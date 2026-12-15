package api

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/exec"
	"mike/backend/git"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/testutil/testgit"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
)

// newTestTaskHandler creates a minimal TaskHandler backed by a temporary store.
func newTestTaskHandler(t *testing.T) (*TaskHandler, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	worktreesDir := filepath.Join(dir, "worktrees")
	if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	s := teststore.StoreIn(t, dbPath)

	s.SetConfigValue("providers", "[]")
	s.SetConfigValue("worker_provider", "")
	s.SetConfigValue("worker_model", "")
	s.SetConfigValue("utility_provider", "")
	s.SetConfigValue("utility_model", "")

	cfgStore := teststore.ConfigStore(t, s, dbPath)
	cfgStore.SetWorkspaceDirOverride(worktreesDir)
	wm := git.NewWorktreeManager(s, cfgStore)
	boardMgr := stream.NewAppStreamManager(s, wm)
	h := NewTaskHandler(TaskDeps{Store: s, BoardStream: boardMgr, ConfigStore: cfgStore, WorktreeMgr: wm})

	return h, s, worktreesDir
}

// newTaskMux creates a ServeMux wired with task handler routes.
func newTaskMux(h *TaskHandler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{projectID}/tasks", h.HandleList)
	mux.HandleFunc("POST /api/projects/{projectID}/tasks", h.HandleList)
	mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}", h.HandleByID)
	mux.HandleFunc("PUT /api/projects/{projectID}/tasks/{taskID}", h.HandleByID)
	mux.HandleFunc("DELETE /api/projects/{projectID}/tasks/{taskID}", h.HandleByID)
	return mux
}

// doTaskRequest sends a request through the task mux and returns the response.
func doTaskRequest(t *testing.T, mux *http.ServeMux, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// setupTaskValidationProject creates a project and task for PUT validation tests.
func setupTaskValidationProject(t *testing.T, h *TaskHandler, s *store.Store) {
	t.Helper()
	projPath := t.TempDir()
	proj := &types.Project{ID: "task-val-proj", Name: "task-val-proj", Path: projPath}
	if err := s.CreateProject(proj); err != nil {
		t.Fatal(err)
	}
	task := &types.Task{
		ID:        "task-val-task",
		ProjectID: proj.ID,
		Title:     "validation task",
		Status:    types.StatusBacklog,
		Branch:    "main",
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatal(err)
	}
}

// --- POST create: operating_mode is the only spelling of the mode ---
//
// The refusal is what an old client sees; converting the alias instead would let it keep winning
// over an explicit operating_mode in the same body.
func TestTaskHandler_POST_RefusesTheRetiredPlanMode(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	if err := s.CreateProject(&types.Project{ID: "pm-proj", Name: "pm-proj", Path: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	mux := newTaskMux(h)

	for _, body := range []map[string]any{
		{"prompt": "Fix the CLI flag", "plan_mode": true},
		{"prompt": "Fix the CLI flag", "plan_mode": false},
		{"prompt": "Fix the CLI flag", "plan_mode": true, "operating_mode": "act"},
		{"prompt": "Fix the CLI flag", "plan_mode": "yes"},
	} {
		rr := doTaskRequest(t, mux, http.MethodPost, "/api/projects/pm-proj/tasks", body)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("plan_mode=%v: status = %d, want 400: %s", body["plan_mode"], rr.Code, rr.Body.String())
			continue
		}
		if !strings.Contains(rr.Body.String(), "operating_mode") {
			t.Errorf("refusal %q does not name the field to send instead", rr.Body.String())
		}
	}

	// The retired field is refused before anything is written: the four bodies above created no rows.
	tasks, err := s.GetTasksByProject("pm-proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Errorf("%d tasks were created by refused requests, want none", len(tasks))
	}

	rr := doTaskRequest(t, mux, http.MethodPost, "/api/projects/pm-proj/tasks",
		map[string]any{"prompt": "Fix the CLI flag", "operating_mode": "plan"})
	if rr.Code != http.StatusCreated {
		t.Fatalf("operating_mode=plan: status = %d, want 201: %s", rr.Code, rr.Body.String())
	}
	var created types.Task
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.OperatingMode != types.ModePlan {
		t.Errorf("operating_mode = %q, want %q", created.OperatingMode, types.ModePlan)
	}
}

// TestTaskHandler_PUT_RefValidation is the whole validation matrix for the three
// git-facing fields of PUT /api/projects/{projectID}/tasks/{taskID}. All three reach a
// git command line, so each must be rejected before it becomes an argument: dash-prefixed
// values (option injection), range/ref operators and spaces, and — for branch — the empty
// string. The accepted rows close the loop twice: the value reads back off the stored task,
// which is what separates "validated" from "silently dropped", and it comes back in the
// response body under its wire name, which is what the panel re-renders.
func TestTaskHandler_PUT_RefValidation(t *testing.T) {
	// stored reads a field back off the task so an accepted row can prove it landed.
	stored := map[string]func(task *types.Task) string{
		"branch":     func(task *types.Task) string { return task.Branch },
		"base_ref":   func(task *types.Task) string { return task.BaseRef },
		"branch_tip": func(task *types.Task) string { return task.BranchTip },
	}

	cases := []struct {
		field string
		value string
		want  int
	}{
		// branch: ValidateBranchName is the tighter of the two validators.
		{"branch", "-f", http.StatusBadRequest},
		{"branch", "--format=json", http.StatusBadRequest},
		{"branch", "", http.StatusBadRequest},
		{"branch", "feat~1", http.StatusBadRequest},
		{"branch", "feat^head", http.StatusBadRequest},
		{"branch", "feat:branch", http.StatusBadRequest},
		{"branch", "feat branch", http.StatusBadRequest},
		{"branch", "feat..branch", http.StatusBadRequest},
		{"branch", "feature/my-branch", http.StatusOK},

		// base_ref: a rev, so ValidateGitRef applies.
		{"base_ref", "-f", http.StatusBadRequest},
		{"base_ref", "-C/tmp/evil", http.StatusBadRequest},
		{"base_ref", "--dry-run", http.StatusBadRequest},
		{"base_ref", "feat~1", http.StatusBadRequest},
		{"base_ref", "feat..branch", http.StatusBadRequest},
		{"base_ref", "feat branch", http.StatusBadRequest},
		{"base_ref", "main", http.StatusOK},
		{"base_ref", "origin/feature-branch", http.StatusOK},

		// branch_tip: a commit, still validated for the same reason.
		{"branch_tip", "-f", http.StatusBadRequest},
		{"branch_tip", "-C/tmp/evil", http.StatusBadRequest},
		{"branch_tip", "--dry-run", http.StatusBadRequest},
		{"branch_tip", "abc~1", http.StatusBadRequest},
		{"branch_tip", "abc..def", http.StatusBadRequest},
		{"branch_tip", "abc def", http.StatusBadRequest},
		{"branch_tip", "abc123def456", http.StatusOK},
		{"branch_tip", "feature-branch", http.StatusOK},
		{"branch_tip", "task/frost-amber-quartz", http.StatusOK},
	}

	slug := strings.NewReplacer("/", "_", " ", "_", "~", "_", "^", "_", ":", "_", "-", "dash-")

	for _, tc := range cases {
		t.Run(tc.field+"/"+slug.Replace(tc.value), func(t *testing.T) {
			// A fresh store per row: rows stay independent, and the accepted write in a
			// row cannot be masked by the row before it.
			h, s, _ := newTestTaskHandler(t)
			setupTaskValidationProject(t, h, s)

			rr := doTaskRequest(t, newTaskMux(h), "PUT",
				"/api/projects/task-val-proj/tasks/task-val-task",
				map[string]string{tc.field: tc.value})
			if rr.Code != tc.want {
				t.Fatalf("%s=%q: status = %d, want %d; body: %s", tc.field, tc.value, rr.Code, tc.want, rr.Body.String())
			}
			if tc.want != http.StatusOK {
				return
			}

			task, err := s.GetTask("task-val-proj", "task-val-task")
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			if got := stored[tc.field](task); got != tc.value {
				t.Errorf("%s = %q after the accepted update, want %q", tc.field, got, tc.value)
			}
			// The body is what the panel re-renders, so the accepted value has to come back in it
			// under the field's wire name, not only in the row.
			var echoed map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &echoed); err != nil {
				t.Fatalf("decode the answer: %v\n%s", err, rr.Body.String())
			}
			if echoed[tc.field] != tc.value {
				t.Errorf("the response echoes %s = %v, want %q", tc.field, echoed[tc.field], tc.value)
			}
		})
	}
}

// --- Every field of one body is validated before any of it is written ---

// TestTaskHandler_PUT_EveryFieldIsValidatedBeforeAnyIsWritten covers the batch shape the panel sends:
// the accepted rows prove three git-facing refs land together, and the refused row proves a body is
// all-or-nothing — the two valid refs beside an invalid one reach neither the response nor the row,
// so a card never ends up half-moved by a request that failed.
func TestTaskHandler_PUT_EveryFieldIsValidatedBeforeAnyIsWritten(t *testing.T) {
	for _, tt := range []struct {
		name   string
		fields map[string]string
		want   int
		// stored is what each named field must hold afterwards.
		stored map[string]string
	}{
		{
			name:   "three valid refs land together",
			fields: map[string]string{"branch": "feature/test", "base_ref": "main", "branch_tip": "abc123"},
			want:   http.StatusOK,
			stored: map[string]string{"branch": "feature/test", "base_ref": "main", "branch_tip": "abc123"},
		},
		{
			name:   "one invalid ref costs the whole body",
			fields: map[string]string{"branch": "feature/test", "base_ref": "main", "branch_tip": "-f"},
			want:   http.StatusBadRequest,
			// The task as setupTaskValidationProject wrote it: none of the body reached the row.
			stored: map[string]string{"branch": "main", "base_ref": "", "branch_tip": ""},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, s, _ := newTestTaskHandler(t)
			setupTaskValidationProject(t, h, s)

			rr := doTaskRequest(t, newTaskMux(h), "PUT",
				"/api/projects/task-val-proj/tasks/task-val-task", tt.fields)
			if rr.Code != tt.want {
				t.Fatalf("body %v: status = %d, want %d; body: %s", tt.fields, rr.Code, tt.want, rr.Body.String())
			}

			task, err := s.GetTask("task-val-proj", "task-val-task")
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			stored := map[string]string{
				"branch": task.Branch, "base_ref": task.BaseRef, "branch_tip": task.BranchTip,
			}
			for field, want := range tt.stored {
				if stored[field] != want {
					t.Errorf("%s = %q, want %q", field, stored[field], want)
				}
			}
		})
	}
}

// TestWorktreeExistsReflectsTheWorktreeDirectory: the board's list and one task's own answer both
// report whether the task's worktree directory is on disk, from the same path, through two entry
// points. Both are asserted in both directions: a row that claims a worktree the editor cannot open
// is as broken as one that hides a worktree that is there.
func TestWorktreeExistsReflectsTheWorktreeDirectory(t *testing.T) {
	for _, tt := range []struct {
		name string
		fill func(tasks []types.Task, workspaceDir string)
	}{
		{"the board's list", func(tasks []types.Task, workspaceDir string) {
			EnrichWorktreeExists(tasks, workspaceDir)
		}},
		{"one task's answer", func(tasks []types.Task, workspaceDir string) {
			for i := range tasks {
				enrichTaskWorktree(&tasks[i], workspaceDir)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const projectID = "test-project"
			workspace := t.TempDir()
			// Only task-1 has a worktree: workspaceDir/projectID/taskID, the one layout
			// backend/git owns.
			if err := os.MkdirAll(filepath.Join(workspace, projectID, "task-1"), 0o755); err != nil {
				t.Fatal(err)
			}

			tasks := []types.Task{
				{ID: "task-1", ProjectID: projectID},
				{ID: "task-2", ProjectID: projectID},
			}
			tt.fill(tasks, workspace)

			if !tasks[0].WorktreeExists {
				t.Error("the task with a worktree directory reported worktree_exists=false")
			}
			if tasks[1].WorktreeExists {
				t.Error("the task with no worktree directory reported worktree_exists=true")
			}
		})
	}
}

// newTaskHandlerWithExecutor builds a TaskHandler wired to a real executor,
// backed by a temp git repo (needed for subtask worktree/branch setup).
func newTaskHandlerWithExecutor(t *testing.T) (*TaskHandler, *store.Store, string) {
	t.Helper()
	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo")
	worktreesDir := filepath.Join(tmpDir, "worktrees")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	testgit.Git(t, repoDir, "init")
	testgit.Git(t, repoDir, "config", "user.email", "test@test.com")
	testgit.Git(t, repoDir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, repoDir, "add", "README.md")
	testgit.Git(t, repoDir, "commit", "-m", "Initial")

	dbPath := filepath.Join(tmpDir, "test.db")
	s := teststore.StoreIn(t, dbPath)

	s.SetConfigValue("providers", "[]")
	s.SetConfigValue("worker_provider", "")
	s.SetConfigValue("worker_model", "")
	s.SetConfigValue("utility_provider", "")
	s.SetConfigValue("utility_model", "")

	cfgStore := teststore.ConfigStore(t, s, dbPath)
	cfgStore.SetWorkspaceDirOverride(worktreesDir)

	projID := "proj-auto-start"
	proj := &types.Project{ID: projID, Name: "auto-start", Path: repoDir}
	if err := s.CreateProject(proj); err != nil {
		t.Fatal(err)
	}

	worktreeMgr := git.NewWorktreeManager(s, cfgStore)
	boardMgr := stream.NewAppStreamManager(s, worktreeMgr)

	executor := exec.NewTaskExecutor(exec.Deps{
		Store:        s,
		ConfigStore:  cfgStore,
		AppStreamMgr: boardMgr,
		WorktreeMgr:  worktreeMgr,
	})
	h := NewTaskHandler(TaskDeps{Store: s, BoardStream: boardMgr, ConfigStore: cfgStore,
		Executor: executor, WorktreeMgr: worktreeMgr})
	return h, s, projID
}

// createChainTask creates a task for chain tests. When seed is true, the
// task's thread is seeded with a user + assistant message pair so StartTask
// persists state and returns early without invoking the LLM.
func createChainTask(t *testing.T, s *store.Store, projectID, id, title string, status types.Status, execState types.ExecutionState, parentID, threadID string, seed bool) {
	t.Helper()
	now := time.Now().UTC()
	task := &types.Task{
		ID: id, ProjectID: projectID, Title: title, Prompt: title + " prompt",
		Status: status, ExecutionState: execState, ParentTaskID: parentID,
		LlamaServerURL: "http://localhost:8080", ModelName: "test-model",
		OperatingMode: "act", CurrentThreadID: threadID,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatal(err)
	}
	if seed && threadID != "" {
		for _, m := range []*types.TaskMessage{
			{ID: id + "-u", TaskID: id, ThreadID: threadID, Role: "user", Content: task.Prompt, CreatedAt: now},
			{ID: id + "-a", TaskID: id, ThreadID: threadID, Role: "assistant", Content: "Done.", CreatedAt: now},
		} {
			if err := s.CreateTaskMessage(m); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func postToMux(t *testing.T, mux *http.ServeMux, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.MarshalWrite(&buf, body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// --- A created row takes no field the product owns ---

// TestTaskHandler_POST_CannotClaimAFieldTheProductOwns: the model's mark on a title is set by the
// title generator, and the memory peak is a reading the sandbox layer takes from a container as it is
// removed. Neither is a caller's to send, so a created row carries neither however the body spells
// them — a body that could claim them could make a typed title read as the model's, or a task that
// never ran read as one that filled its container.
func TestTaskHandler_POST_CannotClaimAFieldTheProductOwns(t *testing.T) {
	for _, tt := range []struct {
		name string
		body map[string]any
		// check reads the stored row and fails on anything the body claimed.
		check func(*testing.T, *types.Task)
	}{
		{
			name: "the model's mark on a title",
			body: map[string]any{"title": "typed by hand", "prompt": "typed by hand", "title_llm": true},
			check: func(t *testing.T, stored *types.Task) {
				if stored.TitleLLM {
					t.Errorf("a created row took the model's mark from the body")
				}
			},
		},
		{
			name: "a measured memory peak",
			body: map[string]any{"title": "seeded peak", "sandbox_memory_peak_mb": 99999},
			check: func(t *testing.T, stored *types.Task) {
				if stored.SandboxMemoryPeakMB != 0 {
					t.Errorf("created task carries peak %d MB, want 0", stored.SandboxMemoryPeakMB)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, s, worktreesDir := newTestTaskHandler(t)
			proj := &types.Project{ID: "claim-proj", Name: "claim", Path: filepath.Join(worktreesDir, "claim")}
			if err := s.CreateProject(proj); err != nil {
				t.Fatal(err)
			}

			rr := doTaskRequest(t, newTaskMux(h), http.MethodPost, "/api/projects/claim-proj/tasks", tt.body)
			if rr.Code != http.StatusCreated {
				t.Fatalf("create task: %d %s", rr.Code, rr.Body.String())
			}
			var created types.Task
			if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
				t.Fatalf("parse created task: %v", err)
			}

			stored, err := s.GetTask(proj.ID, created.ID)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			tt.check(t, stored)
		})
	}
}

// parentWithStagedWork builds the ordinary Review state: work staged but not committed.
func parentWithStagedWork(t *testing.T, h *TaskHandler, projID, repoDir, id string) (*types.Task, string) {
	t.Helper()
	base := strings.TrimSpace(testgit.GitOutput(t, repoDir, "rev-parse", "--abbrev-ref", "HEAD"))
	task := &types.Task{
		ID: id, ProjectID: projID, Title: "parent " + id, Prompt: "work",
		Status: types.StatusReview, Branch: "task/" + id, BaseRef: base, CurrentThreadID: "thread-" + id,
	}
	if err := h.store.CreateTask(task); err != nil {
		t.Fatalf("create parent: %v", err)
	}
	wtPath, _, err := h.worktreeMgr.CreateWorktree(projID, task.ID, task.Branch, "")
	if err != nil {
		t.Fatalf("parent worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "README.md"), []byte("# Test\nthe parent's edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "parent_note.md"), []byte("written by the parent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, wtPath, "add", "README.md", "parent_note.md")
	return task, base
}

// subtaskMergedInto commits one file on a branch cut from the parent, and merges it.
func subtaskMergedInto(t *testing.T, h *TaskHandler, projID string, parent *types.Task, childID, file string) error {
	t.Helper()
	child := &types.Task{
		ID: childID, ProjectID: projID, Title: "child " + childID, Prompt: "work",
		Status: types.StatusReview, Branch: "task/" + childID, ParentTaskID: parent.ID, CurrentThreadID: "thread-" + childID,
	}
	if err := h.store.CreateTask(child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	childWT, _, err := h.worktreeMgr.CreateWorktree(projID, child.ID, child.Branch, parent.Branch)
	if err != nil {
		t.Fatalf("child worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(childWT, file), []byte("written by the subtask\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, childWT, "add", file)
	testgit.Git(t, childWT, "commit", "-m", "subtask work")
	return h.executor.MergeBranch(projID, child.ID, child)
}

func postCommitAndDone(t *testing.T, h *TaskHandler, projID, taskID string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/commit", h.HandleCommitAndDone)
	body, _ := json.Marshal(map[string]string{"commit_message": "the parent's commit"})
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+taskID+"/commit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// --- base_ref is a root task's own: nesting a task drops it ---

// TestNestingATaskDropsItsBaseBranch: a subtask's baseline is its parent's branch, decided when it
// runs, so a base_ref on a nested task is a baseline that no longer exists. Both ways a task becomes
// nested — created under a parent, and re-parented by an update — clear the field.
func TestNestingATaskDropsItsBaseBranch(t *testing.T) {
	for _, tt := range []struct {
		name string
		// nest makes the row a subtask and returns how it was nested, for the failure message.
		nest func(t *testing.T, h *TaskHandler, s *store.Store, parentID string) string
	}{
		{
			name: "created under a parent",
			nest: func(t *testing.T, h *TaskHandler, s *store.Store, parentID string) string {
				rr := doTaskRequest(t, newTaskMux(h), http.MethodPost, "/api/projects/task-val-proj/tasks",
					map[string]any{"prompt": "Part of the plan", "parent_task_id": parentID, "base_ref": "test"})
				if rr.Code != http.StatusCreated {
					t.Fatalf("create: status = %d, want 201: %s", rr.Code, rr.Body.String())
				}
				var created types.Task
				if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
					t.Fatal(err)
				}
				if created.ParentTaskID != parentID {
					t.Fatalf("parent_task_id = %q, want %q", created.ParentTaskID, parentID)
				}
				return created.ID
			},
		},
		{
			name: "re-parented by an update",
			nest: func(t *testing.T, h *TaskHandler, s *store.Store, parentID string) string {
				mux := newTaskMux(h)
				const path = "/api/projects/task-val-proj/tasks/task-val-task"
				if rr := doTaskRequest(t, mux, http.MethodPut, path,
					map[string]string{"base_ref": "test"}); rr.Code != http.StatusOK {
					t.Fatalf("configure base branch: status = %d: %s", rr.Code, rr.Body.String())
				}
				if rr := doTaskRequest(t, mux, http.MethodPut, path,
					map[string]string{"parent_task_id": parentID}); rr.Code != http.StatusOK {
					t.Fatalf("nest task: status = %d: %s", rr.Code, rr.Body.String())
				}
				return "task-val-task"
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, s, _ := newTestTaskHandler(t)
			setupTaskValidationProject(t, h, s)
			if err := s.CreateTask(&types.Task{
				ID: "nest-parent", ProjectID: "task-val-proj", Title: "parent", Status: types.StatusBacklog,
			}); err != nil {
				t.Fatalf("create parent: %v", err)
			}

			id := tt.nest(t, h, s, "nest-parent")

			stored, err := s.GetTask("task-val-proj", id)
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			if stored.BaseRef != "" {
				t.Errorf("base_ref = %q on a nested task, want empty", stored.BaseRef)
			}
		})
	}
}

// TestGitAuthorOfReadsTheProjectsOwnRepository: the config read is scoped to the repository at this
// row's Path. The layering of the three sources is held by
// TestProjectAuthorIdentityAnswersTheProjectFirst.
func TestGitAuthorOfReadsTheProjectsOwnRepository(t *testing.T) {
	origName, origEmail := git.AuthorIdentity()
	defer git.SetAuthorIdentity(origName, origEmail)
	// An empty HOME keeps this person's own global git config out of the answer.
	t.Setenv("HOME", t.TempDir())

	mine := testgit.Repo(t)
	testgit.Git(t, mine, "config", "user.name", "Repo Person")
	testgit.Git(t, mine, "config", "user.email", "repo@example.com")
	theirs := testgit.Repo(t)
	testgit.Git(t, theirs, "config", "user.name", "Someone Else")
	testgit.Git(t, theirs, "config", "user.email", "other@example.com")

	git.SetAuthorIdentity("Boot Person", "boot@example.com")
	if name, email := gitAuthorOf(&types.Project{ID: "p1", Path: mine, GitAuthorName: "Ada Lovelace"}); name != "Ada Lovelace" || email != "boot@example.com" {
		t.Errorf("the row's half: got %q <%q>, want the row's name over the stamped email", name, email)
	}

	// Unstamped, each half the row does not name comes from its own repository.
	git.SetAuthorIdentity("", "")
	if name, email := gitAuthorOf(&types.Project{ID: "p1", Path: mine, GitAuthorEmail: "ada@example.com"}); name != "Repo Person" || email != "ada@example.com" {
		t.Errorf("an unnamed half: got %q <%q>, want this project's repository to name the person", name, email)
	}
	if name, email := gitAuthorOf(&types.Project{ID: "p2", Path: theirs}); name != "Someone Else" || email != "other@example.com" {
		t.Errorf("a second project: got %q <%q>, want its own repository's identity, not the first project's", name, email)
	}

	// Nothing names an identity anywhere: the pair is empty.
	if name, email := gitAuthorOf(&types.Project{ID: "p3", Path: testgit.EmptyRepo(t)}); name != "" || email != "" {
		t.Errorf("nothing configured: got %q <%q>, want the empty pair", name, email)
	}
}

// TestEnrichWorktreeExistsReadsEachProjectOwnDirectory looks up each task under its own project's
// directory. A single listing shared across projects would report another project's worktree as this
// task's own.
func TestEnrichWorktreeExistsReadsEachProjectOwnDirectory(t *testing.T) {
	workspace := t.TempDir()
	// Each project holds one real worktree and the other project's task name as a plain file, so a
	// lookup against the wrong listing cannot pass by name alone.
	if err := os.MkdirAll(filepath.Join(workspace, "p1", "task-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "p2", "task-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "p1", "task-b"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	tasks := []types.Task{
		{ID: "task-a", ProjectID: "p1"},
		{ID: "task-b", ProjectID: "p1"},
		{ID: "task-b", ProjectID: "p2"},
		{ID: "task-a", ProjectID: "p2"},
	}
	EnrichWorktreeExists(tasks, workspace)

	want := []bool{true, false, true, false}
	for i, w := range want {
		if tasks[i].WorktreeExists != w {
			t.Errorf("%s/%s: worktree_exists=%v, want %v", tasks[i].ProjectID, tasks[i].ID, tasks[i].WorktreeExists, w)
		}
	}
}
