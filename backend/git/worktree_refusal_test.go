package git

// What a refused worktree reports: the checkout holding the branch when one does, git's own reason when
// none does, and one automatic recovery — the prune between the two checkouts, which clears only
// registrations whose directory is gone.

import (
	"errors"
	"os"
	"strings"
	"testing"

	"mike/backend/errs"
)

// TestCreateWorktreeNamesTheCheckoutHoldingTheBranch: a live worktree holds someone's work, so it is
// reported, not moved.
func TestCreateWorktreeNamesTheCheckoutHoldingTheBranch(t *testing.T) {
	_, taskID, _, _, wm := setupTestRepo(t)
	const branch = "task/shared-branch"

	held, _, err := wm.CreateWorktree("test-project", taskID, branch, "")
	if err != nil {
		t.Fatalf("create the first worktree: %v", err)
	}

	// A second task row naming the same branch.
	_, _, err = wm.CreateWorktree("test-project", "other-task", branch, "")
	if err == nil {
		t.Fatal("the second task took a branch a live worktree holds")
	}
	var refusal *WorktreeCreateError
	if !errors.As(err, &refusal) {
		t.Fatalf("error is %T (%v), want *WorktreeCreateError", err, err)
	}
	if refusal.holder != held {
		t.Errorf("holder = %q, want the live worktree %q", refusal.holder, held)
	}
	if !errs.IsConflict(err) {
		t.Errorf("a branch the person has to release is not a conflict: %v", err)
	}
	if msg := errs.Message(err); !strings.Contains(msg, held) {
		t.Errorf("the sentence the person reads does not name the checkout to release: %q", msg)
	}
}

// TestCreateWorktreePrunesARegistrationWhoseDirectoryIsGone: the worktrees volume was replaced under a
// repository that survived it, so the branch is held on paper only and the start recovers.
func TestCreateWorktreePrunesARegistrationWhoseDirectoryIsGone(t *testing.T) {
	repoDir, taskID, _, _, wm := setupTestRepo(t)
	const branch = "task/gone-dir"

	orphan, _, err := wm.CreateWorktree("test-project", taskID, branch, "")
	if err != nil {
		t.Fatalf("create the worktree to orphan: %v", err)
	}
	if err := os.RemoveAll(orphan); err != nil {
		t.Fatalf("remove the directory: %v", err)
	}
	if got := WorktreeHolder(repoDir, branch); got != orphan {
		t.Fatalf("test premise: the dead registration must still claim the branch, holder = %q", got)
	}

	path, _, err := wm.CreateWorktree("test-project", "next-task", branch, "")
	if err != nil {
		t.Fatalf("a registration whose directory is gone stopped the start: %v", err)
	}
	if out := runGit(t, path, "rev-parse", "--abbrev-ref", "HEAD"); strings.TrimSpace(out) != branch {
		t.Errorf("the recovered worktree stands on %q, want the task's branch %q", strings.TrimSpace(out), branch)
	}
}

// TestCreateWorktreeReportsWhatGitRefused: a refusal with no holder to name still carries the reason.
func TestCreateWorktreeReportsWhatGitRefused(t *testing.T) {
	repoDir, taskID, _, _, wm := setupTestRepo(t)

	// A name `rev-parse --verify` accepts and a checkout refuses: a tag on a tree object.
	runGit(t, repoDir, "tag", "task/blobbed", "HEAD^{tree}")

	_, _, err := wm.CreateWorktree("test-project", taskID, "task/blobbed", "")
	if err == nil {
		t.Fatal("a branch name that is a tree object checked out")
	}
	var refusal *WorktreeCreateError
	if !errors.As(err, &refusal) {
		t.Fatalf("error is %T (%v), want *WorktreeCreateError", err, err)
	}
	if refusal.reason == "" || refusal.reason == "exit status 128" {
		t.Errorf("the refusal carries no git reason: %q", refusal.reason)
	}
	if !strings.Contains(errs.Message(err), refusal.reason) {
		t.Errorf("the person reads %q, which does not carry git's reason %q", errs.Message(err), refusal.reason)
	}
}
