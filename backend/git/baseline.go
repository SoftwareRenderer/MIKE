package git

// The commit a task's work is measured from: which candidate is usable and which is the one.

// baselineUsable reports whether a recorded baseline ref is a meaningful
// diff baseline for the task's branch

import (
	"strings"
)

import (
	"mike/backend/types"
)

func (wm *WorktreeManager) baselineUsable(projectPath, baseline, taskBranch string) bool {
	if baseline == "" {
		return false
	}
	if baseline == taskBranch {
		return false
	}
	if projectPath == "" {
		return true
	}
	out, err := Run(projectPath, "rev-parse", "--verify", "--quiet", baseline+"^{commit}")
	return err == nil && strings.TrimSpace(out) != ""
}

// baselineMoves reports whether a recorded baseline is a ref other work can move, rather than an object id
// that always names the same commit.
func baselineMoves(baseline string) bool {
	return baseline != "" && types.ValidateCommitHash(baseline) != nil
}

// resolveTaskBaseline returns the commit to diff a task against: the one pinned in BaseCommit, else where the
// task's branch left the branch BaseRef names, else where it left the project's origin branch. A task with no
// branch answers its recorded baseline as written. docs/git-operations.md → A task's diff has one baseline.
func (wm *WorktreeManager) resolveTaskBaseline(projectPath, originBranch string, task *types.Task) string {
	baseline := task.BaseRef
	if task.BaseCommit != "" {
		baseline = task.BaseCommit
	}
	if task.Branch == "" {
		return baseline
	}
	// A base_ref is also the merge target, so it stays a branch name, and a name only says where to look. Diffed
	// from its tip, another task's merged work shows as this task's deletions.
	if baselineMoves(baseline) && baseline != task.Branch {
		if fork := wm.DivergenceBase(projectPath, baseline, task.Branch); fork != "" {
			return fork
		}
	}
	if !wm.baselineUsable(projectPath, baseline, task.Branch) {
		return wm.DivergenceBase(projectPath, originBranch, task.Branch)
	}
	return baseline
}
