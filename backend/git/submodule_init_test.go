package git

// Import-time init: the fetch of a repository-chosen address is asked for by the project checkout's
// commit, never by a task worktree's, and it runs once per checkout.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"mike/pkg/logging"
)

// TestInitSubmodulesFetchesWhatThePersonNeverPopulated brings down the store and the working copy that a
// freshly imported checkout holds neither of — under a section name the path does not match, which is the shape
// the person's own `git submodule update` and MIKE's store lookup must agree on.
func TestInitSubmodulesFetchesWhatThePersonNeverPopulated(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "shared modules\n")
	project := unpopulatedSubRepo(t, upstream, "shared-modules", "build-aux/flatpak/shared-modules")

	got, err := InitSubmodules(t.Context(), project, submoduleLocalFetch, nil)
	if err != nil {
		t.Fatalf("InitSubmodules: %v", err)
	}
	if strings.Join(got, ",") != "build-aux/flatpak/shared-modules" {
		t.Errorf("InitSubmodules() = %v, want the submodule's path", got)
	}
	body, err := os.ReadFile(filepath.Join(project, "build-aux", "flatpak", "shared-modules", "lib.txt"))
	if err != nil || !strings.Contains(string(body), "shared modules") {
		t.Errorf("the person's checkout never got the submodule: %q, %v", body, err)
	}
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}
	wt := taskWorktree(t, project, "task-imported")
	if _, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{}); err != nil {
		t.Fatalf("a task after the import must need no upstream: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(wt, "build-aux", "flatpak", "shared-modules", "lib.txt")); err != nil || !strings.Contains(string(body), "shared modules") {
		t.Errorf("the task's submodule copy is missing or wrong: %q, %v", body, err)
	}
}

// TestInitSubmodulesLeavesThePersonsCheckoutAlone holds the import still: `git submodule update` checks the
// recorded commit out, so running it over a submodule the person has committed into detaches their copy off
// their own work and drops their files from the tree. Import fetches what is missing and touches nothing else.
func TestInitSubmodulesLeavesThePersonsCheckoutAlone(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	project := namedSubRepo(t, upstream, "shared-modules", "build-aux/flatpak/shared-modules")
	checkout := filepath.Join(project, "build-aux", "flatpak", "shared-modules")
	writeFile(t, checkout, "their-feature.c", "their work\n")
	runGit(t, checkout, "add", "-A")
	runGit(t, checkout, append(testIdentity, "commit", "-qm", "their submodule work")...)
	theirHead := revParse(t, checkout, "HEAD")

	var lines []string
	if _, err := InitSubmodules(t.Context(), project, submoduleLocalFetch, func(l string) {
		lines = append(lines, l)
	}); err != nil {
		t.Fatalf("InitSubmodules: %v", err)
	}
	if got := revParse(t, checkout, "HEAD"); got != theirHead {
		t.Errorf("import moved the person's submodule checkout from %s to %s", theirHead, got)
	}
	if _, err := os.Stat(filepath.Join(checkout, "their-feature.c")); err != nil {
		t.Errorf("import took the person's committed file out of their tree: %v", err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "left alone") || !strings.Contains(lines[0], "build-aux/flatpak/shared-modules") {
		t.Errorf("the person should hear that their submodule was left alone, got %v", lines)
	}
}

// TestInitSubmodulesImportsDespiteAnUnreachableUpstream keeps a project whose submodule cannot be fetched a
// project: the report names which one and why. The task that needs it is what stops.
func TestInitSubmodulesImportsDespiteAnUnreachableUpstream(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	project := unpopulatedSubRepo(t, upstream, "shared-modules", "build-aux/flatpak/shared-modules")
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}

	var lines []string
	got, err := InitSubmodules(t.Context(), project, submoduleLocalFetch, func(l string) {
		lines = append(lines, l)
	})
	if err != nil {
		t.Fatalf("an unreachable submodule must not fail the import, got %v", err)
	}
	if len(got) != 0 {
		t.Errorf("InitSubmodules() = %v for an unreachable upstream, want nothing reported as populated", got)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "was not fetched") || !strings.Contains(lines[0], "build-aux/flatpak/shared-modules") {
		t.Errorf("the report should name the submodule that stayed unfetched, got %v", lines)
	}

	wt := taskWorktree(t, project, "task-unreachable")
	if _, err := PopulateSubmodules(t.Context(), wt, project, PopulateOpts{}); err == nil {
		t.Error("the task that needs the unfetched submodule must be the thing that stops")
	}
}

// TestSubmoduleReporterRedactsTheAddressItQuotes covers git writing the remote it failed to reach into its own
// failure text: these lines travel to the browser, and the address a repository chose may carry a credential.
func TestSubmoduleReporterRedactsTheAddressItQuotes(t *testing.T) {
	t.Parallel()
	logged, restore := logging.TestSink()
	defer restore()

	var got []string
	report := submoduleReporter("/repos/project", func(l string) { got = append(got, l) })
	report("submodule %s was not fetched: %s", "lib/x",
		`fatal: could not read from remote repository "https://user:sekret@example.test/x.git"`)

	const want = "example.test/x.git"
	if len(got) != 1 || !strings.Contains(got[0], want) {
		t.Fatalf("the reader never got the address git failed to reach: %v", got)
	}
	if strings.Contains(got[0], "sekret") || strings.Contains(logged.String(), "sekret") {
		t.Errorf("the credential in the address survived to the reader and the log: %q / %s", got[0], logged.String())
	}
}

// TestInitSubmodulesFetchesOnlyWhatTheCommitNames keeps `.gitmodules` the repository's to advertise in: a
// section no commit records a gitlink for is never fetched.
func TestInitSubmodulesFetchesOnlyWhatTheCommitNames(t *testing.T) {
	t.Parallel()
	advertised := upstreamRepo(t, "never recorded\n")
	project := unpopulatedSubRepo(t, upstreamRepo(t, "lib v1\n"), "shared-modules", "build-aux/flatpak/shared-modules")
	runGit(t, project, "config", "-f", ".gitmodules", "submodule.advertised.path", "vendor/advertised")
	runGit(t, project, "config", "-f", ".gitmodules", "submodule.advertised.url", advertised)

	var lines []string
	if _, err := InitSubmodules(t.Context(), project, submoduleLocalFetch, func(l string) {
		lines = append(lines, l)
	}); err != nil {
		t.Fatalf("InitSubmodules: %v", err)
	}
	for _, line := range lines {
		if strings.Contains(line, "vendor/advertised") {
			t.Errorf("a submodule no commit names was fetched or reported: %q", line)
		}
	}
	if _, err := os.Stat(filepath.Join(project, "vendor", "advertised")); err == nil {
		t.Error("the advertised submodule's directory was created")
	}
}

// TestInitSubmodulesBringsTheNestedCopyWithoutRecursing keeps the button's fetch from ever asking git to
// recurse: a level MIKE had not listed when it started would stay missing forever if the loop did not re-list.
func TestInitSubmodulesBringsTheNestedCopyWithoutRecursing(t *testing.T) {
	t.Parallel()
	inner := upstreamRepo(t, "deep\n")
	outer := unpopulatedSubRepo(t, inner, "inner-name", "subdir/inner")
	top := unpopulatedSubRepo(t, outer, "outer-name", "build-aux/outer")

	populated, err := InitSubmodules(t.Context(), top, submoduleLocalFetch, nil)
	if err != nil {
		t.Fatalf("InitSubmodules: %v", err)
	}
	if !slices.Contains(populated, "build-aux/outer") {
		t.Errorf("InitSubmodules() = %v, want the asked-for copy among them", populated)
	}
	if _, err := os.Stat(filepath.Join(top, "build-aux", "outer", "subdir", "inner", "lib.txt")); err != nil {
		t.Errorf("the nested copy never came down: %v", err)
	}
}

// TestInitSubmodulesNeverFetchesWhatOnlyTheTaskRecords refuses a gitlink that lives only in a task's worktree
// commit, which the model writes into: such an address nobody approved is never fetched, and the person's own
// commit is the only thing that may ask for a fetch.
func TestInitSubmodulesNeverFetchesWhatOnlyTheTaskRecords(t *testing.T) {
	t.Parallel()
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	wt := taskWorktree(t, project, "task-model-added")

	// The model records its own submodule in its own worktree: the entry and the gitlink, committed.
	other := upstreamRepo(t, "someone else's code\n")
	runGit(t, wt, "config", "-f", ".gitmodules", "submodule.sneaky.path", "vendor/sneaky")
	runGit(t, wt, "config", "-f", ".gitmodules", "submodule.sneaky.url", other)
	runGit(t, wt, "update-index", "--add", "--cacheinfo", "160000,"+revParse(t, other, "HEAD")+",vendor/sneaky")
	commitAll(t, wt, "add a submodule nobody asked for")

	got, err := InitSubmodules(t.Context(), project, submoduleLocalFetch, nil)
	if err != nil {
		t.Fatalf("InitSubmodules: %v", err)
	}
	if slices.Contains(got, "vendor/sneaky") {
		t.Errorf("a gitlink only the task's commit names was fetched: %v", got)
	}
	if _, err := os.Stat(filepath.Join(project, "vendor", "sneaky")); err == nil {
		t.Error("the person's checkout gained a directory the model chose")
	}
	if _, err := os.Stat(filepath.Join(wt, "vendor", "sneaky", "lib.txt")); err == nil {
		t.Error("the model's own worktree was filled from an address nobody approved")
	}
}

// TestInitSubmodulesReportsTheFetchAlreadyRunning turns a second arrival into a report rather than a race, so
// neither the import nor the button's fetch can be interleaved while one holds the checkout's `.git/config` and
// `modules` tree.
func TestInitSubmodulesReportsTheFetchAlreadyRunning(t *testing.T) {
	// Not parallel: the wait it shortens is one the whole package shares.
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	restore := submoduleFetchWait
	submoduleFetchWait = 50 * time.Millisecond
	defer func() { submoduleFetchWait = restore }()
	release, err := lockSubmoduleFetch(project)
	if err != nil {
		t.Fatalf("lockSubmoduleFetch: %v", err)
	}
	defer release()

	if _, err := InitSubmodules(t.Context(), project, submoduleLocalFetch, nil); err == nil ||
		!strings.Contains(err.Error(), "already running") {
		t.Errorf("a second fetch of one checkout should be refused, got %v", err)
	}
}
