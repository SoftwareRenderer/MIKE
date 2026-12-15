package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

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

// setupForkWithCheckpointStash creates a task and a fork thread, and gives the fork uncommitted work: it
// writes a counter to hello.cs, checkpoint-stashes it, and stores the stash hash on the assistant message
// of the fork.
func setupForkWithCheckpointStash(t *testing.T, s *Server, projID, taskID string) (worktreePath, forkThreadID, stashHash, counterContent string) {
	t.Helper()
	worktreePath = startTaskWorktree(t, s, projID, taskID)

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
