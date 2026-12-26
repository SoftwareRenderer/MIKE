package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"mike/backend/types"
)

// --- One schedule decision, whichever route the click arrived through ---

// postClick sends the click that asks a row to run. `route` is the path suffix and the handler the
// server registers for it; a drag to In Progress is a move with a status, the two start routes take
// no body.
func postClick(t *testing.T, h *TaskHandler, projID, route, taskID string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	var body any
	switch route {
	case "start":
		mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/start", h.HandleStart)
	case "start-subtask":
		mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/start-subtask", h.HandleStartSubtask)
	case "move":
		mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
		body = map[string]any{"status": "in_progress"}
	default:
		t.Fatalf("unknown click route %q", route)
	}
	return postToMux(t, mux, "/api/projects/"+projID+"/tasks/"+taskID+"/"+route, body)
}

// TestClickStartsTheDeepestReadyDescendant: starting a row, starting a subtask and dragging a row to
// In Progress all ask startUnderSchedule the same question, so the answer is asserted once per entry
// point: the clicked row goes to In Progress and waits, and the deepest descendant with nothing left
// to run below it is the one that runs. It is marked autostarted because nobody clicked it — that is
// what makes the auto-answer system answer its questions from the parent's context.
func TestClickStartsTheDeepestReadyDescendant(t *testing.T) {
	type chainRow struct {
		id     string
		parent string
	}
	for _, tt := range []struct {
		name  string
		route string
		chain []chainRow
		click string
	}{
		{
			name:  "start on a parent starts its child",
			route: "start",
			chain: []chainRow{{id: "par-drd", parent: ""}, {id: "child-drd", parent: "par-drd"}},
			click: "par-drd",
		},
		{
			name:  "start-subtask on a middle row starts the leaf",
			route: "start-subtask",
			chain: []chainRow{{id: "root-drd2", parent: ""}, {id: "mid-drd2", parent: "root-drd2"}, {id: "leaf-drd2", parent: "mid-drd2"}},
			click: "mid-drd2",
		},
		{
			name:  "dragging a middle row to In Progress starts the leaf",
			route: "move",
			chain: []chainRow{{id: "root-drd3", parent: ""}, {id: "mid-drd3", parent: "root-drd3"}, {id: "leaf-drd3", parent: "mid-drd3"}},
			click: "mid-drd3",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, s, projID := newTaskHandlerWithExecutor(t)
			deepest := tt.chain[len(tt.chain)-1].id
			for _, row := range tt.chain {
				// The deepest row is the one with a conversation, so its start gets as far as
				// deciding there is nothing left to run and waits in review without an LLM.
				createChainTask(t, s, projID, row.id, row.id, types.StatusBacklog, types.ExecStateIdle,
					row.parent, "thread-"+row.id, row.id == deepest)
				if row.id == deepest {
					// Plan mode keeps this no-LLM scheduling fixture out of auto-answering.
					leaf, err := s.TaskByID(row.id)
					if err != nil {
						t.Fatal(err)
					}
					leaf.OperatingMode = types.ModePlan
					if err := s.UpdateTask(leaf); err != nil {
						t.Fatal(err)
					}
				}
			}

			rr := postClick(t, h, projID, tt.route, tt.click)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s status = %d, body=%s", tt.route, rr.Code, rr.Body.String())
			}

			clicked, err := s.TaskByID(tt.click)
			if err != nil {
				t.Fatal(err)
			}
			if clicked.Status != types.StatusInProgress || clicked.ExecutionState != types.ExecStateIdle {
				t.Errorf("the clicked row should be started-but-pending: status=%q state=%q", clicked.Status, clicked.ExecutionState)
			}

			leaf, err := s.TaskByID(deepest)
			if err != nil {
				t.Fatal(err)
			}
			if leaf.Status != types.StatusReview || leaf.ExecutionState != types.ExecStateIdle {
				t.Errorf("the deepest descendant with nothing to run should wait in review: status=%q state=%q", leaf.Status, leaf.ExecutionState)
			}
			if !leaf.Autostarted {
				t.Error("a row the scheduler started should be marked autostarted, whatever route the click came through")
			}
		})
	}
}

// TestClickRunsItsOwnTurnWhenNothingUnderItIsLeft: once every descendant is Done the row has work of
// its own to do, so its turn starts — and a row the person clicked is never marked autostarted,
// because a human is present to answer what it asks.
func TestClickRunsItsOwnTurnWhenNothingUnderItIsLeft(t *testing.T) {
	for _, route := range []string{"start", "move"} {
		t.Run(route, func(t *testing.T) {
			h, s, projID := newTaskHandlerWithExecutor(t)
			createChainTask(t, s, projID, "par-aod", "Parent", types.StatusBacklog, types.ExecStateIdle, "", "thread-par-aod", true)
			createChainTask(t, s, projID, "child-aod", "Child", types.StatusDone, types.ExecStateCompleted, "par-aod", "", false)

			rr := postClick(t, h, projID, route, "par-aod")
			if rr.Code != http.StatusOK {
				t.Fatalf("%s status = %d, body=%s", route, rr.Code, rr.Body.String())
			}

			parent, err := s.TaskByID("par-aod")
			if err != nil {
				t.Fatal(err)
			}
			if parent.Status != types.StatusReview || parent.ExecutionState != types.ExecStateIdle {
				t.Errorf("a parent with nothing left to run should wait in review: status=%q state=%q", parent.Status, parent.ExecutionState)
			}
			if parent.Autostarted {
				t.Error("a row the person clicked is not one the scheduler started")
			}
		})
	}
}

// TestHandleStart_BlockedChildrenStayPending: starting
// a parent whose subtask is in Review starts nothing — the parent
// stays started-but-pending until the child is moved to Done.
func TestHandleStart_BlockedChildrenStayPending(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	createChainTask(t, s, projID, "par-blk", "Parent", "backlog", "idle", "", "thread-par-blk", false)
	createChainTask(t, s, projID, "child-blk", "Child", "review", "idle", "par-blk", "", false)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/start", h.HandleStart)
	rr := postToMux(t, mux, "/api/projects/"+projID+"/tasks/par-blk/start", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("HandleStart status = %d, body=%s", rr.Code, rr.Body.String())
	}

	parent, _ := s.TaskByID("par-blk")
	if parent.Status != types.StatusInProgress || parent.ExecutionState != types.ExecStateIdle {
		t.Errorf("parent should be started-but-pending: status=%q state=%q", parent.Status, parent.ExecutionState)
	}
	child, _ := s.TaskByID("child-blk")
	if child.Status != types.StatusReview {
		t.Errorf("child should stay in review, got %q", child.Status)
	}
}
