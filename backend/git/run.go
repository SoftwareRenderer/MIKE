package git

// Running git in a directory MIKE owns: the worktree of a task, the project's checkout, a
// bare directory, a git dir — each one a pinned mode of the same execution fence.

import (
	"fmt"
	"path/filepath"
)

func (wm *WorktreeManager) gitRun(dir string, args ...string) error {
	_, err := wm.gitRunInGitDir(dir, args...)
	return err
}

// gitRunInGitDir runs git against dir's own gitdir and returns what git printed, because git writes
// its reason for refusing to stderr and an exit code alone tells the user nothing. GIT_DIR goes in as
// an Env extra rather than an assignment to cmd.Env, which would replace the allowlisted environment.
func (wm *WorktreeManager) gitRunInGitDir(dir string, args ...string) (string, error) {
	cmd := Command(dir, args...)
	cmd.Env = Env("GIT_DIR=" + filepath.Join(dir, ".git"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// GitRunInWorktree runs a git command in the task's worktree directory.
func (wm *WorktreeManager) GitRunInWorktree(taskID string, args ...string) error {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return err
	}
	return wm.gitRun(worktreePath, args...)
}

// GitRunInWorktreeOutput runs a git command in the task's worktree directory and returns its output.
func (wm *WorktreeManager) GitRunInWorktreeOutput(taskID string, args ...string) (string, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return "", err
	}
	return Run(worktreePath, args...)
}

// GitRunInWorktreeOutputAs is GitRunInWorktreeOutput() for a command that creates a commit: it carries
// the project's own identity rather than whatever this process inherited.
func (wm *WorktreeManager) GitRunInWorktreeOutputAs(taskID string, id Identity, args ...string) (string, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return "", err
	}
	return RunWithIdentity(worktreePath, id, args...)
}

// GitRunInProject runs a git command in the project's main directory.
func (wm *WorktreeManager) GitRunInProject(projectID string, args ...string) error {
	project, err := wm.store.GetProject(projectID)
	if err != nil {
		return fmt.Errorf("get project: %w", err)
	}
	return wm.gitRun(project.Path, args...)
}

// GitRunInProjectOutput runs a git command in the project's main directory and returns its output.
func (wm *WorktreeManager) GitRunInProjectOutput(projectID string, args ...string) (string, error) {
	project, err := wm.store.GetProject(projectID)
	if err != nil {
		return "", fmt.Errorf("get project: %w", err)
	}
	return Run(project.Path, args...)
}

// GitRunInDir runs a git command in the given directory.
func (wm *WorktreeManager) GitRunInDir(dir string, args ...string) error {
	return wm.gitRun(dir, args...)
}

// GitRunInDirOutput runs a git command in the given directory and returns its output.
func (wm *WorktreeManager) GitRunInDirOutput(dir string, args ...string) (string, error) {
	return Run(dir, args...)
}
