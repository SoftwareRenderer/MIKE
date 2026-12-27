package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"mike/backend/store"
	"mike/backend/types"
)

// createChildWithoutModelConfig writes a child the way plan-mode decomposition writes it: no model
// config of its own, and a thread whose last word is the assistant's, so a start that gets as far as
// preparing the run ends in review without reaching an LLM.
func createChildWithoutModelConfig(t *testing.T, s *store.Store, projectID, id, parentID string) {
	t.Helper()
	createChainTask(t, s, projectID, id, id, "backlog", "idle", parentID, "thread-"+id, true)
	child, err := s.TaskByID(id)
	if err != nil {
		t.Fatal(err)
	}
	child.LlamaServerURL = ""
	child.ModelName = ""
	if err := s.UpdateTask(child); err != nil {
		t.Fatal(err)
	}
}

// requireStartedOnParentsConfig: a click that starts a child reaches the scheduler, and a child with no
// model config runs on its parent's. exec's TestStartSubtask_InheritsModelConfig pins the inheritance.
func requireStartedOnParentsConfig(t *testing.T, route string, rr *httptest.ResponseRecorder, s *store.Store, id string) {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("%s status = %d, body=%s", route, rr.Code, rr.Body.String())
	}
	child, err := s.TaskByID(id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	if child.LlamaServerURL != "http://localhost:8080" || child.ModelName != "test-model" {
		t.Errorf("start left the child without the parent's model config: server=%q model=%q",
			child.LlamaServerURL, child.ModelName)
	}
	if child.Status != types.StatusReview {
		t.Errorf("started child with nothing left to run should wait in review: status=%q", child.Status)
	}
}

func TestHandleMove_ChildWithoutModelConfigRunsOnTheParents(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	createChainTask(t, s, projID, "root-cfg-mv", "Root", "backlog", "idle", "", "", false)
	createChildWithoutModelConfig(t, s, projID, "child-cfg-mv", "root-cfg-mv")

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
	rr := postToMux(t, mux, "/api/projects/"+projID+"/tasks/child-cfg-mv/move", map[string]any{"status": "in_progress"})

	requireStartedOnParentsConfig(t, "HandleMove", rr, s, "child-cfg-mv")
}

// TestHandleMove_AwaitingUserLeafReturnsToReview: a task sitting in review because the
// agent asked something, dragged into In Progress, has nothing to run — so the move must
// land it back in review, not park it as "Pending".
func TestHandleMove_AwaitingUserLeafReturnsToReview(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	createChainTask(t, s, projID, "leaf-await", "Leaf", "review", "idle", "", "thread-leaf-await", true)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
	rr := postToMux(t, mux, "/api/projects/"+projID+"/tasks/leaf-await/move", map[string]any{"status": "in_progress"})
	if rr.Code != http.StatusOK {
		t.Fatalf("HandleMove status = %d, body=%s", rr.Code, rr.Body.String())
	}

	leaf, _ := s.TaskByID("leaf-await")
	if leaf.Status != types.StatusReview || leaf.ExecutionState != types.ExecStateIdle {
		t.Errorf("task awaiting the user must return to review, not sit Pending in In Progress: status=%q state=%q", leaf.Status, leaf.ExecutionState)
	}
	// the column changed, so the card lands on top of review
	if leaf.MovedAt.IsZero() {
		t.Errorf("moved_at did not advance — the row never changed column: moved_at=%v", leaf.MovedAt)
	}
	// the board moves the card from the response body
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body["status"] != "review" {
		t.Errorf("response status = %v, want review", body["status"])
	}
}

// TestHandleMove_AwaitingUserParentKeepsDoneChildren: same for a parent whose children are
// all Done — it lands in review, and its Done children stay Done.
func TestHandleMove_AwaitingUserParentKeepsDoneChildren(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	createChainTask(t, s, projID, "par-await", "Parent", "review", "idle", "", "thread-par-await", true)
	createChainTask(t, s, projID, "child-await-done1", "D1", "done", "completed", "par-await", "", false)
	createChainTask(t, s, projID, "child-await-done2", "D2", "done", "completed", "par-await", "", false)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
	rr := postToMux(t, mux, "/api/projects/"+projID+"/tasks/par-await/move", map[string]any{"status": "in_progress"})
	if rr.Code != http.StatusOK {
		t.Fatalf("HandleMove status = %d, body=%s", rr.Code, rr.Body.String())
	}

	parent, _ := s.TaskByID("par-await")
	if parent.Status != types.StatusReview || parent.ExecutionState != types.ExecStateIdle {
		t.Errorf("parent with nothing to run should wait in review: status=%q state=%q", parent.Status, parent.ExecutionState)
	}
	for _, id := range []string{"child-await-done1", "child-await-done2"} {
		child, err := s.TaskByID(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if child.Status != types.StatusDone || child.ExecutionState != types.ExecStateCompleted {
			t.Errorf("%s must stay done/completed: status=%q state=%q", id, child.Status, child.ExecutionState)
		}
	}
}

// Moving a parent to In Progress (a start) moves backlog descendants along but does
// not drag them out of review (human gate) or done.
func TestHandleMove_ParentWithGatedChildren_KeepsThemInPlace(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	createChainTask(t, s, projID, "par-gate", "Parent", "backlog", "idle", "", "thread-par-gate", true)
	createChainTask(t, s, projID, "child-gate-review", "InReview", "review", "idle", "par-gate", "", false)
	createChainTask(t, s, projID, "child-gate-done", "Done", "done", "completed", "par-gate", "", false)
	createChainTask(t, s, projID, "child-gate-backlog", "Backlog", "backlog", "idle", "par-gate", "thread-child-gate-backlog", true)
	// Keep this scheduling fixture out of auto-answering; the test asserts the move, not the answering path.
	child, err := s.TaskByID("child-gate-backlog")
	if err != nil {
		t.Fatal(err)
	}
	child.OperatingMode = types.ModePlan
	if err := s.UpdateTask(child); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
	rr := postToMux(t, mux, "/api/projects/"+projID+"/tasks/par-gate/move", map[string]any{"status": "in_progress"})
	if rr.Code != http.StatusOK {
		t.Fatalf("HandleMove status = %d, body=%s", rr.Code, rr.Body.String())
	}

	parent, _ := s.TaskByID("par-gate")
	if parent.Status != types.StatusInProgress || parent.ExecutionState != types.ExecStateIdle {
		t.Errorf("parent should stay started-but-pending: status=%q state=%q", parent.Status, parent.ExecutionState)
	}
	backlog, _ := s.TaskByID("child-gate-backlog")
	// it followed its parent out of Backlog, then waited in review (nothing to run)
	if backlog.Status != types.StatusReview {
		t.Errorf("backlog child should leave Backlog and wait in review (nothing to run): status=%q", backlog.Status)
	}
	review, _ := s.TaskByID("child-gate-review")
	if review.Status != types.StatusReview {
		t.Errorf("review child must not be dragged into In Progress: status=%q", review.Status)
	}
	done, _ := s.TaskByID("child-gate-done")
	if done.Status != types.StatusDone {
		t.Errorf("done child must not be dragged into In Progress: status=%q", done.Status)
	}
}

func TestHandleMove_PausedChildResumesInProgressParent(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	createChainTask(t, s, projID, "move-parent", "Parent", "in_progress", "paused", "", "", false)
	createChainTask(t, s, projID, "move-child", "Child", "in_progress", "paused", "move-parent", "thread-move-child", true)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
	rr := postToMux(t, mux, "/api/projects/"+projID+"/tasks/move-child/move", map[string]any{"status": "in_progress"})
	if rr.Code != http.StatusOK {
		t.Fatalf("HandleMove status = %d, body=%s", rr.Code, rr.Body.String())
	}

	parent, err := s.TaskByID("move-parent")
	if err != nil {
		t.Fatal(err)
	}
	if parent.ExecutionState != types.ExecStateIdle {
		t.Errorf("parent after child move = %s, want idle", parent.ExecutionState)
	}
	child, err := s.TaskByID("move-child")
	if err != nil {
		t.Fatal(err)
	}
	if child.ExecutionState == types.ExecStatePaused {
		t.Error("child remained paused after an explicit move to In Progress")
	}
}

// TestHandleMove_PausedToBacklogRestsIdle: a task paused mid-turn and moved to Backlog
// leaves no turn behind — it rests like a row nobody started, the state a running task
// lands in when it is dragged out of In Progress.
func TestHandleMove_PausedToBacklogRestsIdle(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	createChainTask(t, s, projID, "move-paused", "Paused", "in_progress", "paused", "", "thread-move-paused", false)
	task, err := s.TaskByID("move-paused")
	if err != nil {
		t.Fatal(err)
	}
	task.Output = "Paused by user"
	if err := s.UpdateTask(task); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
	rr := postToMux(t, mux, "/api/projects/"+projID+"/tasks/move-paused/move", map[string]any{"status": "backlog"})
	if rr.Code != http.StatusOK {
		t.Fatalf("HandleMove status = %d, body=%s", rr.Code, rr.Body.String())
	}

	moved, err := s.TaskByID("move-paused")
	if err != nil {
		t.Fatalf("get moved task: %v", err)
	}
	if moved.Status != types.StatusBacklog || moved.ExecutionState != types.ExecStateIdle {
		t.Errorf("a paused row moved to Backlog must rest idle: status=%q state=%q", moved.Status, moved.ExecutionState)
	}
	if moved.Output != "" {
		t.Errorf("the pause text outlived the turn it described: output=%q", moved.Output)
	}
}
