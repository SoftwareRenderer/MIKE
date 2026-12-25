package exec

// A model-chosen branch name waits in tasks.branch_name until the branch can take it. These tests hold both
// halves: the name lands the moment nothing is in the way, and every state that would make the rename false —
// a turn on the worktree, a published branch, a merge already written, a name another task holds — leaves the
// branch as it was.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// namedTask puts a task in the fixture's project holding branch in both git and its row, with name as the
// name its model chose, sitting idle in Review — the state a rename is allowed in.
func namedTask(t *testing.T, te *TaskExecutor, projectID, taskID, branch, name string) *types.Task {
	t.Helper()
	task := &types.Task{
		ID: taskID, ProjectID: projectID, Title: "A task", Prompt: "Do the thing",
		Status: types.StatusReview, Branch: branch, BranchName: name,
	}
	if err := te.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, _, made, err := te.worktreeMgr.CreateTaskWorktree(projectID, taskID, branch, ""); err != nil {
		t.Fatalf("create %s's worktree: %v", taskID, err)
	} else if made != branch {
		t.Fatalf("the task got branch %q, want %q", made, branch)
	}
	if err := te.store.CreateThread(&types.TaskThread{
		TaskID: taskID, Name: "Main", IsActive: true, GitBranch: branch, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create the thread row: %v", err)
	}
	return task
}

// branchTip reads the commit a branch holds, or "" when git has no such branch.
func branchTip(t *testing.T, te *TaskExecutor, projectID, branch string) string {
	t.Helper()
	out, err := te.worktreeMgr.GitRunInProjectOutput(projectID, "rev-parse", branch)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func TestTryApplyBranchName(t *testing.T) {
	t.Parallel()

	t.Run("the chosen name lands on an idle task", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const branch = "task/frost-amber-quartz"
		namedTask(t, te, projectID, "task-a", branch, "fix-login-bug")
		before := branchTip(t, te, projectID, branch)

		got, ok := te.merge.tryApplyBranchName(projectID, "task-a")
		if !ok || got != "task/fix-login-bug" {
			t.Fatalf("tryApplyBranchName = (%q, %v), want (task/fix-login-bug, true)", got, ok)
		}
		if after := branchTip(t, te, projectID, "task/fix-login-bug"); after != before {
			t.Errorf("the renamed branch holds %.12s, want the same commit %.12s", after, before)
		}
		if stale := branchTip(t, te, projectID, branch); stale != "" {
			t.Error("the old name still exists beside the new one")
		}
		stored, err := te.store.Task(projectID, "task-a")
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if stored.Branch != "task/fix-login-bug" {
			t.Errorf("tasks.branch = %q, want the name the model chose", stored.Branch)
		}
		threads, err := te.store.ThreadsByTask("task-a")
		if err != nil || len(threads) != 1 {
			t.Fatalf("get threads: %v (n=%d)", err, len(threads))
		}
		if threads[0].GitBranch != "task/fix-login-bug" {
			t.Errorf("Main's git_branch = %q; a later thread switch would ask git for a branch that is gone", threads[0].GitBranch)
		}
	})

	t.Run("no answer from the model leaves the branch alone", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		namedTask(t, te, projectID, "task-a", "task/frost-amber-quartz", "")
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Error("a task nobody named was renamed; the ID name is the answer for it")
		}
	})

	t.Run("the name it already carries is not a rename", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		namedTask(t, te, projectID, "task-a", "task/fix-login-bug", "fix-login-bug")
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Error("a rename was reported for a branch that already carries the name")
		}
	})

	// A turn holds the worktree, so the name waits; the end of the run is the next safe point, and the run's
	// copy has to carry the new name out of it.
	t.Run("a turn in flight refuses, and the end of the run applies it", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const branch = "task/frost-amber-quartz"
		task := namedTask(t, te, projectID, "task-a", branch, "fix-login-bug")

		release := te.LockWorktree("task-a")
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			release()
			t.Fatal("the rename went through while a turn held the worktree")
		}
		release()

		te.finishIdleTask(&taskExecSetup{task: task, projectID: projectID})
		stored, err := te.store.Task(projectID, "task-a")
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if stored.Branch != "task/fix-login-bug" {
			t.Errorf("the run ended with the branch still named %q", stored.Branch)
		}
		if task.Branch != "task/fix-login-bug" {
			t.Errorf("the caller's copy still names %q; its next save would write the old name back", task.Branch)
		}
	})

	t.Run("a done task keeps the name its history records", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		task := namedTask(t, te, projectID, "task-a", "task/frost-amber-quartz", "fix-login-bug")
		task.Status = types.StatusDone
		if err := te.store.UpdateTask(task); err != nil {
			t.Fatalf("mark done: %v", err)
		}
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Error("a finished task's branch was renamed; the merge commit already names the old one")
		}
	})

	t.Run("a merge conflict waiting on the name refuses", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		task := namedTask(t, te, projectID, "task-a", "task/frost-amber-quartz", "fix-login-bug")
		task.HasMergeConflict = true
		if err := te.store.UpdateTask(task); err != nil {
			t.Fatalf("set the conflict: %v", err)
		}
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Error("the branch was renamed out from under a conflict waiting to continue")
		}
	})

	// A published name is the one safe point no lock covers: origin keeps the old name after a rename, so one
	// piece of work ends up with two names.
	t.Run("a branch origin already publishes is not renamed", func(t *testing.T) {
		te, repoDir, projectID, _ := setupExecutorWithGit(t)
		const branch = "task/frost-amber-quartz"
		namedTask(t, te, projectID, "task-a", branch, "fix-login-bug")

		origin := filepath.Join(t.TempDir(), "origin.git")
		testgit.Git(t, filepath.Dir(origin), "init", "--bare", origin)
		testgit.Git(t, repoDir, "remote", "add", "origin", origin)
		testgit.Git(t, repoDir, "push", "-q", "origin", branch)

		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Fatal("the branch was renamed after it was published, leaving the published name behind")
		}

		// The same task before anyone published it does take the name, so the refusal above is the publish's
		// doing and not an always-no.
		te2, repoDir2, projectID2, _ := setupExecutorWithGit(t)
		namedTask(t, te2, projectID2, "task-a", branch, "fix-login-bug")
		origin2 := filepath.Join(t.TempDir(), "origin.git")
		testgit.Git(t, filepath.Dir(origin2), "init", "--bare", origin2)
		testgit.Git(t, repoDir2, "remote", "add", "origin", origin2)
		if _, ok := te2.merge.tryApplyBranchName(projectID2, "task-a"); !ok {
			t.Error("a configured-but-silent remote refused the rename; nothing has been published")
		}
	})

	t.Run("a fork's thread branch is not the task's to rename", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		namedTask(t, te, projectID, "task-a", "thread/voice-ash", "fix-login-bug")
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Error("a fork's branch was renamed; it is named by its thread id")
		}
	})

	t.Run("a name another task holds is refused, not shared", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		namedTask(t, te, projectID, "task-a", "task/frost-amber-quartz", "fix-login-bug")
		namedTask(t, te, projectID, "task-b", "task/fix-login-bug", "")

		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Fatal("task-a took task-b's name; a creation gets a tail, a rename gets a refusal")
		}
		if branchTip(t, te, projectID, "task/fix-login-bug") == "" {
			t.Error("task-b's branch is gone — the refusal renamed it anyway")
		}
	})

	// The commit-and-done click names the branch it merged in its own commit message, so renaming afterwards
	// leaves the person looking for a branch that click never used.
	t.Run("a click that committed the work keeps the name it named", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		namedTask(t, te, projectID, "task-a", "task/frost-amber-quartz", "fix-login-bug")
		if err := te.store.SetTaskCommittedAt("task-a", projectID, time.Now().UTC()); err != nil {
			t.Fatalf("record the click's commit: %v", err)
		}
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Error("the branch was renamed after a click delivered the work under it")
		}
	})

	// Ancestry is not evidence of delivery: `merge-base --is-ancestor` is as true of a branch that never
	// carried a commit as of one whose work landed, so refusing on it would keep the name off the tasks that
	// most want one.
	t.Run("a branch with nothing on it is still renamed", func(t *testing.T) {
		te, repoDir, projectID, _ := setupExecutorWithGit(t)
		const branch = "task/frost-amber-quartz"
		task := namedTask(t, te, projectID, "task-a", branch, "fix-login-bug")
		task.BaseRef = "base"
		if err := te.store.UpdateTask(task); err != nil {
			t.Fatalf("set the base ref: %v", err)
		}
		testgit.Git(t, repoDir, "branch", "base", "HEAD")
		if out := testgit.GitOutput(t, repoDir, "rev-parse", branch); out != testgit.GitOutput(t, repoDir, "rev-parse", "base") {
			t.Fatal("test premise: the branch is not the commit its base names")
		}

		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); !ok {
			t.Error("the rename refused a branch that had nothing to deliver")
		}
	})

	t.Run("a second attempt renames once", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		namedTask(t, te, projectID, "task-a", "task/frost-amber-quartz", "fix-login-bug")
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); !ok {
			t.Fatal("the first attempt did not rename")
		}
		if _, ok := te.merge.tryApplyBranchName(projectID, "task-a"); ok {
			t.Error("the second attempt reported a rename; two safe points must not both claim it")
		}
	})
}

func TestSweepBranchNamesRepairsStaleMainRow(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	const branch = "task/fix-login-bug"
	task := &types.Task{
		ID: "task-stale-main", ProjectID: projectID, Title: "A task", Prompt: "Do the thing",
		Status: types.StatusReview, Branch: branch, BranchName: "fix-login-bug",
	}
	if err := te.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, _, _, err := te.worktreeMgr.CreateTaskWorktree(projectID, task.ID, branch, ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	if err := te.store.CreateThread(&types.TaskThread{
		TaskID: task.ID, Name: "Main", IsActive: true, GitBranch: "task/old-name", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create stale Main thread: %v", err)
	}

	te.SweepBranchNames()
	threads, err := te.store.ThreadsByTask(task.ID)
	if err != nil || len(threads) != 1 {
		t.Fatalf("get threads: %v (n=%d)", err, len(threads))
	}
	if threads[0].GitBranch != branch {
		t.Errorf("Main's git_branch = %q, want %q", threads[0].GitBranch, branch)
	}
}

// TestSweepBranchNames is the boot that finishes a rename a crash cut short: a task that never runs another
// turn would otherwise keep the wrong name in git log.
func TestSweepBranchNames(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)
	namedTask(t, te, projectID, "task-a", "task/frost-amber-quartz", "fix-login-bug")
	namedTask(t, te, projectID, "task-b", "task/quiet-harbor", "quiet-harbor") // already carries its name
	namedTask(t, te, projectID, "task-c", "task/mist-onyx-flint", "")          // never named

	te.SweepBranchNames()

	for _, tc := range []struct{ taskID, want string }{
		{"task-a", "task/fix-login-bug"},
		{"task-b", "task/quiet-harbor"},
		{"task-c", "task/mist-onyx-flint"},
	} {
		stored, err := te.store.Task(projectID, tc.taskID)
		if err != nil {
			t.Fatalf("get %s: %v", tc.taskID, err)
		}
		if stored.Branch != tc.want {
			t.Errorf("%s holds %q, want %q", tc.taskID, stored.Branch, tc.want)
		}
		if branchTip(t, te, projectID, stored.Branch) == "" {
			t.Errorf("%s names %q, which git has never heard of", tc.taskID, stored.Branch)
		}
	}
}
