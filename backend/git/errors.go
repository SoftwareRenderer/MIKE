package git

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"mike/backend/errs"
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

// gitNamesNothingMarkers are git's own wordings for a name that resolves to no object. Each is measured
// against the git this repo runs with: `rev-parse --verify` on a gone branch says "Needed a single
// revision", an object-shaped name it cannot resolve says "not a valid object name", and a log or diff
// handed a gone branch says the name is an ambiguous argument. Anything git prints besides these — an
// unreadable repository, dubious ownership, a lock it could not take — is a refusal, not an absent ref.
var gitNamesNothingMarkers = []string{
	"needed a single revision",
	"not a valid object name",
	"ambiguous argument",
	"unknown revision",
}

// matchesMarkers reports whether git's output carries one of the wordings in markers, case-insensitively.
// Each marker list above holds only wordings measured against the git this repo runs with.
func matchesMarkers(out string, markers []string) bool {
	lowered := strings.ToLower(out)
	for _, marker := range markers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// GitNamesNothing reports whether git's failure output says the name it was handed resolves to nothing.
// A caller deciding between "this branch is gone" and "git would not read this repository" asks this
// first: read as a missing branch, a refusal skips the work and reports success, so the task is marked
// done holding nothing on the target branch.
func GitNamesNothing(out string) bool {
	return matchesMarkers(out, gitNamesNothingMarkers)
}

// gitHeldByWorktreeMarkers are git's wordings for a branch another checkout holds. Measured: git 2.43
// says "already used by worktree at", earlier git said "already checked out at". A wording neither
// marker matches loses only the holder name — git's own reason is still reported.
var gitHeldByWorktreeMarkers = []string{
	"already checked out",
	"used by worktree",
}

// gitSaysHeldByWorktree reports whether git refused because the branch stands in another checkout —
// the one refusal shape that has a holder to look up.
func gitSaysHeldByWorktree(out string) bool {
	return matchesMarkers(out, gitHeldByWorktreeMarkers)
}

// gitNoSuchRefMarkers are git's wordings for a name the remote does not have, measured on git 2.43. A remote
// that does not answer says something else, and the two mean different things.
var gitNoSuchRefMarkers = []string{
	"couldn't find remote ref",
	"no such ref was fetched",
}

// GitSaysNoSuchRef reports whether git refused a fetch because the remote holds no such branch, rather than
// failing to answer at all.
func GitSaysNoSuchRef(out string) bool {
	return matchesMarkers(out, gitNoSuchRefMarkers)
}

// WorktreeCreateError is a task's worktree, or the branch that goes on it, that git would not make. It
// carries the sentence the person reads and the classification the transport answers with — a held
// branch is a conflict naming the holder, anything else is MIKE's fault. Callers classify with
// errors.As.
type WorktreeCreateError struct {
	// reason is what git printed, collapsed onto one line.
	reason string
	// holder is the checkout that has the branch; "" when no registration names one.
	holder string
	// classified holds the wording, so Error and the transport read one sentence.
	classified error
}

// newWorktreeCreateError words the refusal: `operation` names the step, `out` is what git printed and
// `err` the subprocess failure the log keeps.
func newWorktreeCreateError(repoPath, operation, branch, out string, err error) *WorktreeCreateError {
	e := &WorktreeCreateError{reason: gitMessage(out, err)}
	if gitSaysHeldByWorktree(out) {
		e.holder = WorktreeHolder(repoPath, branch)
	}
	if e.holder != "" {
		e.classified = errs.Conflict(fmt.Sprintf("%s: branch %s is checked out at %s — that checkout has to be released first", operation, branch, e.holder))
	} else {
		e.classified = errs.OperationNaming(operation, e.reason, err)
	}
	return e
}

func (e *WorktreeCreateError) Error() string { return e.classified.Error() }

// Unwrap hands the chain to the classification, so errs.IsConflict, errs.Message and errs.Cause reach
// this error's answer through any wrapping above it.
func (e *WorktreeCreateError) Unwrap() error { return e.classified }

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
