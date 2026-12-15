package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These fixtures drive a real git with a real local remote, because what these tests ask is whether a task
// ever needs that remote.

var testIdentity = []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid"}

// submoduleLocalFetch is what a fixture whose upstream is a directory on this machine passes: the transport
// opened for that one upstream, and the screen that would otherwise refuse the address. Production passes
// neither — TestInitSubmodulesRefusesALocalSubmoduleURL pins what that means.
var submoduleLocalFetch = SubmoduleFetch{
	screen: func(string) error { return nil },
	widen:  []string{"GIT_ALLOW_PROTOCOL=http:https:git:ssh:file"},
}

// TestValidateSubmodulePath rejects a gitlink path that would become a path outside the worktree, or a mount
// point standing where a git pointer lives.
func TestValidateSubmodulePath(t *testing.T) {
	for _, bad := range []string{"", "/abs", "../escape", "a/../b", "./now", "a//b", "a/./b", ".git",
		"vendor/.git/lib", "a\x00b", `back\slash`, ".mike-tmp-claimed"} {
		if err := validateSubmodulePath(bad); err == nil {
			t.Errorf("validateSubmodulePath(%q) accepted it", bad)
		}
	}
	for _, good := range []string{"lib", "vendor/lib", ".hidden/lib", "a/b/c"} {
		if err := validateSubmodulePath(good); err != nil {
			t.Errorf("validateSubmodulePath(%q) = %v", good, err)
		}
	}
}

// TestPopulateSubmodulesNeedsNoUpstream deletes the upstream first, so a clone or a fetch would fail
// rather than allow the test to pass silently.
func TestPopulateSubmodulesNeedsNoUpstream(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	project := superRepo(t, upstream)
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}

	wt := taskWorktree(t, project, "task-1")
	if entries, err := os.ReadDir(filepath.Join(wt, "vendor", "lib")); err != nil || len(entries) != 0 {
		t.Fatalf("a fresh linked worktree should hold an empty submodule dir, err=%v entries=%v", err, entries)
	}

	got, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{})
	if err != nil {
		t.Fatalf("PopulateSubmodules with no upstream reachable: %v", err)
	}
	if strings.Join(got, ",") != "vendor/lib" {
		t.Errorf("PopulateSubmodules() = %v, want [vendor/lib]", got)
	}
	body, err := os.ReadFile(filepath.Join(wt, "vendor", "lib", "lib.txt"))
	if err != nil || !strings.Contains(string(body), "lib v1") {
		t.Errorf("the submodule working copy is missing or wrong: %q, %v", body, err)
	}
	gitDir := strings.TrimSpace(runGit(t, filepath.Join(wt, "vendor", "lib"), "rev-parse", "--absolute-git-dir"))
	if store := filepath.Join(project, ".git", "modules", "vendor", "lib"); !strings.HasPrefix(gitDir, store) {
		t.Errorf("the submodule's gitdir is %q, want it under the project's store %s", gitDir, store)
	}
	if out := runGit(t, wt, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Errorf("populating left the superproject dirty: %q", out)
	}
}

// TestPopulateSubmodulesWalksNestedStores populates a nested store at
// <gitDir>/modules/<outer>/modules/<inner> too, parents first.
func TestPopulateSubmodulesWalksNestedStores(t *testing.T) {
	t.Parallel()
	deep := upstreamRepo(t, "deep\n")
	mid := superRepo(t, deep)
	top := superRepo(t, mid)
	for _, gone := range []string{deep, mid} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
	}

	wt := taskWorktree(t, top, "task-nested")
	got, err := PopulateSubmodules(t.Context(), wt, top, PopulateOpts{})
	if err != nil {
		t.Fatalf("PopulateSubmodules with no upstream reachable: %v", err)
	}
	if strings.Join(got, ",") != "vendor/lib,vendor/lib/vendor/lib" {
		t.Errorf("PopulateSubmodules() = %v, want the outer submodule then its own", got)
	}
	inner := filepath.Join(wt, "vendor", "lib", "vendor", "lib", "lib.txt")
	if body, err := os.ReadFile(inner); err != nil || !strings.Contains(string(body), "deep") {
		t.Errorf("the nested submodule is missing: %q, %v", body, err)
	}
}

// TestPopulateSubmodulesReportsAnUnpopulatedStore stops the task and names the submodule, rather than
// fetching the `.gitmodules` URL or handing over an empty directory.
func TestPopulateSubmodulesReportsAnUnpopulatedStore(t *testing.T) {
	t.Parallel()
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	if err := os.RemoveAll(filepath.Join(project, ".git", "modules", "vendor", "lib")); err != nil {
		t.Fatal(err)
	}

	wt := taskWorktree(t, project, "task-nostore")
	got, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{})
	if err == nil {
		t.Fatalf("an unpopulated store must stop the task, got %v", got)
	}
	for _, want := range []string{"vendor/lib", "no local copy", project, "git submodule update --init --recursive vendor/lib"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure should name %q, so the person knows what to run and where: %v", want, err)
		}
	}
}

// TestPopulateSubmodulesFindsAStoreNamedByItsSection covers a store whose `.gitmodules` section is not its path.
// Deriving the store from the path reports a populated submodule as missing, and the `submodule update --init`
// that refusal tells the person to run is then a no-op, git already considering it populated — so the task fails
// on every retry.
func TestPopulateSubmodulesFindsAStoreNamedByItsSection(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "shared modules\n")
	project := namedSubRepo(t, upstream, "shared-modules", "build-aux/flatpak/shared-modules")
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(project, ".git", "modules", "shared-modules")
	if _, err := os.Stat(store); err != nil {
		t.Fatalf("fixture: git should have kept the store at %s: %v", store, err)
	}

	wt := taskWorktree(t, project, "task-named")
	got, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{})
	if err != nil {
		t.Fatalf("a populated submodule must not stop a task with its upstream gone: %v", err)
	}
	if strings.Join(got, ",") != "build-aux/flatpak/shared-modules" {
		t.Errorf("PopulateSubmodules() = %v, want the workspace-relative path", got)
	}
	body, err := os.ReadFile(filepath.Join(wt, "build-aux", "flatpak", "shared-modules", "lib.txt"))
	if err != nil || !strings.Contains(string(body), "shared modules") {
		t.Errorf("the submodule working copy is missing or wrong: %q, %v", body, err)
	}
	// The pointer must name the store git created, which is what the container pins.
	gitDir := revParse(t, filepath.Join(wt, "build-aux", "flatpak", "shared-modules"), "--absolute-git-dir")
	if !strings.HasPrefix(gitDir, store) {
		t.Errorf("the submodule's gitdir is %q, want it under the store git named, %s", gitDir, store)
	}
}

// TestPopulateSubmodulesFindsNestedStoresByTheirSections reads a parent's `modules` tree the same way, so a
// nested section name is no more derived from a path than a top-level one.
func TestPopulateSubmodulesFindsNestedStoresByTheirSections(t *testing.T) {
	t.Parallel()
	inner := upstreamRepo(t, "deep\n")
	outer := namedSubRepo(t, inner, "inner-name", "subdir/inner")
	top := namedSubRepo(t, outer, "outer-name", "build-aux/outer")
	for _, gone := range []string{inner, outer} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
	}

	wt := taskWorktree(t, top, "task-nested-named")
	got, err := PopulateSubmodules(t.Context(), wt, top, PopulateOpts{})
	if err != nil {
		t.Fatalf("nested stores must be found by the names git gave them: %v", err)
	}
	if want := "build-aux/outer,build-aux/outer/subdir/inner"; strings.Join(got, ",") != want {
		t.Errorf("PopulateSubmodules() = %v, want %s", got, want)
	}
	if body, err := os.ReadFile(filepath.Join(wt, "build-aux", "outer", "subdir", "inner", "lib.txt")); err != nil || !strings.Contains(string(body), "deep") {
		t.Errorf("the nested submodule is missing: %q, %v", body, err)
	}
}

// TestPopulateSubmodulesFindsTheStoresOfAProjectThatIsAWorktree covers a checkout made by `git worktree add`,
// which populates submodule stores under its own gitdir, not the shared one: a project added as a worktree of
// someone's clone has its copies where the common directory holds none.
func TestPopulateSubmodulesFindsTheStoresOfAProjectThatIsAWorktree(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	main := superRepo(t, upstream)
	proj := filepath.Join(t.TempDir(), "proj")
	runGit(t, main, "worktree", "add", "--detach", proj, "HEAD", "-q")
	runGit(t, proj, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "-q")
	// The main checkout's own copies, and the upstream, both go: only the project worktree's answer is left.
	if err := os.RemoveAll(filepath.Join(main, ".git", "modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}

	wt := taskWorktree(t, proj, "task-proj-worktree")
	got, err := PopulateSubmodules(t.Context(), wt, proj, PopulateOpts{})
	if err != nil {
		t.Fatalf("a project that is itself a worktree must find the stores it populated: %v", err)
	}
	if strings.Join(got, ",") != "vendor/lib" {
		t.Errorf("PopulateSubmodules() = %v, want [vendor/lib]", got)
	}
	if body, err := os.ReadFile(filepath.Join(wt, "vendor", "lib", "lib.txt")); err != nil || !strings.Contains(string(body), "lib v1") {
		t.Errorf("the submodule working copy is missing or wrong: %q, %v", body, err)
	}
}

// TestPopulateSubmodulesRefusesAStoreWithoutItsWorkingTree covers the person who kept the shared copy and
// deleted their own checkout of the submodule: the task is stopped with the sentence that fixes it rather than
// with git's complaint about a directory it could not enter.
func TestPopulateSubmodulesRefusesAStoreWithoutItsWorkingTree(t *testing.T) {
	t.Parallel()
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	if err := os.RemoveAll(filepath.Join(project, "vendor", "lib")); err != nil {
		t.Fatal(err)
	}

	wt := taskWorktree(t, project, "task-noworktree")
	_, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{})
	if err == nil {
		t.Fatal("a store without its working tree must stop the task")
	}
	for _, want := range []string{"vendor/lib", "no working tree", project, "git submodule update --init --recursive vendor/lib"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure should name %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "chdir") {
		t.Errorf("git's own complaint reached the person instead of MIKE's sentence: %v", err)
	}
}

// TestSubmodulePathsMatchesWhatWasPopulated keeps the pins a container derives agreeing with what populate
// handed out.
func TestSubmodulePathsMatchesWhatWasPopulated(t *testing.T) {
	t.Parallel()
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	wt := taskWorktree(t, project, "task-2")
	populated, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{})
	if err != nil {
		t.Fatalf("PopulateSubmodules: %v", err)
	}

	derived, err := SubmodulePaths(wt, project)
	if err != nil {
		t.Fatalf("SubmodulePaths: %v", err)
	}
	if strings.Join(derived, ",") != strings.Join(populated, ",") {
		t.Errorf("SubmodulePaths() = %v, want the paths PopulateSubmodules() returned (%v)", derived, populated)
	}

	plain := t.TempDir()
	runGit(t, plain, "init", "-q")
	writeFile(t, plain, "a.txt", "a\n")
	runGit(t, plain, "add", "-A")
	commitAll(t, plain, "one")
	plainWT := taskWorktree(t, plain, "task-3")
	if got, err := SubmodulePaths(plainWT, plain); err != nil || len(got) != 0 {
		t.Errorf("SubmodulePaths() = %v, %v for a repository with no gitlinks", got, err)
	}
}

// TestPopulateSubmodulesIsIdempotent keeps a second call from touching a checkout a running container may
// have mounted.
func TestPopulateSubmodulesIsIdempotent(t *testing.T) {
	t.Parallel()
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	wt := taskWorktree(t, project, "task-4")
	first, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{})
	if err != nil {
		t.Fatalf("PopulateSubmodules: %v", err)
	}
	marker := filepath.Join(wt, "vendor", "lib", "scratch.txt")
	writeFile(t, filepath.Join(wt, "vendor", "lib"), "scratch.txt", "written by the task\n")

	again, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{})
	if err != nil {
		t.Fatalf("second PopulateSubmodules: %v", err)
	}
	if strings.Join(again, ",") != strings.Join(first, ",") {
		t.Errorf("second call returned %v, want %v", again, first)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the second call replaced the submodule checkout, taking the task's own file with it: %v", err)
	}
}

// TestPopulateSubmodulesFetchesAStaleCommit answers a pointer naming a commit the store lacks with the one
// fetch that answers it, landing in the store over the store's own remote.
func TestPopulateSubmodulesFetchesAStaleCommit(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	_, elsewhere, store, wanted := stalePointerCheckout(t, upstream)

	wt := taskWorktree(t, elsewhere, "task-6")
	if _, err := PopulateSubmodules(t.Context(), wt, elsewhere, PopulateOpts{AllowStoreFetch: true, Fetch: submoduleLocalFetch}); err != nil {
		t.Fatalf("PopulateSubmodules should fetch the missing commit: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(wt, "vendor", "lib", "lib.txt"))
	if err != nil || strings.TrimSpace(string(body)) != "lib v2" {
		t.Errorf("the task got %q, want the commit the pointer names (lib v2), err=%v", body, err)
	}
	if Command(store, "cat-file", "-e", wanted+"^{commit}").Run() != nil {
		t.Errorf("the fetch did not land in the shared store at %s, so every task would repeat it", store)
	}
}

// The state of a checkout, and fetching what appeared after the project was added.

// TestPruneSubmoduleWorktreesCleansTheRegistration keeps a submodule store remembering a task's directory until
// it is pruned, as the project's own registry does.
func TestPruneSubmoduleWorktreesCleansTheRegistration(t *testing.T) {
	t.Parallel()
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	wt := taskWorktree(t, project, "task-5")
	if _, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{}); err != nil {
		t.Fatalf("PopulateSubmodules: %v", err)
	}
	store := filepath.Join(project, ".git", "modules", "vendor", "lib")

	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	runGit(t, project, "worktree", "prune")
	if listed := runGit(t, store, "worktree", "list"); !strings.Contains(listed, wt) {
		t.Fatalf("fixture: the submodule store should still remember %q, got %q", wt, listed)
	}

	PruneSubmoduleWorktrees(project)
	if listed := runGit(t, store, "worktree", "list"); strings.Contains(listed, wt) {
		t.Errorf("the submodule store still remembers a directory that is gone: %q", listed)
	}
	// The person's own checkout is never a leftover.
	if sha := strings.TrimSpace(runGit(t, store, "rev-parse", "--verify", "HEAD")); sha == "" {
		t.Errorf("pruning left the store without a HEAD: %q", sha)
	}
	if _, err := os.Stat(filepath.Join(project, "vendor", "lib", "lib.txt")); err != nil {
		t.Errorf("pruning took the person's own submodule checkout: %v", err)
	}
}
