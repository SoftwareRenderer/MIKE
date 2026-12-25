package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mike/backend/git"
	"mike/backend/store"
	"mike/backend/testutil/testgit"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
)

// mustRun executes a command in dir, failing the test on error.
func mustRun(t *testing.T, dir, cmd string, args ...string) {
	t.Helper()
	c := exec.Command(cmd, args...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", cmd, args, err, out)
	}
}

// initGitRepo creates a git repo at path with one committed file.
func initGitRepo(t *testing.T, path string) {
	t.Helper()
	testgit.RepoAt(t, path)
}

// initGitRepoTemp creates a temp directory, initializes a bare git repo there
// (no commits, no user config), and returns the repo path.
func initGitRepoTemp(t *testing.T) string {
	t.Helper()
	return testgit.EmptyRepo(t)
}

// createFile creates a file with the given name and content inside repoPath.
func createFile(t *testing.T, repoPath, filename, content string) {
	t.Helper()
	fullPath := filepath.Join(repoPath, filename)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", filename, err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write file %s: %v", filename, err)
	}
}

// stagedFiles returns the names of files staged in the index.
func stagedFiles(t *testing.T, repoPath string) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", repoPath, "diff", "--cached", "--name-only").Output()
	if err != nil {
		t.Fatalf("git diff --cached: %v: %s", err, out)
	}
	var files []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	return files
}

// createWorktreeAt creates a git worktree at worktreePath with the given branch.
func createWorktreeAt(t *testing.T, projectPath, worktreePath, branch string) {
	t.Helper()
	mustRun(t, projectPath, "git", "worktree", "add", "-B", branch, worktreePath)
}

// gitTestStore creates a temp store and registers cleanup.
func gitTestStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	s := teststore.StoreIn(t, dbPath)
	return s
}

// newTestGitHandler creates a GitHandler backed by a temporary store, config, and
// worktree manager with config values set so ConfigStore.Config() succeeds.
func newTestGitHandler(t *testing.T) (*GitHandler, *store.Store, *git.WorktreeManager, string) {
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
	h := NewGitHandler(s, wm)

	return h, s, wm, worktreesDir
}

// newTestGitMux creates a ServeMux wired with the four git handler routes so
// that {projectID} and {taskID} path values are populated automatically.
func newTestGitMux(h *GitHandler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{projectID}/git/log", h.HandleLog)
	mux.HandleFunc("GET /api/projects/{projectID}/git/diff", h.HandleDiff)
	mux.HandleFunc("GET /api/projects/{projectID}/git/diff/file", h.HandleProjectDiffFile)
	mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/git/log", h.HandleTaskLog)
	mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/diff", h.HandleTaskDiff)
	return mux
}

// doRequest sends a request through the mux and returns the recorded response.
func doRequest(t *testing.T, mux *http.ServeMux, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// newStageRequest builds one stage request naming every path given, as the panel does.
func newStageRequest(t *testing.T, target string, stage bool, paths ...string) *http.Request {
	t.Helper()
	stageStr := "true"
	if !stage {
		stageStr = "false"
	}
	quoted := make([]string, 0, len(paths))
	for _, path := range paths {
		quoted = append(quoted, `"`+path+`"`)
	}
	body := strings.NewReader(`{"paths": [` + strings.Join(quoted, ", ") + `], "stage": ` + stageStr + `}`)
	req := httptest.NewRequest("POST", target, body)
	req.Header.Set("Content-Type", "application/json")
	return req
}

// decodeBatchAnswer reads what a batch git write answered.
func decodeBatchAnswer(t *testing.T, rec *httptest.ResponseRecorder) gitBatchAnswer {
	t.Helper()
	var answer gitBatchAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decode answer: %v (body %s)", err, rec.Body.String())
	}
	return answer
}

// TestGitRefValidation is the ref-injection matrix for every git route that takes a ref:
// project log/diff and task log/diff. A ref lands on a git command line, so two families
// of value must be rejected before that happens — option-looking refs ("-foo",
// "--format=json"), which git would parse as flags, and the rev-syntax characters git
// itself would reinterpret ("~", "^", ":", ".."). Each target carries its own fixture
// because the task routes resolve the ref inside a worktree that has to exist, and each carries the
// spellings it must answer 200 for, which is what proves the 400s come from validation and not from a
// broken route.

// acceptedRef is one ref spelling a route must answer 200 for, with what that answer must hold.
// `query` is the route's whole query string, because each route names its refs differently.
type acceptedRef struct {
	query string
	check func(*testing.T, *httptest.ResponseRecorder)
}

var invalidBranchChars = []string{"~", "^", ":", "?", "*", "[", "\\", " ", "feat..branch"}

// TestHandleProjectStagePaths_DashPrefixedPathIsAFileNotASwitch: every path rides behind `--`, so
// git reads it as a name. Both directions are asserted — a dash-named file reaches the
// index, and a path spelled like a switch is refused as a missing file rather than obeyed as one.
// The ignored file is the witness for the second half: only a force-add could have staged it.
//
// The task route stages through the same stagePaths and needs no copy of these two rows;
// TestHandleStagePaths_StagesEveryPathInOneRequest (git_stage_test.go) is what pins the directory
// that batch runs in.
func TestHandleProjectStagePaths_DashPrefixedPathIsAFileNotASwitch(t *testing.T) {
	for _, tt := range []struct {
		name string
		// plant writes what the repository holds before the request names it.
		plant func(t *testing.T, repoPath string)
		path  string
		// wantApplied/wantFailed are the answer's two lists.
		wantApplied []string
		wantFailed  []string
		// index asserts what the index holds afterwards.
		index func(*testing.T, []string)
	}{
		{
			name:        "a dash-named file is staged",
			plant:       func(t *testing.T, repoPath string) { createFile(t, repoPath, "-dash-file.txt", "content\n") },
			path:        "-dash-file.txt",
			wantApplied: []string{"-dash-file.txt"},
			index: func(t *testing.T, staged []string) {
				t.Helper()
				if slices.Contains(staged, "-dash-file.txt") {
					return
				}
				t.Errorf("expected %q to be staged, got: %v", "-dash-file.txt", staged)
			},
		},
		{
			name: "a path spelled like a switch is refused as a path",
			plant: func(t *testing.T, repoPath string) {
				createFile(t, repoPath, ".gitignore", "ignored.txt\n")
				createFile(t, repoPath, "ignored.txt", "only a force-add would stage this\n")
			},
			path:       "-f",
			wantFailed: []string{"-f"},
			index: func(t *testing.T, staged []string) {
				t.Helper()
				if len(staged) != 0 {
					t.Errorf("-f reached git as a flag: the index holds %v", staged)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repoPath := initGitRepoTemp(t)
			s := gitTestStore(t)
			if err := s.CreateProject(&types.Project{ID: "test-proj", Name: "test", Path: repoPath}); err != nil {
				t.Fatalf("create project: %v", err)
			}
			tt.plant(t, repoPath)

			h := &GitHandler{store: s}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/projects/{projectID}/git/stage", h.HandleProjectStagePaths)

			req := newStageRequest(t, "/api/projects/test-proj/git/stage", true, tt.path)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			answer := decodeBatchAnswer(t, rec)
			if strings.Join(answer.Applied, "|") != strings.Join(tt.wantApplied, "|") {
				t.Errorf("applied = %v, want %v", answer.Applied, tt.wantApplied)
			}
			if len(answer.Failed) != len(tt.wantFailed) {
				t.Fatalf("failed = %v, want %v", answer.Failed, tt.wantFailed)
			}
			for i, f := range answer.Failed {
				if f.Path != tt.wantFailed[i] {
					t.Errorf("failed[%d] = %q, want %q", i, f.Path, tt.wantFailed[i])
				}
			}
			tt.index(t, stagedFiles(t, repoPath))
		})
	}
}

func TestHandleCheckout_DashPrefix(t *testing.T) {
	h, s, _, _ := newTestGitHandler(t)

	projPath := t.TempDir()
	initGitRepo(t, projPath)
	proj := &types.Project{ID: "checkout-proj", Name: "checkout-proj", Path: projPath}
	if err := s.CreateProject(proj); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/git/checkout", h.HandleCheckout)
	body := strings.NewReader(`{"branch": "-foo"}`)
	req := httptest.NewRequest("POST", "/api/projects/checkout-proj/git/checkout", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for dash-prefixed checkout branch, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestHandleBranchesNamesTheWorktreeHoldingEachRef is the branch listing's holder contract: the
// screen decides what it can check out from the holder the route reports, never from the ref's name.
// One checkout, one worktree per held ref, and the task rows behind some of them: a branch the
// project itself has checked out is not a holder, a free branch names none, a branch another
// worktree holds names that worktree, a held task branch names the task whose row owns it (a row
// with nothing to open is a dead row), and a held branch no task row owns names no task.
func TestHandleBranchesNamesTheWorktreeHoldingEachRef(t *testing.T) {
	h, s, _, _ := newTestGitHandler(t)

	projPath := t.TempDir()
	initGitRepo(t, projPath)
	testgit.Git(t, projPath, "branch", "free-branch")
	head := strings.TrimSpace(testgit.GitOutput(t, projPath, "rev-parse", "--abbrev-ref", "HEAD"))
	testgit.Git(t, projPath, "worktree", "add", "-q", "-b", "task/held-there", filepath.Join(t.TempDir(), "task-worktree"), "HEAD")

	if err := s.CreateProject(&types.Project{ID: "branches-holder-proj", Name: "branches-holder-proj", Path: projPath}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(&types.Task{
		ID: "branches-task-row", ProjectID: "branches-holder-proj", Title: "keep", Status: types.StatusBacklog,
		Branch: "task/keep-this-one",
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := s.CreateTask(&types.Task{
		ID: "branches-thread-row", ProjectID: "branches-holder-proj", Title: "thread", Status: types.StatusBacklog,
	}); err != nil {
		t.Fatalf("create thread-owning task: %v", err)
	}
	if err := s.CreateThread(&types.TaskThread{
		TaskID: "branches-thread-row", Name: "Main", GitBranch: "task/thread-held",
	}); err != nil {
		t.Fatalf("create Main thread: %v", err)
	}
	testgit.Git(t, projPath, "branch", "task/thread-held")
	testgit.Git(t, projPath, "worktree", "add", "-q", "-b", "task/keep-this-one", filepath.Join(t.TempDir(), "held"), "HEAD")
	// This ref is held by a worktree with no task row behind it.
	testgit.Git(t, projPath, "worktree", "add", "-q", "-b", "unclaimed", filepath.Join(t.TempDir(), "mine"), "HEAD")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{projectID}/git/branches", h.HandleBranches)
	rr := doRequest(t, mux, http.MethodGet, "/api/projects/branches-holder-proj/git/branches")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 listing branches, got %d: %s", rr.Code, rr.Body.String())
	}

	var refs []struct {
		Name     string `json:"name"`
		Worktree string `json:"worktree"`
		TaskID   string `json:"task_id"`
	}
	if err := json.UnmarshalRead(rr.Body, &refs); err != nil {
		t.Fatalf("decode branch rows: %v: %s", err, rr.Body.String())
	}
	holder := map[string]string{}
	taskOf := map[string]string{}
	for _, ref := range refs {
		holder[ref.Name] = ref.Worktree
		taskOf[ref.Name] = ref.TaskID
	}

	if _, ok := holder[head]; !ok {
		t.Fatalf("the checked-out branch is missing from the listing: %+v", holder)
	}
	if holder[head] != "" {
		t.Errorf("the checkout itself reported a holder %q; the screen must still be able to show its own branch", holder[head])
	}
	if got, ok := holder["free-branch"]; !ok || got != "" {
		t.Errorf("free-branch: holder %q (present %v), want no holder", got, ok)
	}
	if holder["task/held-there"] == "" {
		t.Errorf("a branch a second worktree holds reported no holder: %+v", holder)
	}
	if taskOf["task/keep-this-one"] != "branches-task-row" {
		t.Errorf("a held task branch naming no task is a row with nothing to open; got %q", taskOf["task/keep-this-one"])
	}
	if taskOf["task/thread-held"] != "branches-thread-row" {
		t.Errorf("a branch held by a task-named thread names %q, want its task", taskOf["task/thread-held"])
	}
	if taskOf["unclaimed"] != "" {
		t.Errorf("a branch no task row owns must not name a task, got %q", taskOf["unclaimed"])
	}
}

// storeGitProject stores the project row the route helpers above resolve.
func storeGitProject(t *testing.T, s *store.Store, id, projPath string) {
	t.Helper()
	if err := s.CreateProject(&types.Project{ID: id, Name: id, Path: projPath}); err != nil {
		t.Fatal(err)
	}
}
