package git

// A task's branch is renamed, never recreated, so the commit its work sits on survives the name change. These
// tests hold both halves: the commit survives, and every wrong pair of names is refused before git is asked.

import (
	"strings"
	"testing"
)

// namedTaskFixture is a project, one task row holding branch, and that branch checked out in the task's
// worktree with one commit of its own — the work a rename must carry across.
func namedTaskFixture(t *testing.T, taskID, branch string) *gitFixture {
	t.Helper()
	f := newGitFixture(t, fixtureSpec{projectID: "proj-1", taskID: taskID, taskBranch: branch})
	if _, _, made, err := f.Manager.CreateTaskWorktree(f.ProjectID, taskID, branch, ""); err != nil {
		t.Fatalf("create %s's worktree: %v", taskID, err)
	} else if made != branch {
		t.Fatalf("the task got %q, want its own %q", made, branch)
	}
	wtPath, err := f.Manager.WorktreePath(taskID)
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	commitOn(t, wtPath, "work.txt", "the task's own commit\n")
	return f
}

func TestPruneOrphanedBranchesFollowsRename(t *testing.T) {
	repoDir, taskID, s, _, wm := setupTestRepo(t)
	const from, to = "task/old-name", "task/new-name"
	if err := s.SetTaskBranch(taskID, "test-project", from); err != nil {
		t.Fatalf("set old branch: %v", err)
	}
	runGit(t, repoDir, "branch", from)
	if err := wm.RenameBranch("test-project", taskID, from, to); err != nil {
		t.Fatalf("rename branch: %v", err)
	}
	if moved, err := s.RenameTaskBranch("test-project", taskID, from, to); err != nil || !moved {
		t.Fatalf("reconcile rename = (%v, %v)", moved, err)
	}

	if removed := wm.PruneOrphanedBranches("test-project"); removed != 0 {
		t.Fatalf("live renamed branch was pruned; removed %d branches", removed)
	}
	if !wm.branchExistsInRepo(repoDir, to) {
		t.Fatal("the live task's renamed branch is missing")
	}

	if err := s.DeleteTask("test-project", taskID); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	if removed := wm.PruneOrphanedBranches("test-project"); removed != 1 {
		t.Fatalf("deleted task's renamed branch was not pruned; removed %d branches", removed)
	}
	if wm.branchExistsInRepo(repoDir, to) {
		t.Fatal("the deleted task's renamed branch still exists")
	}
}

func TestRenameBranchMovesTheNameAndKeepsTheWork(t *testing.T) {
	const from, to = "task/fix-login-bug", "task/login-page-css"
	f := namedTaskFixture(t, "task-a", from)
	before := tip(t, f.RepoDir, from)

	if err := f.Manager.RenameBranch(f.ProjectID, "task-a", from, to); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if got := tip(t, f.RepoDir, to); got != before {
		t.Errorf("%s holds %.12s, want the same commit %.12s the branch had under its old name", to, got, before)
	}
	for _, branch := range getBranches(t, f.RepoDir) {
		if branch == from {
			t.Errorf("%s still exists next to %s — a task would find two branches for one row", from, to)
		}
	}
	wtPath, err := f.Manager.WorktreePath("task-a")
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	if got := strings.TrimSpace(runGit(t, wtPath, "rev-parse", "--abbrev-ref", "HEAD")); got != to {
		t.Errorf("the worktree stands on %q after the rename, want %q", got, to)
	}
	if got := strings.TrimSpace(runGit(t, wtPath, "status", "--porcelain")); got != "" {
		t.Errorf("the renamed worktree reports uncommitted state:\n%s", got)
	}
}

// TestRenameBranchRefuses covers each wrong pair of names, and checks that a refusal moved nothing.
func TestRenameBranchRefuses(t *testing.T) {
	const hexID = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct {
		name        string
		from, to    string
		otherHolder string // another task row to plant, holding this branch
		want        string // a fragment of the refusal
	}{
		{name: "the same name twice", from: "task/fix-login-bug", to: "task/fix-login-bug", want: "already carries"},
		{name: "no name at all", from: "task/fix-login-bug", to: "", want: "both names are needed"},
		{name: "nothing to rename from", from: "", to: "task/login-page-css", want: "both names are needed"},
		{name: "a name git would refuse", from: "task/fix-login-bug", to: "task/login page", want: "invalid character"},
		{name: "a name that reads as an option", from: "task/fix-login-bug", to: "-task/login", want: "must not start with a hyphen"},
		{name: "a name holding a range", from: "task/fix-login-bug", to: "task/a..b", want: ".."},
		{name: "a name that is a whole object id", from: "task/fix-login-bug", to: hexID, want: "object id"},
		{name: "the source is already gone", from: "task/never-existed", to: "task/login-page-css", want: "no such branch"},
		{name: "the target already exists", from: "task/fix-login-bug", to: "task/other", want: "already exists"},
		{name: "another task's row claims the target", from: "task/fix-login-bug", to: "task/claimed-by-another", otherHolder: "task/claimed-by-another", want: "holds that branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGitFixture(t, fixtureSpec{projectID: "proj-1", taskID: "task-a", taskBranch: "task/fix-login-bug"})
			// The fixture writes the row; git has to be told the branch exists too.
			runGit(t, f.RepoDir, "branch", "task/fix-login-bug", "HEAD")
			runGit(t, f.RepoDir, "branch", "task/other", "HEAD")
			if tc.otherHolder != "" {
				addTaskRow(t, f, "task-b", tc.otherHolder)
			}

			err := f.Manager.RenameBranch(f.ProjectID, "task-a", tc.from, tc.to)
			if err == nil {
				t.Fatalf("rename %q → %q was accepted, want a refusal", tc.from, tc.to)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refusal = %q, want it to say %q", err.Error(), tc.want)
			}
			if got := tip(t, f.RepoDir, "task/fix-login-bug"); got == "" {
				t.Error("the task's own branch is gone — the refusal renamed something anyway")
			}
		})
	}
}

// TestRenameBranchTwice: the second rename's source no longer exists, and reporting success there would
// leave the row naming a branch git never had.
func TestRenameBranchTwice(t *testing.T) {
	f := namedTaskFixture(t, "task-a", "task/fix-login-bug")
	if err := f.Manager.RenameBranch(f.ProjectID, "task-a", "task/fix-login-bug", "task/login-page-css"); err != nil {
		t.Fatalf("first rename: %v", err)
	}
	err := f.Manager.RenameBranch(f.ProjectID, "task-a", "task/fix-login-bug", "task/login-page-style")
	if err == nil {
		t.Fatal("the second rename was accepted; its source no longer exists")
	}
	if !strings.Contains(err.Error(), "no such branch") {
		t.Errorf("refusal = %q, want it to name the missing branch", err)
	}
	if got := tip(t, f.RepoDir, "task/login-page-css"); got == "" {
		t.Error("the name the first rename made is gone")
	}
}

// TestRenameBranchOfAnotherTasksBranch is the same refusal seen from the other task's row: the name belongs
// to the row that holds it, whoever is asking.
func TestRenameBranchOfAnotherTasksBranch(t *testing.T) {
	f := newGitFixture(t, fixtureSpec{projectID: "proj-1", taskID: "task-a", taskBranch: "task/fix-login-bug"})
	runGit(t, f.RepoDir, "branch", "task/fix-login-bug", "HEAD")
	addTaskRow(t, f, "task-b", "task/other-name")
	runGit(t, f.RepoDir, "branch", "task/other-name", "HEAD")

	if err := f.Manager.RenameBranch(f.ProjectID, "task-b", "task/fix-login-bug", "task/stolen"); err == nil {
		t.Fatal("task-b renamed a branch its own row does not hold")
	}
	if got := tip(t, f.RepoDir, "task/fix-login-bug"); got == "" {
		t.Error("task-a's branch was moved by a rename it never asked for")
	}
}
