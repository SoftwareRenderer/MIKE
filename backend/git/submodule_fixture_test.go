package git

// The submodule fixtures: a person's own upstream, a superproject naming it, and the task worktree
// a populated copy is handed to. The shapes are declared here and nowhere else.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func commitAll(t *testing.T, dir, message string) {
	t.Helper()
	runGit(t, dir, "add", "-A")
	runGit(t, dir, append(testIdentity, "commit", "-qm", message)...)
}

// upstreamRepo is the repository a submodule points at, a real clone source rather than a stand-in.
func upstreamRepo(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	writeFile(t, dir, "lib.txt", body)
	runGit(t, dir, "add", "-A")
	commitAll(t, dir, "lib v1")
	return dir
}

// superRepo makes a checkout that names upstream at vendor/lib and has populated it the way a person would,
// under the section name `git submodule add` itself writes: the path.
func superRepo(t *testing.T, upstream string) string {
	t.Helper()
	return namedSubRepo(t, upstream, "vendor/lib", "vendor/lib")
}

// taskWorktree is the shape CreateWorktree() leaves: a linked worktree whose submodule path is an empty
// directory, which neither clone nor `git worktree add` populates.
func taskWorktree(t *testing.T, project, name string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), name)
	runGit(t, project, "worktree", "add", "--detach", wt, "HEAD")
	return wt
}

// namedSubRepo makes a checkout that records upstream at subPath under a `.gitmodules` section the path does
// not match — which `git submodule add` never writes, because it names the two the same — and populates it the
// way a person would. The `-c` is there because git refuses `file:` for a submodule operation by default.
func namedSubRepo(t *testing.T, upstream, section, subPath string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	writeFile(t, dir, "main.go", "package main\n")
	runGit(t, dir, "add", "-A")
	commitAll(t, dir, "init")
	runGit(t, dir, "config", "-f", ".gitmodules", "submodule."+section+".path", subPath)
	runGit(t, dir, "config", "-f", ".gitmodules", "submodule."+section+".url", upstream)
	runGit(t, dir, "add", ".gitmodules")
	commitAll(t, dir, "gitmodules")
	// The gitlink is recorded by hand and committed on its own: `git add -A` prunes it again, the directory
	// not existing on disk yet.
	runGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+revParse(t, upstream, "HEAD")+","+subPath)
	runGit(t, dir, append(testIdentity, "commit", "-qm", "record submodule")...)
	runGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "-q")
	return dir
}

// unpopulatedSubRepo is a namedSubRepo with the person's copy taken away again: the gitlink and the
// `.gitmodules` entry recorded and nothing fetched — the state a clone arrives in.
func unpopulatedSubRepo(t *testing.T, upstream, section, subPath string) string {
	t.Helper()
	dir := namedSubRepo(t, upstream, section, subPath)
	if err := os.RemoveAll(filepath.Join(dir, ".git", "modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(subPath))); err != nil {
		t.Fatal(err)
	}
	return dir
}

// stalePointerCheckout is a project whose submodule pointer names a commit one of its checkouts does not
// hold: the first checkout bumps the pointer after the submodule advances, and a clone taken before the bump
// is left with a store that cannot answer it. It returns the project, the clone, the clone's shared store and
// the commit the pointer wants.
func stalePointerCheckout(t *testing.T, upstream string) (project, elsewhere, store, wanted string) {
	t.Helper()
	project = superRepo(t, upstream)

	elsewhere = filepath.Join(t.TempDir(), "clone")
	runGit(t, filepath.Dir(elsewhere), "-c", "protocol.file.allow=always", "clone", "-q", project, "clone")
	runGit(t, elsewhere, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "-q")

	// The submodule advances, and the first checkout bumps the pointer.
	writeFile(t, upstream, "lib.txt", "lib v2\n")
	commitAll(t, upstream, "lib v2")
	runGit(t, filepath.Join(project, "vendor", "lib"), "fetch", "-q", "origin")
	runGit(t, filepath.Join(project, "vendor", "lib"), "checkout", "-q", "FETCH_HEAD")
	runGit(t, project, "add", "vendor/lib")
	commitAll(t, project, "bump submodule")

	// The second checkout learns of the bump without learning the submodule commit, which needs recursion
	// turned off: `fetch.recurseSubmodules` is on-demand by default.
	runGit(t, elsewhere, "-c", "fetch.recurseSubmodules=no", "pull", "-q", "origin", "HEAD")
	store = filepath.Join(elsewhere, ".git", "modules", "vendor", "lib")
	wanted = strings.TrimSpace(runGit(t, elsewhere, "rev-parse", "HEAD:vendor/lib"))
	if Command(store, "cat-file", "-e", wanted+"^{commit}").Run() == nil {
		t.Fatalf("fixture: %s already holds %s, so this proves nothing", store, wanted)
	}
	return project, elsewhere, store, wanted
}

// stateOf finds one row of a listing by path, and fails the test where it is absent: a listing that lost a
// submodule is exactly the silence a notice must not have.
func stateOf(t *testing.T, states []SubmoduleState, path string) SubmoduleState {
	t.Helper()
	for _, s := range states {
		if s.Path == path {
			return s
		}
	}
	t.Fatalf("the listing has no row for %s: %+v", path, states)
	return SubmoduleState{}
}
