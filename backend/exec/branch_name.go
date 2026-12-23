package exec

// A task's model-chosen branch name sits in tasks.branch_name until it is safe to put on the branch. The name
// arrives whenever the Utility provider answers, often while the task's first turn is running, and a branch is
// never renamed under somebody who is working on it. tryApplyBranchName is the one place that decides, and
// every safe point calls it.

import (
	"strings"

	"mike/backend/types"

	"mike/pkg/logging"
)

// tryApplyBranchName renames the task's branch to the name its model chose, when it is safe to do so. It
// reports the new name and whether the branch moved; a caller holding a task copy sets its Branch from the
// first answer, because a copy still naming the old branch would write it back on the next save.
//
// A refusal leaves the current name standing until the next safe point. A rename must never contradict what
// git, a row, or the remote already says.
func (m *mergeOrchestrator) tryApplyBranchName(projectID, taskID string) (string, bool) {
	task, err := m.store.Task(projectID, taskID)
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name not applied: %v", err)
		return "", false
	}
	if reason := m.branchRenameRefusal(projectID, task); reason != "" {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: %s", task.BranchName, reason)
		return "", false
	}

	// A ref write, so it takes the task's worktree lock the way a read does, and never waits for it.
	release, held := m.tryLockWorktree(taskID)
	if !held {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: a turn holds the worktree", task.BranchName)
		return "", false
	}
	defer release()

	target := types.TaskBranchPrefix + task.BranchName
	if err := m.worktreeMgr.RenameBranch(projectID, taskID, task.Branch, target); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch name %q not applied: %v", task.BranchName, err)
		return "", false
	}

	moved, err := m.store.RenameTaskBranch(projectID, taskID, task.Branch, target)
	if err != nil {
		// git moved and the row did not. The pair is the invariant, so git goes back rather than leaving a
		// branch no row owns for the sweep to delete.
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch %s renamed to %s but the row did not follow (%v); renaming it back", task.Branch, target, err)
		if back := m.worktreeMgr.RenameBranch(projectID, taskID, target, task.Branch); back != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not put %s back (%v); recoverMissingBranch() has the pair from here", target, back)
		}
		return "", false
	}
	if !moved {
		// Another writer named the row first, so this rename is the one that goes back.
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("branch %s renamed to %s but another writer moved the row first; renaming it back", task.Branch, target)
		if back := m.worktreeMgr.RenameBranch(projectID, taskID, target, task.Branch); back != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not put %s back: %v", target, back)
		}
		return "", false
	}

	logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("branch renamed %s → %s", task.Branch, target)
	task.Branch = target
	if m.appStreamMgr != nil {
		m.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	}
	return target, true
}

// branchRenameRefusal answers why the task's branch may not be renamed now, or "" when it may. An empty
// BranchName is the common yes: no model answered, or types.BranchNameSlug refused what it answered, and
// the ID-named branch is the right name for that task.
func (m *mergeOrchestrator) branchRenameRefusal(projectID string, task *types.Task) string {
	switch {
	case task.BranchName == "":
		return "no name was chosen for it"
	case task.Branch == "":
		// Nothing to rename yet; the name is taken at creation instead.
		return "the task has no branch yet"
	case !strings.HasPrefix(task.Branch, types.TaskBranchPrefix):
		// A fork's thread/<id> branch is named by its thread and is not this task's to rename.
		return "its branch is " + task.Branch + ", not a task branch"
	case task.Status == types.StatusDone:
		return "the task is done, so that name is already in the history"
	case task.CommittedAt != nil:
		// The commit-and-done click committed the work under this name; renaming now would leave the person
		// looking for the branch that click named.
		return "a commit of this work already landed under " + task.Branch
	case task.HasMergeConflict:
		return "a merge conflict is waiting on the current name"
	}
	if task.Branch == types.TaskBranchPrefix+task.BranchName {
		return "" // already the name the model chose; nothing to do
	}
	project, err := m.store.Project(projectID)
	if err != nil {
		return "its project is gone"
	}
	if m.remoteCarriesBranch(project, task.Branch) {
		return "origin already carries " + task.Branch + ", and renaming would leave that name behind"
	}
	if target := types.TaskBranchPrefix + task.BranchName; m.branchExists(projectID, target) {
		// Another task took the name first, or a branch the person made. A creation resolves that with a
		// random tail; a rename into a taken name does not.
		return target + " already exists"
	}
	// Whether the branch has been merged is deliberately not asked. `merge-base --is-ancestor` is as true of
	// a branch that never carried a commit as of one whose work landed, so it cannot tell a delivered name
	// from a meaningless one. The states above are what say the work landed.
	return ""
}

// SweepBranchNames tries the rename for every task still holding a chosen name its branch does not carry. It
// runs at startup, beside the other stale-flag clears, for the rename a crash cut short: a task that never
// runs another turn would otherwise keep the wrong name in git log. Every task goes through the same gate as
// every other attempt, so a task mid-something is left for the next boot.
func (te *TaskExecutor) SweepBranchNames() {
	tasks, err := te.store.TasksNeedingRename()
	if err != nil {
		logging.For(logging.Merge).Warnf("startup: could not list tasks holding a chosen branch name: %v", err)
		return
	}
	renamed := 0
	for _, t := range tasks {
		if _, ok := te.merge.tryApplyBranchName(t.ProjectID, t.ID); ok {
			renamed++
		}
	}
	if renamed > 0 {
		logging.For(logging.Merge).Infof("startup: %d task branches took the name their model chose", renamed)
	}
}
