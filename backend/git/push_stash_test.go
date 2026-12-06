package git

// The stash stack is shared by every worktree of the project and holds the user's own entries, so
// PushStash identifies the entry it created rather than the entry on top: handing back the top entry
// would store the user's state as this thread's work, and then drop it.

import (
	"errors"
	"strings"
	"testing"
)

// seedUserStash puts one stash entry in the repo as a user would, and returns its hash.
func seedUserStash(t *testing.T, wm *WorktreeManager, repoDir string) string {
	t.Helper()
	writeFile(t, repoDir, "user.txt", "the user's own work\n")
	if err := wm.gitRun(repoDir, "stash", "push", "-u", "-m", "the user's own entry"); err != nil {
		t.Fatalf("seed the user's stash entry: %v", err)
	}
	entries, err := wm.listStashEntries(repoDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one stash entry, got %v (%v)", entries, err)
	}
	return entries[0].Hash
}

func TestPushStashReturnsTheEntryItCreated(t *testing.T) {
	repoDir, _, _, _, _, wm := setupStashTest(t)
	userHash := seedUserStash(t, wm, repoDir)

	writeFile(t, repoDir, "task.txt", "in-flight work\n")
	got, err := wm.PushStash(repoDir, "mike-switch-task")
	if err != nil {
		t.Fatalf("PushStash: %v", err)
	}
	if got == "" || got == userHash {
		t.Fatalf("PushStash returned %q, want the entry it created (the user's is %q)", got, userHash)
	}

	entries, err := wm.listStashEntries(repoDir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("both entries should be listed, got %v (%v)", entries, err)
	}
	// Releasing the entry by hash has the same reason: the user's entry has to survive it.
	if err := wm.DropStashByHash(repoDir, got); err != nil {
		t.Fatalf("drop our entry: %v", err)
	}
	if entries, _ = wm.listStashEntries(repoDir); len(entries) != 1 || entries[0].Hash != userHash {
		t.Errorf("dropping our entry took the user's with it: %v", entries)
	}
}

// A clean worktree makes `git stash push` exit successfully without creating anything. That is not a saved
// state, and the entry already in the list belongs to the user.
func TestPushStashWithNothingToStashNamesNoEntry(t *testing.T) {
	repoDir, _, _, _, _, wm := setupStashTest(t)
	userHash := seedUserStash(t, wm, repoDir)

	got, err := wm.PushStash(repoDir, "mike-switch-task")
	if !errors.Is(err, ErrNothingToStash) {
		t.Errorf("PushStash error = %v, want ErrNothingToStash", err)
	}
	if got != "" {
		t.Errorf("PushStash returned %q for nothing to stash; the only entry is the user's (%q)", got, userHash)
	}
	if entries, _ := wm.listStashEntries(repoDir); len(entries) != 1 || entries[0].Hash != userHash {
		t.Errorf("the user's stash list changed: %v", entries)
	}
}

// Why git refused has to survive into the error: it is what the user is shown when a switch or a fork is
// refused. The injection must be a refusal git states in its own words: `git stash push` swallows the output of
// its children, so an index lock is refused in silence, while a blocked stash ref is refused by `stash` proper.
func TestPushStashCarriesGitReason(t *testing.T) {
	repoDir, _, _, _, _, wm := setupStashTest(t)
	writeFile(t, repoDir, "task.txt", "in-flight work\n")
	release := blockStashRef(t, repoDir)
	defer release()

	// Read the reason off git rather than quoting it: the claim is that MIKE carries what git said, not that
	// git says this particular sentence.
	raw, _ := Command(repoDir, "stash", "push", "-u", "-m", "mike-switch-task").CombinedOutput()
	reason := strings.TrimSpace(string(raw))
	if reason == "" {
		t.Fatal("git refused the blocked stash ref without saying why, so there is no reason to carry")
	}

	_, err := wm.PushStash(repoDir, "mike-switch-task")
	if err == nil {
		t.Fatal("PushStash succeeded with the stash ref blocked")
	}
	if !strings.Contains(err.Error(), reason) {
		t.Errorf("error %q does not say why git refused (%q)", err, reason)
	}
}

// A checkout left holding conflict markers cannot be parked — `git stash push` refuses a tree with unmerged
// paths. The refusal is read from the index rather than from git's stderr, and it names the files: the
// bracket that follows opens with `git checkout -f`, and only the person can resolve them.
func TestPushStashRefusesADirectoryMidConflict(t *testing.T) {
	repoDir, _, _, _, _, wm := setupStashTest(t)
	writeFile(t, repoDir, "shared.txt", "the original\n")
	runGit(t, repoDir, "add", "shared.txt")
	runGit(t, repoDir, "commit", "-qm", "shared")
	runGit(t, repoDir, "checkout", "-qb", "side")
	writeFile(t, repoDir, "shared.txt", "the side's wording\n")
	runGit(t, repoDir, "commit", "-qam", "side")
	runGit(t, repoDir, "checkout", "master")
	writeFile(t, repoDir, "shared.txt", "the person's wording\n")
	runGit(t, repoDir, "commit", "-qam", "mine")
	_ = wm.gitRun(repoDir, "merge", "side", "--no-edit") // conflicts; left open the way a restore leaves it

	_, err := wm.PushStash(repoDir, StashMessageForAutoMerge("mid-conflict-task"))
	var blocked *PushConflictError
	if !errors.As(err, &blocked) {
		t.Fatalf("PushStash = %v, want *PushConflictError", err)
	}
	if strings.Join(blocked.Paths, ",") != "shared.txt" {
		t.Errorf("Paths = %v, want the file left unmerged", blocked.Paths)
	}
	if n := countStashEntries(t, repoDir); n != 0 {
		t.Errorf("%d entries on the stack, want 0 — the refusal took the tree anyway", n)
	}
}
