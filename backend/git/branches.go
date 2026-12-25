package git

import (
	"fmt"
	"strings"

	"mike/backend/types"
	"mike/pkg/logging"
)

// refreshTaskBranch reloads stale copies when the current row connects the names.
func (wm *WorktreeManager) refreshTaskBranch(projectID string, task *types.Task) {
	if wm == nil || wm.store == nil || task == nil {
		return
	}
	_, _, _, _ = wm.store.ReloadTaskBranchCopy(projectID, task.ID, task)
}

// ResolveMainBranch returns the Main thread's branch, recovering owned names when the canonical ref is missing.
func (wm *WorktreeManager) ResolveMainBranch(projectID string, task *types.Task, canonicalBranch string) string {
	if task == nil {
		return canonicalBranch
	}
	wm.refreshTaskBranch(projectID, task)
	if task.Branch != "" && strings.HasPrefix(task.Branch, types.TaskBranchPrefix) {
		canonicalBranch = task.Branch
	}
	if canonicalBranch == "" {
		canonicalBranch = types.TaskBranchPrefix + task.ID
	}
	if wm.branchExistsInProject(projectID, canonicalBranch) {
		_, held, err := wm.store.TaskHoldingBranch(projectID, canonicalBranch, task.ID)
		if err != nil || held {
			return ""
		}
		return canonicalBranch
	}
	// Recover only exact owned names or validated tails that no other task claims.
	for _, base := range types.TaskBranchBases(task) {
		if wm.branchExistsInProject(projectID, base) {
			_, held, err := wm.store.TaskHoldingBranch(projectID, base, task.ID)
			if err != nil {
				return ""
			}
			if !held {
				return base
			}
		}
		if best, ok := wm.newestBranchUnder(projectID, base+"-", task.ID); ok {
			return best
		}
	}
	return canonicalBranch
}

// newestBranchUnder returns the branch under prefix with the newest commit. Several matches mean
// re-created tasks, and the one worked on last is the one that holds the work.
func (wm *WorktreeManager) newestBranchUnder(projectID, prefix, exceptTaskID string) (string, bool) {
	all, err := wm.ListProjectBranches(projectID, prefix)
	if err != nil || len(all) == 0 {
		return "", false
	}
	base := strings.TrimSuffix(prefix, "-")
	best, bestTS := "", int64(-1)
	for _, b := range all {
		if !types.TaskBranchMatchesBase(b, base) {
			continue
		}
		_, held, err := wm.store.TaskHoldingBranch(projectID, b, exceptTaskID)
		if err != nil || held {
			continue
		}
		tsOut, err := wm.GitRunInProjectOutput(projectID, "log", "-1", "--format=%ct", b)
		if err != nil {
			if best == "" {
				best = b
			}
			continue
		}
		var ts int64
		if _, err := fmt.Sscanf(strings.TrimSpace(tsOut), "%d", &ts); err == nil && (best == "" || ts > bestTS) {
			bestTS, best = ts, b
		}
	}
	return best, best != ""
}

// ListProjectBranches lists the branch names in one project that match the prefix.
func (wm *WorktreeManager) ListProjectBranches(projectID, prefix string) ([]string, error) {
	project, err := wm.store.Project(projectID)
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	return wm.listBranchNames(project.Path, prefix)
}

// listBranchNames lists the branches matching the prefix. It uses for-each-ref to avoid the decoration
// ("* " and "+ ") git branch --list writes.
func (wm *WorktreeManager) listBranchNames(dir, prefix string) ([]string, error) {
	// A plain for-each-ref pattern matches only up to a slash boundary, so the glob is needed for a
	// slug prefix to match anything.
	pattern := "refs/heads/" + prefix
	if !strings.HasSuffix(pattern, "*") {
		pattern += "*"
	}
	out, err := Run(dir, "for-each-ref", "--format=%(refname:short)", pattern)
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.SplitSeq(out, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// deleteBranch force-deletes a branch. It uses -D because the task row owning the branch is already deleted.
func (wm *WorktreeManager) deleteBranch(dir, branch string) error {
	out, err := Run(dir, "branch", "-D", branch)
	if err == nil {
		return nil
	}
	logging.For(logging.Worktree).Warnf("deleting branch %s failed: %s", branch, strings.TrimSpace(out))
	return fmt.Errorf("delete branch %s: %s", branch, strings.TrimSpace(out))
}

// branchExistsInProject reports whether the branch exists in a project's repository.
func (wm *WorktreeManager) branchExistsInProject(projectID, branch string) bool {
	_, err := wm.GitRunInProjectOutput(projectID, "rev-parse", "--verify", "--quiet", branch)
	return err == nil
}

// branchExistsInRepo reports whether the branch exists in the repository at repoPath.
func (wm *WorktreeManager) branchExistsInRepo(repoPath, branchName string) bool {
	_, err := Run(repoPath, "rev-parse", "--verify", branchName)
	return err == nil
}

// usableBranchName reports whether the name is safe to pass to git as an argument: not empty, not a
// leading '-', and holding no control character or space.
func usableBranchName(name string) bool {
	if name == "" || name[0] == '-' {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

// gitCurrentBranch returns the current branch name, or an error when it is missing or not usable.
func (wm *WorktreeManager) gitCurrentBranch(dir string) (string, error) {
	out, err := Run(dir, "rev-parse", "--abbrev-ref", "HEAD")
	name := strings.TrimSpace(out)
	if err != nil {
		return "", err
	}
	if !usableBranchName(name) {
		logging.For(logging.Worktree).Warnf("ignoring current branch %q in %s: it cannot be passed back to git as an argument", name, dir)
		return "", fmt.Errorf("current branch %q cannot be passed back to git as an argument", name)
	}
	return name, nil
}

// RenameBranch moves a task's branch from one name to the other, and refuses when the two names are not a
// legal, unclaimed, existing rename:
//
//   - from and to are the same, or either is empty — the rename would be a no-op its caller reports as done;
//   - to is not a ref git accepts (types.ValidateBranchName) or is a whole object id, which git reads as a
//     commit — the same reason CreateWorktree refuses one;
//   - from is not there; recoverMissingBranch() is the answer to that state, not this;
//   - to is already a branch, or another task's row already claims it — or from belongs to another task.
//
// The check and the rename run under the project's worktree lock, the one that also guards a worktree creation
// and a prune, so no other operation can claim the name between them. Renaming a branch its own worktree has
// checked out moves that worktree's HEAD with it. The task rows still name the old branch when this returns:
// the caller moves them, with Store.RenameTaskBranch, under the same lock.
func (wm *WorktreeManager) RenameBranch(projectID, taskID, from, to string) error {
	if from == "" || to == "" {
		return fmt.Errorf("rename a task branch: both names are needed (from %q to %q)", from, to)
	}
	if from == to {
		return fmt.Errorf("rename a task branch: %s already carries that name", from)
	}
	if err := types.ValidateBranchName(to); err != nil {
		return fmt.Errorf("rename a task branch to %q: %w", to, err)
	}
	if hexRe.MatchString(to) {
		return fmt.Errorf("rename a task branch to %q: the name is a whole object id, which git reads as a commit", to)
	}

	project, err := wm.store.Project(projectID)
	if err != nil {
		return fmt.Errorf("get project: %w", err)
	}

	unlockWorktree, locked := wm.tryLockProjectWorktree(projectID, worktreeLockTimeout)
	if !locked {
		return fmt.Errorf("rename %s to %s: another worktree operation is running", from, to)
	}
	defer unlockWorktree()

	if !wm.branchExistsInRepo(project.Path, from) {
		return fmt.Errorf("rename %s: no such branch", from)
	}
	if wm.branchExistsInRepo(project.Path, to) {
		return fmt.Errorf("rename %s to %s: the branch already exists", from, to)
	}
	if holder, held, err := wm.store.TaskHoldingBranch(projectID, to, taskID); err != nil {
		return err
	} else if held {
		return fmt.Errorf("rename %s to %s: task %s holds that branch", from, to, holder)
	}
	if holder, held, err := wm.store.TaskHoldingBranch(projectID, from, taskID); err != nil {
		return err
	} else if held {
		return fmt.Errorf("rename %s to %s: that branch belongs to task %s", from, to, holder)
	}

	if out, err := Run(project.Path, "branch", "-m", from, to); err != nil {
		return fmt.Errorf("rename %s to %s: %s", from, to, gitMessage(out, err))
	}
	logging.For(logging.Worktree).With(logging.TaskID, taskID).Infof("renamed branch %s to %s", from, to)
	return nil
}

// IsMergedInto reports whether taskBranch has been merged into targetBranch.
func (wm *WorktreeManager) IsMergedInto(projectPath, taskBranch, targetBranch string) bool {
	if taskBranch == "" || targetBranch == "" {
		return false
	}
	cmd := Command("", "-C", projectPath, "merge-base", "--is-ancestor", taskBranch, targetBranch)
	return cmd.Run() == nil
}

// DivergenceBase returns the commit at which taskBranch diverged from the project's main branch.
func (wm *WorktreeManager) DivergenceBase(projectPath, mainBranch, taskBranch string) string {
	if projectPath == "" || taskBranch == "" {
		return ""
	}
	if mainBranch == "" {
		var err error
		mainBranch, err = wm.gitCurrentBranch(projectPath)
		if err != nil {
			return ""
		}
	}
	if mainBranch == "HEAD" {
		// Detached HEAD — no main branch exists to measure divergence from.
		return ""
	}
	out, err := Run(projectPath, "merge-base", taskBranch, mainBranch)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}
