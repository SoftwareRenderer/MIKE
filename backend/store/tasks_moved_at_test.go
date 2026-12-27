package store

import (
	"testing"
	"time"

	"mike/backend/types"
)

// TestCreateTaskSetsMovedAtFromCreated pins that a new task's position is its creation time.
func TestCreateTaskSetsMovedAtFromCreated(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	created := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	task := newTask("task-1", "proj-1")
	task.CreatedAt = created
	task.UpdatedAt = created
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	got, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !got.MovedAt.Equal(created) {
		t.Fatalf("expected moved_at = created_at (%v), got %v", created, got.MovedAt)
	}
}

// TestUpdateTaskSameStatusKeepsMovedAt pins that writes which leave the task in its column do not
// touch moved_at, even though updated_at keeps advancing.
func TestUpdateTaskSameStatusKeepsMovedAt(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	past := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	task := newTask("task-1", "proj-1")
	task.CreatedAt = past
	task.UpdatedAt = past
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	got, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	got.Title = "renamed"
	got.Output = "some run output"
	got.SessionCost = 1.25
	got.ExecutionState = types.ExecStateRunning
	if err := s.UpdateTaskClaimingExecution(got); err != nil {
		t.Fatalf("update task: %v", err)
	}

	after, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task after update: %v", err)
	}
	if !after.MovedAt.Equal(past) {
		t.Errorf("moved_at must not advance without a column change: %v -> %v", past, after.MovedAt)
	}
	if !after.UpdatedAt.After(past) {
		t.Errorf("updated_at should still advance on a plain write, got %v", after.UpdatedAt)
	}
	// UpdateTask mirrors the stored value back into the struct (RETURNING).
	if !got.MovedAt.Equal(past) {
		t.Errorf("expected in-memory moved_at to mirror the stored value %v, got %v", past, got.MovedAt)
	}
	if !got.UpdatedAt.Equal(after.UpdatedAt) {
		t.Errorf("expected in-memory updated_at to mirror the stored value %v, got %v", after.UpdatedAt, got.UpdatedAt)
	}
}

// TestUpdateTaskColumnChangeBumpsMovedAt pins that a real move re-ranks the card.
func TestUpdateTaskColumnChangeBumpsMovedAt(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	past := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	task := newTask("task-1", "proj-1")
	task.CreatedAt = past
	task.UpdatedAt = past
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	got, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	got.Status = types.StatusReview
	if err := s.UpdateTask(got); err != nil {
		t.Fatalf("update task: %v", err)
	}

	after, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task after move: %v", err)
	}
	if !after.MovedAt.After(past) {
		t.Fatalf("expected moved_at to advance on a column change, got %v (was %v)", after.MovedAt, past)
	}
	if !got.MovedAt.Equal(after.MovedAt) {
		t.Errorf("expected in-memory moved_at %v to match stored %v", got.MovedAt, after.MovedAt)
	}

	// Moving again must advance it once more.
	after.Status = types.StatusDone
	if err := s.UpdateTask(after); err != nil {
		t.Fatalf("second update task: %v", err)
	}
	second, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task after second move: %v", err)
	}
	if second.MovedAt.Before(after.MovedAt) {
		t.Fatalf("expected moved_at to stay monotonic across moves, got %v then %v", after.MovedAt, second.MovedAt)
	}
}
