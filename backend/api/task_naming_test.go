package api

// The create route is where a task gets its two names: the title from the prompt's first line and, a
// request later, the words the model chose for its branch. These tests hold the route's half of that —
// who may ask, and who may write the name column.

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"mike/backend/exec"
	"mike/backend/git"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
)

// namingLLM is the mock the create route's naming request reaches: it answers both lines at once and
// records nothing else, so a test reads the row back rather than the wire.
func namingLLM(t *testing.T, answer string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` +
			quoteAnswer(answer) + `,"finish_reason":"stop"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func quoteAnswer(s string) string { return strconv.Quote(s) }

func namingHarness(t *testing.T, answer string) (*http.ServeMux, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := dir + "/test.db"
	s := teststore.StoreIn(t, dbPath)
	srv := namingLLM(t, answer)

	s.SetConfigValue("providers", `[{"name":"namer","display_name":"Namer","url":"`+srv.URL+`","models":[{"name":"m1","reasoning_effort":"off"}],"concurrency":1}]`)
	s.SetConfigValue("worker_provider", "")
	s.SetConfigValue("worker_model", "")
	s.SetConfigValue("utility_provider", "namer")
	s.SetConfigValue("utility_model", "m1")

	cfgStore := teststore.ConfigStore(t, s, dbPath)
	cfgStore.SetWorkspaceDirOverride(dir + "/worktrees")
	wm := git.NewWorktreeManager(s, cfgStore)
	boardMgr := stream.NewAppStreamManager(s, wm)
	te := exec.NewTaskExecutor(exec.Deps{Store: s, ConfigStore: cfgStore, AppStreamMgr: boardMgr, WorktreeMgr: wm})
	h := NewTaskHandler(TaskDeps{Store: s, BoardStream: boardMgr, ConfigStore: cfgStore, Executor: te, WorktreeMgr: wm})

	projPath := t.TempDir()
	initGitRepo(t, projPath)
	if err := s.CreateProject(&types.Project{ID: "naming-proj", Name: "Naming", Path: projPath}); err != nil {
		t.Fatal(err)
	}
	return newTaskMux(h), s, "naming-proj"
}

// createNamingTask posts one task and answers with its id.
func createNamingTask(t *testing.T, mux *http.ServeMux, projectID, prompt string) string {
	t.Helper()
	rr := doTaskRequest(t, mux, http.MethodPost, "/api/projects/"+projectID+"/tasks", map[string]any{"prompt": prompt})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("parse created task: %v", err)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatal("the created task came back with no id")
	}
	return id
}

// waitForBranchName reads the row back until the naming answer landed, or the test says it never will.
func waitForBranchName(t *testing.T, s *store.Store, projectID, taskID, want string) *types.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		task, err := s.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("read task: %v", err)
		}
		if task.BranchName == want {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	task, _ := s.Task(projectID, taskID)
	t.Fatalf("branch_name = %q after the naming call, want %q (title=%q title_generating=%v)",
		task.BranchName, want, task.Title, task.TitleGenerating)
	return nil
}

// A prompt short enough to be its own title gets no spinner and no model-written title, but the same request
// is what names the task's branch.
func TestShortPromptTaskStillGetsAModelBranchName(t *testing.T) {
	mux, s, projectID := namingHarness(t, "Ignored title\nfix login bug")

	taskID := createNamingTask(t, mux, projectID, "fix the login bug")

	task, err := s.Task(projectID, taskID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if task.TitleGenerating {
		t.Error("a prompt that is its own title grew a spinner anyway")
	}
	if task.Title != "fix the login bug" {
		t.Errorf("title = %q, want the prompt's first line", task.Title)
	}

	task = waitForBranchName(t, s, projectID, taskID, "fix-login-bug")
	if task.Title != "fix the login bug" {
		t.Errorf("title = %q; this task never asked for a title, so the model's line should not have landed", task.Title)
	}
}

// A long-enough prompt does ask for a title, and one request answers for both names.
func TestLongPromptTaskTakesBothNamesFromOneCall(t *testing.T) {
	mux, s, projectID := namingHarness(t, "Fix the login bug\nfix login bug")

	taskID := createNamingTask(t, mux, projectID, "please fix the login bug that appears when the session expires and the page reloads")

	task := waitForBranchName(t, s, projectID, taskID, "fix-login-bug")
	if task.Title != "Fix the login bug" {
		t.Errorf("title = %q, want the model's line", task.Title)
	}
	if task.TitleGenerating {
		t.Error("title_generating stayed set after the answer")
	}
}

// The name column is the model's to fill, through the judge. A request body that brings one would name a
// branch no model chose and no judge accepted.
func TestCreateTaskRefusesABranchNameFromTheBody(t *testing.T) {
	mux, _, projectID := namingHarness(t, "Fix the login bug\nfix login bug")

	rr := doTaskRequest(t, mux, http.MethodPost, "/api/projects/"+projectID+"/tasks", map[string]any{
		"prompt":      "please fix the login bug that appears when the session expires and the page reloads",
		"branch_name": "someone-elses-name",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("parse created task: %v", err)
	}
	if got, _ := created["branch_name"].(string); got != "" {
		t.Fatalf("the created task came back named %q; a body cannot name a branch", got)
	}
}
