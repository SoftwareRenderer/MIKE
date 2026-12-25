package git

// A task's branch name is decided here: the requested name is taken verbatim when no other task's row holds
// it, and gets the random tail only when one does.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/types"
)

// addTaskRow puts another task row in the fixture's database, holding the branch it is given. An empty
// branch is a task that has not been named yet. A row is what makes a name somebody's; git holding one does
// not.
func addTaskRow(t *testing.T, f *gitFixture, id, branch string) {
	t.Helper()
	if err := f.Store.CreateTask(&types.Task{
		ID: id, ProjectID: f.ProjectID, Title: "Another task", Prompt: "Another prompt",
		Status: types.StatusInProgress, Branch: branch,
	}); err != nil {
		t.Fatalf("create task %s: %v", id, err)
	}
}

// commitOn writes a file into a worktree and commits it, returning the commit the branch now holds. A
// branch reset under the code under test loses this commit, which is what the assertions read back.
func commitOn(t *testing.T, worktreeDir, file, content string) string {
	t.Helper()
	writeFile(t, worktreeDir, file, content)
	runGit(t, worktreeDir, "add", file)
	runGit(t, worktreeDir, "commit", "-m", "work on "+file)
	return strings.TrimSpace(runGit(t, worktreeDir, "rev-parse", "HEAD"))
}

func tip(t *testing.T, repoDir, branch string) string {
	t.Helper()
	return strings.TrimSpace(runGit(t, repoDir, "rev-parse", branch))
}

// TestCreateTaskWorktreeTakesTheNameItIsGivenWhenNothingHoldsIt: a name no other task holds is taken
// verbatim, with no tail on it.
func TestCreateTaskWorktreeTakesTheNameItIsGivenWhenNothingHoldsIt(t *testing.T) {
	f := newGitFixture(t, fixtureSpec{projectID: "proj-1", taskID: "task-a"})

	_, _, branch, err := f.Manager.CreateTaskWorktree(f.ProjectID, "task-a", "task/fix-login-bug", "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	if branch != "task/fix-login-bug" {
		t.Errorf("CreateTaskWorktree made %q, want the name it was given", branch)
	}
	if got := tip(t, f.RepoDir, "task/fix-login-bug"); got == "" {
		t.Error("git holds no such branch — the row would name a branch that does not exist")
	}
}

// TestCreateTaskWorktreeTailsOnlyANameAnotherTaskHolds: the row is the claim on a name, so a name another
// task's row holds gets the tail. The other branch's commit is the assertion — checkout -B would move that
// branch to this worktree's start commit.
func TestCreateTaskWorktreeTailsOnlyANameAnotherTaskHolds(t *testing.T) {
	f := newGitFixture(t, fixtureSpec{projectID: "proj-1", taskID: "task-a"})
	addTaskRow(t, f, "task-b", "")

	const base = "task/fix-login-bug"
	if err := f.Store.SetTaskBranch("task-a", f.ProjectID, base); err != nil {
		t.Fatalf("give task-a the branch %s: %v", base, err)
	}
	wtA, _, branchA, err := f.Manager.CreateTaskWorktree(f.ProjectID, "task-a", base, "")
	if err != nil {
		t.Fatalf("create task-a worktree: %v", err)
	}
	if branchA != base {
		t.Fatalf("task-a got %q, want %q", branchA, base)
	}
	theirWork := commitOn(t, wtA, "theirs.txt", "work only task-a has\n")

	_, _, branchB, err := f.Manager.CreateTaskWorktree(f.ProjectID, "task-b", base, "")
	if err != nil {
		t.Fatalf("create task-b worktree: %v", err)
	}
	if branchB == base {
		t.Fatalf("task-b took %q from task-a; the two would share one branch", branchB)
	}
	if !strings.HasPrefix(branchB, base+"-") {
		t.Errorf("task-b's branch %q is not base-plus-tail", branchB)
	}
	tail := strings.TrimPrefix(branchB, base+"-")
	if !types.TaskBranchMatchesBase(branchB, base) || !types.IsValidTaskBranchTail(tail) || len(tail) != types.TaskBranchSuffixLen {
		t.Errorf("task-b's branch %q does not have a valid %d-character tail", branchB, types.TaskBranchSuffixLen)
	}
	if got := tip(t, f.RepoDir, base); got != theirWork {
		t.Errorf("task-a's branch was reset from %.12s to %.12s — its work is gone", theirWork, got)
	}
}

// advanceBranch gives a branch a commit of its own without leaving a checkout on it, so the case below asks
// about a branch no worktree holds.
func advanceBranch(t *testing.T, f *gitFixture, branch, file string) string {
	t.Helper()
	side := filepath.Join(t.TempDir(), "side")
	runGit(t, f.RepoDir, "worktree", "add", "--detach", side, "HEAD")
	commit := commitOn(t, side, file, "the branch's own commit\n")
	runGit(t, f.RepoDir, "worktree", "remove", "--force", side)
	runGit(t, f.RepoDir, "branch", "-f", branch, commit)
	return commit
}

// TestCreateTaskWorktreeKeepsTheNameTheTaskAlreadyHolds: a parent whose branch EnsureParentBranch made comes
// back for the name its own row holds. A second name would strand the work on the first.
func TestCreateTaskWorktreeKeepsTheNameTheTaskAlreadyHolds(t *testing.T) {
	const mine = "task/count-hello-files"
	f := newGitFixture(t, fixtureSpec{projectID: "proj-1", taskID: "parent", taskBranch: mine})
	runGit(t, f.RepoDir, "branch", mine, "HEAD")
	itsWork := advanceBranch(t, f, mine, "mine.txt")

	_, _, branch, err := f.Manager.CreateTaskWorktree(f.ProjectID, "parent", mine, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	if branch != mine {
		t.Errorf("a task came back with %q for the name its own row holds", branch)
	}
	if got := tip(t, f.RepoDir, mine); got != itsWork {
		t.Errorf("%s was reset from %.12s to %.12s", mine, itsWork, got)
	}
	wtPath, err := f.Manager.WorktreePath("parent")
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	if got := strings.TrimSpace(runGit(t, wtPath, "rev-parse", "--abbrev-ref", "HEAD")); got != mine {
		t.Errorf("the worktree stands on %q, want %q", got, mine)
	}
}

// TestCreateTaskWorktreeRefusesATakenNameWithNoRoomForATail: a name at the cap cannot carry a tail, and
// sharing another task's branch is no answer either, so the creation refuses.
func TestCreateTaskWorktreeRefusesATakenNameWithNoRoomForATail(t *testing.T) {
	f := newGitFixture(t, fixtureSpec{projectID: "proj-1", taskID: "task-a"})
	addTaskRow(t, f, "task-b", "")
	taken := types.TaskBranchPrefix + strings.Repeat("a", types.MaxBranchName-len(types.TaskBranchPrefix))
	if err := f.Store.SetTaskBranch("task-a", f.ProjectID, taken); err != nil {
		t.Fatalf("give task-a the branch %s: %v", taken, err)
	}
	runGit(t, f.RepoDir, "branch", taken, "HEAD")

	if _, _, _, err := f.Manager.CreateTaskWorktree(f.ProjectID, "task-b", taken, ""); err == nil {
		t.Fatal("a taken name at the cap was accepted — it has nowhere to put a tail")
	}
	if _, err := os.Stat(filepath.Join(f.WorktreesDir, f.ProjectID, "task-b")); err == nil {
		t.Error("the refusal left a worktree directory behind")
	}
}
