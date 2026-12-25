package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"mike/backend/exec"
	"mike/backend/types"
)

const (
	clickOldBranch = "task/onyx-anvil-myth"
	clickNewSlug   = "task-branch-deletion-scenarios"
	clickNewBranch = "task/" + clickNewSlug
)

func awaitClickStatus(t *testing.T, frames <-chan map[string]any, taskID, want string) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatalf("stream closed while waiting for commit status %s", want)
			}
			if frame["type"] == "commit_status" && frame["task_id"] == taskID && frame["status"] == want {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for commit status %s", want)
		}
	}
}

func TestHandleCommitAndDoneUsesBranchRenamedWhileClickWaits(t *testing.T) {
	h, s, projectID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()

	task := &types.Task{
		ID:              "onyx-anvil-myth",
		ProjectID:       projectID,
		Title:           "Rename while the click waits",
		Prompt:          "test the branch handoff",
		Status:          types.StatusReview,
		Branch:          clickOldBranch,
		BranchName:      clickNewSlug,
		CurrentThreadID: "thread-onyx-anvil-myth",
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, _, err := h.worktreeMgr.CreateWorktree(projectID, task.ID, clickOldBranch, ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	if err := s.CreateThread(&types.TaskThread{
		ID: task.CurrentThreadID, TaskID: task.ID, Name: "Main", IsActive: true,
		GitBranch: clickOldBranch, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create Main thread: %v", err)
	}

	// Rename after the queued read and before the worktree lock.
	releaseQueue := h.commitQueue.Acquire(projectID)
	queueHeld := true
	defer func() {
		if queueHeld {
			releaseQueue()
		}
	}()
	frames := watchProject(t, h, projectID)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/commit", h.HandleCommitAndDone)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost,
			"/api/projects/"+projectID+"/tasks/"+task.ID+"/commit",
			bytes.NewBufferString(`{"commit_message":"rename regression"}`))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		done <- rr
	}()
	awaitClickStatus(t, frames, task.ID, "queued")

	h.executor.SweepBranchNames()
	releaseQueue()
	queueHeld = false

	var rr *httptest.ResponseRecorder
	select {
	case rr = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("commit-and-done did not finish")
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done status = %d, body = %s", rr.Code, rr.Body.String())
	}

	stored, err := s.Task(projectID, task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Branch != clickNewBranch || stored.Status != types.StatusDone {
		t.Errorf("stored task branch/status = %q/%q, want %q/%q", stored.Branch, stored.Status, clickNewBranch, types.StatusDone)
	}
	threads, err := s.ThreadsByTask(task.ID)
	if err != nil {
		t.Fatalf("get threads: %v", err)
	}
	if len(threads) != 1 || threads[0].GitBranch != clickNewBranch {
		t.Errorf("Main thread branch = %+v, want %q", threads, clickNewBranch)
	}
	if _, err := h.worktreeMgr.GitRunInProjectOutput(projectID, "rev-parse", "--verify", clickNewBranch); err != nil {
		t.Errorf("renamed branch is missing after the click: %v", err)
	}
}
