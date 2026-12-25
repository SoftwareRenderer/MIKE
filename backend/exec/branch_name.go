package exec

// Model-chosen branch names are stored in tasks.branch_name and applied at safe points.
// tryApplyBranchName is the only rename decision point.

import (
	"strings"

	"mike/backend/types"

	"mike/pkg/logging"
)

// tryApplyBranchName applies the model's branch name at a safe point.
// It reports the new name and whether the rename completed.
func (m *mergeOrchestrator) tryApplyBranchName(projectID, taskID string) (string, bool) {
	// Do not rename while delivery holds the project branch lock.
	releaseBranch, heldBranch := m.branchMu.TryLock(projectID, branchOperationTryLockWait)
	if !heldBranch {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name not applied: a delivery holds the branch")
		return "", false
	}
	defer releaseBranch()

	task, err := m.store.Task(projectID, taskID)
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name not applied: %v", err)
		return "", false
	}
	if task.BranchName == "" || task.Branch == "" || !strings.HasPrefix(task.Branch, types.TaskBranchPrefix) {
		if reason := m.branchRenameRefusal(projectID, task); reason != "" {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: %s", task.BranchName, reason)
		}
		return "", false
	}

	// Take the worktree lock without waiting for an active turn.
	release, held := m.tryLockWorktree(taskID)
	if !held {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: a turn holds the worktree", task.BranchName)
		return "", false
	}
	defer release()

	target := types.TaskBranchPrefix + task.BranchName
	rowExists, err := m.branchState(projectID, task.Branch)
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch name %q not applied: %v", task.BranchName, err)
		return "", false
	}
	targetExists := rowExists
	if task.Branch != target {
		targetExists, err = m.branchState(projectID, target)
		if err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch name %q not applied: %v", task.BranchName, err)
			return "", false
		}
	}
	broadcast := func(current *types.Task) {
		if m.appStreamMgr != nil {
			m.appStreamMgr.BroadcastTaskUpdated(projectID, current)
		}
	}

	// Repair thread rows when git and the task row already agree.
	if task.Branch == target && targetExists {
		if _, err := m.reconcileTaskBranch(projectID, taskID, target, nil, task); err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not reconcile branch %s: %v", target, err)
		}
		return "", false
	}

	// Finish a git-first rename after verifying the target is owned and unclaimed.
	if task.Branch != target && !rowExists && targetExists {
		if reason := m.branchRenameRefusalWithTarget(projectID, task, true); reason != "" {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: %s", task.BranchName, reason)
			return "", false
		}
		available, err := m.ownedBranchAvailable(projectID, task, target)
		if err != nil || !available {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("interrupted branch rename target %s is not owned: %v", target, err)
			return "", false
		}
		moved, err := m.store.RenameTaskBranch(projectID, taskID, task.Branch, target)
		if err != nil || !moved {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not finish interrupted rename %s → %s: moved=%v err=%v", task.Branch, target, moved, err)
			return "", false
		}
		task.Branch = target
		if current, err := m.store.Task(projectID, taskID); err == nil {
			task = current
		}
		broadcast(task)
		return target, true
	}

	// Move a surviving owned ref when the row changed first; leave failures for the next sweep.
	if !rowExists {
		source, err := m.firstOwnedBranch(projectID, task, task.Branch, target)
		if err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not find an owned branch for %s: %v", taskID, err)
			return "", false
		}
		if source == "" {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: no owned ref exists", task.BranchName)
			return "", false
		}
		sourceTask := *task
		sourceTask.Branch = source
		if reason := m.branchRenameRefusal(projectID, &sourceTask); reason != "" {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: %s", task.BranchName, reason)
			return "", false
		}
		if err := m.worktreeMgr.RenameBranch(projectID, taskID, source, target); err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch name %q not applied: %v", task.BranchName, err)
			return "", false
		}
		if _, err := m.reconcileTaskBranch(projectID, taskID, target, &sourceTask, task); err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("git renamed %s to %s but the rows did not follow: %v", source, target, err)
			return "", false
		}
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("branch renamed %s → %s", source, target)
		return target, true
	}

	if reason := m.branchRenameRefusal(projectID, task); reason != "" {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Debugf("branch name %q not applied: %s", task.BranchName, reason)
		return "", false
	}
	if err := m.worktreeMgr.RenameBranch(projectID, taskID, task.Branch, target); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch name %q not applied: %v", task.BranchName, err)
		return "", false
	}

	moved, err := m.store.RenameTaskBranch(projectID, taskID, task.Branch, target)
	if err != nil {
		// Restore the old ref when the row update does not follow.
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch %s renamed to %s but the row did not follow (%v); renaming it back", task.Branch, target, err)
		if back := m.worktreeMgr.RenameBranch(projectID, taskID, target, task.Branch); back != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not put %s back (%v); recoverMissingBranch() has the pair from here", target, back)
		}
		return "", false
	}
	if !moved {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("branch %s renamed to %s but another writer moved the row first; renaming it back", task.Branch, target)
		if back := m.worktreeMgr.RenameBranch(projectID, taskID, target, task.Branch); back != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not put %s back: %v", target, back)
		}
		return "", false
	}

	logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("branch renamed %s → %s", task.Branch, target)
	task.Branch = target
	if current, reloadErr := m.store.Task(projectID, taskID); reloadErr == nil {
		task = current
	}
	broadcast(task)
	return target, true
}

// branchRenameRefusal reports why the current branch cannot be renamed.
func (m *mergeOrchestrator) branchRenameRefusal(projectID string, task *types.Task) string {
	return m.branchRenameRefusalWithTarget(projectID, task, false)
}

func (m *mergeOrchestrator) branchRenameRefusalWithTarget(projectID string, task *types.Task, allowExistingTarget bool) string {
	switch {
	case task.BranchName == "":
		return "no name was chosen for it"
	case task.Branch == "":
		// Nothing to rename yet; the name is taken at creation instead.
		return "the task has no branch yet"
	case !strings.HasPrefix(task.Branch, types.TaskBranchPrefix):
		// Fork branches belong to their thread.
		return "its branch is " + task.Branch + ", not a task branch"
	case task.Status == types.StatusDone:
		return "the task is done, so that name is already in the history"
	case task.CommittedAt != nil:
		// A committed click must retain the branch it used.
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
	if target := types.TaskBranchPrefix + task.BranchName; !allowExistingTarget && m.branchExists(projectID, target) {
		// Creation may add a tail; rename must not overwrite a taken name.
		return target + " already exists"
	}
	// Merge ancestry cannot distinguish delivered work from an untouched branch.
	return ""
}

// SweepBranchNames retries interrupted automatic renames at startup.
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
