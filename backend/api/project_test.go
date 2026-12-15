package api

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/sandbox"
	"mike/backend/store"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
)

// createBareRepo creates a bare git repository at the given path to act as a
// clone source for tests.
func createBareRepo(t *testing.T, path string) {
	t.Helper()
	cmd := exec.Command("git", "init", "--bare", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, out)
	}
}

// TestRepoNameFromGitURL reads the repository name out of SSH and HTTPS git URLs, and
// out of local paths.
func TestRepoNameFromGitURL(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"https://github.com/org/repo.git", "repo"},
		{"https://github.com/org/repo", "repo"},
		{"https://github.com/org/my.repo.git", "my.repo"},
		{"git@github.com:org/repo.git", "repo"},
		{"ssh://git@github.com/org/repo.git", "repo"},
		{filepath.Join("local", "path", "to", "repo"), "repo"},
	}
	for _, c := range cases {
		got, err := repoNameFromGitURL(c.url)
		if err != nil {
			t.Fatalf("repoNameFromGitURL(%q) error: %v", c.url, err)
		}
		if got != c.want {
			t.Fatalf("repoNameFromGitURL(%q) = %q, want %q", c.url, got, c.want)
		}
	}
	if _, err := repoNameFromGitURL(""); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if _, err := repoNameFromGitURL("/"); err == nil {
		t.Fatal("expected error for root URL")
	}
}

// testProjectHandlerGranted is the fixture carrying the DANGER_ZONE grant — the permission to create
// a project with sandboxing disabled. Production decides it once, at boot (startup.Config.DangerZone,
// injected into NewProjectHandler), so a test names the process it is pretending to have booted
// instead of editing this one's environment. The refusal is what a closed grant produces, and that is
// pinned by TestSandboxCreateDisabledBlockedWithoutDangerZone.
func testProjectHandlerGranted(t *testing.T) (*ProjectHandler, string) {
	t.Helper()
	h, projID := testProjectHandler(t)
	h.dangerZone = sandbox.DangerZone(true)
	return h, projID
}

// TestHandleCreateClone clones a repo into a subdirectory of the target parent and
// creates the project from it.
func TestHandleCreateClone(t *testing.T) {
	h, _ := testProjectHandlerGranted(t)
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "my-remote-repo")
	createBareRepo(t, remote)
	workspace := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	body, _ := json.Marshal(types.CreateProjectRequest{
		Path:   workspace,
		GitURL: remote,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(string(body)))
	rr := httptest.NewRecorder()
	h.HandleCreate(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	var proj types.Project
	if err := json.Unmarshal(rr.Body.Bytes(), &proj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	expectedPath := filepath.Join(workspace, "my-remote-repo")
	if proj.Path != expectedPath {
		t.Fatalf("expected path %q, got %q", expectedPath, proj.Path)
	}
	if proj.Name != "my-remote-repo" {
		t.Fatalf("expected name %q, got %q", "my-remote-repo", proj.Name)
	}
	if !git.IsGitRepo(expectedPath) {
		t.Fatal("cloned path is not a git repository")
	}
	if !proj.Cloned {
		t.Error("a folder this server cloned answered as though the person already had it")
	}
}

// makeCommittedRepo creates a non-bare git repo with `commits` commits at
// path. The file:// form of its URL is returned: cloning a plain local path
// uses git's hardlink optimization (no pack transfer, no progress output),
// while file:// goes through the upload-pack protocol and reports progress.
func makeCommittedRepo(t *testing.T, path string, commits int) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", path}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@test.com")
	runGit("config", "user.name", "Test")
	for i := range commits {
		content := fmt.Sprintf("line %d %s", i, strings.Repeat("x", 512))
		if err := os.WriteFile(filepath.Join(path, "data.txt"), []byte(content), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
		runGit("add", "data.txt")
		runGit("commit", "-m", "commit")
	}
	return "file://" + path
}

// testProjectHandler creates a ProjectHandler with a temporary database for testing.
func testProjectHandler(t *testing.T) (*ProjectHandler, string) {
	t.Helper()
	h, projID, _ := testProjectHandlerWithStore(t)
	return h, projID
}

// mkdirTestTree creates the directory a test plants files in.
func mkdirTestTree(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
}

// testProjectHandlerWithStore also returns the store, for tests that seed tasks and
// messages next to the project.
func testProjectHandlerWithStore(t *testing.T) (*ProjectHandler, string, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	worktreesDir := filepath.Join(dir, "worktrees")
	mkdirTestTree(t, worktreesDir)

	s := teststore.StoreIn(t, dbPath)

	cfgStore := teststore.ConfigStore(t, s, dbPath)

	h := &ProjectHandler{
		store:       s,
		configStore: cfgStore,
		secrets:     s.NewProjectSecrets(nil),
		// The fixtures are t.TempDir() directories under the system temp dir, so declare
		// it as a root the way a real install declares its workspace dir.
		hostRoot: fsutil.NewHostRoot(true, os.TempDir()),
	}

	proj := &types.Project{
		ID:   "test-proj",
		Name: "test",
		Path: dir,
	}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	return h, "test-proj", s
}

// createTestTaskWithMessages creates a task with assistant messages for stats testing.
func createTestTaskWithMessages(t *testing.T, s *store.Store, projID, taskID, modelName, providerName string,
	promptTokens, predictedTokens, cacheTokens, promptMs, predictedMs int,
) {
	t.Helper()
	task := &types.Task{
		ID:        taskID,
		ProjectID: projID,
		Title:     "test task",
		Status:    types.StatusBacklog,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	msg := &types.TaskMessage{
		ID:              taskID + "-msg-1",
		TaskID:          taskID,
		Role:            "assistant",
		Content:         "test response",
		ModelName:       modelName,
		ProviderName:    providerName,
		PromptTokens:    promptTokens,
		PredictedTokens: predictedTokens,
		CacheTokens:     cacheTokens,
		PromptMs:        promptMs,
		PredictedMs:     predictedMs,
		CreatedAt:       time.Now(),
	}
	if err := s.CreateTaskMessage(msg); err != nil {
		t.Fatalf("create message: %v", err)
	}
}

// recordingSandbox answers the project handler's sandbox calls with the batches it was handed, and a build with
// the result or the failure the test put in it.
type recordingSandbox struct {
	stoppedProjects []string
	// removedImages names each project whose image a deletion retired.
	removedImages []string
	result        *sandbox.BuildResult
	err           error
	// watching says whether a preparation is in flight. watch is the queue a viewer is handed.
	watching bool
	watch    chan types.SandboxImageStatus
	// cancelled is what a cancel click is answered with, and cancelCalls counts the clicks.
	cancelled   bool
	cancelCalls int
}

func (r *recordingSandbox) BuildProjectImage(context.Context, *types.Project, func(string)) (*sandbox.BuildResult, error) {
	return r.result, r.err
}

func (r *recordingSandbox) WatchImagePreparation(context.Context, *types.Project) (<-chan types.SandboxImageStatus, bool) {
	if !r.watching {
		return nil, false
	}
	return r.watch, true
}

func (r *recordingSandbox) CancelImagePreparation(*types.Project) bool {
	r.cancelCalls++
	return r.cancelled
}

func (r *recordingSandbox) StopProjectContainers(projectID string, _ []string) {
	r.stoppedProjects = append(r.stoppedProjects, projectID)
}

func (r *recordingSandbox) RemoveProjectImage(projectName string) error {
	r.removedImages = append(r.removedImages, projectName)
	return nil
}

// sseDataFrames is the payload of every `data:` frame of an SSE body, in the order they were written.
func sseDataFrames(body string) []string {
	var frames []string
	for line := range strings.SplitSeq(body, "\n") {
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			frames = append(frames, strings.TrimPrefix(value, " "))
		}
	}
	return frames
}

// readSSEEvents parses the "data: <json>" frames of an SSE response body.
func readSSEEvents(t *testing.T, body io.Reader) []map[string]any {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	var events []map[string]any
	for _, frame := range sseDataFrames(string(raw)) {
		var ev map[string]any
		if err := json.Unmarshal([]byte(frame), &ev); err != nil {
			t.Fatalf("bad SSE frame %q: %v", frame, err)
		}
		events = append(events, ev)
	}
	return events
}

// pricingMessage is one assistant message the stats aggregate over.
type pricingMessage struct {
	taskID, model, provider                    string
	promptTokens, predictedTokens, cacheTokens int
	promptMs, predictedMs                      int
}

// pricingModelWant is one model row's expected answer.
type pricingModelWant struct {
	cost     float64
	powerKwh float64
}

// putProject sends a partial-update body to the project route and answers what the handler did. The
// body is raw JSON so a test can name a field the request type has not been given yet.
func putProject(t *testing.T, h *ProjectHandler, projID, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/projects/{projectID}", h.HandleByID)
	req := httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(body))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// TestUpdateProjectCommitTrailer: commit_assisted_by is written both ways, and a request that does not
// mention it leaves the stored answer alone.
func TestUpdateProjectCommitTrailer(t *testing.T) {
	h, projID := testProjectHandler(t)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/projects/{projectID}", h.HandleByID)

	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(body))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}
	stored := func() *bool {
		t.Helper()
		p, err := h.store.GetProject(projID)
		if err != nil {
			t.Fatalf("get project: %v", err)
		}
		return p.CommitAssistedBy
	}

	for _, want := range []bool{false, true} {
		rr := put(fmt.Sprintf(`{"commit_assisted_by":%t}`, want))
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT %t: status = %d, want 200 (%s)", want, rr.Code, rr.Body.String())
		}
		var answered types.Project
		if err := json.Unmarshal(rr.Body.Bytes(), &answered); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if answered.CommitAssistedBy == nil || *answered.CommitAssistedBy != want {
			t.Errorf("PUT %t: response carries %v", want, answered.CommitAssistedBy)
		}
		if got := stored(); got == nil || *got != want {
			t.Errorf("PUT %t: stored %v", want, got)
		}
	}

	if rr := put(`{"name":"Renamed"}`); rr.Code != http.StatusOK {
		t.Fatalf("PUT name: status = %d (%s)", rr.Code, rr.Body.String())
	}
	if got := stored(); got == nil || !*got {
		t.Errorf("an update that never mentioned the trailer changed it to %v", got)
	}
}
