package server

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"mike/backend/git"
	"mike/backend/sandbox"
	"mike/backend/testutil/sandboxcheck"
	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// TestTaskCreateTitlesTheTask fixes the title a created task carries: the title the person typed, or the
// first line of the prompt when they typed none. The board has no other name to show.
func TestTaskCreateTitlesTheTask(t *testing.T) {
	rows := []struct {
		name string
		body map[string]any
		want string
	}{
		{"a prompt names it", map[string]any{"prompt": "Add login feature"}, "Add login feature"},
		{"its first line, when the prompt has more", map[string]any{
			"prompt": "Add login feature\nwith oauth and a session store"}, "Add login feature"},
		{"a typed title wins", map[string]any{
			"prompt": "Add login feature", "title": "Custom Title"}, "Custom Title"},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)

			rr := testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks", tc.body))
			if rr.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
			}
			result := mustJSON[map[string]any](t, rr.Body)
			if result["title"] != tc.want {
				t.Fatalf("title = %v, want %q", result["title"], tc.want)
			}
			if result["id"] == "" || result["id"] == nil {
				t.Fatal("task ID should not be empty")
			}
			if result["status"] != "backlog" {
				t.Fatalf("expected status=backlog, got %s", result["status"])
			}
			if result["project_id"] != projID {
				t.Fatalf("wrong project_id: %s", result["project_id"])
			}
		})
	}
}

// TestTaskRequestErrors covers the rejection set of the task API: a body that is not JSON, a task that
// does not exist, and a subtask naming a parent that does not exist. Each answer carries a status the SPA
// branches on. A create that accepted a dangling parent_task_id would leave a subtask no one can reach.
func TestTaskRequestErrors(t *testing.T) {
	cases := []struct {
		name   string
		method string
		// path builds the route once the project id is known.
		path func(projID string) string
		body any
		want int
	}{
		{
			name: "malformed JSON body", method: "POST",
			path: func(p string) string { return "/api/projects/" + p + "/tasks" },
			body: "not json", want: http.StatusBadRequest,
		},
		{
			name: "unknown task", method: "GET",
			path: func(p string) string { return "/api/projects/" + p + "/tasks/nonexistent" },
			want: http.StatusNotFound,
		},
		{
			name: "subtask with a missing parent", method: "POST",
			path: func(p string) string { return "/api/projects/" + p + "/tasks" },
			body: map[string]any{"prompt": "Child with missing parent", "parent_task_id": "nonexistent-parent"},
			want: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)

			rr := testResponseAuth(t, s, testRequest(tc.method, tc.path(projID), tc.body))
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d; body: %s", rr.Code, tc.want, rr.Body.String())
			}
		})
	}
}

// TestStartedTaskLandsInProgress covers both ways a task starts: the move endpoint auto-starts, and the
// start endpoint is the play button of the board. Both leave the row in_progress.
func TestStartedTaskLandsInProgress(t *testing.T) {
	rows := []struct {
		name  string
		start func(t *testing.T, s *Server, projID, taskID string) map[string]any
	}{
		{"moved to in_progress", func(t *testing.T, s *Server, projID, taskID string) map[string]any {
			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]any{"status": "in_progress"}))
			if rr.Code != http.StatusOK {
				t.Fatalf("move: %d %s", rr.Code, rr.Body.String())
			}
			return mustJSON[map[string]any](t, rr.Body)
		}},
		{"started", func(t *testing.T, s *Server, projID, taskID string) map[string]any {
			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/start", nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("start: %d %s", rr.Code, rr.Body.String())
			}
			return mustJSON[map[string]any](t, rr.Body)
		}},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)
			taskID := createTestTaskWithLLM(t, s, projID, "start-me")

			// Both starts begin from the backlog.
			if got := getTaskStatus(t, s, projID, taskID); got != "backlog" {
				t.Fatalf("expected backlog, got %s", got)
			}
			result := tc.start(t, s, projID, taskID)
			if result["status"] != "in_progress" {
				t.Fatalf("the answer says status=%s, want in_progress", result["status"])
			}
			if got := getTaskStatus(t, s, projID, taskID); got != "in_progress" {
				t.Fatalf("the row says %s, want in_progress", got)
			}
		})
	}
}

// TestTaskMoveAutoStartFailReverts returns the row to the backlog when the start a move to in_progress
// asks for cannot run.
func TestTaskMoveAutoStartFailReverts(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	// No LLM config, so the auto-start cannot run.
	taskID := createTestTask(t, s, projID, "No LLM task")

	req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]any{
		"status": "in_progress",
	})
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	result := mustJSON[map[string]any](t, rr.Body)
	if result["status"] != "backlog" {
		t.Fatalf("expected status=backlog (reverted on auto-start failure), got %s", result["status"])
	}
	if result["execution_state"] != "idle" {
		t.Fatalf("expected execution_state=idle, got %s", result["execution_state"])
	}
}

// TestTaskParentValidation keeps a parent in any column accepting children: the column decides where the
// new card lands, not whether it may exist. TestTaskRequestErrors holds the refusals.
func TestTaskParentValidation(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)

	parentID := createTestTask(t, s, projID, "Parent task")

	if id := createTestSubtask(t, s, projID, parentID, "Child task"); id == "" {
		t.Fatal("expected a child id")
	}

	for _, status := range []string{"in_progress", "review", "done"} {
		updateTask(t, s, projID, parentID, map[string]any{"status": status, "execution_state": "idle"})
		child := map[string]any{"prompt": "Child of a " + status + " parent", "parent_task_id": parentID}
		req := testRequest("POST", "/api/projects/"+projID+"/tasks", child)
		rr := testResponseAuth(t, s, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("parent in %s: expected 201, got %d: %s", status, rr.Code, rr.Body.String())
		}
	}
}

// createTestTaskWithLLM creates a task carrying the LLM configuration a start needs.
func createTestTaskWithLLM(t *testing.T, s *Server, projectID string, prompt string) string {
	t.Helper()
	task := map[string]any{
		"prompt":           prompt,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}

// createTestSubtask creates a subtask of parentTaskID through the API.
func createTestSubtask(t *testing.T, s *Server, projectID string, parentTaskID string, prompt string) string {
	t.Helper()
	task := map[string]any{
		"prompt":         prompt,
		"parent_task_id": parentTaskID,
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create subtask: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}

// createTestSubtaskWithLLM creates a subtask carrying the LLM configuration a start needs.
func createTestSubtaskWithLLM(t *testing.T, s *Server, projectID string, parentTaskID string, prompt string) string {
	t.Helper()
	task := map[string]any{
		"prompt":           prompt,
		"parent_task_id":   parentTaskID,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create subtask with LLM: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}

// Both readers below read one task with getTask and return one field of it.

// getTaskStatus returns the status of one task.
func getTaskStatus(t *testing.T, s *Server, projectID string, taskID string) string {
	t.Helper()
	return getTask(t, s, projectID, taskID)["status"].(string)
}

// getTaskExecutionState returns the execution_state of one task, or an empty string when it has none.
func getTaskExecutionState(t *testing.T, s *Server, projectID string, taskID string) string {
	t.Helper()
	if ss, ok := getTask(t, s, projectID, taskID)["execution_state"].(string); ok {
		return ss
	}
	return ""
}

// moveTask moves a task to a status through the move endpoint.
func moveTask(t *testing.T, s *Server, projectID string, taskID string, status string) {
	t.Helper()
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks/"+taskID+"/move", map[string]any{
		"status": status,
	})
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("move task to %s: %d %s", status, rr.Code, rr.Body.String())
	}
}

// updateTask writes fields through the task PUT endpoint, which applies neither the move rules nor a
// start.
func updateTask(t *testing.T, s *Server, projectID string, taskID string, updates map[string]any) {
	t.Helper()
	req := testRequest("PUT", "/api/projects/"+projectID+"/tasks/"+taskID, updates)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("update task: %d %s", rr.Code, rr.Body.String())
	}
}

// TestSubtaskMovesUnderAStartedParent keeps the column rules for the child of a running parent: a
// forward move is open, a move back to the backlog is refused while an ancestor works, and a move of the
// parent does not drag a card that is waiting for a person.
func TestSubtaskMovesUnderAStartedParent(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	parentID := createTestTask(t, s, projID, "parent-task")
	// The child exists first, so the parent has work to wait for instead of starting a turn.
	subID := createTestSubtask(t, s, projID, parentID, "subtask")

	moveTask(t, s, projID, subID, "review")

	// The parent starts and the review row does not move: it waits for a person.
	moveTask(t, s, projID, parentID, "in_progress")
	if got := getTaskStatus(t, s, projID, subID); got != "review" {
		t.Fatalf("review subtask must stay in review, got %s", got)
	}
	if got := getTaskStatus(t, s, projID, parentID); got != "in_progress" {
		t.Fatalf("the parent did not start: %s", got)
	}

	// The backlog move is the one refusal: it takes work away from the ancestor that holds it.
	rr := testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+subID+"/move",
		map[string]any{"status": "backlog"}))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if got := getTaskStatus(t, s, projID, subID); got != "review" {
		t.Fatalf("expected review (blocked), got %s", got)
	}

	// Both forward moves stay open while the ancestor runs.
	moveTask(t, s, projID, subID, "done")
	if got := getTaskStatus(t, s, projID, subID); got != "done" {
		t.Fatalf("expected done, got %s", got)
	}
	moved := createTestSubtask(t, s, projID, parentID, "subtask-two")
	moveTask(t, s, projID, moved, "review")
	if got := getTaskStatus(t, s, projID, moved); got != "review" {
		t.Fatalf("expected review, got %s", got)
	}
}

// TestMoveSubtaskMovesOnlyItself keeps a move local to the row it names: neither the parent above nor a
// sibling follows, in either direction.
func TestMoveSubtaskMovesOnlyItself(t *testing.T) {
	t.Run("a first move leaves the backlog neighbours", func(t *testing.T) {
		s := testServer(t)
		projID := createTestProject(t, s)
		parentID := createTestTask(t, s, projID, "parent-isolated")
		subA := createTestSubtask(t, s, projID, parentID, "sub-a")
		subB := createTestSubtask(t, s, projID, parentID, "sub-b")

		moveTask(t, s, projID, subA, "review")

		if getTaskStatus(t, s, projID, subA) != "review" {
			t.Fatal("subA should be review")
		}
		if got := getTaskStatus(t, s, projID, parentID); got != "backlog" {
			t.Fatalf("parent should stay in backlog, got %s", got)
		}
		if got := getTaskStatus(t, s, projID, subB); got != "backlog" {
			t.Fatalf("subB should stay in backlog (sibling isolation), got %s", got)
		}
	})

	t.Run("moving back to in_progress leaves a finished sibling", func(t *testing.T) {
		s := testServer(t)
		projID := createTestProject(t, s)
		parentID := createTestTask(t, s, projID, "parent-sibling")
		// subA carries LLM config so its move back to in_progress can start.
		subA := createTestSubtaskWithLLM(t, s, projID, parentID, "sub-a")
		subB := createTestSubtask(t, s, projID, parentID, "sub-b")

		// All three reach in_progress through the PUT endpoint, so no start runs.
		updateTask(t, s, projID, parentID, map[string]any{"status": "in_progress", "execution_state": "idle"})
		updateTask(t, s, projID, subA, map[string]any{"status": "in_progress", "execution_state": "idle"})
		updateTask(t, s, projID, subB, map[string]any{"status": "in_progress", "execution_state": "idle"})

		moveTask(t, s, projID, subA, "review")
		moveTask(t, s, projID, subB, "done")

		moveTask(t, s, projID, subA, "in_progress")

		if got := getTaskStatus(t, s, projID, subA); got != "in_progress" {
			t.Fatalf("subA expected in_progress, got %s", got)
		}
		if got := getTaskStatus(t, s, projID, subB); got != "done" {
			t.Fatalf("subB expected done (sibling isolation), got %s", got)
		}
	})
}

// TestTaskDeleteCascadesToSubtasksInDifferentStates deletes a whole subtree, whichever column each row
// holds.
func TestTaskDeleteCascadesToSubtasksInDifferentStates(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	parentID := createTestTask(t, s, projID, "parent-multi-state")

	subBacklog := createTestSubtask(t, s, projID, parentID, "sub-backlog")
	subReview := createTestSubtask(t, s, projID, parentID, "sub-review")
	subDone := createTestSubtask(t, s, projID, parentID, "sub-done")

	moveTask(t, s, projID, subReview, "review")
	moveTask(t, s, projID, subDone, "done")

	if getTaskStatus(t, s, projID, subBacklog) != "backlog" {
		t.Fatal("subBacklog should be backlog")
	}
	if getTaskStatus(t, s, projID, subReview) != "review" {
		t.Fatal("subReview should be review")
	}
	if getTaskStatus(t, s, projID, subDone) != "done" {
		t.Fatal("subDone should be done")
	}

	req := testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+parentID, nil)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete parent: expected 204, got %d %s", rr.Code, rr.Body.String())
	}

	for _, id := range []string{parentID, subBacklog, subReview, subDone} {
		req = testRequest("GET", "/api/projects/"+projID+"/tasks/"+id, nil)
		rr = testResponseAuth(t, s, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s, got %d", id, rr.Code)
		}
	}
}

// TestClearDoneCascadesToSubtasks deletes a cleared done row together with the descendants that moved
// into the column with it.
func TestClearDoneCascadesToSubtasks(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	parentID := createTestTask(t, s, projID, "parent-clear-done")
	subID := createTestSubtask(t, s, projID, parentID, "sub-clear-done")

	// The child starts in another column, so the cascade has to reach across columns.
	moveTask(t, s, projID, subID, "review")

	moveTask(t, s, projID, parentID, "done")

	if getTaskStatus(t, s, projID, parentID) != "done" {
		t.Fatal("parent should be done")
	}
	if getTaskStatus(t, s, projID, subID) != "done" {
		t.Fatalf("subtask should follow parent to done, got %s", getTaskStatus(t, s, projID, subID))
	}

	req := testRequest("DELETE", "/api/projects/"+projID+"/tasks/done", nil)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("clear done: expected 200, got %d %s", rr.Code, rr.Body.String())
	}

	for _, id := range []string{parentID, subID} {
		req = testRequest("GET", "/api/projects/"+projID+"/tasks/"+id, nil)
		rr = testResponseAuth(t, s, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s after clear done, got %d", id, rr.Code)
		}
	}
}

// TestSubtaskConsolidation moves a child between its own column and the column of its parent, and back.
func TestSubtaskConsolidation(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	parentID := createTestTask(t, s, projID, "parent-consolidate")
	subID := createTestSubtask(t, s, projID, parentID, "sub-consolidate")

	moveTask(t, s, projID, subID, "review")

	moveTask(t, s, projID, subID, "backlog")
	status := getTaskStatus(t, s, projID, subID)
	if status != "backlog" {
		t.Fatalf("expected backlog, got %s", status)
	}

	moveTask(t, s, projID, subID, "review")
	moveTask(t, s, projID, subID, "done")
	status = getTaskStatus(t, s, projID, subID)
	if status != "done" {
		t.Fatalf("expected done, got %s", status)
	}
}

// TestMoveToAndFromDoneSetsTheExecutionState ties the outcome to the column: entering done completes the
// row, and leaving done clears the completion so the task can run again.
func TestMoveToAndFromDoneSetsTheExecutionState(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "done-state")

	moveTask(t, s, projID, taskID, "done")
	if got := getTaskExecutionState(t, s, projID, taskID); got != "completed" {
		t.Fatalf("expected completed, got %s", got)
	}

	moveTask(t, s, projID, taskID, "review")
	if got := getTaskExecutionState(t, s, projID, taskID); got != "idle" {
		t.Fatalf("expected idle after moving away from done, got %s", got)
	}
}

// TestCreateSubtaskWithLLM answers a created child with both its parent and the model fields it was
// given.
func TestCreateSubtaskWithLLM(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	parentID := createTestTask(t, s, projID, "parent-llm")

	req := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{
		"prompt":           "subtask with llm",
		"parent_task_id":   parentID,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
	})
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create subtask with LLM: %d %s", rr.Code, rr.Body.String())
	}

	result := mustJSON[map[string]any](t, rr.Body)
	if result["parent_task_id"] != parentID {
		t.Fatalf("expected parent_task_id=%s, got %s", parentID, result["parent_task_id"])
	}
	if result["llama_server_url"] != "http://localhost:9999/v1" {
		t.Fatalf("expected llama_server_url, got %s", result["llama_server_url"])
	}
}

// TestCommitAndDoneMovesTheTaskToDone keeps the column and the execution state the click leaves behind,
// whoever wrote the message. No worktree exists here; the contents of the commit are
// TestCommitAndDoneIncludesManualEditsAfterStaging.
func TestCommitAndDoneMovesTheTaskToDone(t *testing.T) {
	rows := []struct {
		name   string
		review bool
		body   map[string]any
	}{
		{"from review with the generated message", true, nil},
		{"from review with the message the person wrote", true, map[string]any{"commit_message": "My custom commit message"}},
		{"from backlog with no worktree", false, nil},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)
			taskID := createTestTask(t, s, projID, "commit-done")

			if tc.review {
				moveTask(t, s, projID, taskID, "review")
			}
			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/commit", tc.body))
			if rr.Code != http.StatusOK {
				t.Fatalf("commit-and-done: %d %s", rr.Code, rr.Body.String())
			}
			result := mustJSON[map[string]any](t, rr.Body)
			if result["status"] != "done" {
				t.Fatalf("expected status=done, got %s", result["status"])
			}
			if result["execution_state"] != "completed" {
				t.Fatalf("expected execution_state=completed, got %s", result["execution_state"])
			}
		})
	}
}

// TestCommitPreviewStream fixes the commit-message preview contract the Commit dialog reads: one
// metadata frame naming the author and the merge target, then the generated message. A stream that names
// neither leaves the dialog empty.
func TestCommitPreviewStream(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "preview-test")

	// The commit routes need the row in review.
	moveReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]any{"status": "review"})
	if moveRR := testResponseAuth(t, s, moveReq); moveRR.Code != http.StatusOK {
		t.Fatalf("move to review: %d %s", moveRR.Code, moveRR.Body.String())
	}

	req := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/commit-preview/stream", nil)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("commit-preview/stream: %d %s", rr.Code, rr.Body.String())
	}

	var metadata map[string]any
	var message string
	for _, ev := range readNamedSSE(t, rr.Body) {
		switch ev.event {
		case "metadata":
			if err := json.Unmarshal([]byte(ev.data), &metadata); err != nil {
				t.Fatalf("metadata frame %q: %v", ev.data, err)
			}
		case "done":
			var body map[string]any
			if err := json.Unmarshal([]byte(ev.data), &body); err != nil {
				t.Fatalf("done frame %q: %v", ev.data, err)
			}
			message, _ = body["content"].(string)
		case "error":
			t.Fatalf("commit-preview/stream reported an error: %s", ev.data)
		}
	}

	if metadata == nil {
		t.Fatal("no metadata event — the dialog opens on author_name, author_email and merge_target")
	}
	// gitAuthorOf answers an identity, so each author key is non-empty. merge_target stays empty until
	// the task has a branch to merge into, so the check holds only its presence.
	for _, key := range []string{"author_name", "author_email"} {
		if v, ok := metadata[key].(string); !ok || v == "" {
			t.Errorf("metadata[%s] is not a non-empty string: %v", key, metadata)
		}
	}
	if _, ok := metadata["merge_target"].(string); !ok {
		t.Errorf("metadata has no merge_target key: %v", metadata)
	}
	if !strings.Contains(message, "preview-test") {
		t.Fatalf("commit message should contain task title, got: %q", message)
	}
}

// sseFrame is one SSE frame: the name after `event:` and the payload after `data:`.
type sseFrame struct{ event, data string }

// readNamedSSE splits an SSE body into frames by event name. This stream names each frame with
// `event:`, which is what the client switches on; the reader of the clone stream keys on a `type` field
// inside the payload instead.
func readNamedSSE(t *testing.T, body io.Reader) []sseFrame {
	t.Helper()
	var frames []sseFrame
	var frame sseFrame
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			frame.event = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			frame.data = line[len("data: "):]
		case line == "":
			if frame.event != "" {
				frames = append(frames, frame)
			}
			frame = sseFrame{}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	return frames
}

// taskWorktreePath returns the directory this server gave a task for its worktree. The worktrees
// directory is a decision resolved at boot and handed to NewServer(), so it comes from the configuration
// of the server rather than from the environment.
func taskWorktreePath(t *testing.T, s *Server, projID, taskID string) string {
	t.Helper()
	cfg, err := s.configStore.GetConfig()
	if err != nil {
		t.Fatalf("workspace dir: %v", err)
	}
	return filepath.Join(cfg.WorkspaceDir, projID, taskID)
}

// TestCommitAndDoneIncludesManualEditsAfterStaging keeps the staged and unstaged contract of the
// commit: an edit made after staging is committed, and a file that stayed unstaged is not.
func TestCommitAndDoneIncludesManualEditsAfterStaging(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	initGitRepo(t, tmpDir)

	cookie, csrfToken := loginTestCSRF(t, s)
	proj := map[string]any{"name": "manual-edit-commit", "path": tmpDir}
	req := testRequest("POST", "/api/projects", proj)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create project: %d %s", rr.Code, rr.Body.String())
	}
	projID := mustJSON[map[string]any](t, rr.Body)["id"].(string)

	taskReq := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{
		"prompt": "test manual edits on commit",
	})
	withAuthCSRF(taskReq, cookie, csrfToken)
	taskRR := testResponse(t, s, taskReq)
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", taskRR.Code, taskRR.Body.String())
	}
	taskID := mustJSON[map[string]any](t, taskRR.Body)["id"].(string)

	branchName := "task/" + taskID
	testgit.Git(t, tmpDir, "branch", branchName)
	wtPath := taskWorktreePath(t, s, projID, taskID)
	testgit.Git(t, tmpDir, "worktree", "add", wtPath, branchName)

	taskDB, _ := s.store.GetTask(projID, taskID)
	taskDB.Branch = branchName
	taskDB.BaseRef = "master"
	if err := s.store.UpdateTask(taskDB); err != nil {
		t.Fatalf("update task: %v", err)
	}

	os.WriteFile(filepath.Join(wtPath, "feature.txt"), []byte("line1\n"), 0o644)
	testgit.Git(t, wtPath, "add", "feature.txt")
	testgit.Git(t, wtPath, "commit", "-m", "base version")

	// line2 is staged, then line3 is written on top of it and left unstaged.
	os.WriteFile(filepath.Join(wtPath, "feature.txt"), []byte("line1\nline2\n"), 0o644)
	testgit.Git(t, wtPath, "add", "feature.txt")
	os.WriteFile(filepath.Join(wtPath, "feature.txt"), []byte("line1\nline2\nline3\n"), 0o644)

	// scratch.txt is never staged, so the commit does not carry it.
	os.WriteFile(filepath.Join(wtPath, "scratch.txt"), []byte("scratch\n"), 0o644)

	// The answer of the commit means nothing unless the row is staged and then edited.
	status := testgit.GitOutput(t, wtPath, "status", "--porcelain")
	if !strings.Contains(status, "MM feature.txt") {
		t.Fatalf("expected feature.txt in MM state, got:\n%s", status)
	}

	moveTask(t, s, projID, taskID, "review")

	commitReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/commit", map[string]any{
		"commit_message": "commit with manual edits",
	})
	commitRR := testResponseAuth(t, s, commitReq)
	if commitRR.Code != http.StatusOK {
		t.Fatalf("commit-and-done: %d %s", commitRR.Code, commitRR.Body.String())
	}
	result := mustJSON[map[string]any](t, commitRR.Body)
	if result["status"] != "done" {
		t.Fatalf("expected status=done, got %s", result["status"])
	}

	commitContent := testgit.GitOutput(t, tmpDir, "show", branchName+":feature.txt")
	if !strings.Contains(commitContent, "line3") {
		t.Fatalf("expected committed feature.txt to include manual edit line3, got:\n%s", commitContent)
	}

	branchFiles := testgit.GitOutput(t, tmpDir, "ls-tree", "-r", "--name-only", branchName)
	if strings.Contains(branchFiles, "scratch.txt") {
		t.Fatalf("expected scratch.txt to NOT be committed, got:\n%s", branchFiles)
	}
}

// TestStartAnswersNetworkIsolationByProviderKind decides a start from the pair (provider kind, network
// isolation). An agent provider is the one kind that cannot live behind isolation: the agent binary runs
// on the host and answers over the network. A refusal is a 409 naming what the person has to change, not
// a server fault.
func TestStartAnswersNetworkIsolationByProviderKind(t *testing.T) {
	rows := []struct {
		name       string
		kind       string
		url        string
		isolation  bool
		wantCode   int
		wantStatus string
		denyStatus string
		wantBody   string
	}{
		{name: "an agent under isolation is refused", kind: "agent", url: "agent://test-agent",
			isolation: true, wantCode: http.StatusConflict, wantStatus: "backlog",
			wantBody: "agent requires network to be enabled"},
		{name: "an agent without isolation starts", kind: "agent", url: "agent://test-agent-2",
			isolation: false, wantCode: http.StatusOK, denyStatus: "backlog"},
		{name: "an LLM under isolation starts", kind: "llm", url: "http://localhost:9999/v1",
			isolation: true, wantCode: http.StatusOK, wantStatus: "in_progress"},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)

			cfg, err := s.configStore.GetConfig()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			cfg.Providers = append(cfg.Providers, types.Provider{
				Name: "test-" + tc.kind, Kind: tc.kind, URL: tc.url, Concurrency: 1,
			})
			if err := s.configStore.UpdateConfig(cfg); err != nil {
				t.Fatalf("update config: %v", err)
			}
			if err := s.store.UpdateProjectSandboxNetworkIsolation(projID, tc.isolation); err != nil {
				t.Fatalf("set network isolation: %v", err)
			}

			var taskID string
			if tc.kind == "llm" {
				taskID = createTestTaskWithLLM(t, s, projID, "llm-task")
			} else {
				taskID = createTestTaskWithAgent(t, s, projID, "agent-task", tc.url)
			}

			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/start", nil))
			if rr.Code != tc.wantCode {
				t.Fatalf("expected %d, got %d: %s", tc.wantCode, rr.Code, rr.Body.String())
			}
			if tc.wantBody != "" && !strings.Contains(rr.Body.String(), tc.wantBody) {
				t.Fatalf("expected the sentence the person can act on (%q), got: %s", tc.wantBody, rr.Body.String())
			}
			status := getTaskStatus(t, s, projID, taskID)
			if tc.wantStatus != "" && status != tc.wantStatus {
				t.Fatalf("task status = %s, want %s", status, tc.wantStatus)
			}
			// A missing agent binary lands the task in review. The isolation check never puts it
			// back in the backlog.
			if tc.denyStatus != "" && status == tc.denyStatus {
				t.Fatalf("task was blocked by the network-isolation check, got status %s", status)
			}
		})
	}
}

// TestMoveParentMovesEveryDescendant moves the whole subtree with the row the click named: every
// descendant follows, at any depth and from whatever column it sat in, and a descendant in a finished
// column follows back out.
func TestMoveParentMovesEveryDescendant(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	top := createTestTask(t, s, projID, "top")
	subA := createTestSubtask(t, s, projID, top, "sub-a")
	subB := createTestSubtask(t, s, projID, top, "sub-b")
	grandchildA := createTestSubtask(t, s, projID, subA, "grandchild-a")
	grandchildB := createTestSubtask(t, s, projID, subB, "grandchild-b")

	// Two rows start in other columns, so a cascade that reaches only the rows beside the parent, or
	// only the backlog rows, cannot pass.
	moveTask(t, s, projID, subB, "review")
	moveTask(t, s, projID, grandchildB, "done")

	all := []string{top, subA, subB, grandchildA, grandchildB}

	moveTask(t, s, projID, top, "review")
	for _, id := range all {
		if got := getTaskStatus(t, s, projID, id); got != "review" {
			t.Fatalf("after moving the top row to review, %s is %s", id, got)
		}
	}

	moveTask(t, s, projID, top, "done")
	for _, id := range all {
		if got := getTaskStatus(t, s, projID, id); got != "done" {
			t.Fatalf("after moving the top row to done, %s is %s", id, got)
		}
		if got := getTaskExecutionState(t, s, projID, id); got != "completed" {
			t.Fatalf("%s followed its ancestor without an outcome: execution_state=%s", id, got)
		}
	}
}

// createTestTaskWithAgent creates a task whose llama_server_url names an agent provider.
func createTestTaskWithAgent(t *testing.T, s *Server, projectID string, prompt string, serverURL string) string {
	t.Helper()
	task := map[string]any{
		"prompt":           prompt,
		"llama_server_url": serverURL,
		"model_name":       "agent-model",
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create task with agent: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}

// stashWork writes one change, stages it, and stashes it under MIKE's own label, as the executor does.
func stashWork(t *testing.T, dir, label string) {
	t.Helper()
	os.WriteFile(filepath.Join(dir, "change.txt"), []byte(label+"\n"), 0o644)
	testgit.Git(t, dir, "add", "change.txt")
	testgit.Git(t, dir, "stash", "push", "-u", "-m", label)
}

// stashProject is a project with one task and a repo to hold stash entries for it.
func stashProject(t *testing.T) (*Server, string, string, string) {
	t.Helper()
	s := testServer(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	initGitRepo(t, dir)

	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest("POST", "/api/projects", map[string]any{"name": "stash-cleanup-test", "path": dir})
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
	return s, projID, mustJSON[map[string]any](t, taskRR.Body)["id"].(string), dir
}

// gitListStashes returns the stash subjects of a git repo. The %gs format answers the stash message
// itself.
func gitListStashes(t *testing.T, dir string) []string {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "stash", "list", "--format=%gs")
	out, err := cmd.Output()
	if err != nil {
		return nil // no stashes
	}
	var subjects []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			subjects = append(subjects, line)
		}
	}
	return subjects
}

// TestTaskDeleteDropsItsStashEntries deletes every stash entry labelled for the task and keeps every
// other task's. The sweep reads the task ID out of the label, so it also runs for a task that never got a
// branch; a sweep keyed on task.branch would leave these entries behind.
func TestTaskDeleteDropsItsStashEntries(t *testing.T) {
	t.Run("switch_and_fork_labels", func(t *testing.T) {
		s, projID, taskID, dir := stashProject(t)

		stashWork(t, dir, git.StashMessageForSwitch(taskID))
		stashWork(t, dir, git.StashMessageForFork(taskID))
		const otherTaskID = "other-task-xyz"
		stashWork(t, dir, git.StashMessageForSwitch(otherTaskID))

		if got := gitListStashes(t, dir); len(got) != 3 {
			t.Fatalf("expected 3 stashes before delete, got %d: %v", len(got), got)
		}

		rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+taskID, nil))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("delete task: expected 204, got %d %s", rr.Code, rr.Body.String())
		}

		var foundOther bool
		for _, subject := range gitListStashes(t, dir) {
			if strings.Contains(subject, taskID) {
				t.Errorf("stash for deleted task %s should be gone, found: %s", taskID, subject)
			}
			if strings.Contains(subject, otherTaskID) {
				foundOther = true
			}
		}
		if !foundOther {
			t.Errorf("the other task's stash went with this deletion")
		}
	})

	t.Run("legacy_checkpoint_labels", func(t *testing.T) {
		s, projID, taskID, dir := stashProject(t)

		// The task has started, so it has a branch — the label a checkpoint left carries it.
		branchName := "task/" + taskID
		testgit.Git(t, dir, "branch", branchName)
		task, _ := s.store.GetTask(projID, taskID)
		task.Branch = branchName
		if err := s.store.UpdateTask(task); err != nil {
			t.Fatalf("record the branch: %v", err)
		}

		// Written the way backend/git/snapshots.go labelled entries before snapshots became pinned
		// refs. The label is spelled out instead of built by a helper: real repositories hold these
		// entries, and the sweep must keep matching them whatever the current code calls its labels.
		for _, body := range []string{"checkpoint1", "checkpoint2"} {
			os.WriteFile(filepath.Join(dir, "change.txt"), []byte(body+"\n"), 0o644)
			testgit.Git(t, dir, "add", "change.txt")
			hash := testgit.GitOutput(t, dir, "stash", "create")
			testgit.Git(t, dir, "stash", "store", "-m",
				"On "+branchName+": mike-checkpoint-"+taskID, hash)
		}
		if got := gitListStashes(t, dir); len(got) < 2 {
			t.Fatalf("expected at least 2 stashes before delete, got %d: %v", len(got), got)
		}

		rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+taskID, nil))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("delete task: expected 204, got %d %s", rr.Code, rr.Body.String())
		}
		for _, subject := range gitListStashes(t, dir) {
			if strings.Contains(subject, taskID) {
				t.Errorf("checkpoint stash for task %s should be gone, found: %s", taskID, subject)
			}
		}
	})

	t.Run("a_task_that_never_started", func(t *testing.T) {
		s, projID, taskID, dir := stashProject(t)

		stashWork(t, dir, git.StashMessageForSwitch(taskID))
		if got := gitListStashes(t, dir); len(got) != 1 {
			t.Fatalf("expected 1 stash before delete, got %d: %v", len(got), got)
		}

		rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+taskID, nil))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("delete task: expected 204, got %d %s", rr.Code, rr.Body.String())
		}
		if got := gitListStashes(t, dir); len(got) != 0 {
			t.Errorf("expected 0 stashes after delete, got %d: %v", len(got), got)
		}
	})
}

// getTask returns one task as the map the API answers with.
func getTask(t *testing.T, s *Server, projectID string, taskID string) map[string]any {
	t.Helper()
	req := testRequest("GET", "/api/projects/"+projectID+"/tasks/"+taskID, nil)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("get task: %d %s", rr.Code, rr.Body.String())
	}
	return mustJSON[map[string]any](t, rr.Body)
}

// conflictTask builds a task whose branch and whose project both changed shared.txt, so the sync-merge
// that commit-and-done runs has to stop on a conflict. autoMerge is the setting the interruption leaves
// alone. The row starts in review, the column that offers the click.
func conflictTask(t *testing.T, name string, autoMerge bool) (*Server, string, string) {
	t.Helper()
	s := testServer(t)
	tmpDir := t.TempDir()
	initGitRepo(t, tmpDir)

	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest("POST", "/api/projects", map[string]any{"name": name, "path": tmpDir})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create project: %d %s", rr.Code, rr.Body.String())
	}
	projID := mustJSON[map[string]any](t, rr.Body)["id"].(string)

	taskReq := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{
		"prompt":           "test merge conflict " + name,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
		"auto_merge":       autoMerge,
	})
	withAuthCSRF(taskReq, cookie, csrfToken)
	taskRR := testResponse(t, s, taskReq)
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", taskRR.Code, taskRR.Body.String())
	}
	taskID := mustJSON[map[string]any](t, taskRR.Body)["id"].(string)
	// A commit on a conflicted task hands the task to the executor, so this fixture leaves a turn running.
	// StopTask waits for its goroutine: that turn's git work writes under the repo in t.TempDir, and a
	// removal that races it fails with "directory not empty".
	t.Cleanup(func() { _ = s.executor.StopTask(taskID) })
	// The conflict path reports these settings back, so the fixture has to have set them.
	if got := getTask(t, s, projID, taskID)["auto_merge"]; got != autoMerge {
		t.Fatalf("the fixture stored auto_merge=%v, want %v", got, autoMerge)
	}

	branchName := "task/" + taskID
	testgit.Git(t, tmpDir, "branch", branchName)
	testgit.Git(t, tmpDir, "checkout", branchName)
	os.WriteFile(filepath.Join(tmpDir, "shared.txt"), []byte("task version\n"), 0o644)
	testgit.Git(t, tmpDir, "add", "shared.txt")
	testgit.Git(t, tmpDir, "commit", "-m", "task edit shared")
	testgit.Git(t, tmpDir, "checkout", "master")

	os.WriteFile(filepath.Join(tmpDir, "shared.txt"), []byte("master version\n"), 0o644)
	testgit.Git(t, tmpDir, "add", "shared.txt")
	testgit.Git(t, tmpDir, "commit", "-m", "master edit shared")

	wtPath := taskWorktreePath(t, s, projID, taskID)
	testgit.Git(t, tmpDir, "worktree", "add", wtPath, branchName)
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("worktree does not exist at %q: %v", wtPath, err)
	}

	taskDB, _ := s.store.GetTask(projID, taskID)
	taskDB.Branch = branchName
	taskDB.BaseRef = "master"
	if err := s.store.UpdateTask(taskDB); err != nil {
		t.Fatalf("record the branch: %v", err)
	}

	moveTask(t, s, projID, taskID, "review")
	return s, projID, taskID
}

// TestCommitAndDoneLeavesAConflictToBeResolved stops on a conflict without cancelling the click: the row
// returns to in_progress carrying the conflict flag, and the merge settings the person chose survive
// unchanged, because the resolver that finishes the merge reads them.
func TestCommitAndDoneLeavesAConflictToBeResolved(t *testing.T) {
	rows := []struct {
		name      string
		autoMerge bool
	}{
		{"a task that was not going to auto merge", false},
		{"a task that was", true},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s, projID, taskID := conflictTask(t, "conflict-"+strconv.FormatBool(tc.autoMerge), tc.autoMerge)
			before := getTask(t, s, projID, taskID)

			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/commit", nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("commit-and-done: %d %s", rr.Code, rr.Body.String())
			}
			result := mustJSON[map[string]any](t, rr.Body)

			if result["status"] != "in_progress" {
				t.Fatalf("expected status=in_progress, got %s", result["status"])
			}
			if result["has_merge_conflict"] != true {
				t.Fatalf("expected has_merge_conflict=true, got %v", result["has_merge_conflict"])
			}
			for _, setting := range []string{"auto_merge", "auto_commit"} {
				if result[setting] != before[setting] {
					t.Errorf("%s changed from %v to %v during the interruption", setting, before[setting], result[setting])
				}
			}
		})
	}
}

// TestCommitAndDoneReportsTheConflictInTheConversation writes the conflict into the conversation as a
// system row, naming the conflict and the agent asked to resolve it. A system row is never dressed as a
// message the person wrote.
func TestCommitAndDoneReportsTheConflictInTheConversation(t *testing.T) {
	s, projID, taskID := conflictTask(t, "conflict-system-msg", false)

	rr := testResponseAuth(t, s, testRequest("POST",
		"/api/projects/"+projID+"/tasks/"+taskID+"/commit", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done: %d %s", rr.Code, rr.Body.String())
	}

	msgs, err := s.store.GetTaskMessages(taskID, "")
	if err != nil {
		t.Fatalf("get task messages: %v", err)
	}
	var found bool
	for _, msg := range msgs {
		if msg.Role != "system" || !strings.Contains(msg.Content, "Merge conflict detected") {
			continue
		}
		found = true
		if !strings.Contains(msg.Content, "resolving with agent") {
			t.Fatalf("system message should mention resolving with agent, got: %s", msg.Content)
		}
	}
	if !found {
		t.Fatal("expected system message about merge conflict resolution")
	}
}

// getTaskAutoMerge reports whether one task has auto_merge.
func getTaskAutoMerge(t *testing.T, s *Server, projectID string, taskID string) bool {
	t.Helper()
	if v, ok := getTask(t, s, projectID, taskID)["auto_merge"]; ok {
		return v.(bool)
	}
	return false
}

// TestSubtasksAutoMergePropagatesToTheSubtree carries the answer of the parent down every level:
// switching it on hands each descendant a merge and the commit a merge presupposes, and switching it off
// takes both back. A descendant that kept its own copy would merge into a branch its ancestor no longer
// allows.
func TestSubtasksAutoMergePropagatesToTheSubtree(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	parentID := createTestTask(t, s, projID, "parent-auto-merge")
	subA := createTestSubtask(t, s, projID, parentID, "sub-a")
	subB := createTestSubtask(t, s, projID, parentID, "sub-b")
	grandchildA := createTestSubtask(t, s, projID, subA, "grandchild-a")
	all := []string{subA, subB, grandchildA}

	// Nothing asked for a merge, so nothing has one, including the commit that only a merge brings.
	for _, id := range all {
		row := getTask(t, s, projID, id)
		if row["auto_merge"] == true || row["auto_commit"] == true {
			t.Fatalf("%s starts with auto_merge=%v auto_commit=%v", id, row["auto_merge"], row["auto_commit"])
		}
	}

	updateTask(t, s, projID, parentID, map[string]any{"subtasks_auto_merge": true})
	if getTask(t, s, projID, parentID)["subtasks_auto_merge"] != true {
		t.Fatal("parent subtasks_auto_merge should be true")
	}
	for _, id := range all {
		row := getTask(t, s, projID, id)
		if row["auto_merge"] != true {
			t.Fatalf("%s did not inherit its ancestor's answer", id)
		}
		if row["auto_commit"] != true {
			t.Fatalf("%s was handed a merge without the commit it presupposes", id)
		}
	}

	updateTask(t, s, projID, parentID, map[string]any{"subtasks_auto_merge": false})
	for _, id := range all {
		if getTaskAutoMerge(t, s, projID, id) {
			t.Fatalf("%s kept a merge its ancestor revoked", id)
		}
	}
}

func TestTaskOperatingModeRemount(t *testing.T) {
	s := testServer(t)
	sandboxcheck.Require(t, sandbox.BaseImage)
	projID := createTestProject(t, s)

	cookie, csrfToken := loginTestCSRF(t, s)
	reqEnable := testRequest(http.MethodPut, "/api/projects/"+projID, map[string]any{
		"sandbox_enabled": true,
	})
	withAuthCSRF(reqEnable, cookie, csrfToken)
	rrEnable := testResponse(t, s, reqEnable)
	if rrEnable.Code != http.StatusOK {
		t.Fatalf("enable sandbox: %d %s", rrEnable.Code, rrEnable.Body.String())
	}

	taskID := createTestTaskWithAgent(t, s, projID, "Test mode remount", "http://localhost:9999/v1")

	t.Run("remounts when not running", func(t *testing.T) {
		reqStart := testRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+taskID+"/start", nil)
		rrStart := testResponseAuth(t, s, reqStart)
		if rrStart.Code != http.StatusOK {
			t.Fatalf("start task failed: %d %s", rrStart.Code, rrStart.Body.String())
		}

		// The container appears asynchronously in the executor goroutine, and parallel runs contend on
		// podman, so the wait is long.
		for i := 0; i < 100; i++ {
			if s.sandboxMgr.ContainerIsRunning(taskID) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to be created after start")
		}

		// A stop leaves the container running and sets the row idle.
		reqStop := testRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+taskID+"/stop", nil)
		rrStop := testResponseAuth(t, s, reqStop)
		if rrStop.Code != http.StatusOK {
			t.Fatalf("stop task failed: %d %s", rrStop.Code, rrStop.Body.String())
		}

		// The row stops reporting running only after the executor goroutine exits and its deferred
		// cleanup writes the database.
		for i := 0; i < 100; i++ {
			task, _ := s.store.GetTask(projID, taskID)
			if task != nil && task.ExecutionState != types.ExecStateRunning {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		reqMode := testRequest(http.MethodPut, "/api/projects/"+projID+"/tasks/"+taskID, map[string]any{
			"operating_mode": "plan",
		})
		rrMode := testResponseAuth(t, s, reqMode)
		if rrMode.Code != http.StatusOK {
			t.Fatalf("update mode failed: %d %s", rrMode.Code, rrMode.Body.String())
		}

		if s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to be stopped after mode change")
		}
	})

	t.Run("does not remount when running", func(t *testing.T) {
		reqStart := testRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+taskID+"/start", nil)
		rrStart := testResponseAuth(t, s, reqStart)
		if rrStart.Code != http.StatusOK {
			t.Fatalf("start task failed: %d %s", rrStart.Code, rrStart.Body.String())
		}

		for i := 0; i < 100; i++ {
			if s.sandboxMgr.ContainerIsRunning(taskID) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to be created after start")
		}

		reqMode := testRequest(http.MethodPut, "/api/projects/"+projID+"/tasks/"+taskID, map[string]any{
			"operating_mode": "act", // switch back to act
		})
		rrMode := testResponseAuth(t, s, reqMode)
		if rrMode.Code != http.StatusOK {
			t.Fatalf("update mode failed: %d %s", rrMode.Code, rrMode.Body.String())
		}

		// A mode switch while the task runs stops the container and creates another one in the
		// executor loop, so the wait is for the new container.
		for i := 0; i < 100; i++ {
			if s.sandboxMgr.ContainerIsRunning(taskID) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to remain active while task is running")
		}
	})
}

// createTaskDirect writes a task row straight to the store, so the API defaults do not overwrite the
// auto-merge fields a case asks for.
func createTaskDirect(t *testing.T, s *Server, projID, taskID string, autoCommit, autoMerge, subtasksAutoMerge bool, parentTaskID string) {
	t.Helper()
	now := time.Now().UTC()
	task := &types.Task{
		ID:                taskID,
		ProjectID:         projID,
		Title:             "Direct Task",
		Prompt:            "Direct prompt",
		Status:            types.StatusBacklog,
		ExecutionState:    types.ExecStateIdle,
		AutoCommit:        autoCommit,
		AutoMerge:         autoMerge,
		SubtasksAutoMerge: subtasksAutoMerge,
		ParentTaskID:      parentTaskID,
		OperatingMode:     "act",
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := s.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
}

// TestTaskUpdateParentDecidesAutoMerge covers the four answers PUT gives when the parent of a task
// changes: the preference of the parent is inherited, an explicit value in the same request outranks it,
// un-nesting falls back to the server default, and re-sending the parent the task already has changes
// nothing. The fifth case is the refusal: a parent that does not exist. A task's own subtasks_auto_merge
// is never part of the deal.
func TestTaskUpdateParentDecidesAutoMerge(t *testing.T) {
	type spec struct {
		id                    string
		autoCommit, autoMerge bool
		subtasksAutoMerge     bool
		parent                string
	}
	rows := []struct {
		name             string
		defaultAutoMerge string
		parent, target   spec
		put              map[string]any
		wantCode         int
		want             map[string]any
	}{
		{
			name:     "a nested task inherits the parent's answer",
			parent:   spec{id: "parent-put-1", autoCommit: true, autoMerge: true, subtasksAutoMerge: false},
			target:   spec{id: "target-put-1", autoCommit: true, autoMerge: true, subtasksAutoMerge: true},
			put:      map[string]any{"parent_task_id": "parent-put-1"},
			wantCode: http.StatusOK,
			want: map[string]any{
				"parent_task_id": "parent-put-1",
				"auto_merge":     false,
				// The answer of the task for its own children survives.
				"subtasks_auto_merge": true,
			},
		},
		{
			name:     "an explicit answer in the same request outranks the parent",
			parent:   spec{id: "parent-put-2", autoCommit: true, autoMerge: true, subtasksAutoMerge: false},
			target:   spec{id: "target-put-2", autoCommit: true, autoMerge: true, subtasksAutoMerge: true},
			put:      map[string]any{"parent_task_id": "parent-put-2", "auto_merge": true},
			wantCode: http.StatusOK,
			want:     map[string]any{"auto_merge": true},
		},
		{
			name:             "un-nesting falls back to the server default",
			defaultAutoMerge: "true",
			parent:           spec{id: "parent-put-3", autoCommit: true, autoMerge: true, subtasksAutoMerge: false},
			target:           spec{id: "target-put-3", autoCommit: true, autoMerge: false, subtasksAutoMerge: true, parent: "parent-put-3"},
			put:              map[string]any{"parent_task_id": ""},
			wantCode:         http.StatusOK,
			want: map[string]any{
				"auto_merge":          true,
				"auto_commit":         true,
				"subtasks_auto_merge": true,
			},
		},
		{
			name:     "the parent it already has changes nothing",
			parent:   spec{id: "parent-put-4", autoCommit: true, autoMerge: true, subtasksAutoMerge: false},
			target:   spec{id: "target-put-4", autoCommit: true, autoMerge: true, subtasksAutoMerge: true, parent: "parent-put-4"},
			put:      map[string]any{"parent_task_id": "parent-put-4"},
			wantCode: http.StatusOK,
			want:     map[string]any{"auto_merge": true},
		},
		{
			name:     "a parent that does not exist is refused",
			target:   spec{id: "target-put-5", autoCommit: true, autoMerge: true, subtasksAutoMerge: true},
			put:      map[string]any{"parent_task_id": "does-not-exist"},
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)
			if tc.defaultAutoMerge != "" {
				if err := s.store.SetConfigValue("default_auto_merge", tc.defaultAutoMerge); err != nil {
					t.Fatalf("set config: %v", err)
				}
			}
			for _, spec := range []spec{tc.parent, tc.target} {
				if spec.id == "" {
					continue
				}
				createTaskDirect(t, s, projID, spec.id, spec.autoCommit, spec.autoMerge, spec.subtasksAutoMerge, spec.parent)
			}

			rr := testResponseAuth(t, s, testRequest("PUT",
				"/api/projects/"+projID+"/tasks/"+tc.target.id, tc.put))
			if rr.Code != tc.wantCode {
				t.Fatalf("expected %d, got %d: %s", tc.wantCode, rr.Code, rr.Body.String())
			}
			if tc.wantCode != http.StatusOK {
				return
			}
			result := mustJSON[map[string]any](t, rr.Body)
			for key, want := range tc.want {
				got, present := result[key]
				if !present {
					t.Errorf("%s is missing from the response", key)
					continue
				}
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
			}
		})
	}
}

// TestMoveAndEditAdvanceTheirOwnTimestamp keeps the two timestamps the board sorts on apart: moved_at
// belongs to the column and moves only when the column does, and updated_at belongs to the row and moves
// on any write to it. Each check reads the stored row, because a response can echo a value the store does
// not hold.
func TestMoveAndEditAdvanceTheirOwnTimestamp(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "Move me later")

	// The timestamps sit in the past, so a change inside the same second stays observable.
	old := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second).Format(time.RFC3339)
	if _, err := s.store.Exec(`UPDATE tasks SET created_at = ?, updated_at = ?, moved_at = ? WHERE id = ?`, old, old, old, taskID); err != nil {
		t.Fatalf("seed timestamps: %v", err)
	}

	// An ordinary edit is an update, not a move.
	rr := testResponseAuth(t, s, testRequest("PUT", "/api/projects/"+projID+"/tasks/"+taskID,
		map[string]any{"title": "Renamed"}))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	edited := mustJSON[map[string]any](t, rr.Body)
	if edited["moved_at"] != old {
		t.Fatalf("title edit must not change moved_at: expected %v, got %v", old, edited["moved_at"])
	}
	if edited["updated_at"] == old {
		t.Fatal("updated_at should still advance on an edit")
	}

	// A move is both: the column changed, and the row was written.
	rr = testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/move",
		map[string]any{"status": "review"}))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	moved := mustJSON[map[string]any](t, rr.Body)
	movedAt, err := time.Parse(time.RFC3339, moved["moved_at"].(string))
	if err != nil {
		t.Fatalf("parse moved_at %v: %v", moved["moved_at"], err)
	}
	oldT, _ := time.Parse(time.RFC3339, old)
	if !movedAt.After(oldT) {
		t.Fatalf("expected moved_at to advance after a move, got %v (was %v)", moved["moved_at"], old)
	}
	if moved["updated_at"] == old {
		t.Fatal("a move that does not count as an update leaves the row sorted behind its own history")
	}

	stored := getTask(t, s, projID, taskID)
	if stored["moved_at"] != moved["moved_at"] {
		t.Fatalf("API echoed moved_at %v but stored %v", moved["moved_at"], stored["moved_at"])
	}
}
