package git

// The repository's own local ignore file, .git/info/exclude: where it lives and how a MIKE-owned
// pattern is added to it once.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"mike/backend/fsutil"
	"mike/backend/types"
	"mike/pkg/logging"
)

// ensureWorktreesExcluded keeps the worktrees directory out of git status when it sits inside the project.
func (wm *WorktreeManager) ensureWorktreesExcluded(project *types.Project, worktreesDir string) {
	cleanRoot := filepath.Clean(project.Path)
	rel, err := filepath.Rel(cleanRoot, filepath.Clean(worktreesDir))
	if err != nil || !fsutil.RelBelowRoot(rel) {
		return
	}

	entry := strings.NewReplacer(`*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(rel) + string(filepath.Separator)
	if err := EnsureExcluded(cleanRoot, entry, "# kanban worktrees (kept out of project status)"); err != nil {
		logging.For(logging.Worktree).With(logging.ProjectID, project.ID).Warnf("failed to exclude the worktrees dir: %v", err)
	}
}

// EnsureExcluded appends a pattern once to the repository's local .git/info/exclude. That file lives in the
// common git dir, so a pattern written under a linked worktree's own gitdir is a silent no-op.
func EnsureExcluded(projectRoot, pattern, header string) error {
	excludePath, err := repoExcludeFile(projectRoot)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(excludePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", excludePath, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == pattern {
			return nil
		}
	}

	infoDir := filepath.Dir(excludePath)
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", infoDir, err)
	}
	f, err := os.OpenFile(excludePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open %s: %w", excludePath, err)
	}
	defer f.Close()
	if _, err := f.WriteString("\n" + header + "\n" + pattern + "\n"); err != nil {
		return fmt.Errorf("write %s: %w", excludePath, err)
	}
	return nil
}

// repoExcludeFile locates the repository's local exclude file, which lives in the common git dir.
func repoExcludeFile(projectRoot string) (string, error) {
	common, err := CommonGitDir(projectRoot)
	if err != nil {
		return "", err
	}
	return filepath.Join(common, "info", "exclude"), nil
}
