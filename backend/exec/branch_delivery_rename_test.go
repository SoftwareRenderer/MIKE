package exec

import (
	"testing"

	"mike/backend/types"
)

const (
	renameOldBranch = "task/onyx-anvil-myth"
	renameNewSlug   = "task-branch-deletion-scenarios"
	renameNewBranch = "task/" + renameNewSlug
)

func TestBranchToDeliverUsesRenamedBranchFromStore(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "onyx-anvil-myth", renameOldBranch, renameNewSlug)
	stale := *task

	if got, ok := te.merge.tryApplyBranchName(projectID, task.ID); !ok || got != renameNewBranch {
		t.Fatalf("tryApplyBranchName = (%q, %v), want (%q, true)", got, ok, renameNewBranch)
	}
	project, err := te.store.Project(projectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}

	release := te.merge.branchMu.Lock(project.ID)
	got, err := te.merge.branchToDeliverLocked(project, task.ID, &stale)
	release()
	if err != nil {
		t.Fatalf("branchToDeliverLocked with a stale task copy: %v", err)
	}
	if got != renameNewBranch {
		t.Errorf("branchToDeliverLocked = %q, want %q", got, renameNewBranch)
	}
}

func TestBranchToDeliverRecoversInterruptedRename(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "onyx-anvil-myth", renameOldBranch, renameNewSlug)

	// Simulate a git-first interrupted rename.
	if err := te.worktreeMgr.RenameBranch(projectID, task.ID, renameOldBranch, renameNewBranch); err != nil {
		t.Fatalf("rename git branch: %v", err)
	}
	project, err := te.store.Project(projectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}

	release := te.merge.branchMu.Lock(project.ID)
	got, err := te.merge.branchToDeliverLocked(project, task.ID, task)
	release()
	if err != nil {
		t.Fatalf("branchToDeliverLocked after an interrupted rename: %v", err)
	}
	if got != renameNewBranch {
		t.Errorf("branchToDeliverLocked = %q, want %q", got, renameNewBranch)
	}

	stored, err := te.store.Task(projectID, task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Branch != renameNewBranch {
		t.Errorf("tasks.branch = %q, want %q", stored.Branch, renameNewBranch)
	}
	threads, err := te.store.ThreadsByTask(task.ID)
	if err != nil {
		t.Fatalf("get threads: %v", err)
	}
	if len(threads) != 1 || threads[0].GitBranch != renameNewBranch {
		t.Errorf("Main thread branch = %+v, want %q", threads, renameNewBranch)
	}
}

func TestPushBranchUsesRenamedBranchFromStore(t *testing.T) {
	f := setupPush(t)

	// Start the publish fixture on the old branch.
	if err := f.te.worktreeMgr.RenameBranch(pushProjectID, pushTaskID, pushBranch, renameOldBranch); err != nil {
		t.Fatalf("rename fixture branch: %v", err)
	}
	if moved, err := f.s.RenameTaskBranch(pushProjectID, pushTaskID, pushBranch, renameOldBranch); err != nil || !moved {
		t.Fatalf("record fixture branch rename: moved=%v err=%v", moved, err)
	}
	f.task.Branch = renameOldBranch
	if err := f.s.SetTaskBranchName(pushProjectID, pushTaskID, renameNewSlug); err != nil {
		t.Fatalf("set model branch name: %v", err)
	}
	f.task.BranchName = renameNewSlug

	if got, ok := f.te.merge.tryApplyBranchName(pushProjectID, pushTaskID); !ok || got != renameNewBranch {
		t.Fatalf("tryApplyBranchName = (%q, %v), want (%q, true)", got, ok, renameNewBranch)
	}
	stale := *f.task
	if err := f.te.MergeBranch(pushProjectID, pushTaskID, &stale); err != nil {
		t.Fatalf("publish with a stale task copy: %v", err)
	}
	if got := remoteHead(t, f.origin, renameNewBranch); got == "" {
		t.Errorf("remote does not hold the renamed branch %s", renameNewBranch)
	}
	for _, old := range []string{pushBranch, renameOldBranch} {
		if got := remoteHead(t, f.origin, old); got != "" {
			t.Errorf("remote retained old branch %s at %s", old, got)
		}
	}
}

func TestTryApplyBranchNameRecoversRowFirstRename(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "onyx-anvil-myth", renameOldBranch, renameNewSlug)
	before := branchTip(t, te, projectID, renameOldBranch)

	// The row moved first; the next safe point must move the surviving ref and repair both rows.
	if err := te.store.SetTaskBranch(task.ID, projectID, renameNewBranch); err != nil {
		t.Fatalf("move row first: %v", err)
	}
	if got, ok := te.merge.tryApplyBranchName(projectID, task.ID); !ok || got != renameNewBranch {
		t.Fatalf("tryApplyBranchName = (%q, %v), want (%q, true)", got, ok, renameNewBranch)
	}
	if got := branchTip(t, te, projectID, renameNewBranch); got != before || got == "" {
		t.Errorf("new branch tip = %q, want the original tip %q", got, before)
	}
	if got := branchTip(t, te, projectID, renameOldBranch); got != "" {
		t.Errorf("old branch still exists at %q", got)
	}
	threads, err := te.store.ThreadsByTask(task.ID)
	if err != nil {
		t.Fatalf("get threads: %v", err)
	}
	if len(threads) != 1 || threads[0].GitBranch != renameNewBranch {
		t.Errorf("Main thread branch = %+v, want %q", threads, renameNewBranch)
	}
}

func TestTryApplyBranchNameDoesNotAdoptAnUnrelatedRenameSource(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "task-id", renameOldBranch, renameNewSlug)

	// Leave an unrelated task-ID branch as a negative control.
	threads, err := te.store.ThreadsByTask(task.ID)
	if err != nil {
		t.Fatalf("get threads: %v", err)
	}
	for _, thread := range threads {
		if err := te.store.DeleteThread(thread.ID); err != nil {
			t.Fatalf("delete thread evidence: %v", err)
		}
	}
	if err := te.store.SetTaskBranch(task.ID, projectID, renameNewBranch); err != nil {
		t.Fatalf("move row first: %v", err)
	}
	if err := te.worktreeMgr.GitRunInProject(projectID, "branch", "task/task-id"); err != nil {
		t.Fatalf("create unrelated task-ID branch: %v", err)
	}

	if got, ok := te.merge.tryApplyBranchName(projectID, task.ID); ok || got != "" {
		t.Fatalf("tryApplyBranchName = (%q, %v), want no rename", got, ok)
	}
	if got := branchTip(t, te, projectID, "task/task-id"); got == "" {
		t.Fatal("the unrelated task-ID branch was renamed or deleted")
	}
	if got := branchTip(t, te, projectID, renameNewBranch); got != "" {
		t.Fatal("the target was created from an unrelated branch")
	}
}

func TestExecutorWriteDoesNotRestoreRenamedBranch(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "onyx-anvil-myth", renameOldBranch, renameNewSlug)
	stale := *task

	if got, ok := te.merge.tryApplyBranchName(projectID, task.ID); !ok || got != renameNewBranch {
		t.Fatalf("tryApplyBranchName = (%q, %v), want (%q, true)", got, ok, renameNewBranch)
	}
	stale.Output = "an executor update from before the rename"
	if err := te.storeTask(&stale, projectID); err != nil {
		t.Fatalf("write stale executor copy: %v", err)
	}
	stored, err := te.store.Task(projectID, task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stored.Branch != renameNewBranch || stale.Branch != renameNewBranch {
		t.Errorf("branch after stale executor write = stored %q, copy %q; want %q", stored.Branch, stale.Branch, renameNewBranch)
	}
}

func TestEnsureParentBranchUsesRenamedParentFromStore(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	parent := namedTask(t, te, projectID, "parent-task", renameOldBranch, renameNewSlug)
	child := &types.Task{ID: "child-task", ProjectID: projectID, Title: "Child", ParentTaskID: parent.ID}
	if err := te.store.CreateTask(child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	stale := *parent
	if got, ok := te.merge.tryApplyBranchName(projectID, parent.ID); !ok || got != renameNewBranch {
		t.Fatalf("tryApplyBranchName = (%q, %v), want (%q, true)", got, ok, renameNewBranch)
	}

	if err := te.EnsureParentBranch(projectID, &stale); err != nil {
		t.Fatalf("EnsureParentBranch with stale parent copy: %v", err)
	}
	if stale.Branch != renameNewBranch {
		t.Errorf("stale parent branch = %q, want %q", stale.Branch, renameNewBranch)
	}
	if got := te.ResolveMergeTarget(projectID, child); got != renameNewBranch {
		t.Errorf("child merge target = %q, want renamed parent %q", got, renameNewBranch)
	}
}

func TestBranchToDeliverKeepsUnrelatedExplicitBranch(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "onyx-anvil-myth", renameOldBranch, renameNewSlug)
	if got, ok := te.merge.tryApplyBranchName(projectID, task.ID); !ok || got != renameNewBranch {
		t.Fatalf("tryApplyBranchName = (%q, %v), want (%q, true)", got, ok, renameNewBranch)
	}
	project, err := te.store.Project(projectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	explicit := *task
	explicit.Branch = "task/unrelated-explicit"

	release := te.merge.branchMu.Lock(project.ID)
	_, err = te.merge.branchToDeliverLocked(project, task.ID, &explicit)
	release()
	if err == nil {
		t.Fatal("branchToDeliverLocked replaced an unrelated explicit branch with the task's renamed branch")
	}
}

func TestBranchToDeliverKeepsCurrentExplicitBranch(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "onyx-anvil-myth", renameOldBranch, renameNewSlug)
	if got, ok := te.merge.tryApplyBranchName(projectID, task.ID); !ok || got != renameNewBranch {
		t.Fatalf("tryApplyBranchName = (%q, %v), want (%q, true)", got, ok, renameNewBranch)
	}
	current, err := te.store.Task(projectID, task.ID)
	if err != nil {
		t.Fatalf("get renamed task: %v", err)
	}
	stale := *current

	const explicitBranch = "task/operator-choice"
	if err := te.worktreeMgr.GitRunInProject(projectID, "branch", explicitBranch); err != nil {
		t.Fatalf("create explicit branch: %v", err)
	}
	explicit, err := te.store.Task(projectID, task.ID)
	if err != nil {
		t.Fatalf("get task for explicit update: %v", err)
	}
	explicit.Branch = explicitBranch
	if err := te.store.UpdateTaskBranch(explicit); err != nil {
		t.Fatalf("choose explicit branch: %v", err)
	}

	project, err := te.store.Project(projectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	release := te.merge.branchMu.Lock(project.ID)
	got, err := te.merge.branchToDeliverLocked(project, task.ID, &stale)
	release()
	if err != nil {
		t.Fatalf("branchToDeliverLocked with a stale model-era copy: %v", err)
	}
	if got != explicitBranch || stale.Branch != explicitBranch {
		t.Errorf("delivered branch = %q, stale copy = %q; want %q", got, stale.Branch, explicitBranch)
	}
	related, _, err := te.store.TaskBranchRenamed(projectID, task.ID, renameNewBranch, explicitBranch)
	if err != nil {
		t.Fatalf("read rename history: %v", err)
	}
	if related {
		t.Error("an explicit operator choice was recorded as an automatic rename")
	}
}

func TestBranchToDeliverDoesNotUseAnUnrelatedBranch(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	task := namedTask(t, te, projectID, "onyx-anvil-myth", renameOldBranch, "")
	project, err := te.store.Project(projectID)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}

	if err := te.worktreeMgr.RemoveWorktree(projectID, task.ID, renameOldBranch); err != nil {
		t.Fatalf("remove the task worktree and branch: %v", err)
	}
	if err := te.worktreeMgr.GitRunInProject(projectID, "branch", "task/unrelated-branch"); err != nil {
		t.Fatalf("create unrelated branch: %v", err)
	}

	release := te.merge.branchMu.Lock(project.ID)
	_, err = te.merge.branchToDeliverLocked(project, task.ID, task)
	release()
	if err == nil {
		t.Error("branchToDeliverLocked recovered an unrelated branch instead of reporting the missing owned branch")
	}
}
