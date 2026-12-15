package store

import (
	"testing"
)

func TestTaskAutostartedPersistence(t *testing.T) {
	s := testStoreWithTask(t, "proj-autostart", "task-default")
	got, err := s.GetTask("proj-autostart", "task-default")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Autostarted {
		t.Errorf("default Autostarted should be false")
	}

	got.Autostarted = true
	if err := s.UpdateTask(got); err != nil {
		t.Fatalf("update task: %v", err)
	}
	got2, err := s.GetTaskByID("task-default")
	if err != nil {
		t.Fatalf("get task by ID: %v", err)
	}
	if !got2.Autostarted {
		t.Errorf("Autostarted should be true after update")
	}

	autoTask := newTask("task-auto", "proj-autostart")
	autoTask.Autostarted = true
	if err := s.CreateTask(autoTask); err != nil {
		t.Fatalf("create auto task: %v", err)
	}
	autoGot, err := s.GetTask("proj-autostart", "task-auto")
	if err != nil {
		t.Fatalf("get auto task: %v", err)
	}
	if !autoGot.Autostarted {
		t.Errorf("Autostarted should be true for created task")
	}
}
