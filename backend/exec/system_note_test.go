package exec

import (
	"testing"
	"time"

	"mike/backend/types"
)

// TestSystemNoteRecordShapes: the retry hint needs record's tolerance for an empty thread; the
// pause and merge notes want recordOnThread.
func TestSystemNoteRecordShapes(t *testing.T) {
	t.Parallel()
	_, s := newTestExecutorWithStore(t)
	now := time.Now().UTC()
	if err := s.CreateProject(&types.Project{ID: "proj-note2", Name: "note2", Path: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ id, thread string }{
		{"task-unthreaded", ""},
		{"task-threaded", "thread-x"},
	} {
		if err := s.CreateTask(&types.Task{
			ID: spec.id, ProjectID: "proj-note2", Title: spec.id, CurrentThreadID: spec.thread,
			Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateThread(&types.TaskThread{ID: "thread-x", TaskID: "task-threaded", Name: "Main", IsActive: true, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	note := systemNote{kind: memoryPauseNoteKind, severity: "warning", content: "why it stopped"}

	if row := note.record(s, "task-unthreaded", ""); row.id == "" {
		t.Fatal("record must write with no thread to name — the retry hint's note has nowhere else to go")
	}
	if row := note.recordOnThread(s, "task-unthreaded", ""); row.id != "" {
		t.Errorf("recordOnThread must decline an empty thread, got id %q", row.id)
	}
	rows, err := s.TaskMessages("task-unthreaded", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("want the one row record wrote, got %d: %+v", len(rows), rows)
	}
	if rows[0].Role != "system" || rows[0].Kind != memoryPauseNoteKind || rows[0].Severity != "warning" {
		t.Errorf("row = role %q kind %q severity %q, want system/%s/warning", rows[0].Role, rows[0].Kind, rows[0].Severity, memoryPauseNoteKind)
	}

	if row := note.recordOnThread(s, "task-threaded", "thread-x"); row.id == "" {
		t.Fatal("recordOnThread must write when there is a thread")
	}
	rows, err = s.TaskMessages("task-threaded", "thread-x")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Content != "why it stopped" {
		t.Fatalf("want the note on the thread, got %+v", rows)
	}
}

// TestSystemNoteShowDatesItsRow: the frame that shows a note carries the instant its row was stored at, and
// a note with no row carries neither an id nor an instant — nothing stored describes either.
func TestSystemNoteShowDatesItsRow(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)
	const taskID = "note-show-task"

	storedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	note := systemNote{kind: retryNoteKind, severity: "warning", content: "Connection interrupted, retrying the request."}

	frames := taskStreamFramesDuring(t, te.appStreamMgr, projectID, taskID, func() {
		note.show(te.appStreamMgr, projectID, taskID, storedRow{id: "note-row-1", at: storedAt}, nil)
		note.show(te.appStreamMgr, projectID, taskID, storedRow{}, nil)
	})

	var shown []map[string]any
	for _, f := range frames {
		if f.Event == "hint" {
			shown = append(shown, f.Data)
		}
	}
	if len(shown) != 2 {
		t.Fatalf("hint frames = %d, want one per note shown: %+v", len(shown), frames)
	}
	if shown[0]["id"] != "note-row-1" || shown[0]["created_at"] != storedAt.Format(time.RFC3339) {
		t.Errorf("the shown note carries id %v and created_at %v, want note-row-1 and %v",
			shown[0]["id"], shown[0]["created_at"], storedAt.Format(time.RFC3339))
	}
	if _, ok := shown[1]["id"]; ok {
		t.Errorf("a note with no row carries id %v", shown[1]["id"])
	}
	if _, ok := shown[1]["created_at"]; ok {
		t.Errorf("a note with no row carries created_at %v — no row backs that instant", shown[1]["created_at"])
	}
}
