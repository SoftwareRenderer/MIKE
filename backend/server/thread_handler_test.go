package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// TestThreadForkActivatesTheThreadAndSwitchGivesItBack makes a fork the active thread of the task, answers
// the row the client will draw, and is named by counting the forks when no edited question came with it. A
// switch moves the pointer of the task back. Exactly one thread is ever active: a second one leaves the
// picker showing two conversations as current.
func TestThreadForkActivatesTheThreadAndSwitchGivesItBack(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")
	taskPath := "/api/projects/" + projID + "/tasks/" + taskID

	mainThreadID := mustJSON[[]map[string]any](t, testResponseAuth(t, s,
		testRequest(http.MethodGet, taskPath+"/threads", nil)).Body)[0]["id"].(string)

	forkedFrom := mustJSON[map[string]any](t, testResponseAuth(t, s, testRequest(http.MethodPost,
		taskPath+"/messages", map[string]any{"role": "user", "content": "Message to fork from"})).Body)

	rr := testResponseAuth(t, s, testRequest(http.MethodPost, taskPath+"/threads/fork",
		map[string]any{"from_thread_id": mainThreadID, "from_message_id": forkedFrom["id"].(string)}))
	if rr.Code != http.StatusCreated {
		t.Fatalf("fork: expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	fork := mustJSON[map[string]any](t, rr.Body)
	forkThreadID, _ := fork["id"].(string)
	if fork["task_id"] != taskID {
		t.Errorf("the fork answered task_id %v, want %s", fork["task_id"], taskID)
	}
	if fork["is_active"] != true {
		t.Errorf("the fork answered is_active %v, want true — the response is what the tab opens on", fork["is_active"])
	}
	if name, _ := fork["name"].(string); name != "Fork #2" {
		t.Errorf("a fork with no edited question is named %q, want the fork count", name)
	}

	if got, _ := getTaskField(t, s, projID, taskID, "current_thread_id").(string); got != forkThreadID {
		t.Errorf("current_thread_id = %s after the fork, want %s", got, forkThreadID)
	}
	if got := onlyActiveThread(t, s, projID, taskID); got != forkThreadID {
		t.Errorf("the active thread is %s after the fork, want %s", got, forkThreadID)
	}

	rr = testResponseAuth(t, s, testRequest(http.MethodPost, taskPath+"/threads/switch",
		map[string]any{"thread_id": mainThreadID}))
	if rr.Code != http.StatusOK {
		t.Fatalf("switch to Main: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if got, _ := getTaskField(t, s, projID, taskID, "current_thread_id").(string); got != mainThreadID {
		t.Errorf("current_thread_id = %s after the switch, want %s", got, mainThreadID)
	}
	if got := onlyActiveThread(t, s, projID, taskID); got != mainThreadID {
		t.Errorf("the active thread is %s after the switch, want %s", got, mainThreadID)
	}
}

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

func TestMessageScopedToThread(t *testing.T) {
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

	createReq2 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", map[string]any{
		"role":    "user",
		"content": "Fork point",
	})
	createRR2 := testResponseAuth(t, s, createReq2)
	msg := mustJSON[map[string]any](t, createRR2.Body)
	msgID := msg["id"].(string)

	forkReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": msgID,
	})
	forkRR := testResponseAuth(t, s, forkReq)
	fork := mustJSON[map[string]any](t, forkRR.Body)
	forkThreadID := fork["id"].(string)

	createReq3 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", map[string]any{
		"role":    "user",
		"content": "Message in Fork",
	})
	testResponseAuth(t, s, createReq3)

	// The message list is scoped to the current thread, which is the fork.
	listMsgReq := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", nil)
	listMsgRR := testResponseAuth(t, s, listMsgReq)
	msgs := mustJSON[[]map[string]any](t, listMsgRR.Body)

	var hasForkMsg bool
	for _, m := range msgs {
		if m["content"] == "Message in Fork" {
			hasForkMsg = true
			break
		}
	}
	if !hasForkMsg {
		t.Fatal("fork thread should contain 'Message in Fork'")
	}
	for _, m := range msgs {
		if m["thread_id"] != forkThreadID {
			t.Fatalf("message should be in fork thread, got thread_id=%s", m["thread_id"])
		}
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
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
			"thread_id": forkThreadID,
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		mu.Lock()
		results = append(results, rr.Code)
		mu.Unlock()
	}()

	// Switch back to the main thread.
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
			"thread_id": mainThreadID,
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		mu.Lock()
		results = append(results, rr.Code)
		mu.Unlock()
	}()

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

func verifyWorktreeContent(t *testing.T, worktreePath, filePath, expectedContent, label string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(worktreePath, filePath))
	if err != nil {
		t.Fatalf("[%s] read worktree file: %v", label, err)
	}
	if string(data) != expectedContent {
		t.Fatalf("[%s] expected %q, got %q", label, expectedContent, string(data))
	}
}

// TestThreadForkFromInactiveThread forks from a thread that is not active without corrupting the worktree
// stash hash that thread saved. A fork stashes the current worktree, so saving that stash under the
// inactive thread would replace the stash of that thread with the state of the wrong worktree.
func TestThreadForkFromInactiveThread(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	initialContent := "hello world\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "file.txt"), []byte(initialContent), 0o644); err != nil {
		t.Fatalf("write initial file: %v", err)
	}
	initGitRepo(t, tmpDir)
	// file.txt is committed so git tracks it: `clean -fd` discards an untracked file.
	testgit.Git(t, tmpDir, "add", "file.txt")
	testgit.Git(t, tmpDir, "commit", "-m", "Add file.txt")

	cookie, csrfToken := loginTestCSRF(t, s)
	proj := map[string]any{"name": "fork-inactive-test", "path": tmpDir}
	req := testRequest("POST", "/api/projects", proj)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create project: %d %s", rr.Code, rr.Body.String())
	}
	projID := mustJSON[map[string]any](t, rr.Body)["id"].(string)

	taskReq := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{"prompt": "test task"})
	withAuthCSRF(taskReq, cookie, csrfToken)
	taskRR := testResponse(t, s, taskReq)
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", taskRR.Code, taskRR.Body.String())
	}
	taskData := mustJSON[map[string]any](t, taskRR.Body)
	taskID := taskData["id"].(string)

	worktreePath, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Branch = "task/" + taskID
	task.BaseRef = "master"
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task branch: %v", err)
	}

	// Thread A (Main) writes "hello friend".
	friendContent := "hello friend\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "file.txt"), []byte(friendContent), 0o644); err != nil {
		t.Fatalf("write friend content: %v", err)
	}

	listReq := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/threads", nil)
	listRR := testResponseAuth(t, s, listReq)
	threads := mustJSON[[]map[string]any](t, listRR.Body)
	mainThreadID := threads[0]["id"].(string)

	// Two checkpoint messages on Main give the two fork points.
	msgReq1 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", map[string]any{
		"role":    "user",
		"content": "Message 1",
	})
	withAuthCSRF(msgReq1, cookie, csrfToken)
	msgRR1 := testResponse(t, s, msgReq1)
	msg1Data := mustJSON[map[string]any](t, msgRR1.Body)
	msg1ID := msg1Data["id"].(string)

	msgReq2 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/messages", map[string]any{
		"role":    "user",
		"content": "Message 2",
	})
	withAuthCSRF(msgReq2, cookie, csrfToken)
	msgRR2 := testResponse(t, s, msgReq2)
	msg2Data := mustJSON[map[string]any](t, msgRR2.Body)
	msg2ID := msg2Data["id"].(string)

	// Thread B forks from Message 1.
	forkReq1 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": msg1ID,
	})
	withAuthCSRF(forkReq1, cookie, csrfToken)
	forkRR1 := testResponse(t, s, forkReq1)
	if forkRR1.Code != http.StatusCreated {
		t.Fatalf("fork B: %d %s", forkRR1.Code, forkRR1.Body.String())
	}
	fork1Data := mustJSON[map[string]any](t, forkRR1.Body)
	forkBID := fork1Data["id"].(string)

	// Thread B writes "hello choom".
	choomContent := "hello choom\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "file.txt"), []byte(choomContent), 0o644); err != nil {
		t.Fatalf("write choom content: %v", err)
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", choomContent, "on fork B")

	// Thread C forks from Message 2 on Main while the worktree stands on B. A fork does not rewrite the
	// stash hash of Main.
	forkReq2 := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": msg2ID,
	})
	withAuthCSRF(forkReq2, cookie, csrfToken)
	forkRR2 := testResponse(t, s, forkReq2)
	if forkRR2.Code != http.StatusCreated {
		t.Fatalf("fork C: %d %s", forkRR2.Code, forkRR2.Body.String())
	}
	fork2Data := mustJSON[map[string]any](t, forkRR2.Body)
	forkCID := fork2Data["id"].(string)

	// A switch to Main shows "hello friend".
	switchReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": mainThreadID,
	})
	withAuthCSRF(switchReq, cookie, csrfToken)
	switchRR := testResponse(t, s, switchReq)
	if switchRR.Code != http.StatusOK {
		t.Fatalf("switch to main: %d %s", switchRR.Code, switchRR.Body.String())
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", friendContent, "switch#1 Main")

	// A switch back to fork B shows "hello choom".
	switchReq = testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkBID,
	})
	withAuthCSRF(switchReq, cookie, csrfToken)
	switchRR = testResponse(t, s, switchReq)
	if switchRR.Code != http.StatusOK {
		t.Fatalf("switch to fork B: %d %s", switchRR.Code, switchRR.Body.String())
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", choomContent, "switch#2 Fork B")

	// A switch to fork C shows the checkpoint content, "hello world".
	switchReq = testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
		"thread_id": forkCID,
	})
	withAuthCSRF(switchReq, cookie, csrfToken)
	switchRR = testResponse(t, s, switchReq)
	if switchRR.Code != http.StatusOK {
		t.Fatalf("switch to fork C: %d %s", switchRR.Code, switchRR.Body.String())
	}
	verifyWorktreeContent(t, worktreePath, "file.txt", initialContent, "switch#3 Fork C")

	// Each round-trip asks for the content of the thread it names: Main, B, C, three times over.
	roundTripSwitch := func(label, want string, threadID string) {
		switchReq = testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/switch", map[string]any{
			"thread_id": threadID,
		})
		withAuthCSRF(switchReq, cookie, csrfToken)
		switchRR = testResponse(t, s, switchReq)
		if switchRR.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", label, switchRR.Code, switchRR.Body.String())
		}
		verifyWorktreeContent(t, worktreePath, "file.txt", want, label)
	}

	roundTripSwitch("round2 Main", friendContent, mainThreadID)
	roundTripSwitch("round2 Fork B", choomContent, forkBID)
	roundTripSwitch("round2 Fork C", initialContent, forkCID)

	roundTripSwitch("round3 Main", friendContent, mainThreadID)
	roundTripSwitch("round3 Fork B", choomContent, forkBID)
	roundTripSwitch("round3 Fork C", initialContent, forkCID)

	// Round 4 reverses the order: C, B, Main, C, B, Main.
	roundTripSwitch("round4 Main", friendContent, mainThreadID)
	roundTripSwitch("round4 Fork B", choomContent, forkBID)
	roundTripSwitch("round4 Fork C", initialContent, forkCID)
	roundTripSwitch("round4 Fork B", choomContent, forkBID)
	roundTripSwitch("round4 Main", friendContent, mainThreadID)
}

// TestThreadSwitchRestoresForkCheckpoint restores the checkpoint commit of a fork thread whose changes were
// committed, so it has no worktree stash. A thread without a stash does not fall through to
// `reset --hard baseRef`, which would discard the committed file state of the fork and leave an empty diff.
func TestThreadSwitchRestoresForkCheckpoint(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Test task")

	worktreePath, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Branch = "task/" + taskID
	task.BaseRef = "master"
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task branch: %v", err)
	}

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

	worktreePath, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Branch = "task/" + taskID
	task.BaseRef = "master"
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task branch: %v", err)
	}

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

	worktreePath, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Branch = "task/" + taskID
	task.BaseRef = "master"
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task branch: %v", err)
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

// setupForkWithCheckpointStash creates a task and a fork thread, and gives the fork uncommitted work: it
// writes a counter to hello.cs, checkpoint-stashes it, and stores the stash hash on the assistant message
// of the fork.
func setupForkWithCheckpointStash(t *testing.T, s *Server, projID, taskID string) (worktreePath, forkThreadID, stashHash, counterContent string) {
	t.Helper()
	var err error
	worktreePath, _, err = s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Branch = "task/" + taskID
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
		ID: "ckpt-msg-assistant", TaskID: taskID, ThreadID: mainThreadID, Role: "assistant",
		Content: "done", GitCommitHash: commitHash, CreatedAt: base,
	}
	if err := s.store.CreateTaskMessage(assistantMsg); err != nil {
		t.Fatalf("create assistant msg: %v", err)
	}
	checkpointMsg := &types.TaskMessage{
		ID: "ckpt-msg-checkpoint", TaskID: taskID, ThreadID: mainThreadID, Role: "user",
		Content: "add a counter to 7", CreatedAt: base.Add(time.Second),
	}
	if err := s.store.CreateTaskMessage(checkpointMsg); err != nil {
		t.Fatalf("create checkpoint msg: %v", err)
	}

	// Fork becomes active on thread/<forkID> at the checkpoint.
	forkData := mustJSON[map[string]any](t, testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/threads/fork", map[string]any{
		"from_thread_id":  mainThreadID,
		"from_message_id": checkpointMsg.ID,
	})).Body)
	forkThreadID = forkData["id"].(string)
	if got := testgit.GitOutput(t, worktreePath, "branch", "--show-current"); got != "thread/"+forkThreadID {
		t.Fatalf("after fork, expected branch thread/%s, got %s", forkThreadID, got)
	}

	// The fork writes its counter to hello.cs and does not commit it.
	counterContent = csContent + "// counter to 7\n"
	if err := os.WriteFile(filepath.Join(worktreePath, "hello.cs"), []byte(counterContent), 0o644); err != nil {
		t.Fatalf("write counter: %v", err)
	}
	// The work of createCheckpoint is staged, then stashed with create and store; the worktree stays dirty.
	testgit.Git(t, worktreePath, "add", "-A")
	stashHash = strings.TrimSpace(testgit.GitOutput(t, worktreePath, "stash", "create"))
	if stashHash == "" {
		t.Fatal("stash create returned empty")
	}
	testgit.Git(t, worktreePath, "stash", "store", "-m", "On thread/"+forkThreadID+": kanban-checkpoint-"+taskID, stashHash)
	forkAssistant := &types.TaskMessage{
		ID: "ckpt-msg-forkassistant", TaskID: taskID, ThreadID: forkThreadID, Role: "assistant",
		Content: "done counter", GitCommitHash: stashHash, CreatedAt: base.Add(2 * time.Second),
	}
	if err := s.store.CreateTaskMessage(forkAssistant); err != nil {
		t.Fatalf("create fork assistant msg: %v", err)
	}
	return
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

// TestForkRefusesAForkPointFromAnotherThread cuts the copy of the conversation at the entry of the named
// row, so a row of another thread names a conversation that does not end where the fork claims. The fork
// rewinds the shared worktree on the way, so the refusal arrives before anything is stopped, stashed or
// moved.
func TestForkRefusesAForkPointFromAnotherThread(t *testing.T) {
	s := testServer(t)
	fx := setupForkWithCheckpoint(t, s, "fork-refused")

	// The setup fork is the active thread, so this row lives there and nowhere else.
	foreign := postMessageIn(t, s, fx, "a row of the active fork")
	before := threadCount(t, s, fx.projID, fx.taskID)
	activeBefore := activeThreadID(t, s, fx.projID, fx.taskID)
	branchesBefore := testgit.GitOutput(t, fx.worktreePath, "branch", "--list", "thread/*")

	fork := func(messageID string) *httptest.ResponseRecorder {
		return testResponseAuth(t, s, testRequest("POST",
			"/api/projects/"+fx.projID+"/tasks/"+fx.taskID+"/threads/fork",
			map[string]any{"from_thread_id": fx.mainThreadID, "from_message_id": messageID, "new_content": "edited"}))
	}

	for name, messageID := range map[string]string{"another thread's row": foreign, "no such row": "no-such-message"} {
		rr := fork(messageID)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d: %s", name, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "from_message_id") {
			t.Errorf("%s: the refusal should name the field, got %s", name, rr.Body.String())
		}
	}

	if got := threadCount(t, s, fx.projID, fx.taskID); got != before {
		t.Errorf("a refused fork created a thread: %d, want %d", got, before)
	}
	if got := activeThreadID(t, s, fx.projID, fx.taskID); got != activeBefore {
		t.Errorf("a refused fork moved the active thread to %s", got)
	}
	if got := testgit.GitOutput(t, fx.worktreePath, "branch", "--list", "thread/*"); got != branchesBefore {
		t.Errorf("a refused fork left a branch:\n%s\nwant\n%s", got, branchesBefore)
	}
	verifyWorktreeContent(t, fx.worktreePath, "file.txt", fx.fileContent, "after a refused fork")
}
