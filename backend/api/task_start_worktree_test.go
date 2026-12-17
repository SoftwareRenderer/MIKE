package api

// What every entry point that starts a turn owes the person when git refuses the worktree: the reason in
// the answer, a card left on a column that tells the truth, and a row on the task's history that outlives
// the toast.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

// startRoute is one entry point that starts a task's own turn.
type startRoute struct {
	name string
	path string
	// parent is the row this one hangs from, which is what makes /start-subtask start a subtask.
	parent string
}

var startRoutes = []startRoute{
	{"move to in_progress", "/move", ""},
	{"start", "/start", ""},
	{"start-subtask", "/start-subtask", "wt-holder-parent"},
}

// TestWorktreeRefusalAnswersTheClick: no start entry point answers 200 for a run that never began.
func TestWorktreeRefusalAnswersTheClick(t *testing.T) {
	for _, route := range startRoutes {
		t.Run(route.name, func(t *testing.T) {
			h, s, projID := newTaskHandlerWithExecutor(t)

			const branch = "task/held-branch"
			const serverURL, model = "http://127.0.0.1:1/v1", "a-model"
			// Another task's live worktree takes the branch this row names.
			holder, _, err := h.worktreeMgr.CreateWorktree(projID, "wt-holder", branch, "")
			if err != nil {
				t.Fatalf("create the holding worktree: %v", err)
			}

			if route.parent != "" {
				if err := s.CreateTask(&types.Task{ID: route.parent, ProjectID: projID, Title: "parent",
					Prompt: "p", Status: types.StatusBacklog, LlamaServerURL: serverURL, ModelName: model}); err != nil {
					t.Fatalf("create parent: %v", err)
				}
			}

			task := &types.Task{
				ID:             "wt-refusal",
				ProjectID:      projID,
				Title:          "Refused start",
				Prompt:         "do the thing",
				Status:         types.StatusBacklog,
				ExecutionState: types.ExecStateIdle,
				ParentTaskID:   route.parent,
				Branch:         branch,
				// Without a server configured the start fails before the worktree is reached.
				LlamaServerURL:  serverURL,
				ModelName:       model,
				CurrentThreadID: "thread-wt-refusal",
			}
			if err := s.CreateTask(task); err != nil {
				t.Fatalf("create task: %v", err)
			}

			w := httptest.NewRecorder()
			var req *http.Request
			switch route.path {
			case "/move":
				req = httptest.NewRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+task.ID+"/move",
					bytes.NewReader([]byte(`{"status":"in_progress"}`)))
				req.Header.Set("Content-Type", "application/json")
			default:
				req = httptest.NewRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+task.ID+route.path, nil)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", h.HandleMove)
			mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/start", h.HandleStart)
			mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/start-subtask", h.HandleStartSubtask)
			mux.ServeHTTP(w, req)

			if w.Code == http.StatusOK {
				t.Fatalf("a start that never began answered 200: %s", w.Body.String())
			}
			if w.Code != http.StatusConflict {
				t.Errorf("status = %d, want 409 — the branch is held by a checkout the person can release: %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), holder) {
				t.Errorf("the answer does not name the checkout to release (%s): %s", holder, w.Body.String())
			}

			updated, err := s.Task(projID, task.ID)
			if err != nil {
				t.Fatalf("read the task back: %v", err)
			}
			if updated.Status != types.StatusBacklog {
				t.Errorf("status = %q, want the column the click came from", updated.Status)
			}
			if updated.ExecutionState != types.ExecStateIdle {
				t.Errorf("execution state = %q, want idle", updated.ExecutionState)
			}

			// The history keeps the account after the toast is gone.
			msgs, err := s.TaskMessages(task.ID, task.CurrentThreadID)
			if err != nil {
				t.Fatalf("read the task's messages: %v", err)
			}
			var noted bool
			for _, m := range msgs {
				if m.Role == "system" && strings.Contains(m.Content, holder) {
					noted = true
				}
			}
			if !noted {
				t.Errorf("no system row says the start did not happen; the task shows %d message(s) and none names %s", len(msgs), holder)
			}
		})
	}
}
