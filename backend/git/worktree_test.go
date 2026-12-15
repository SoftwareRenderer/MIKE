package git

import (
	"strings"
	"testing"
)

// TestCreateWorktree_BothPathsReturnBranchName has both the fresh-creation and the early-return (worktree
// exists) path return a branch name, not a commit SHA, so BaseRef is always a usable merge target.
func TestCreateWorktree_BothPathsReturnBranchName(t *testing.T) {
	_, taskID, _, _, wm := setupTestRepo(t)

	branchName := "task/" + taskID
	_, baseRefFresh, err := wm.CreateWorktree("test-project", taskID, branchName, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	if len(baseRefFresh) == 40 {
		t.Errorf("fresh CreateWorktree returned a 40-char SHA %q, expected branch name", baseRefFresh)
	}
	if baseRefFresh == "" {
		t.Error("fresh CreateWorktree returned empty baseRef")
	}

	// Call CreateWorktree again — worktree already exists, hits early return
	_, baseRefEarly, err := wm.CreateWorktree("test-project", taskID, branchName, "")
	if err != nil {
		t.Fatalf("create worktree (early return): %v", err)
	}
	if len(baseRefEarly) == 40 {
		t.Errorf("early return returned a 40-char SHA %q, expected branch name", baseRefEarly)
	}
	if baseRefEarly == "" {
		t.Error("early return returned empty baseRef")
	}

	if baseRefFresh != baseRefEarly {
		t.Errorf("inconsistent baseRef: fresh=%q, early=%q", baseRefFresh, baseRefEarly)
	}
	t.Logf("fresh baseRef=%q, early return baseRef=%q (both branch names)", baseRefFresh, baseRefEarly)
}

// A branch name that is empty or 40 hex reaches one guard in CreateWorktree, which names the worktree's
// branch task/<taskID>. The hex shape is the one that hurts: git reads such a branch as the commit itself.
func TestCreateWorktree_GeneratesBranchNameForAnUnusableRef(t *testing.T) {
	for _, branchName := range []string{"", "abcdef1234567890abcdef1234567890abcdef12"} {
		_, taskID, _, _, wm := setupTestRepo(t)

		wtPath, _, err := wm.CreateWorktree("test-project", taskID, branchName, "")
		if err != nil {
			t.Fatalf("branchName %q: unexpected error: %v", branchName, err)
		}

		currentBranch, _ := Run(wtPath, "rev-parse", "--abbrev-ref", "HEAD")
		currentBranch = strings.TrimSpace(currentBranch)
		if currentBranch != "task/"+taskID {
			t.Errorf("branchName %q: HEAD is on %q, want 'task/%s'", branchName, currentBranch, taskID)
		}
	}
}
