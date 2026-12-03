package git

import (
	"fmt"
	"strings"

	"mike/backend/types"
	"mike/pkg/logging"
)

// ResolveMainBranch returns the branch a task's Main thread uses. When the canonical branch is missing it
// recovers a slug-named branch (task/<slug>-<random6>) and otherwise names the canonical branch.
func (wm *WorktreeManager) ResolveMainBranch(projectID, taskID, title, canonicalBranch string) string {
	if canonicalBranch == "" {
		canonicalBranch = types.TaskBranchPrefix + taskID
	}
	if wm.branchExistsInProject(projectID, canonicalBranch) {
		return canonicalBranch
	}
	slug := types.SlugifyBranchName(title)
	if slug == "" {
		return canonicalBranch
	}
	prefix := types.TaskBranchPrefix + slug + "-"
	all, err := wm.ListProjectBranches(projectID, prefix)
	if err != nil {
		return canonicalBranch
	}
	var matches []string
	for _, b := range all {
		if b != canonicalBranch {
			matches = append(matches, b)
		}
	}
	if len(matches) == 0 {
		return canonicalBranch
	}
	// Several slug matches mean re-created tasks; the branch with the newest commit wins.
	best := matches[0]
	var bestTS int64 = -1
	for _, b := range matches {
		tsOut, err := wm.GitRunInProjectOutput(projectID, "log", "-1", "--format=%ct", b)
		if err != nil {
			continue
		}
		var ts int64
		if _, err := fmt.Sscanf(strings.TrimSpace(tsOut), "%d", &ts); err == nil && ts > bestTS {
			bestTS = ts
			best = b
		}
	}
	return best
}

// ListProjectBranches lists the branch names in one project that match the prefix.
func (wm *WorktreeManager) ListProjectBranches(projectID, prefix string) ([]string, error) {
	project, err := wm.store.GetProject(projectID)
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
