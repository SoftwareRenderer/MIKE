package store

import (
	"testing"
	"time"

	"mike/backend/types"
)

// TestSetTaskBranchName pins the column's single writer: the name arrives from a goroutine that read the row
// at creation, so UpdateTask of any copy older than that answer leaves it standing — the same rule
// committed_at lives by.
func TestSetTaskBranchName(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	if err := s.SetTaskBranchName("proj-1", "task-1", "fix-login-bug"); err != nil {
		t.Fatalf("set branch name: %v", err)
	}
	got, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.BranchName != "fix-login-bug" {
		t.Fatalf("branch_name = %q, want fix-login-bug", got.BranchName)
	}

	stale := *got
	stale.Title = "a title from before the answer"
	if err := s.UpdateTask(&stale); err != nil {
		t.Fatalf("update task: %v", err)
	}
	got, err = s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.BranchName != "fix-login-bug" {
		t.Errorf("UpdateTask cleared the model's name to %q; only SetTaskBranchName writes it", got.BranchName)
	}
	if got.Title != "a title from before the answer" {
		t.Errorf("UpdateTask did not write the title it was given: %q", got.Title)
	}
}

func TestUpdateTaskPreservingBranch(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")
	if set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/old-name"); err != nil || !set {
		t.Fatalf("seed branch: set=%v err=%v", set, err)
	}
	stale, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	moved, err := s.RenameTaskBranch("proj-1", "task-1", "task/old-name", "task/new-name")
	if err != nil || !moved {
		t.Fatalf("rename = (%v, %v), want (true, nil)", moved, err)
	}
	stale.Title = "an executor update from before the rename"
	if err := s.UpdateTaskPreservingBranch(stale); err != nil {
		t.Fatalf("write stale copy: %v", err)
	}
	got, err := s.Task("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Branch != "task/new-name" || stale.Branch != "task/new-name" {
		t.Errorf("branch after preserving write = stored %q, copy %q; want task/new-name", got.Branch, stale.Branch)
	}
}

func TestTaskBranchRenamed(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")
	if set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/old-name"); err != nil || !set {
		t.Fatalf("seed branch: set=%v err=%v", set, err)
	}
	for _, rename := range [][2]string{{"task/old-name", "task/middle-name"}, {"task/middle-name", "task/new-name"}} {
		moved, err := s.RenameTaskBranch("proj-1", "task-1", rename[0], rename[1])
		if err != nil || !moved {
			t.Fatalf("rename %s -> %s = (%v, %v)", rename[0], rename[1], moved, err)
		}
	}
	related, history, err := s.TaskBranchRenamed("proj-1", "task-1", "task/old-name", "task/new-name")
	if err != nil || !related || !history {
		t.Errorf("old -> new = (related=%v, history=%v, err=%v), want (true, true, nil)", related, history, err)
	}
	related, history, err = s.TaskBranchRenamed("proj-1", "task-1", "task/unrelated", "task/new-name")
	if err != nil || related || !history {
		t.Errorf("unrelated -> new = (related=%v, history=%v, err=%v), want (false, true, nil)", related, history, err)
	}
}

func TestRenameTaskBranchRepairsEmptyMain(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")
	if set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/old-name"); err != nil || !set {
		t.Fatalf("seed branch: set=%v err=%v", set, err)
	}
	if err := s.CreateThread(&types.TaskThread{TaskID: "task-1", Name: "Main", GitBranch: ""}); err != nil {
		t.Fatalf("create empty Main thread: %v", err)
	}
	moved, err := s.RenameTaskBranch("proj-1", "task-1", "task/old-name", "task/new-name")
	if err != nil || !moved {
		t.Fatalf("rename = (%v, %v), want (true, nil)", moved, err)
	}
	threads, err := s.ThreadsByTask("task-1")
	if err != nil || len(threads) != 1 {
		t.Fatalf("get threads: %v (n=%d)", err, len(threads))
	}
	if threads[0].GitBranch != "task/new-name" {
		t.Errorf("empty Main branch = %q, want task/new-name", threads[0].GitBranch)
	}
}

// TestRenameTaskBranch pins the pair of rows one rename moves. Both hold the branch name, and the sweep
// keeps the branches the rows name — so a rename that landed one row without the other is a live branch
// the sweep deletes.
func TestRenameTaskBranch(t *testing.T) {
	seeded := func(t *testing.T) *Store {
		t.Helper()
		s := testStoreWithTask(t, "proj-1", "task-1")
		if set, err := s.SetTaskBranchIfEmpty("task-1", "proj-1", "task/frost-amber-quartz"); err != nil || !set {
			t.Fatalf("seed branch: set=%v err=%v", set, err)
		}
		if err := s.CreateThread(&types.TaskThread{
			TaskID: "task-1", Name: "Main", IsActive: true,
			GitBranch: "task/frost-amber-quartz", CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create main thread: %v", err)
		}
		if err := s.CreateThread(&types.TaskThread{
			TaskID: "task-1", Name: "Fork",
			GitBranch: "thread/voice-ash", CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create fork thread: %v", err)
		}
		return s
	}
	rows := func(t *testing.T, s *Store) (string, map[string]string) {
		t.Helper()
		task, err := s.Task("proj-1", "task-1")
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		threads, err := s.ThreadsByTask("task-1")
		if err != nil {
			t.Fatalf("get threads: %v", err)
		}
		byName := make(map[string]string, len(threads))
		for _, th := range threads {
			byName[th.Name] = th.GitBranch
		}
		return task.Branch, byName
	}

	t.Run("both rows move, and the fork's own name is left alone", func(t *testing.T) {
		s := seeded(t)
		moved, err := s.RenameTaskBranch("proj-1", "task-1", "task/frost-amber-quartz", "task/fix-login-bug")
		if err != nil || !moved {
			t.Fatalf("rename = (%v, %v), want (true, nil)", moved, err)
		}
		branch, threads := rows(t, s)
		if branch != "task/fix-login-bug" {
			t.Errorf("tasks.branch = %q, want task/fix-login-bug", branch)
		}
		if threads["Main"] != "task/fix-login-bug" {
			t.Errorf("Main's git_branch = %q, want it to follow the task", threads["Main"])
		}
		if threads["Fork"] != "thread/voice-ash" {
			t.Errorf("a fork branch named by its thread id was renamed to %q", threads["Fork"])
		}
	})

	// The old name is a condition of the write: a rename whose name is no longer the row's must move nothing
	// and report false, or the caller would rename in git what it no longer owns.
	t.Run("a rename from a name the row does not hold moves nothing", func(t *testing.T) {
		s := seeded(t)
		moved, err := s.RenameTaskBranch("proj-1", "task-1", "task/some-other-name", "task/fix-login-bug")
		if err != nil || moved {
			t.Fatalf("rename = (%v, %v), want (false, nil)", moved, err)
		}
		branch, threads := rows(t, s)
		if branch != "task/frost-amber-quartz" || threads["Main"] != "task/frost-amber-quartz" {
			t.Errorf("the refused rename moved the pair to %q / %q", branch, threads["Main"])
		}
	})

	t.Run("a rename naming another project changes nothing", func(t *testing.T) {
		s := seeded(t)
		moved, err := s.RenameTaskBranch("wrong-proj", "task-1", "task/frost-amber-quartz", "task/fix-login-bug")
		if err != nil || moved {
			t.Fatalf("rename under another project = (%v, %v), want (false, nil)", moved, err)
		}
		if branch, _ := rows(t, s); branch != "task/frost-amber-quartz" {
			t.Errorf("the wrong-project rename took the branch: %q", branch)
		}
	})

	t.Run("the second rename of a raced pair loses", func(t *testing.T) {
		s := seeded(t)
		first, err := s.RenameTaskBranch("proj-1", "task-1", "task/frost-amber-quartz", "task/fix-login-bug")
		if err != nil || !first {
			t.Fatalf("first rename = (%v, %v), want (true, nil)", first, err)
		}
		second, err := s.RenameTaskBranch("proj-1", "task-1", "task/frost-amber-quartz", "task/count-hello-files")
		if err != nil || second {
			t.Fatalf("the losing rename = (%v, %v), want (false, nil)", second, err)
		}
		if branch, threads := rows(t, s); branch != "task/fix-login-bug" || threads["Main"] != "task/fix-login-bug" {
			t.Errorf("the losing rename moved the pair to %q / %q", branch, threads["Main"])
		}
	})
}
