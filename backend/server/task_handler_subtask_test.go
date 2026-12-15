package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"mike/backend/types"
)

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
