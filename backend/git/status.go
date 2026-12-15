package git

// The worktree's status: what git reports changed, and the paths read out of it.

// GitStatus returns the `git status --porcelain` output of a task's worktree.

import (
	"fmt"
	"strings"
)

func (wm *WorktreeManager) GitStatus(taskID string) (string, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return "", err
	}

	out, err := Run(worktreePath, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	return out, nil
}

// ParseStatusPaths reads `git status --porcelain` (v1) output into workspace-relative paths: two status
// columns, a space, then the path — "R  old -> new" for a rename, whose destination is the file that
// exists, quoted when it holds unusual characters. An untracked directory ("?? dir/") comes back
// unexpanded; use walkUntrackedEntries for the files inside it.
func ParseStatusPaths(out string) []string {
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		path := strings.TrimSpace(line[2:])
		if _, dest, found := strings.Cut(path, " -> "); found {
			path = dest // a rename is about its destination
		}
		path = strings.Trim(strings.ReplaceAll(path, "\\", "/"), `"`)
		if path != "" {
			files = append(files, path)
		}
	}
	return files
}
