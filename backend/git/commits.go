package git

import (
	"fmt"
	"strings"
)

// TaskCommit is one commit in a task's history.
type TaskCommit struct {
	Hash    string `json:"hash"`
	Short   string `json:"short"`
	Subject string `json:"subject"`
	Date    string `json:"date"`
}

// TaskCommitsResult holds the commit at the divergence point and the task's own commits.
type TaskCommitsResult struct {
	BaseCommit *TaskCommit  `json:"base_commit,omitzero"` // commit at the divergence point
	Commits    []TaskCommit `json:"commits"`
}

// taskCommitFormat is the git log format for a task's commit list. It separates the fields with %x1f
// because a commit subject may hold a pipe.
const taskCommitFormat = "--format=%H%x1f%h%x1f%s%x1f%aI"

// parseTaskCommits turns that output into commits, newest first. A line missing any of the four fields is
// dropped rather than half-parsed.
func parseTaskCommits(out string) []TaskCommit {
	commits := []TaskCommit{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x1f", 4)
		if len(parts) != 4 {
			continue
		}
		commits = append(commits, TaskCommit{
			Hash:    parts[0],
			Short:   parts[1],
			Subject: parts[2],
			Date:    parts[3],
		})
	}
	return commits
}

// TaskCommitsIn reads the commit log of the checkout in dir over the range baseRef..headRef, and resolves the
// base commit when baseRef is given. --end-of-options keeps a ref starting with '-' from reading as a flag.
func TaskCommitsIn(dir, baseRef, headRef string) (*TaskCommitsResult, error) {
	if headRef == "" {
		headRef = "HEAD"
	}
	result := &TaskCommitsResult{Commits: []TaskCommit{}}

	// The divergence point is display metadata: an unresolvable baseRef still leaves a commit list worth
	// showing.
	if baseRef != "" {
		if baseOut, err := Run(dir, "log", taskCommitFormat, "-1", "--end-of-options", baseRef); err == nil {
			if base := parseTaskCommits(baseOut); len(base) > 0 {
				result.BaseCommit = &base[0]
			}
		}
	}

	ref := headRef
	if baseRef != "" {
		ref = baseRef + ".." + headRef
	}
	out, err := Run(dir, "log", taskCommitFormat, "--end-of-options", ref)
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}
	result.Commits = parseTaskCommits(out)
	return result, nil
}

// GetTaskCommits returns the commit log of a task's branch. With a baseRef it returns only the commits
// after the divergence from that ref (baseRef..HEAD), plus the commit at baseRef for display.
func (wm *WorktreeManager) GetTaskCommits(taskID, baseRef string) (*TaskCommitsResult, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return nil, err
	}

	return TaskCommitsIn(worktreePath, baseRef, "")
}

// IsHeadAncestor reports whether the worktree's HEAD is an ancestor of, or equal to, descendant.
func (wm *WorktreeManager) IsHeadAncestor(taskID, descendant string) bool {
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return false
	}
	cmd := Command("", "-C", worktreePath, "merge-base", "--is-ancestor", "HEAD", descendant)
	return cmd.Run() == nil
}
