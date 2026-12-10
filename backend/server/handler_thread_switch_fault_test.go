package server

// Which thread a task is on is one fact held by two tables, so the delete paths move it with one store
// section. When that section refuses, the click answers MIKE's own fault with its cause in the log, and
// nothing after the switch runs: the branch delete, the worktree reset and the broadcasts all speak for a
// thread the task never got to.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mike/backend/store"
	"mike/backend/testutil/testgit"
	"mike/backend/types"
	"mike/pkg/logging"
)

// abortThreadSwitchOn arms a trigger that refuses the task write of a switch onto targetThreadID. Only the
// statement that moves current_thread_id fails, so what is measured is the switch and not some other task
// write on the same path.
func abortThreadSwitchOn(t *testing.T, s *Server, taskID, targetThreadID string) {
	t.Helper()
	// A trigger body admits no bound parameter, so the ids go into the statement text. Both are this
	// process's own word-pair ids.
	stmt := `CREATE TRIGGER abort_thread_switch BEFORE UPDATE ON tasks
		WHEN NEW.id = '` + taskID + `' AND NEW.current_thread_id = '` + targetThreadID + `' AND OLD.current_thread_id <> '` + targetThreadID + `'
		BEGIN SELECT RAISE(ABORT, 'injected: the task row cannot move'); END`
	if _, err := s.store.Exec(stmt); err != nil {
		t.Fatalf("arm the switch abort: %v", err)
	}
}

// assertSwitchFaulted is the answer a failed switch owes: a server fault in MIKE's own words, its cause in
// the log and never in the body. `loggedOperation` is the operation the handler named for Fail — the record
// beside the cause is what shows the answer was classified rather than recovered from a panic.
func assertSwitchFaulted(t *testing.T, rr *httptest.ResponseRecorder, sink *logging.SafeBuffer, loggedOperation string) {
	t.Helper()
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("failed switch: expected 500, got %d: %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "switch active thread failed") {
		t.Errorf("answer %s, want MIKE's own sentence for the failed switch", body)
	}
	if strings.Contains(body, "injected") {
		t.Errorf("answer %s carries the cause, which belongs in the log", body)
	}
	if !loggedSwitchFault(sink.String(), loggedOperation) {
		t.Errorf("no http error line recorded %q with its cause; log:\n%s", loggedOperation, sink.String())
	}
}

// loggedSwitchFault finds the record Fail writes for a server fault: the operation it was doing, and the
// cause it kept out of the answer.
func loggedSwitchFault(log, loggedOperation string) bool {
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "component=http") && strings.Contains(line, "level=ERROR") &&
			strings.Contains(line, loggedOperation) && strings.Contains(line, "injected") {
			return true
		}
	}
	return false
}

// activeThreadsOf lists the threads the store still flags active for a task.
func activeThreadsOf(t *testing.T, s *Server, taskID string) []string {
	t.Helper()
	threads, err := s.store.GetThreadsByTask(taskID)
	if err != nil {
		t.Fatalf("read the task's threads: %v", err)
	}
	var active []string
	for _, th := range threads {
		if th.IsActive {
			active = append(active, th.ID)
		}
	}
	return active
}

// TestThreadDeleteThatCannotSwitchTheActiveThreadAnswersAFault is the thread-delete path with the switch
// refused after the surviving thread's branch was checked out. The click may not be answered as a success,
// and nothing the click promised after the switch may have touched the repository.
func TestThreadDeleteThatCannotSwitchTheActiveThreadAnswersAFault(t *testing.T) {
	sink, restore := logging.TestSink()
	defer restore()
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "count to 10")

	wt, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	mainID := task.CurrentThreadID
	task.Branch = "task/" + taskID
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("record the task branch: %v", err)
	}

	const secondID = "thread-second"
	if err := s.store.CreateThread(&types.TaskThread{
		ID: secondID, TaskID: taskID, ParentThreadID: mainID, Name: "Fork",
		GitBranch: "thread/" + secondID, CreatedAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("create the thread under test: %v", err)
	}
	testgit.Git(t, wt, "branch", "thread/"+secondID)
	if err := s.store.SwitchActiveThread(task, secondID); err != nil {
		t.Fatalf("move onto the thread under test: %v", err)
	}

	abortThreadSwitchOn(t, s, taskID, mainID)
	rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+taskID+"/threads",
		map[string]any{"thread_id": secondID}))
	assertSwitchFaulted(t, rr, sink, "switch active thread failed")

	after, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("read the task back: %v", err)
	}
	if after.CurrentThreadID != secondID {
		t.Errorf("current_thread_id = %q, want the refused %q — the answer said the click failed, so the row may not have moved", after.CurrentThreadID, secondID)
	}
	if active := activeThreadsOf(t, s, taskID); len(active) != 0 {
		t.Errorf("threads flagged active after the refused switch = %v, want none — the thread half landed without the task row, which is the half-applied pair the section exists to prevent", active)
	}
	if out := strings.TrimSpace(testgit.GitOutput(t, wt, "branch", "--list", "thread/"+secondID)); out == "" {
		t.Error("the deleted thread's branch is gone, so the cleanup after the switch ran on a click that failed")
	}
}

// TestDeletedForkThreadThatCannotSwitchToItsParentAnswersAFault is the message-delete path: deleting the row a
// fork's checkpoint names deletes the active fork, and the switch back onto its parent is refused.
func TestDeletedForkThreadThatCannotSwitchToItsParentAnswersAFault(t *testing.T) {
	sink, restore := logging.TestSink()
	defer restore()
	s := testServer(t)
	fx := setupForkWithCheckpoint(t, s, "fork-switch-fault")

	fork, err := s.store.GetThread(fx.forkID)
	if err != nil {
		t.Fatalf("read the fork: %v", err)
	}
	if !fork.IsActive {
		t.Fatal("setup: the fork is not the task's active thread")
	}
	if fork.CheckpointMessageID == "" {
		t.Fatal("setup: the fork names no checkpoint row")
	}

	abortThreadSwitchOn(t, s, fx.taskID, fx.mainThreadID)
	rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+fx.projID+"/tasks/"+fx.taskID+"/messages",
		map[string]any{"message_id": fork.CheckpointMessageID}))
	assertSwitchFaulted(t, rr, sink, "delete messages failed")

	if _, err := s.store.GetThread(fx.forkID); !errors.Is(err, store.ErrThreadNotFound) {
		t.Errorf("the fork survived the delete that was asked for, so the fault came from somewhere else: %v", err)
	}
	after, err := s.store.GetTask(fx.projID, fx.taskID)
	if err != nil {
		t.Fatalf("read the task back: %v", err)
	}
	if after.CurrentThreadID != fx.forkID {
		t.Errorf("current_thread_id = %q, want the refused %q — the answer said the click failed, so the row may not have moved", after.CurrentThreadID, fx.forkID)
	}
	if active := activeThreadsOf(t, s, fx.taskID); len(active) != 0 {
		t.Errorf("threads flagged active after the refused switch = %v, want none — Main was activated without the task row following it", active)
	}
}
