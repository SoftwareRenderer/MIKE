package store

import (
	"testing"

	"mike/backend/types"
)

func TestUpdateTaskExecutionState(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	if err := s.UpdateTaskExecutionState("task-1", "proj-1", "running"); err != nil {
		t.Fatalf("update status state: %v", err)
	}

	got, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.ExecutionState != types.ExecStateRunning {
		t.Fatalf("unexpected status state: %s", got.ExecutionState)
	}
	if got.Status != types.StatusBacklog {
		t.Fatalf("status should be unchanged: %s", got.Status)
	}
}

// TestUpdateTaskGuardBlocksInFlightPromotion pins that a full-row write cannot put a
// stopped task back to "running".
func TestUpdateTaskGuardBlocksInFlightPromotion(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-guard", "guard", "/tmp/guard")); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Typed sets: the loop variables feed ExecutionState directly, so the values they
	// range over cannot drift into a state the store does not know.
	for _, stored := range []types.ExecutionState{"idle", "paused", "completed", "failed"} {
		for _, wanted := range []types.ExecutionState{"running", "pulling_image"} {
			id := "task-" + string(stored) + "-" + string(wanted)
			newTaskInState(t, s, id, "proj-guard", "in_progress", stored)

			got, err := s.GetTaskByID(id)
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			got.ExecutionState = wanted
			got.Title = "written by the stale writer"
			got.Output = "output written by the stale writer"
			if err := s.UpdateTask(got); err != nil {
				t.Fatalf("update task (%s -> %s): %v", stored, wanted, err)
			}

			after, err := s.GetTaskByID(id)
			if err != nil {
				t.Fatalf("get task after update: %v", err)
			}
			if after.ExecutionState != stored {
				t.Errorf("%s -> %s: execution_state = %s, want stored %s", stored, wanted, after.ExecutionState, stored)
			}
			// The struct must mirror what was stored, not what was asked for.
			if got.ExecutionState != stored {
				t.Errorf("%s -> %s: in-memory execution_state = %s, want stored %s", stored, wanted, got.ExecutionState, stored)
			}
			// Every other column is still written normally.
			if after.Title != "written by the stale writer" || after.Output != "output written by the stale writer" {
				t.Errorf("%s -> %s: other columns must still be written, got title=%q output=%q", stored, wanted, after.Title, after.Output)
			}
		}
	}
}

// TestUpdateTaskGuardAllowsOtherExecutionStateWrites pins that the guard does not get in
// the way of a live run keeping the row in-flight, or of settling it.
func TestUpdateTaskGuardAllowsOtherExecutionStateWrites(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-guard2", "guard2", "/tmp/guard2")); err != nil {
		t.Fatalf("create project: %v", err)
	}

	newTaskInState(t, s, "task-live", "proj-guard2", "in_progress", "running")

	got, err := s.GetTaskByID("task-live")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	// Writing "running" again while running keeps it running.
	if err := s.UpdateTask(got); err != nil {
		t.Fatalf("re-write running: %v", err)
	}
	if after, _ := s.GetTaskByID("task-live"); after.ExecutionState != types.ExecStateRunning {
		t.Fatalf("running -> running: got %s", after.ExecutionState)
	}

	// Settling to any resting state works.
	for _, want := range []types.ExecutionState{"idle", "paused", "completed", "failed"} {
		got.ExecutionState = want
		if err := s.UpdateTask(got); err != nil {
			t.Fatalf("settle to %s: %v", want, err)
		}
		if after, _ := s.GetTaskByID("task-live"); after.ExecutionState != want {
			t.Fatalf("running -> %s: got %s", want, after.ExecutionState)
		}
		got.ExecutionState = types.ExecStateRunning
		if err := s.UpdateTaskClaimingExecution(got); err != nil {
			t.Fatalf("re-claim running: %v", err)
		}
	}
}

// TestUpdateTaskClaimingExecutionPromotes pins that whoever owns a run can start or keep
// an in-flight state, including right after a stop.
func TestUpdateTaskClaimingExecutionPromotes(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-guard3", "guard3", "/tmp/guard3")); err != nil {
		t.Fatalf("create project: %v", err)
	}

	newTaskInState(t, s, "task-claim", "proj-guard3", "in_progress", "paused")

	got, err := s.GetTaskByID("task-claim")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	got.Status = types.StatusInProgress
	got.ExecutionState = types.ExecStateRunning
	if err := s.UpdateTaskClaimingExecution(got); err != nil {
		t.Fatalf("claim: %v", err)
	}
	after, err := s.GetTaskByID("task-claim")
	if err != nil {
		t.Fatalf("get task after claim: %v", err)
	}
	if after.ExecutionState != types.ExecStateRunning {
		t.Fatalf("claiming write must promote to running, got %s", after.ExecutionState)
	}
	if got.ExecutionState != types.ExecStateRunning {
		t.Fatalf("in-memory copy must mirror the promoted state, got %s", got.ExecutionState)
	}
}
