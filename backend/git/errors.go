package git

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// ErrWorktreeNotFound says a task's worktree is missing. Callers classify it with errors.Is.
var ErrWorktreeNotFound = errors.New("worktree not found")

// ErrNothingToStash says PushStash() found no change to stash. Callers classify it with errors.Is.
var ErrNothingToStash = errors.New("stash push created no entry")

// RestoreConflictError is a failed stash apply that left unmerged paths. The work remains on the stack and in
// the working tree with conflict markers. Callers classify it with errors.As.
type RestoreConflictError struct {
	Hash  string
	Paths []string
	// GitMessage is git's reason for the failed apply.
	GitMessage string
}

func (e *RestoreConflictError) Error() string {
	return fmt.Sprintf("stash apply %s left %d unmerged file(s) (%s); the entry is still on the stack: %s",
		shortHash(e.Hash), len(e.Paths), strings.Join(e.Paths, ", "), e.GitMessage)
}

// PushConflictError is a stash push refused because the directory already holds unmerged paths: nothing was
// parked, so the bracketed work must not run. Callers classify it with errors.As.
type PushConflictError struct {
	// Paths are the files the index holds unmerged.
	Paths []string
}

func (e *PushConflictError) Error() string {
	return fmt.Sprintf("cannot park the working copy: %d file(s) are already conflicted (%s)",
		len(e.Paths), strings.Join(e.Paths, ", "))
}

// RestoreRefusedError is a stash apply git refused without leaving unmerged paths: the entry stays on the
// stack, so the parked work is neither lost nor back in the tree. Callers classify it with errors.As.
type RestoreRefusedError struct {
	Hash string
	// GitMessage is the reason for the refused apply.
	GitMessage string
}

func (e *RestoreRefusedError) Error() string {
	return fmt.Sprintf("stash apply %s was refused; the entry is still on the stack: %s",
		shortHash(e.Hash), e.GitMessage)
}

// gitMessage returns git's failure message on one line, falling back to the exit status.
func gitMessage(out string, err error) string {
	msg := strings.Join(strings.Fields(strings.TrimSpace(out)), " ")
	if msg == "" {
		if err != nil {
			return err.Error()
		}
		return "unknown error"
	}
	return msg
}

// GitExitCode returns the exit code of the git subprocess. An exit code of 128 often means a repository-level
// failure, such as a bad revision.
func GitExitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

// shortHash renders a commit hash for a log line or an error message.
func shortHash(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[:8]
}
