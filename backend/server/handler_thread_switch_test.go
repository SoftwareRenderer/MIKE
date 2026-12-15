package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// onlyActiveThread answers the one thread the task holds active, and fails the test over none or two.
func onlyActiveThread(t *testing.T, s *Server, projID, taskID string) string {
	t.Helper()
	threads := mustJSON[[]map[string]any](t, testResponseAuth(t, s,
		testRequest(http.MethodGet, "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)).Body)
	var active []string
	for _, th := range threads {
		if isActive, _ := th["is_active"].(bool); isActive {
			active = append(active, th["id"].(string))
		}
	}
	if len(active) != 1 {
		t.Fatalf("%d threads claim to be active (%v), want exactly one", len(active), active)
	}
	return active[0]
}

func TestThreadSwitchNotFound(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": "nonexistent-thread",
	})
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusNotFound && rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 404 or 400 for nonexistent thread, got %d", rr.Code)
	}
}

func TestThreadSwitchConcurrent(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	listReq := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)
	listRR := testResponseAuth(t, s, listReq)
	threads := mustJSON[[]map[string]any](t, listRR.Body)
	if len(threads) < 1 {
		t.Fatal("expected at least 1 thread")
	}
	mainThreadID := threads[0]["id"].(string)

	createReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", map[string]any{
		"role":    "user",
		"content": "Fork point",
	})
	createRR := testResponseAuth(t, s, createReq)
	msg := mustJSON[map[string]any](t, createRR.Body)
	msgID := msg["id"].(string)

	forkReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": msgID,
	})
	forkRR := testResponseAuth(t, s, forkReq)
	fork := mustJSON[map[string]any](t, forkRR.Body)
	forkThreadID := fork["id"].(string)

	// Two thread switch requests run at once, back and forth.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var results []int

	// Switch to the fork thread.
	wg.Go(func() {
		req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
			"thread_id": forkThreadID,
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		mu.Lock()
		results = append(results, rr.Code)
		mu.Unlock()
	})

	// Switch back to the main thread.
	wg.Go(func() {
		req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
			"thread_id": mainThreadID,
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		mu.Lock()
		results = append(results, rr.Code)
		mu.Unlock()
	})

	wg.Wait()

	// Both requests succeed: the switches are serialized, not rejected.
	for i, code := range results {
		if code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d", i, code)
		}
	}

	// The final state holds exactly one active thread.
	taskReq := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID, nil)
	taskRR := testResponseAuth(t, s, taskReq)
	task := mustJSON[map[string]any](t, taskRR.Body)

	currentThreadID := task["current_thread_id"].(string)
	if currentThreadID != mainThreadID && currentThreadID != forkThreadID {
		t.Fatalf("unexpected current_thread_id: %s", currentThreadID)
	}

	listReq2 := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)
	listRR2 := testResponseAuth(t, s, listReq2)
	threads2 := mustJSON[[]map[string]any](t, listRR2.Body)

	activeCount := 0
	for _, th := range threads2 {
		if th["is_active"] == true {
			activeCount++
		}
	}
	if activeCount != 1 {
		t.Fatalf("expected 1 active thread after concurrent switches, got %d", activeCount)
	}
}

// TestThreadSwitchRestoresForkCheckpoint restores the checkpoint commit of a fork thread whose changes were
// committed, so it has no worktree stash. A thread without a stash does not fall through to
// `reset --hard baseRef`, which would discard the committed file state of the fork and leave an empty diff.
func TestThreadSwitchRestoresForkCheckpoint(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	worktreePath := startTaskWorktree(t, s, projID, taskID)

	// Commit hello.cs to the task branch so the fork's checkpoint contains it.
	csContent := "class Hello {}\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "hello.cs"), []byte(csContent), 0o644); err != nil {
		t.Fatalf("write hello.cs: %v", err)
	}
	testgit.Git(t, worktreePath, "add", "hello.cs")
	testgit.Git(t, worktreePath, "commit", "-m", "Add hello.cs")
	commitHash := strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD"))

	threads := mustJSON[[]map[string]any](t, testResponseAuth(t, s, testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)).Body)
	if len(threads) < 1 {
		t.Fatal("expected at least 1 thread")
	}
	mainThreadID := threads[0]["id"].(string)

	// GetLastCommitHashBeforeMessage uses created_at < cutoff, so the commit hash sits on a message
	// strictly before the checkpoint message: an assistant message carrying the hash, then a later user
	// checkpoint message.
	base := time.Now().UTC()
	assistantMsg := &types.TaskMessage{
		ID: "forkcheck-msg-assistant", TaskID: taskID, ThreadID: mainThreadID, Role: "assistant",
		Content: "done", GitCommitHash: commitHash, CreatedAt: base,
	}
	if err := s.store.CreateTaskMessage(assistantMsg); err != nil {
		t.Fatalf("create assistant msg: %v", err)
	}
	checkpointMsg := &types.TaskMessage{
		ID: "forkcheck-msg-checkpoint", TaskID: taskID, ThreadID: mainThreadID, Role: "user",
		Content: "add a counter to 7", CreatedAt: base.Add(time.Second),
	}
	if err := s.store.CreateTaskMessage(checkpointMsg); err != nil {
		t.Fatalf("create checkpoint msg: %v", err)
	}

	forkData := mustJSON[map[string]any](t, testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": checkpointMsg.ID,
	})).Body)
	forkThreadID := forkData["id"].(string)
	forkThread, err := s.store.GetThread(forkThreadID)
	if err != nil {
		t.Fatalf("get fork thread: %v", err)
	}
	if forkThread.CheckpointCommitHash != commitHash {
		t.Fatalf("expected fork checkpoint_commit_hash=%s, got %s", commitHash, forkThread.CheckpointCommitHash)
	}
	if forkThread.WorktreeStashHash != "" {
		t.Fatal("expected fresh fork to have no worktree stash hash")
	}

	verifyWorktreeContent(t, worktreePath, "hello.cs", csContent, "after fork")

	// The fork is clean, so this switch creates no stash.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": mainThreadID,
	}))
	// Main uses the branch of the task, which holds hello.cs, committed before the fork. With no stash it
	// force-checks out the HEAD of that branch, so hello.cs is present.
	verifyWorktreeContent(t, worktreePath, "hello.cs", csContent, "after switch to Main")

	// The fork has no stash, so the switch restores its checkpoint commit, with hello.cs present, instead
	// of resetting to baseRef.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkThreadID,
	}))
	verifyWorktreeContent(t, worktreePath, "hello.cs", csContent, "after switch back to fork")
}

// TestSwitchToMainRestoresTaskBranch puts the worktree back on the original branch of the task after a
// switch to the Main thread, which has no git branch of its own. The worktree does not stay on the branch
// of the fork.
func TestSwitchToMainRestoresTaskBranch(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	worktreePath := startTaskWorktree(t, s, projID, taskID)

	if err := os.WriteFile(filepath.Join(worktreePath, "hello.cs"), []byte("class Hello {}\n"), 0o644); err != nil {
		t.Fatalf("write hello.cs: %v", err)
	}
	testgit.Git(t, worktreePath, "add", "hello.cs")
	testgit.Git(t, worktreePath, "commit", "-m", "Add hello.cs")

	threads := mustJSON[[]map[string]any](t, testResponseAuth(t, s, testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)).Body)
	mainThreadID := threads[0]["id"].(string)

	base := time.Now().UTC()
	assistantMsg := &types.TaskMessage{
		ID: "switchmain-msg-assistant", TaskID: taskID, ThreadID: mainThreadID, Role: "assistant",
		Content: "done", GitCommitHash: strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD")), CreatedAt: base,
	}
	if err := s.store.CreateTaskMessage(assistantMsg); err != nil {
		t.Fatalf("create assistant msg: %v", err)
	}
	checkpointMsg := &types.TaskMessage{
		ID: "switchmain-msg-checkpoint", TaskID: taskID, ThreadID: mainThreadID, Role: "user",
		Content: "add a counter to 7", CreatedAt: base.Add(time.Second),
	}
	if err := s.store.CreateTaskMessage(checkpointMsg); err != nil {
		t.Fatalf("create checkpoint msg: %v", err)
	}

	// The fork becomes the active thread, on the thread/<forkID> branch.
	forkData := mustJSON[map[string]any](t, testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": checkpointMsg.ID,
	})).Body)
	forkThreadID := forkData["id"].(string)
	if got := testgit.GitOutput(t, worktreePath, "branch", "--show-current"); got != "thread/"+forkThreadID {
		t.Fatalf("after fork, expected branch thread/%s, got %s", forkThreadID, got)
	}

	// Switch back to Main.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": mainThreadID,
	}))
	got := testgit.GitOutput(t, worktreePath, "branch", "--show-current")
	if got != "task/"+taskID {
		t.Fatalf("after switch to Main, expected branch task/%s, got %s", taskID, got)
	}
}

// TestSwitchToAdvancedForkPreservesCommittedWork keeps the work a fork committed past its checkpoint: a
// switch to that fork does not roll it back to the checkpoint.
func TestSwitchToAdvancedForkPreservesCommittedWork(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	worktreePath := startTaskWorktree(t, s, projID, taskID)

	csContent := "class Hello {}\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "hello.cs"), []byte(csContent), 0o644); err != nil {
		t.Fatalf("write hello.cs: %v", err)
	}
	testgit.Git(t, worktreePath, "add", "hello.cs")
	testgit.Git(t, worktreePath, "commit", "-m", "Add hello.cs")
	commitHash := strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD"))

	threads := mustJSON[[]map[string]any](t, testResponseAuth(t, s, testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)).Body)
	mainThreadID := threads[0]["id"].(string)

	base := time.Now().UTC()
	assistantMsg := &types.TaskMessage{
		ID: "advfork-msg-assistant", TaskID: taskID, ThreadID: mainThreadID, Role: "assistant",
		Content: "done", GitCommitHash: commitHash, CreatedAt: base,
	}
	if err := s.store.CreateTaskMessage(assistantMsg); err != nil {
		t.Fatalf("create assistant msg: %v", err)
	}
	checkpointMsg := &types.TaskMessage{
		ID: "advfork-msg-checkpoint", TaskID: taskID, ThreadID: mainThreadID, Role: "user",
		Content: "add a counter to 7", CreatedAt: base.Add(time.Second),
	}
	if err := s.store.CreateTaskMessage(checkpointMsg); err != nil {
		t.Fatalf("create checkpoint msg: %v", err)
	}

	// The fork becomes the active thread, on the thread/<forkID> branch at the checkpoint commit.
	forkData := mustJSON[map[string]any](t, testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": checkpointMsg.ID,
	})).Body)
	forkThreadID := forkData["id"].(string)
	if got := testgit.GitOutput(t, worktreePath, "branch", "--show-current"); got != "thread/"+forkThreadID {
		t.Fatalf("after fork, expected branch thread/%s, got %s", forkThreadID, got)
	}

	// The fork advances past its checkpoint by committing counter work, as a fork does while it works.
	counterContent := csContent + "// counter to 7\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "hello.cs"), []byte(counterContent), 0o644); err != nil {
		t.Fatalf("write counter: %v", err)
	}
	testgit.Git(t, worktreePath, "add", "hello.cs")
	testgit.Git(t, worktreePath, "commit", "-m", "Add counter to 7")
	forkAdvHash := strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD"))

	// The fork is committed and clean, so this switch creates no stash.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": mainThreadID,
	}))

	// The committed work of the fork survives the switch; a reset to the checkpoint would strip the
	// counter.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkThreadID,
	}))
	if got := testgit.GitOutput(t, worktreePath, "branch", "--show-current"); got != "thread/"+forkThreadID {
		t.Fatalf("after switch back to fork, expected branch thread/%s, got %s", forkThreadID, got)
	}
	if got := strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD")); got != forkAdvHash {
		t.Fatalf("expected fork branch HEAD %s after switch back, got %s (work was rolled back to checkpoint)", forkAdvHash, got)
	}
	verifyWorktreeContent(t, worktreePath, "hello.cs", counterContent, "after switch back to advanced fork")
}

// TestSwitchToMainRecoversSlugBranchPreservesFork switches to Main on a titled task, whose Main branch is
// slug-named, and back to the fork, and keeps the committed work of the fork.
func TestSwitchToMainRecoversSlugBranchPreservesFork(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Hey")

	slugBranch := "task/hey-zimxpq"
	worktreePath, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, slugBranch, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Title = "Hey"
	task.Branch = slugBranch
	task.BaseRef = "master"
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task: %v", err)
	}

	csContent := "class Hello {}\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "hello.cs"), []byte(csContent), 0o644); err != nil {
		t.Fatalf("write hello.cs: %v", err)
	}
	testgit.Git(t, worktreePath, "add", "hello.cs")
	testgit.Git(t, worktreePath, "commit", "-m", "Add hello.cs")
	commitHash := strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD"))

	threads := mustJSON[[]map[string]any](t, testResponseAuth(t, s, testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)).Body)
	mainThreadID := threads[0]["id"].(string)

	base := time.Now().UTC()
	assistantMsg := &types.TaskMessage{
		ID: "slugmsg-assistant", TaskID: taskID, ThreadID: mainThreadID, Role: "assistant",
		Content: "done", GitCommitHash: commitHash, CreatedAt: base,
	}
	if err := s.store.CreateTaskMessage(assistantMsg); err != nil {
		t.Fatalf("create assistant msg: %v", err)
	}
	checkpointMsg := &types.TaskMessage{
		ID: "slugmsg-checkpoint", TaskID: taskID, ThreadID: mainThreadID, Role: "user",
		Content: "add a counter to 7", CreatedAt: base.Add(time.Second),
	}
	if err := s.store.CreateTaskMessage(checkpointMsg); err != nil {
		t.Fatalf("create checkpoint msg: %v", err)
	}

	forkData := mustJSON[map[string]any](t, testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": checkpointMsg.ID,
	})).Body)
	forkThreadID := forkData["id"].(string)
	if got := testgit.GitOutput(t, worktreePath, "branch", "--show-current"); got != "thread/"+forkThreadID {
		t.Fatalf("after fork, expected branch thread/%s, got %s", forkThreadID, got)
	}

	counterContent := csContent + "// counter to 7\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "hello.cs"), []byte(counterContent), 0o644); err != nil {
		t.Fatalf("write counter: %v", err)
	}
	testgit.Git(t, worktreePath, "add", "hello.cs")
	testgit.Git(t, worktreePath, "commit", "-m", "Add counter to 7")
	forkAdvHash := strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD"))

	// Main has an empty git_branch and task/<taskID> does not exist, so ResolveMainBranch() recovers the
	// slug Main branch task/hey-zimxpq.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": mainThreadID,
	}))
	if got := testgit.GitOutput(t, worktreePath, "branch", "--show-current"); got != slugBranch {
		t.Fatalf("after switch to Main, expected recovered slug branch %s, got %s", slugBranch, got)
	}

	// The committed work of the fork survives the switch, so HEAD is forkAdvHash.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkThreadID,
	}))
	if got := strings.TrimSpace(testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD")); got != forkAdvHash {
		t.Fatalf("expected fork HEAD %s after switch back, got %s (fork work lost)", forkAdvHash, got)
	}
	verifyWorktreeContent(t, worktreePath, "hello.cs", counterContent, "after switch back to fork")
}

// TestSameThreadSwitchDoesNotWipeUncommittedWork keeps the uncommitted work of a thread through a switch to
// that same thread, which is what a page load with a thread URL parameter does.
func TestSameThreadSwitchDoesNotWipeUncommittedWork(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	worktreePath, forkThreadID, _, counterContent := setupForkWithCheckpointStash(t, s, projID, taskID)

	verifyWorktreeContent(t, worktreePath, "hello.cs", counterContent, "before same-thread switch")

	// A page load switches to the fork, which is already the active thread.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkThreadID,
	}))

	// The counter is still there: the switch did not wipe the worktree.
	verifyWorktreeContent(t, worktreePath, "hello.cs", counterContent, "after same-thread switch")
}

// TestSwitchRestoresForkCheckpointStash re-applies the last checkpoint stash of a fork whose worktree stash
// is empty, which restores the content of the fork.
func TestSwitchRestoresForkCheckpointStash(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	worktreePath, forkThreadID, _, counterContent := setupForkWithCheckpointStash(t, s, projID, taskID)

	// The worktree is left clean at the branch checkpoint, as a wiped fork leaves it: the counter lives
	// only in the checkpoint stash.
	testgit.Git(t, worktreePath, "checkout", "-f", "HEAD")
	testgit.Git(t, worktreePath, "clean", "-fd")

	threads := mustJSON[[]map[string]any](t, testResponseAuth(t, s, testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)).Body)
	mainThreadID := threads[0]["id"].(string)

	// The worktree of the fork is clean, so this switch-away saves no stash.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": mainThreadID,
	}))
	// The checkpoint stash of the fork is re-applied.
	testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkThreadID,
	}))
	if got := testgit.GitOutput(t, worktreePath, "branch", "--show-current"); got != "thread/"+forkThreadID {
		t.Fatalf("after switch back, expected branch thread/%s, got %s", forkThreadID, got)
	}
	verifyWorktreeContent(t, worktreePath, "hello.cs", counterContent, "after switching back to fork (checkpoint stash re-applied)")
}
