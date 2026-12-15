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
	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// --- Auto-answer provenance (autostarted) ---
//
// Starting a parent task runs its subtasks autonomously (no human present to
// answer ask_question). The selected subtask must therefore be marked
// autostarted=true, so the auto-answer system answers its questions from parent
// context instead of stopping to wait for a person.

// TestHandleCommitAndDone_ExcludesUnstagedFiles: untracked worktree files stay local.
func TestHandleCommitAndDone_ExcludesUnstagedFiles(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()

	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}

	task := &types.Task{
		ID:              "cdn-unstaged",
		ProjectID:       projID,
		Title:           "Commit and done unstaged",
		Prompt:          "make changes",
		Status:          types.StatusReview,
		Branch:          "task/cdn-unstaged",
		CurrentThreadID: "thread-cdn",
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	wtPath, _, err := h.worktreeMgr.CreateWorktree(projID, task.ID, task.Branch, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	// Staged change: committed. Untracked file: not committed.
	if err := os.WriteFile(filepath.Join(wtPath, "staged.txt"), []byte("staged content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, wtPath, "add", "staged.txt")
	if err := os.WriteFile(filepath.Join(wtPath, "scratch.txt"), []byte("scratch content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/commit", h.HandleCommitAndDone)
	body, _ := json.Marshal(map[string]string{"commit_message": "test commit"})
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+task.ID+"/commit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done status = %d, body=%s", rr.Code, rr.Body.String())
	}

	updated, err := s.GetTask(projID, task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if updated.Status != types.StatusDone {
		t.Fatalf("task status = %q, want done", updated.Status)
	}

	// Untracked file must remain in the worktree...
	if _, err := os.Stat(filepath.Join(wtPath, "scratch.txt")); err != nil {
		t.Errorf("scratch.txt should remain in the worktree: %v", err)
	}
	// ...and must not exist in the project's main folder.
	if _, err := os.Stat(filepath.Join(proj.Path, "scratch.txt")); !os.IsNotExist(err) {
		t.Errorf("scratch.txt must not be copied to the project dir (stat err=%v)", err)
	}
	// It must not be part of the merged branch either.
	if out := testgit.GitOutput(t, proj.Path, "log", "--all", "--oneline", "--", "scratch.txt"); strings.TrimSpace(out) != "" {
		t.Errorf("scratch.txt appears in project branch history: %s", out)
	}
	// And it must not show up as untracked content in the project status.
	if status := testgit.GitOutput(t, proj.Path, "status", "--porcelain"); strings.Contains(status, "scratch.txt") {
		t.Errorf("scratch.txt appears in project git status: %s", status)
	}
	// The staged change must still be committed and merged into the project.
	if out := testgit.GitOutput(t, proj.Path, "show", "HEAD:staged.txt"); !strings.Contains(out, "staged content") {
		t.Errorf("staged.txt not merged into project HEAD, got: %q", out)
	}
	// A click that merged cleanly must leave no intent behind for a later turn to act on.
	if h.executor.CommitAndDonePending(task.ID) {
		t.Error("a clean commit-and-done left a click armed")
	}
}

// TestHandleCommitAndDone_ArmsClickForConflictResolution: when the click's merge conflicts, the turn
// that resolves it has to know the conflict came from this click, or it can only stop in Review.
func TestHandleCommitAndDone_ArmsClickForConflictResolution(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()

	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	target := strings.TrimSpace(testgit.GitOutput(t, proj.Path, "rev-parse", "--abbrev-ref", "HEAD"))

	// ExecutionState=running makes the handler re-arm and return without starting an executor, so no
	// LLM is involved.
	task := &types.Task{
		ID:              "arm-on-click",
		ProjectID:       projID,
		Title:           "Arm on click",
		Prompt:          "make changes",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateRunning,
		Branch:          "task/arm-on-click",
		BaseRef:         target,
		CurrentThreadID: "thread-arm",
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	wtPath, _, err := h.worktreeMgr.CreateWorktree(projID, task.ID, task.Branch, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	// Both sides change the same line: committing is fine, merging conflicts.
	if err := os.WriteFile(filepath.Join(wtPath, "shared.txt"), []byte("task change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, wtPath, "add", "shared.txt")
	if err := os.WriteFile(filepath.Join(proj.Path, "shared.txt"), []byte("project change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, proj.Path, "add", "shared.txt")
	testgit.Git(t, proj.Path, "commit", "-m", "project change")

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/commit", h.HandleCommitAndDone)
	body, _ := json.Marshal(map[string]string{"commit_message": "test commit"})
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+task.ID+"/commit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done status = %d, body=%s", rr.Code, rr.Body.String())
	}
	updated, err := s.GetTask(projID, task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !updated.HasMergeConflict {
		t.Fatal("fixture: the merge should have conflicted")
	}
	if updated.Status == types.StatusDone {
		t.Fatal("a conflicted task must not be marked done")
	}
	if !h.executor.CommitAndDonePending(task.ID) {
		t.Error("the click that hit the conflict was not recorded for the resolution to finish")
	}
}

// TestHandleCommitAndDone_CommitsTheParentsOwnWorkAfterASubtaskMerge: a restore that comes back
// unstaged commits part of the task and deletes the rest with its worktree.
func TestHandleCommitAndDone_CommitsTheParentsOwnWorkAfterASubtaskMerge(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()
	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatal(err)
	}

	parent, base := parentWithStagedWork(t, h, projID, proj.Path, "parent-merge-click")
	if err := subtaskMergedInto(t, h, projID, parent, "child-disjoint", "child_work.txt"); err != nil {
		t.Fatalf("subtask merge: %v", err)
	}

	rr := postCommitAndDone(t, h, projID, parent.ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done status = %d, body=%s", rr.Code, rr.Body.String())
	}

	readme := testgit.GitOutput(t, proj.Path, "show", base+":README.md")
	if !strings.Contains(readme, "the parent's edit") {
		t.Errorf("the parent's own edit never reached %s; it reads %q", base, readme)
	}
	if out := testgit.GitOutput(t, proj.Path, "ls-tree", "--name-only", base); !strings.Contains(out, "child_work.txt") {
		t.Errorf("the subtask's work never reached %s: %q", base, out)
	}
}

// TestHandleCommitAndDone_HandsWorktreeConflictToTheResolver: the click finds the worktree
// conflicted by a subtask merge, so the model resolves it and the armed click completes.
func TestHandleCommitAndDone_HandsWorktreeConflictToTheResolver(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()
	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatal(err)
	}

	parent, _ := parentWithStagedWork(t, h, projID, proj.Path, "parent-clash-click")
	// The same file as the parent's uncommitted edit: the merge lands, the restore cannot.
	child := &types.Task{
		ID: "child-clash", ProjectID: projID, Title: "clashing child", Prompt: "work",
		Status: types.StatusReview, Branch: "task/child-clash", ParentTaskID: parent.ID, CurrentThreadID: "thread-clash",
	}
	if err := h.store.CreateTask(child); err != nil {
		t.Fatal(err)
	}
	childWT, _, err := h.worktreeMgr.CreateWorktree(projID, child.ID, child.Branch, parent.Branch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childWT, "README.md"), []byte("# Test\nthe subtask's edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, childWT, "add", "README.md")
	testgit.Git(t, childWT, "commit", "-m", "subtask edit to the same file")
	if err := h.executor.MergeBranch(projID, child.ID, child); err == nil {
		t.Fatal("the fixture must leave the parent's worktree with a conflict to resolve")
	}

	rr := postCommitAndDone(t, h, projID, parent.ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	updated, err := s.GetTask(projID, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.HasMergeConflict {
		t.Error("the conflict must be flagged for the resolving turn")
	}
	if updated.Status == types.StatusDone {
		t.Error("a task whose work could not be committed must not be Done")
	}
	if !h.executor.CommitAndDonePending(parent.ID) {
		t.Error("the click must stay armed so the resolving turn completes it")
	}
	var handedToModel bool
	msgs, err := h.store.GetTaskMessages(parent.ID, parent.CurrentThreadID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == "user" && strings.Contains(m.Content, "conflict") {
			handedToModel = true
		}
	}
	if !handedToModel {
		t.Error("the conflict was never handed to the model")
	}

	wtPath, err := h.worktreeMgr.WorktreePath(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(filepath.Join(wtPath, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(onDisk), "the parent's edit") {
		t.Errorf("the parent's own edit was discarded instead of left to resolve: %q", onDisk)
	}
	onBranch := testgit.GitOutput(t, proj.Path, "show", parent.Branch+":README.md")
	if strings.Contains(onBranch, "<<<<<<<") {
		t.Errorf("conflict markers were committed onto the branch: %q", onBranch)
	}
}

// TestHandleCommitAndDone_ReportsACommitThatGitRefused: a refusal must end the request, not
// merge, mark the task Done and delete the worktree that holds the work.
func TestHandleCommitAndDone_ReportsACommitThatGitRefused(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()
	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatal(err)
	}

	parent, base := parentWithStagedWork(t, h, projID, proj.Path, "parent-locked")
	wtPath, err := h.worktreeMgr.WorktreePath(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Another git process holding this worktree's index: the ordinary way a commit is refused.
	wtName := filepath.Base(strings.TrimSpace(testgit.GitOutput(t, wtPath, "rev-parse", "--git-dir")))
	lock := filepath.Join(proj.Path, ".git", "worktrees", wtName, "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(lock) })

	rr := postCommitAndDone(t, h, projID, parent.ID)
	if rr.Code == http.StatusOK {
		t.Fatal("a refused commit answered OK: the task would be merged, marked Done and its worktree deleted")
	}
	updated, err := s.GetTask(projID, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status == types.StatusDone {
		t.Error("the task reached Done on a commit that never happened")
	}
	if out := testgit.GitOutput(t, proj.Path, "ls-tree", "--name-only", base); strings.Contains(out, "parent_note.md") {
		t.Error("the uncommitted work was merged to the target branch anyway")
	}
}

// TestHandleCommitAndDone_DoneWhenOnlyTheProjectOwnsTheConflict: the task's branch reached the target
// branch and the only thing that came back conflicted was the project checkout's own uncommitted edit,
// which the merge bracket had parked to run. The click asked for commit + merge + done and got all
// three, so the task finishes and the leftover conflict is reported by name.
func TestHandleCommitAndDone_DoneWhenOnlyTheProjectOwnsTheConflict(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()

	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	target := strings.TrimSpace(testgit.GitOutput(t, proj.Path, "rev-parse", "--abbrev-ref", "HEAD"))

	// One line both sides will reword, committed so the merge and the parked edit share a base.
	if err := os.WriteFile(filepath.Join(proj.Path, "shared.txt"), []byte("the original sentence\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, proj.Path, "add", "shared.txt")
	testgit.Git(t, proj.Path, "commit", "-m", "shared line")

	task := &types.Task{
		ID:              "merged-anyway",
		ProjectID:       projID,
		Title:           "Merged anyway",
		Prompt:          "make changes",
		Status:          types.StatusReview,
		Branch:          "task/merged-anyway",
		BaseRef:         target,
		CurrentThreadID: "thread-merged-anyway",
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	wtPath, _, err := h.worktreeMgr.CreateWorktree(projID, task.ID, task.Branch, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	// The task rewords the line...
	if err := os.WriteFile(filepath.Join(wtPath, "shared.txt"), []byte("the task wording\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, wtPath, "add", "shared.txt")
	// ...and so does the person, in the project checkout, uncommitted.
	if err := os.WriteFile(filepath.Join(proj.Path, "shared.txt"), []byte("the project's own wording\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/commit", h.HandleCommitAndDone)
	body, _ := json.Marshal(map[string]string{"commit_message": "task work"})
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+task.ID+"/commit", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done status = %d, body=%s", rr.Code, rr.Body.String())
	}

	updated, err := s.GetTask(projID, task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if updated.Status != types.StatusDone {
		t.Fatalf("status = %q, want done — the work reached %s (output=%q)", updated.Status, target, updated.Output)
	}
	if updated.ExecutionState != types.ExecStateCompleted {
		t.Errorf("execution_state = %q, want completed", updated.ExecutionState)
	}
	if updated.HasMergeConflict {
		t.Error("the task is flagged for the conflict resolver: that path has the model edit and stage the project's own words")
	}
	if out := testgit.GitOutput(t, proj.Path, "show", "HEAD:shared.txt"); !strings.Contains(out, "the task wording") {
		t.Errorf("the merge did not deliver the task's work: HEAD:shared.txt = %q", out)
	}

	// What is left over is the project's working copy, and it has to be reported: the file, and where
	// the parked version still is.
	if status := testgit.GitOutput(t, proj.Path, "status", "--porcelain"); !strings.Contains(status, "UU shared.txt") {
		t.Errorf("the project checkout was not left holding the conflict: %q", status)
	}
	label := git.StashMessageForAutoMerge(task.ID)
	if out := testgit.GitOutput(t, proj.Path, "stash", "list"); !strings.Contains(out, label) {
		t.Errorf("the entry holding the project's own wording was dropped: %q", out)
	}
	msgs, err := s.GetTaskMessages(task.ID, task.CurrentThreadID)
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	var reported bool
	for _, m := range msgs {
		if strings.Contains(m.Content, "Merge failed") {
			t.Errorf("a merged task is told its merge failed: %q", m.Content)
		}
		if strings.Contains(m.Content, "shared.txt") && strings.Contains(m.Content, label) {
			reported = true
		}
	}
	if !reported {
		t.Error("nothing tells the user which file is left conflicted and which stash entry holds their version")
	}
}

// commitError reads the sentence the click answered with. "internal error" is what an unclassified failure
// reads as, which is what these two tests refuse to accept.
func commitError(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %s: %v", rr.Body.String(), err)
	}
	return body["error"]
}

// leaveProjectCheckoutMidConflict leaves the project's own checkout holding an unresolved merge — what a
// parked-work restore that conflicted leaves behind, and the state the next click has to park.
func leaveProjectCheckoutMidConflict(t *testing.T, dir string) {
	t.Helper()
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(dir, "conflict.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		testgit.Git(t, dir, "add", "conflict.txt")
	}
	write("the original\n")
	testgit.Git(t, dir, "commit", "-m", "shared line")
	testgit.Git(t, dir, "checkout", "-qb", "conflicting-side")
	write("the side's wording\n")
	testgit.Git(t, dir, "commit", "-m", "the side's wording")
	testgit.Git(t, dir, "checkout", "master")
	write("the person's wording\n")
	testgit.Git(t, dir, "commit", "-m", "the person's wording")
	if _, err := git.Run(dir, "merge", "conflicting-side", "--no-edit"); err == nil {
		t.Fatal("the fixture must leave the checkout mid-merge")
	}
}

// TestHandleCommitAndDoneNamesTheCheckoutThatCannotBeParked: the click's merge has to park the project's own
// in-progress work, and a checkout already holding conflict markers cannot be parked. The person has to be
// told which files to resolve — "internal error" sends them looking for a server fault they did not cause.
func TestHandleCommitAndDoneNamesTheCheckoutThatCannotBeParked(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()
	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatal(err)
	}
	leaveProjectCheckoutMidConflict(t, proj.Path)

	task := &types.Task{ID: "park-blocked", ProjectID: projID, Title: "park blocked", Prompt: "work",
		Status: types.StatusReview, Branch: "task/park-blocked", CurrentThreadID: "th-park-blocked"}
	if err := s.CreateTask(task); err != nil {
		t.Fatal(err)
	}
	wtPath, _, err := h.worktreeMgr.CreateWorktree(projID, task.ID, task.Branch, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "task_note.md"), []byte("task work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, wtPath, "add", "task_note.md")

	rr := postCommitAndDone(t, h, projID, task.ID)

	if rr.Code != http.StatusConflict {
		t.Fatalf("commit-and-done status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	answer := commitError(t, rr)
	if !strings.Contains(answer, "conflict.txt") {
		t.Errorf("the answer does not name the file to resolve: %q", answer)
	}
	if strings.Contains(answer, "internal error") {
		t.Errorf("the person's own checkout is reported as a server fault: %q", answer)
	}
	updated, err := s.GetTask(projID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status == types.StatusDone {
		t.Error("the task is Done although its branch never reached the target")
	}
	if out := testgit.GitOutput(t, proj.Path, "ls-tree", "--name-only", "master"); strings.Contains(out, "task_note.md") {
		t.Error("the task's work was merged onto master despite the refused park")
	}
}

// TestHandleCommitAndDoneNamesTheStrandedParkedWork: the merge landed, but the person's own untracked file
// sits at a path the task also writes, so the stash restore is refused and their work stays on the stack.
// The answer has to say where it is; the task itself waits in Review for that to be settled.
func TestHandleCommitAndDoneNamesTheStrandedParkedWork(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()
	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatal(err)
	}

	task := &types.Task{ID: "park-stranded", ProjectID: projID, Title: "park stranded", Prompt: "work",
		Status: types.StatusReview, Branch: "task/park-stranded", CurrentThreadID: "th-park-stranded"}
	if err := s.CreateTask(task); err != nil {
		t.Fatal(err)
	}
	wtPath, _, err := h.worktreeMgr.CreateWorktree(projID, task.ID, task.Branch, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "notes.md"), []byte("the task's notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, wtPath, "add", "notes.md")
	// The person's in-progress work: the same path, untracked, so nothing can merge the two.
	if err := os.WriteFile(filepath.Join(proj.Path, "notes.md"), []byte("the person's notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rr := postCommitAndDone(t, h, projID, task.ID)

	if rr.Code != http.StatusConflict {
		t.Fatalf("commit-and-done status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	answer := commitError(t, rr)
	if !strings.Contains(answer, git.StashMessageForAutoMerge(task.ID)) {
		t.Errorf("the answer does not say which stash entry holds the person's work: %q", answer)
	}
	if strings.Contains(answer, "internal error") {
		t.Errorf("the person's own file is reported as a server fault: %q", answer)
	}
	if out := testgit.GitOutput(t, proj.Path, "stash", "list"); !strings.Contains(out, git.StashMessageForAutoMerge(task.ID)) {
		t.Errorf("the parked work is gone from the stack: %q", out)
	}
	updated, err := s.GetTask(projID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status == types.StatusDone {
		t.Error("the task moved to Done while the person's own work is still stranded in the stash")
	}
}

// TestHandleCommitAndDone_BoundsTheNextCommitMessage: the click's commit is the boundary the next message
// is written from, so the row must carry its instant. A click whose commit git refused claims nothing: the
// work never landed, so it has nothing to describe.
func TestHandleCommitAndDone_BoundsTheNextCommitMessage(t *testing.T) {
	t.Run("a landed commit stamps the row", func(t *testing.T) {
		h, s, projID := newTaskHandlerWithExecutor(t)
		h.commitQueue = exec.NewCommitQueue()
		proj, err := s.GetProject(projID)
		if err != nil {
			t.Fatal(err)
		}
		parent, _ := parentWithStagedWork(t, h, projID, proj.Path, "parent-stamped")
		before := time.Now().UTC().Add(-time.Second)

		rr := postCommitAndDone(t, h, projID, parent.ID)
		if rr.Code != http.StatusOK {
			t.Fatalf("commit-and-done status = %d, body=%s", rr.Code, rr.Body.String())
		}

		updated, err := s.GetTask(projID, parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.CommittedAt == nil {
			t.Fatal("a click that committed left no boundary for the next commit message")
		}
		if updated.CommittedAt.Before(before) {
			t.Errorf("committed_at = %v, want the instant of this click's commit", *updated.CommittedAt)
		}
	})

	t.Run("a refused commit stamps nothing", func(t *testing.T) {
		h, s, projID := newTaskHandlerWithExecutor(t)
		h.commitQueue = exec.NewCommitQueue()
		proj, err := s.GetProject(projID)
		if err != nil {
			t.Fatal(err)
		}
		parent, _ := parentWithStagedWork(t, h, projID, proj.Path, "parent-unstamped")
		wtPath, err := h.worktreeMgr.WorktreePath(parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		wtName := filepath.Base(strings.TrimSpace(testgit.GitOutput(t, wtPath, "rev-parse", "--git-dir")))
		lock := filepath.Join(proj.Path, ".git", "worktrees", wtName, "index.lock")
		if err := os.WriteFile(lock, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(lock) })

		rr := postCommitAndDone(t, h, projID, parent.ID)
		if rr.Code == http.StatusOK {
			t.Fatal("a refused commit answered OK")
		}
		updated, err := s.GetTask(projID, parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.CommittedAt != nil {
			t.Errorf("committed_at = %v on a commit that never happened", *updated.CommittedAt)
		}
	})
}
