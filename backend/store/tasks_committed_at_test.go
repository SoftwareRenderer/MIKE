package store

import (
	"testing"
	"time"

	"mike/backend/types"
)

// committed_at is the floor of a range over task_messages.created_at. Three facts carry it: the column is
// NULL until a commit stamps it, the stored instant keeps the precision that range compares against
// (docs/storage.md → An instant that SQL compares is fixed-width UTC), and only SetTaskCommittedAt() writes
// it.

func TestTaskCommittedAtIsNilUntilACommit(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-cmt", "cmt", "/tmp/cmt")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-uncmitted", "proj-cmt")); err != nil {
		t.Fatalf("create the unstamped task: %v", err)
	}
	stamped := newTask("task-cmitted", "proj-cmt")
	if err := s.CreateTask(stamped); err != nil {
		t.Fatalf("create the task to stamp: %v", err)
	}
	at := time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.UTC)
	if err := s.SetTaskCommittedAt("task-cmitted", "proj-cmt", at); err != nil {
		t.Fatalf("stamp the commit: %v", err)
	}

	for _, read := range []struct {
		name string
		fn   func(string) (*types.Task, error)
	}{
		{"by project and id", func(id string) (*types.Task, error) { return s.GetTask("proj-cmt", id) }},
		{"by id alone", s.GetTaskByID},
	} {
		got, err := read.fn("task-uncmitted")
		if err != nil {
			t.Fatalf("%s the unstamped task: %v", read.name, err)
		}
		if got.CommittedAt != nil {
			t.Errorf("%s: a never-committed task read back stamped at %v", read.name, *got.CommittedAt)
		}
		got, err = read.fn("task-cmitted")
		if err != nil {
			t.Fatalf("%s the stamped task: %v", read.name, err)
		}
		if got.CommittedAt == nil || !got.CommittedAt.Equal(at) {
			t.Errorf("%s: committed_at = %v, want %v", read.name, got.CommittedAt, at)
		}
	}

	listed, err := s.GetTasksByProject("proj-cmt")
	if err != nil {
		t.Fatalf("list the project's tasks: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("GetTasksByProject = %d rows, want 2", len(listed))
	}
	for _, task := range listed {
		stampedRow := task.ID == "task-cmitted"
		if stampedRow != (task.CommittedAt != nil) {
			t.Errorf("%s: stamped = %v, want %v", task.ID, task.CommittedAt != nil, stampedRow)
		}
	}
}

// TestTaskCommittedAtKeepsTheSubSecondFloor compares the boundary against a message's created_at. A second
// holds many rows, so a boundary stored at whole seconds would drop the rows around it.
func TestTaskCommittedAtKeepsTheSubSecondFloor(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-cmt-ns", "cmt-ns", "/tmp/cmt-ns")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-cmt-ns", "proj-cmt-ns")); err != nil {
		t.Fatalf("create task: %v", err)
	}

	at := time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.UTC)
	if err := s.SetTaskCommittedAt("task-cmt-ns", "proj-cmt-ns", at); err != nil {
		t.Fatalf("stamp the commit: %v", err)
	}

	var stored string
	if err := s.db.QueryRow(`SELECT committed_at FROM tasks WHERE id = 'task-cmt-ns'`).Scan(&stored); err != nil {
		t.Fatalf("read the stored text: %v", err)
	}
	if want := "2026-03-04T05:06:07.123456789Z"; stored != want {
		t.Errorf("committed_at is stored as %q, want the message instant's form %q", stored, want)
	}

	got, err := s.GetTaskByID("task-cmt-ns")
	if err != nil {
		t.Fatalf("get the task: %v", err)
	}
	if got.CommittedAt == nil || !got.CommittedAt.Equal(at) {
		t.Errorf("committed_at read back %v, want %v", got.CommittedAt, at)
	}
}

// TestUpdateTaskKeepsTheCommitBoundary: an executor holds one task copy across a run, and UpdateTask() writes
// only the columns that copy carries. A copy taken before the click must not clear the commit.
func TestUpdateTaskKeepsTheCommitBoundary(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-cmt-copy", "cmt-copy", "/tmp/cmt-copy")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-cmt-copy", "proj-cmt-copy")); err != nil {
		t.Fatalf("create task: %v", err)
	}
	before, err := s.GetTask("proj-cmt-copy", "task-cmt-copy")
	if err != nil {
		t.Fatalf("get the task: %v", err)
	}

	at := time.Now().UTC()
	if err := s.SetTaskCommittedAt("task-cmt-copy", "proj-cmt-copy", at); err != nil {
		t.Fatalf("stamp the commit: %v", err)
	}
	before.Status = types.StatusReview
	if err := s.UpdateTask(before); err != nil {
		t.Fatalf("update from the stale copy: %v", err)
	}

	got, err := s.GetTask("proj-cmt-copy", "task-cmt-copy")
	if err != nil {
		t.Fatalf("get the task back: %v", err)
	}
	if got.Status != types.StatusReview {
		t.Errorf("status = %q, want the stale copy's %q", got.Status, types.StatusReview)
	}
	if got.CommittedAt == nil {
		t.Fatal("an UpdateTask from a copy taken before the commit cleared the boundary")
	}
	if !got.CommittedAt.Equal(at) {
		t.Errorf("committed_at = %v, want %v", got.CommittedAt, at)
	}
}
