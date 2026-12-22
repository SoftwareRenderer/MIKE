package git

// The merge gate tells a branch that is gone from a git that refused the repository; only the first may skip a
// merge. The publish lane makes the same distinction about a fetch. Both are measured against git's own answers.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGitNamesNothingSeparatesAGoneBranchFromARefusedRepository: the two failures git produces for the
// command the merge gate runs, taken from git itself rather than from a transcription of it.
func TestGitNamesNothingSeparatesAGoneBranchFromARefusedRepository(t *testing.T) {
	f := newGitFixture(t, fixtureSpec{})

	out, err := Run(f.RepoDir, "rev-parse", "--verify", "task/branch-never-created")
	if err == nil {
		t.Fatalf("precondition: git accepted a branch that does not exist: %s", out)
	}
	if !GitNamesNothing(out) {
		t.Errorf("git's answer for a gone branch is not read as one: %q", out)
	}

	// git's own hook for pretending a directory belongs to someone else.
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
	out, err = Run(f.RepoDir, "rev-parse", "--verify", "task/branch-never-created")
	if err == nil {
		t.Fatal("precondition: git read a repository it should have refused")
	}
	if !strings.Contains(out, "dubious ownership") {
		t.Fatalf("the refusal this classifier exists for did not happen; git said: %q", out)
	}
	if GitNamesNothing(out) {
		t.Errorf("a repository git refused is read as a branch that went missing: %q", out)
	}
}

// TestGitNamesNothingReadsGitsOwnWordings pins the wordings the classifier matches on, measured against
// the git this repo runs with. An unrecognised failure is a refusal, which is the answer that fails loudly.
func TestGitNamesNothingReadsGitsOwnWordings(t *testing.T) {
	namedNothing := []string{
		"fatal: Needed a single revision",
		"fatal: ambiguous argument 'task/x': unknown revision or path not in the working tree",
		"fatal: not a valid object name task/x",
	}
	for _, out := range namedNothing {
		if !GitNamesNothing(out) {
			t.Errorf("git's answer %q should read as a name that resolves to nothing", out)
		}
	}

	refused := []string{
		"fatal: detected dubious ownership in repository at '/srv/project'",
		"fatal: not a git repository, or any of the parent directories: .git",
		"fatal: Unable to create '/srv/project/.git/index.lock': File exists",
		"fatal: cannot change to '/srv/project': No such file or directory",
		"",
	}
	for _, out := range refused {
		if GitNamesNothing(out) {
			t.Errorf("git's answer %q is a refusal, and must not read as an absent ref", out)
		}
	}
}

// TestGitSaysNoSuchRefSeparatesAnAbsentRemoteBranchFromAnUnreachableRemote: the publish lane decides a subtask's
// delivery on which of these two git said, so both answers are taken from git rather than from a transcription.
func TestGitSaysNoSuchRefSeparatesAnAbsentRemoteBranchFromAnUnreachableRemote(t *testing.T) {
	repo := newGitRepo(t)
	origin := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, filepath.Dir(origin), "init", "--bare", origin)
	runGit(t, repo, "remote", "add", "origin", origin)
	runGit(t, repo, "push", "origin", "HEAD")

	const refspec = "+refs/heads/task/gone:refs/remotes/origin/task/gone"

	out, err := Run(repo, "fetch", "--end-of-options", "origin", refspec)
	if err == nil {
		t.Fatalf("precondition: the remote took a fetch of a name it does not have: %s", out)
	}
	if !GitSaysNoSuchRef(out) {
		t.Errorf("git's answer for a name the remote does not have is not read as one: %q", out)
	}

	if err := os.RemoveAll(origin); err != nil {
		t.Fatalf("remove the remote: %v", err)
	}
	out, err = Run(repo, "fetch", "--end-of-options", "origin", refspec)
	if err == nil {
		t.Fatal("precondition: a removed remote answered a fetch")
	}
	if GitSaysNoSuchRef(out) {
		t.Errorf("a remote that will not answer is read as a branch the remote never had: %q", out)
	}
}

// TestGitSaysNoSuchRefReadsGitsOwnWordings pins the wordings the classifier matches on; anything else is a
// remote that would not answer.
func TestGitSaysNoSuchRefReadsGitsOwnWordings(t *testing.T) {
	absent := []string{
		"fatal: couldn't find remote ref refs/heads/task/x",
		"error: no such ref was fetched: refs/heads/task/x",
	}
	for _, out := range absent {
		if !GitSaysNoSuchRef(out) {
			t.Errorf("git's answer %q should read as a name the remote does not have", out)
		}
	}

	unreachable := []string{
		"fatal: '../origin.git' does not appear to be a git repository",
		"fatal: Could not read from remote repository.",
		"fatal: unable to access 'https://github.com/acme/widgets/': Failed to connect",
		"",
	}
	for _, out := range unreachable {
		if GitSaysNoSuchRef(out) {
			t.Errorf("git's answer %q is a remote that would not answer, and must not read as an absent ref", out)
		}
	}
}
