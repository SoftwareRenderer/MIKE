package store

import (
	"testing"
)

// The branch column names the worktree a task owns: it is written once, by whoever got there first, and
// only by a request that names the task's own project — a task id is drawn from the same alphabet as a
// project id, so the pair is the row's identity.
func TestTaskBranchWrites(t *testing.T) {
	seeded := func(t *testing.T) *Store {
		t.Helper()
		return testStoreWithTask(t, "proj-1", "task-1")
	}
	branch := func(t *testing.T, s *Store) string {
		t.Helper()
		got, err := s.GetTask("proj-1", "task-1")
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		return got.Branch
	}

	t.Run("the first write wins and a second is refused", func(t *testing.T) {
		s := seeded(t)
		if got := branch(t, s); got != "" {
			t.Fatalf("a new task carries branch %q, want none", got)
		}

		set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/branch-1")
		if err != nil || !set {
			t.Fatalf("first set = (%v, %v), want (true, nil)", set, err)
		}
		if got := branch(t, s); got != "task/branch-1" {
			t.Fatalf("branch = %q, want task/branch-1", got)
		}

		set, err = s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/branch-2")
		if err != nil {
			t.Fatalf("second set: %v", err)
		}
		if set {
			t.Error("a second write took a branch that was already named — the task would own a worktree nobody made")
		}
		if got := branch(t, s); got != "task/branch-1" {
			t.Fatalf("the refused write changed the branch to %q", got)
		}
	})

	t.Run("clearing empties the row and opens it to a new branch", func(t *testing.T) {
		s := seeded(t)
		if set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/branch-1"); err != nil || !set {
			t.Fatalf("set branch: set=%v err=%v", set, err)
		}

		if err := s.ClearTaskBranch("task-1", "proj-1"); err != nil {
			t.Fatalf("clear branch: %v", err)
		}
		if got := branch(t, s); got != "" {
			t.Fatalf("branch = %q after the clear, want empty", got)
		}

		if set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/branch-2"); err != nil || !set {
			t.Fatalf("set after clear: set=%v err=%v", set, err)
		}
		if got := branch(t, s); got != "task/branch-2" {
			t.Fatalf("branch = %q, want the new branch the cleared row accepted", got)
		}
	})

	t.Run("a write naming another project changes nothing", func(t *testing.T) {
		s := seeded(t)
		if set, err := s.SetTaskBranchIfEmpty("task-1", "wrong-proj", "task/branch-1"); err != nil || set {
			t.Fatalf("set under another project = (set=%v, err=%v), want (false, nil)", set, err)
		}
		if got := branch(t, s); got != "" {
			t.Fatalf("the wrong-project set stored branch %q", got)
		}

		if set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/branch-1"); err != nil || !set {
			t.Fatalf("set branch: set=%v err=%v", set, err)
		}
		if err := s.ClearTaskBranch("task-1", "wrong-proj"); err != nil {
			t.Fatalf("clear under another project: %v", err)
		}
		if got := branch(t, s); got != "task/branch-1" {
			t.Fatalf("the wrong-project clear took the branch: %q", got)
		}
	})
}

func TestSetTaskBranchIfEmpty_Concurrent(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	// Only one concurrent call succeeds
	const goroutines = 10
	results := make(chan bool, goroutines)
	for i := range goroutines {
		go func(i int) {
			set, _ := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/branch-"+string(rune('0'+i)))
			results <- set
		}(i)
	}

	successCount := 0
	for range goroutines {
		if <-results {
			successCount++
		}
	}
	if successCount != 1 {
		t.Fatalf("expected exactly 1 success from %d concurrent calls, got %d", goroutines, successCount)
	}

	got, _ := s.GetTask("proj-1", "task-1")
	if got.Branch == "" {
		t.Fatal("expected branch to be set")
	}
	if len(got.Branch) != len("task/branch-0") {
		t.Fatalf("unexpected branch format: %q", got.Branch)
	}
}
