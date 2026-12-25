package git

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/logging"
)

// threadBranchNamespace is the namespace fork branches live under.
const threadBranchNamespace = "thread/"

func setOf(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

// liveBranchAndThreadRefs returns the branch and thread references GC must preserve. Both rows that carry a
// branch are read: tasks.branch, and a thread's git_branch, which still names a task's Main branch after a
// fork takes the active slot.
func (wm *WorktreeManager) liveBranchAndThreadRefs() (branches, threads map[string]bool) {
	activeBranches, err := wm.store.AllTaskBranches()
	if err != nil {
		logging.For(logging.Worktree).Warnf("error getting task branches: %v", err)
	}
	threadBranches, err := wm.store.AllThreadBranches()
	if err != nil {
		logging.For(logging.Worktree).Warnf("error getting thread branches: %v", err)
	}
	branches = setOf(append(activeBranches, threadBranches...))

	activeThreadIDs, err := wm.store.AllThreadIDs()
	if err != nil {
		logging.For(logging.Worktree).Warnf("error getting thread IDs: %v", err)
	}
	threads = setOf(activeThreadIDs)
	return branches, threads
}

// GarbageCollect removes worktree directories with no matching task in the database.
func (wm *WorktreeManager) GarbageCollect(dryRun bool) (int, error) {
	worktreesDir := wm.worktreesRoot()

	if _, err := os.Stat(worktreesDir); os.IsNotExist(err) {
		return 0, nil
	}

	activeTaskIDs, err := wm.store.AllTaskIDs()
	if err != nil {
		return 0, fmt.Errorf("get task IDs: %w", err)
	}
	activeSet := setOf(activeTaskIDs)
	activeBranchSet, activeThreadSet := wm.liveBranchAndThreadRefs()

	projects, err := wm.store.ListProjects()
	if err != nil {
		logging.For(logging.Worktree).Warnf("error listing projects: %v", err)
		return 0, nil
	}

	removed := 0
	projectSet := make(map[string]bool, len(projects))
	for _, p := range projects {
		projectSet[p.ID] = true
	}

	if entries, err := os.ReadDir(worktreesDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || entry.Name()[0] == '.' {
				continue
			}
			projectID := entry.Name()
			if !projectSet[projectID] {
				continue
			}
			projectDir := filepath.Join(worktreesDir, projectID)
			taskEntries, err := os.ReadDir(projectDir)
			if err != nil {
				continue
			}
			for _, taskEntry := range taskEntries {
				if !taskEntry.IsDir() || taskEntry.Name()[0] == '.' {
					continue
				}
				taskName := taskEntry.Name()
				if !activeSet[taskName] {
					orphanPath := filepath.Join(projectDir, taskName)
					if dryRun {
						logging.For(logging.Worktree).Infof("would remove orphaned worktree: %s", orphanPath)
						removed++
					} else {
						logging.For(logging.Worktree).Infof("removing orphaned worktree: %s", orphanPath)
						if err := os.RemoveAll(orphanPath); err != nil {
							logging.For(logging.Worktree).Warnf("error removing %s: %v", orphanPath, err)
						} else {
							removed++
						}
					}
				}
			}
		}
	}

	for _, p := range projects {
		// The same lock CreateWorktree takes: prune rewrites the repository's .git/worktrees/ registry
		// while add writes into it. It is released after the prune, not held across the sweep.
		if unlockWorktree, locked := wm.tryLockProjectWorktree(p.ID, worktreeLockTimeout); locked {
			wm.gitRun(p.Path, "worktree", "prune")
			// The same sweep for every submodule store's own registry, under the same lock for the same
			// reason.
			PruneSubmoduleWorktrees(p.Path)
			unlockWorktree()
		} else {
			// Branch GC is skipped with it: this project is busy, and the next GC round covers it.
			logging.For(logging.Worktree).Infof("skipping project %s this round: a worktree operation holds the lock", p.Name)
			continue
		}
		keepNames := taskBranchKeepSet(wm.store, p.ID)
		branches, err := wm.listBranchNames(p.Path, types.TaskBranchPrefix)
		if err != nil {
			continue
		}
		for _, branch := range branches {
			taskID := strings.TrimPrefix(branch, types.TaskBranchPrefix)
			if !activeSet[taskID] && !activeBranchSet[branch] && !taskBranchKept(branch, keepNames) {
				if dryRun {
					logging.For(logging.Worktree).Infof("would delete orphaned branch %s in project %s", branch, p.Name)
				} else {
					logging.For(logging.Worktree).Infof("deleting orphaned branch %s in project %s", branch, p.Name)
					wm.deleteBranch(p.Path, branch)
				}
			}
		}
		threadBranches, err := wm.listBranchNames(p.Path, threadBranchNamespace)
		if err != nil {
			continue
		}
		for _, branch := range threadBranches {
			threadID := strings.TrimPrefix(branch, threadBranchNamespace)
			if !activeThreadSet[threadID] {
				if dryRun {
					logging.For(logging.Worktree).Infof("would delete orphaned thread branch %s in project %s", branch, p.Name)
				} else {
					logging.For(logging.Worktree).Infof("deleting orphaned thread branch %s in project %s", branch, p.Name)
					wm.deleteBranch(p.Path, branch)
				}
			}
		}
	}

	// Drop the MIKE-labelled stashes whose task ID is no longer in the active set. The match is by label; the
	// drop uses the positional ref from this listing under the stash lock, so the loop runs in reverse.
	for _, p := range projects {
		entries, err := wm.listStashEntries(p.Path)
		if err != nil {
			continue
		}
		var dropRefs []StashEntry
		for _, e := range entries {
			if !hasKanbanLabel(e.Subject) {
				continue
			}
			belongsToActiveTask := false
			for taskID := range activeSet {
				if matchKanbanTaskID(e.Subject, taskID) {
					belongsToActiveTask = true
					break
				}
			}
			if !belongsToActiveTask {
				dropRefs = append(dropRefs, e)
			}
		}
		unlockStash := wm.LockProjectStash(p.ID)
		for i := len(dropRefs) - 1; i >= 0; i-- {
			e := dropRefs[i]
			if dryRun {
				logging.For(logging.Worktree).Infof("would drop stale stash entry %s in project %s", e.Hash[:8], p.Name)
			} else {
				logging.For(logging.Worktree).Infof("dropping stale stash entry %s in project %s", e.Hash[:8], p.Name)
				_ = wm.gitRun(p.Path, "stash", "drop", e.Ref)
			}
		}
		unlockStash()
	}

	if dryRun {
		logging.For(logging.Worktree).Infof("dry-run complete: %d orphaned worktrees would be removed", removed)
	} else {
		logging.For(logging.Worktree).Infof("complete: %d orphaned worktrees removed", removed)
	}

	return removed, nil
}

// PruneOrphanedBranches deletes orphaned task/* and thread/* branches from a project.
func (wm *WorktreeManager) PruneOrphanedBranches(projectID string) int {
	project, err := wm.store.Project(projectID)
	if err != nil {
		logging.For(logging.Worktree).Warnf("error getting project %s: %v", projectID, err)
		return 0
	}

	activeTaskIDs, err := wm.store.AllTaskIDs()
	if err != nil {
		logging.For(logging.Worktree).Warnf("error getting task IDs: %v", err)
		return 0
	}
	activeTaskSet := setOf(activeTaskIDs)
	activeBranchSet, activeThreadSet := wm.liveBranchAndThreadRefs()
	keepNames := taskBranchKeepSet(wm.store, projectID)

	// Prune before listing: a branch a registration still holds is one git refuses to delete
	// (RemoveWorktree). The prune takes the lock CreateWorktree takes, as in GarbageCollect.
	unlockWorktree, locked := wm.tryLockProjectWorktree(projectID, worktreeLockTimeout)
	if !locked {
		logging.For(logging.Worktree).Infof("skipping branch sweep for project %s: a worktree operation holds the lock", project.Name)
		return 0
	}
	_ = wm.gitRun(project.Path, "worktree", "prune")
	unlockWorktree()

	removed := 0

	if branches, err := wm.listBranchNames(project.Path, types.TaskBranchPrefix); err == nil {
		for _, branch := range branches {
			taskID := strings.TrimPrefix(branch, types.TaskBranchPrefix)
			if !activeTaskSet[taskID] && !activeBranchSet[branch] && !taskBranchKept(branch, keepNames) {
				logging.For(logging.Worktree).Infof("deleting orphaned branch %s in project %s", branch, project.Name)
				if wm.deleteBranch(project.Path, branch) == nil {
					removed++
				}
			}
		}
	}

	if threadBranches, err := wm.listBranchNames(project.Path, threadBranchNamespace); err == nil {
		for _, branch := range threadBranches {
			threadID := strings.TrimPrefix(branch, threadBranchNamespace)
			if !activeThreadSet[threadID] {
				logging.For(logging.Worktree).Infof("deleting orphaned thread branch %s in project %s", branch, project.Name)
				if wm.deleteBranch(project.Path, branch) == nil {
					removed++
				}
			}
		}
	}

	if removed > 0 {
		logging.For(logging.Worktree).Infof("project %s: removed %d orphaned branches", project.Name, removed)
	}

	return removed
}

// taskBranchKeepSet returns live task branch names for exact and collision-tail matching.
// GC must use exact names and validated collision tails, not an ambiguous slug parse.
func taskBranchKeepSet(store *store.Store, projectID string) map[string]bool {
	set := make(map[string]bool)
	tasks, err := store.TasksByProject(projectID)
	if err != nil {
		return set
	}
	for i := range tasks {
		for _, name := range []string{
			tasks[i].Branch,
			types.TaskBranchPrefix + tasks[i].ID,
			types.TaskBranchPrefix + tasks[i].BranchName,
			types.TaskBranchPrefix + types.SlugifyBranchName(tasks[i].Title),
		} {
			if !strings.HasPrefix(name, types.TaskBranchPrefix) || name == types.TaskBranchPrefix {
				continue
			}
			set[name] = true
		}
	}
	return set
}

func taskBranchKept(branch string, names map[string]bool) bool {
	for name := range names {
		if branch == name {
			return true
		}
		prefix := name + "-"
		if !strings.HasPrefix(branch, prefix) {
			continue
		}
		if types.IsValidTaskBranchTail(strings.TrimPrefix(branch, prefix)) {
			return true
		}
	}
	return false
}
