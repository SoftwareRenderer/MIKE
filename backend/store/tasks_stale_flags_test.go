package store

import (
	"testing"
	"time"
)

func TestClearStaleTitleGenerating(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	for _, id := range []string{"task-1", "task-2"} {
		task := newTask(id, "proj-1")
		task.TitleGenerating = true
		if err := s.CreateTask(task); err != nil {
			t.Fatalf("create task: %v", err)
		}
	}

	task := newTask("task-3", "proj-1")
	task.TitleGenerating = false
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	if err := s.ClearStaleTitleGenerating(); err != nil {
		t.Fatalf("clear stale: %v", err)
	}

	for _, id := range []string{"task-1", "task-2", "task-3"} {
		got, err := s.GetTask("proj-1", id)
		if err != nil {
			t.Fatalf("get task %s: %v", id, err)
		}
		if got.TitleGenerating {
			t.Fatalf("task %s should have title_generating=false after clear", id)
		}
	}
}

// TestSetTaskSummarizing pins the dedicated flag transition: the flag
// round-trips and updated_at is bumped (used as the summary anchor).
func TestSetTaskSummarizing(t *testing.T) {
	s := testStoreWithTask(t, "proj-sum", "task-sum")
	if err := s.SetTaskSummarizing("task-sum", true); err != nil {
		t.Fatalf("set summarizing: %v", err)
	}
	got, err := s.GetTaskByID("task-sum")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !got.Summarizing {
		t.Error("Summarizing should be true after SetTaskSummarizing(true)")
	}
	before := got.UpdatedAt
	time.Sleep(1100 * time.Millisecond) // stored timestamps have second precision
	if err := s.SetTaskSummarizing("task-sum", false); err != nil {
		t.Fatalf("clear summarizing: %v", err)
	}
	got, err = s.GetTaskByID("task-sum")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Summarizing {
		t.Error("Summarizing should be false after SetTaskSummarizing(false)")
	}
	if !got.UpdatedAt.After(before) {
		t.Errorf("updated_at should be bumped by SetTaskSummarizing (was %s, now %s)", before, got.UpdatedAt)
	}
}

// TestUpdateTask_DoesNotTouchSummarizingFlag pins that a full-row write from a task copy loaded while the
// flag was set does not resurrect the flag after it was cleared.
func TestUpdateTask_DoesNotTouchSummarizingFlag(t *testing.T) {
	s := testStoreWithTask(t, "proj-sum-stale", "task-stale")

	// In-progress summarization: flag set in the DB, and a concurrent writer
	// (HandleSend, HandleByID or an executor persist) loads the row.
	if err := s.SetTaskSummarizing("task-stale", true); err != nil {
		t.Fatalf("set summarizing: %v", err)
	}
	stale, err := s.GetTaskByID("task-stale")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !stale.Summarizing {
		t.Fatal("precondition: loaded copy should have Summarizing=true")
	}

	// Summarization completes: the flag is cleared through the dedicated update.
	if err := s.SetTaskSummarizing("task-stale", false); err != nil {
		t.Fatalf("clear summarizing: %v", err)
	}

	// The stale full-row write lands afterwards — it must not resurrect the
	// flag even though the in-memory copy still says true.
	if err := s.UpdateTask(stale); err != nil {
		t.Fatalf("update task: %v", err)
	}
	got, err := s.GetTaskByID("task-stale")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Summarizing {
		t.Error("full-row UpdateTask must not resurrect a cleared summarizing flag")
	}

	// Other fields on the same write must still be applied.
	stale.Title = "renamed"
	if err := s.UpdateTask(stale); err != nil {
		t.Fatalf("update task: %v", err)
	}
	got, err = s.GetTaskByID("task-stale")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Title != "renamed" {
		t.Errorf("expected title rename to be applied, got %q", got.Title)
	}
	if got.Summarizing {
		t.Error("full-row UpdateTask must not resurrect a cleared summarizing flag (after field change)")
	}
}
