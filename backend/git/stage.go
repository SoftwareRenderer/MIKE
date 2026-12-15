package git

// Staging the indexed files a commit takes, and leaving what a conflict still owns unstaged.

// StageIndexedFiles refreshes the index entries of the staged files from the working tree, so an edit
// made after staging lands in the next commit instead of being dropped. A never-staged file is left
// alone, and a failure is logged rather than blocking the commit.
//
// An unmerged path is skipped: `git add` is how git is told a conflict is resolved. The paths it left
// alone are returned, so the caller can refuse the commit.

import (
	"strings"
)

import (
	"mike/pkg/logging"
)

func (wm *WorktreeManager) StageIndexedFiles(taskID string) []string {
	out, err := wm.GitRunInWorktreeOutput(taskID, "diff", "--staged", "--name-only", "-z", "HEAD")
	if err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("failed to list staged files: %v", err)
		return nil
	}
	unmerged, err := wm.GitRunInWorktreeOutput(taskID, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("failed to list unmerged files: %v", err)
		return nil
	}
	skip := map[string]bool{}
	var unmergedList []string
	for _, p := range strings.Split(unmerged, "\x00") {
		if p != "" {
			skip[p] = true
			unmergedList = append(unmergedList, p)
		}
	}
	// git separates the names with NUL, so the final token after the trailing NUL is empty.
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" || skip[p] {
			continue
		}
		paths = append(paths, p)
	}
	if len(unmergedList) > 0 {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("left %d unmerged file(s) unstaged: %s", len(unmergedList), strings.Join(unmergedList, ", "))
	}
	if len(paths) == 0 {
		return unmergedList
	}
	args := append([]string{"add", "--"}, paths...)
	if err := wm.GitRunInWorktree(taskID, args...); err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("failed to re-stage %d file(s): %v", len(paths), err)
	}
	return unmergedList
}
