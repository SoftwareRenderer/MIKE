package server

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"mike/backend/types"
)

// TestDoneTaskDiffReturnsCommittedDiff answers the diff of a done task with the committed diff
// (BaseCommit..BranchTip), not with a working-tree diff.
func TestDoneTaskDiffReturnsCommittedDiff(t *testing.T) {
	s := testServer(t)

	dir := t.TempDir()
	exec.Command("git", "-C", dir, "init", "-b", "main").Run()
	exec.Command("git", "-C", dir, "config", "user.name", "Test").Run()
	exec.Command("git", "-C", dir, "config", "user.email", "test@test.com").Run()

	// The initial commit is the task's base.
	writeTestFile(t, join(dir, "initial.txt"), "initial\n")
	exec.Command("git", "-C", dir, "add", "initial.txt").Run()
	exec.Command("git", "-C", dir, "commit", "-m", "Initial commit").Run()
	baseCommit := strings.TrimSpace(execOutput(t, "git", "-C", dir, "rev-parse", "HEAD"))

	proj := &types.Project{
		ID:   "diff-test-proj",
		Name: "diff-test",
		Path: dir,
	}
	s.store.CreateProject(proj)

	exec.Command("git", "-C", dir, "checkout", "-b", "task/test-done-diff").Run()
	writeTestFile(t, join(dir, "new-file.txt"), "committed content\n")
	exec.Command("git", "-C", dir, "add", "new-file.txt").Run()
	exec.Command("git", "-C", dir, "commit", "-m", "Add new file").Run()
	branchTip := strings.TrimSpace(execOutput(t, "git", "-C", dir, "rev-parse", "HEAD"))

	task := &types.Task{
		ID:         "done-diff-task",
		ProjectID:  proj.ID,
		Title:      "Done diff test",
		Prompt:     "Test done task diff",
		Status:     types.StatusDone,
		Branch:     "task/test-done-diff",
		BaseRef:    "main",
		BaseCommit: baseCommit,
		BranchTip:  branchTip,
	}
	s.store.CreateTask(task)

	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest(http.MethodGet, "/api/projects/diff-test-proj/tasks/done-diff-task/diff", nil)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("diff API returned %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]any
	json.UnmarshalRead(rr.Body, &resp)

	// A done task answers with a raw diff string, not a manifest.
	diff, ok := resp["diff"].(string)
	if !ok {
		t.Fatalf("expected 'diff' field (string) in response, got: %v", resp)
	}

	if !strings.Contains(diff, "new-file.txt") {
		t.Fatalf("diff does not contain committed file 'new-file.txt':\n%s", diff)
	}
	if !strings.Contains(diff, "committed content") {
		t.Fatalf("diff does not contain committed content:\n%s", diff)
	}
}

// TestDoneTaskDiffServedFromSnapshot stores the canonical done-task diff as a snapshot on the first fetch
// and replays it from the snapshot on every later fetch, even when git is no longer usable, for example
// when the repository or the worktree is gone.
func TestDoneTaskDiffServedFromSnapshot(t *testing.T) {
	s := testServer(t)

	dir := t.TempDir()
	exec.Command("git", "-C", dir, "init", "-b", "main").Run()
	exec.Command("git", "-C", dir, "config", "user.name", "Test").Run()
	exec.Command("git", "-C", dir, "config", "user.email", "test@test.com").Run()

	writeTestFile(t, join(dir, "initial.txt"), "initial\n")
	exec.Command("git", "-C", dir, "add", "initial.txt").Run()
	exec.Command("git", "-C", dir, "commit", "-m", "Initial commit").Run()
	baseCommit := strings.TrimSpace(execOutput(t, "git", "-C", dir, "rev-parse", "HEAD"))

	proj := &types.Project{
		ID:   "diff-snap-proj",
		Name: "diff-snap",
		Path: dir,
	}
	s.store.CreateProject(proj)

	exec.Command("git", "-C", dir, "checkout", "-b", "task/test-done-snap").Run()
	writeTestFile(t, join(dir, "new-file.txt"), "committed content\n")
	exec.Command("git", "-C", dir, "add", "new-file.txt").Run()
	exec.Command("git", "-C", dir, "commit", "-m", "Add new file").Run()
	branchTip := strings.TrimSpace(execOutput(t, "git", "-C", dir, "rev-parse", "HEAD"))

	task := &types.Task{
		ID:         "done-snap-task",
		ProjectID:  proj.ID,
		Title:      "Done snapshot test",
		Prompt:     "Test done task diff snapshot",
		Status:     types.StatusDone,
		Branch:     "task/test-done-snap",
		BaseRef:    "main",
		BaseCommit: baseCommit,
		BranchTip:  branchTip,
	}
	s.store.CreateTask(task)

	cookie, csrfToken := loginTestCSRF(t, s)
	diffRequest := func() *httptest.ResponseRecorder {
		req := testRequest(http.MethodGet, "/api/projects/diff-snap-proj/tasks/done-snap-task/diff", nil)
		withAuthCSRF(req, cookie, csrfToken)
		return testResponse(t, s, req)
	}

	// First fetch materializes the snapshot.
	first := diffRequest()
	if first.Code != http.StatusOK {
		t.Fatalf("first diff fetch returned %d: %s", first.Code, first.Body.String())
	}
	snap, err := s.store.GetTaskDiffSnapshot("done-snap-task")
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	if snap == nil {
		t.Fatal("expected a persisted snapshot after the first fetch")
	}
	if snap.BaseCommit != baseCommit || snap.BranchTip != branchTip {
		t.Fatalf("unexpected snapshot refs: %+v", snap)
	}

	// The second fetch comes from the snapshot, so git is taken away.
	if err := os.Rename(join(dir, ".git"), join(dir, ".git.bak")); err != nil {
		t.Fatalf("rename .git: %v", err)
	}
	t.Cleanup(func() { _ = os.Rename(join(dir, ".git.bak"), join(dir, ".git")) })

	second := diffRequest()
	if second.Code != http.StatusOK {
		t.Fatalf("second diff fetch returned %d: %s", second.Code, second.Body.String())
	}
	if second.Body.String() != first.Body.String() {
		t.Fatalf("snapshot replay differs from the live response:\nfirst: %s\nsecond: %s", first.Body.String(), second.Body.String())
	}
}

// TestDoneTaskDiffSnapshotBypassedForFullAndCustomRefs sends a full (untruncated) request and a custom ref
// comparison down the live git path, and never serves them the truncated snapshot.
func TestDoneTaskDiffSnapshotBypassedForFullAndCustomRefs(t *testing.T) {
	s := testServer(t)

	dir := t.TempDir()
	exec.Command("git", "-C", dir, "init", "-b", "main").Run()
	exec.Command("git", "-C", dir, "config", "user.name", "Test").Run()
	exec.Command("git", "-C", dir, "config", "user.email", "test@test.com").Run()

	writeTestFile(t, join(dir, "initial.txt"), "initial\n")
	exec.Command("git", "-C", dir, "add", "initial.txt").Run()
	exec.Command("git", "-C", dir, "commit", "-m", "Initial commit").Run()
	baseCommit := strings.TrimSpace(execOutput(t, "git", "-C", dir, "rev-parse", "HEAD"))

	proj := &types.Project{
		ID:   "diff-bypass-proj",
		Name: "diff-bypass",
		Path: dir,
	}
	s.store.CreateProject(proj)

	exec.Command("git", "-C", dir, "checkout", "-b", "task/test-done-bypass").Run()
	writeTestFile(t, join(dir, "new-file.txt"), "line1\nline2\n")
	exec.Command("git", "-C", dir, "add", "new-file.txt").Run()
	exec.Command("git", "-C", dir, "commit", "-m", "Add new file").Run()
	branchTip := strings.TrimSpace(execOutput(t, "git", "-C", dir, "rev-parse", "HEAD"))

	task := &types.Task{
		ID:         "done-bypass-task",
		ProjectID:  proj.ID,
		Title:      "Done bypass test",
		Prompt:     "Test snapshot bypass",
		Status:     types.StatusDone,
		Branch:     "task/test-done-bypass",
		BaseRef:    "main",
		BaseCommit: baseCommit,
		BranchTip:  branchTip,
	}
	s.store.CreateTask(task)

	cookie, csrfToken := loginTestCSRF(t, s)

	// full=1 goes through the live path even for a done task.
	req := testRequest(http.MethodGet, "/api/projects/diff-bypass-proj/tasks/done-bypass-task/diff?full=1&head="+branchTip, nil)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("full diff fetch returned %d: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	json.UnmarshalRead(rr.Body, &resp)
	if d, _ := resp["diff"].(string); !strings.Contains(d, "line2") {
		t.Fatalf("full=1 response missing diff content: %v", resp)
	}

	// A materialized snapshot is what the canonical request reads while the custom ref comparison goes
	// down the live path, so breaking git separates the two.
	req = testRequest(http.MethodGet, "/api/projects/diff-bypass-proj/tasks/done-bypass-task/diff?head="+branchTip, nil)
	withAuthCSRF(req, cookie, csrfToken)
	if rr = testResponse(t, s, req); rr.Code != http.StatusOK {
		t.Fatalf("canonical diff fetch returned %d: %s", rr.Code, rr.Body.String())
	}
	if snap, err := s.store.GetTaskDiffSnapshot("done-bypass-task"); err != nil || snap == nil {
		t.Fatalf("expected a persisted snapshot (err=%v snap=%+v)", err, snap)
	}

	if err := os.Rename(join(dir, ".git"), join(dir, ".git.bak")); err != nil {
		t.Fatalf("rename .git: %v", err)
	}
	t.Cleanup(func() { _ = os.Rename(join(dir, ".git.bak"), join(dir, ".git")) })

	req = testRequest(http.MethodGet, "/api/projects/diff-bypass-proj/tasks/done-bypass-task/diff?head="+branchTip, nil)
	withAuthCSRF(req, cookie, csrfToken)
	if rr = testResponse(t, s, req); rr.Code != http.StatusOK {
		t.Fatalf("canonical diff from snapshot returned %d: %s", rr.Code, rr.Body.String())
	}

	req = testRequest(http.MethodGet, "/api/projects/diff-bypass-proj/tasks/done-bypass-task/diff?base=main&head="+branchTip, nil)
	withAuthCSRF(req, cookie, csrfToken)
	rr = testResponse(t, s, req)
	if rr.Code == http.StatusOK {
		t.Fatalf("expected custom-base diff to fail without git (snapshot bypass), got 200: %s", rr.Body.String())
	}
}
