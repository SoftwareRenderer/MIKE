package api

// The one path that deletes a task. A row, its subtree, and everything that exists because of it — the
// container, the terminal session, the worktree, its branches and stashes, its snapshot refs — go together,
// and no caller gets to choose a subset (docs/storage.md).

import (
	"errors"
	"fmt"
	"slices"

	"mike/backend/types"
	"mike/pkg/logging"
)

// taskTreeDeleter is the subtree deletion the task routes call.
type taskTreeDeleter interface {
	deleteTaskTrees(projectID string, taskIDs ...string) error
}

// deleteTaskTrees is the one path that deletes a task: each row's whole subtree goes with it, the
// branches of every project its rows lived in are swept once for the batch, and every deleted row is
// broadcast.
func (h *TaskHandler) deleteTaskTrees(projectID string, taskIDs ...string) error {
	var errs []error
	projects := []string{projectID}
	for _, taskID := range taskIDs {
		// Read before anything is deleted: parent_task_id is ON DELETE SET NULL, so cleanupSingleTask
		// deletes descendant rows. An unreadable subtree is not empty; leave its rows and resources alone.
		descendants, err := h.store.AllDescendants(taskID)
		if err != nil {
			errs = append(errs, fmt.Errorf("list descendants of task %s: %w", taskID, err))
			continue
		}
		deleted, cleanupErr := h.cleanupTask(taskID, descendants)
		h.broadcastTaskDeleted(deleted...)
		if cleanupErr != nil {
			errs = append(errs, fmt.Errorf("clean up task %s: %w", taskID, cleanupErr))
		}
		// A subtask may name a parent in another project, so its own project needs the sweep too.
		for _, d := range descendants {
			projects = append(projects, d.ProjectID)
		}
	}
	// Once per project the batch touched, not once per task: PruneOrphanedBranches scans the whole
	// project (three table reads plus a git run) and sees the branches the batch orphaned only once all
	// of its rows are gone.
	if len(taskIDs) > 0 && h.worktreeMgr != nil {
		slices.Sort(projects)
		for _, id := range slices.Compact(projects) {
			h.worktreeMgr.PruneOrphanedBranches(id)
		}
	}
	h.boardStreamMgr.Broadcast(projectID)
	return errors.Join(errs...)
}

func (h *TaskHandler) broadcastTaskDeleted(tasks ...types.Task) {
	for _, task := range tasks {
		h.boardStreamMgr.BroadcastTaskDeleted(task.ProjectID, task.ID)
	}
}

// cleanupTask tears down a task and its descendants.
func (h *TaskHandler) cleanupTask(taskID string, descendants []types.Task) ([]types.Task, error) {
	var deleted []types.Task
	var errs []error
	// Reverse of the depth-first order: subtasks before their parent.
	for i := len(descendants) - 1; i >= 0; i-- {
		deletedRow, err := h.cleanupSingleTask(&descendants[i])
		if deletedRow {
			deleted = append(deleted, descendants[i])
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("clean up descendant %s: %w", descendants[i].ID, err))
		}
	}
	task, err := h.store.TaskByID(taskID)
	if err != nil {
		// The row names the project and the branch, so an unreadable row cannot be torn down; what
		// needs no row still goes.
		h.stopTaskRun(taskID)
		errs = append(errs, fmt.Errorf("read task %s: %w", taskID, err))
		return deleted, errors.Join(errs...)
	}
	deletedRow, err := h.cleanupSingleTask(task)
	if deletedRow {
		deleted = append(deleted, *task)
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("clean up task row %s: %w", taskID, err))
	}
	return deleted, errors.Join(errs...)
}

// stopTaskRun stops what a task runs and what it serves, none of which needs the row.
func (h *TaskHandler) stopTaskRun(taskID string) {
	// A development version loaded from this task is served from a copy under the extensions tree; the
	// task's own teardown is what removes it, so no served bytes outlive the task they came from.
	if h.devStagingPrune != nil {
		h.devStagingPrune(taskID)
	}
	if h.executor != nil {
		_ = h.executor.StopTask(taskID)
		h.executor.StopSandbox(taskID)
	}
	h.terminalMgr.RemoveSession(taskID)
}

// cleanupSingleTask tears down one task and deletes its row.
func (h *TaskHandler) cleanupSingleTask(task *types.Task) (bool, error) {
	var errs []error
	taskID := task.ID
	h.stopTaskRun(taskID)
	if h.worktreeMgr != nil {
		// A rolled-back branch name still leaves a worktree and its registration, so nothing here asks
		// the branch column first (docs/git-operations.md → Removing a worktree).
		h.boardStreamMgr.UnwatchWorktree(taskID)
		if err := h.worktreeMgr.RemoveWorktree(task.ProjectID, taskID, task.Branch); err != nil {
			errs = append(errs, fmt.Errorf("remove worktree: %w", err))
		}
		// Clean up fork thread branches (thread/<threadID>) before DB CASCADE deletes thread rows.
		threads, err := h.store.ThreadsByTask(taskID)
		if err != nil {
			errs = append(errs, fmt.Errorf("list threads: %w", err))
		} else {
			// RemoveWorktree already attempted task.Branch, which a fork thread can name too.
			attemptedBranches := map[string]bool{task.Branch: true}
			for _, th := range threads {
				if th.GitBranch == "" || attemptedBranches[th.GitBranch] {
					continue
				}
				attemptedBranches[th.GitBranch] = true
				if err := h.worktreeMgr.GitRunInProject(task.ProjectID, "branch", "-D", th.GitBranch); err != nil {
					errs = append(errs, fmt.Errorf("delete thread branch %s: %w", th.GitBranch, err))
				}
			}
		}
	}
	// Drop the cached done-task diff snapshot (the FK cascade is a backstop).
	if err := h.store.DeleteTaskDiffSnapshot(taskID); err != nil {
		errs = append(errs, fmt.Errorf("delete diff snapshot: %w", err))
	}
	if err := h.store.DeleteTask(task.ProjectID, taskID); err != nil {
		// The sweeps below belong to a task that exists, so a row that survived keeps its work.
		errs = append(errs, fmt.Errorf("delete task row: %w", err))
		return false, errors.Join(errs...)
	}
	// Clean up stash entries for all branches associated with this task.
	// A task may have stashes on its original branch (task/<taskID>), its current
	// branch (which may be a fork), and thread branches (thread/<threadID>).
	if h.worktreeMgr != nil {
		// Unpin this task's snapshots so git can reclaim their objects. These refs are MIKE's own
		// namespace; the stash sweep below still serves repos written before snapshots were refs.
		if n, err := h.worktreeMgr.DeleteTaskSnapshots(task.ProjectID, taskID); err != nil {
			errs = append(errs, fmt.Errorf("delete snapshots: %w", err))
		} else if n > 0 {
			logging.For(logging.Managers).Infof("task delete: unpinned %d snapshot(s) for %s", n, taskID)
		}
		if err := h.worktreeMgr.DropStashEntriesForTask(task.ProjectID, taskID); err != nil {
			errs = append(errs, fmt.Errorf("drop task stashes: %w", err))
		}
		// Also clean branch-labeled stashes (non-kanban stashes from agent operations).
		var branchesToClean []string
		originalBranch := fmt.Sprintf("task/%s", taskID)
		branchesToClean = append(branchesToClean, originalBranch)
		if task.Branch != "" && task.Branch != originalBranch {
			branchesToClean = append(branchesToClean, task.Branch)
		}
		for _, branch := range branchesToClean {
			if err := h.worktreeMgr.DropStashEntriesForBranch(task.ProjectID, branch); err != nil {
				errs = append(errs, fmt.Errorf("drop stashes for branch %s: %w", branch, err))
			}
		}
	}
	return true, errors.Join(errs...)
}
