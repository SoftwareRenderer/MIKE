package git

// The listing a person is shown: one entry per gitlink the commit names, with the address its own
// records hold, so a diverging checkout is named rather than silently used.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSubmoduleStatesNamesADivergingCheckoutAddress keeps the person deciding from the row: a row whose address
// is not the one git would dial says so, rather than showing one address and contacting another.
func TestSubmoduleStatesNamesADivergingCheckoutAddress(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	project := unpopulatedSubRepo(t, upstream, "vendor/lib", "vendor/lib")
	runGit(t, project, "config", "submodule.vendor/lib.url", "https://mirror.example/lib")

	states, err := CheckoutSubmoduleStates(t.Context(), project, submoduleLocalFetch)
	if err != nil {
		t.Fatal(err)
	}
	row := stateOf(t, states, "vendor/lib")
	if row.Populated {
		t.Fatal("fixture: the copy is populated")
	}
	if !strings.Contains(row.URL, filepath.Base(upstream)) {
		t.Errorf("URL = %q, want the address %s records", row.URL, gitmodulesFile)
	}
	if !strings.Contains(row.Note, "git submodule sync") {
		t.Errorf("Note = %q, want it to name the checkout's different address", row.Note)
	}
}

// TestSubmoduleStatesNamesTheMissingCopyWithItsURL builds the notice a person decides from out of this listing,
// so the path and the address must be there even when nothing can be read. The section is named
// `shared-modules` and its path is not, which is the case a derived lookup loses.
func TestSubmoduleStatesNamesTheMissingCopyWithItsURL(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	project := unpopulatedSubRepo(t, upstream, "shared-modules", "build-aux/flatpak/shared-modules")
	wt := taskWorktree(t, project, "task-listing")

	states, err := SubmoduleStates(t.Context(), wt, project, SubmoduleFetch{})
	if err != nil {
		t.Fatalf("SubmoduleStates: %v", err)
	}
	row := stateOf(t, states, "build-aux/flatpak/shared-modules")
	if row.Populated {
		t.Errorf("an unpopulated submodule is listed as populated: %+v", row)
	}
	if row.URL != upstream {
		t.Errorf("URL = %q, want the address git records for that path (%s)", row.URL, upstream)
	}
	if !strings.Contains(row.Note, "path on this machine") {
		t.Errorf("Note = %q, want the address refusal a fetch would meet", row.Note)
	}
}

// TestSubmoduleStatesListsAPopulatedCopy lists the populated case as it is and without an address: a populated
// store costs no `.gitmodules` read, because nothing about it needs a decision.
func TestSubmoduleStatesListsAPopulatedCopy(t *testing.T) {
	t.Parallel()
	project := superRepo(t, upstreamRepo(t, "lib v1\n"))
	wt := taskWorktree(t, project, "task-listing-ok")

	states, err := SubmoduleStates(t.Context(), wt, project, SubmoduleFetch{})
	if err != nil {
		t.Fatalf("SubmoduleStates: %v", err)
	}
	row := stateOf(t, states, "vendor/lib")
	if !row.Populated || row.Note != "" {
		t.Errorf("a populated submodule is listed as %s (%q)", row.Path, row.Note)
	}
	if row.URL != "" {
		t.Errorf("URL = %q for a copy that is already there, want none", row.URL)
	}
}

// TestSubmoduleStatesReadsANestedURLFromItsParentsFile reads a nested submodule's record from its parent's
// `.gitmodules`, not the project's, and shows the workspace-relative path.
func TestSubmoduleStatesReadsANestedURLFromItsParentsFile(t *testing.T) {
	t.Parallel()
	inner := upstreamRepo(t, "deep\n")
	outer := namedSubRepo(t, inner, "inner-name", "subdir/inner")
	top := namedSubRepo(t, outer, "outer-name", "build-aux/outer")
	if err := os.RemoveAll(filepath.Join(top, ".git", "modules", "outer-name", "modules", "inner-name")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(top, "build-aux", "outer", "subdir", "inner")); err != nil {
		t.Fatal(err)
	}

	states, err := SubmoduleStates(t.Context(), top, top, SubmoduleFetch{})
	if err != nil {
		t.Fatalf("SubmoduleStates: %v", err)
	}
	if out := stateOf(t, states, "build-aux/outer"); !out.Populated {
		t.Fatalf("the outer copy is there and was listed missing: %+v", out)
	}
	row := stateOf(t, states, "build-aux/outer/subdir/inner")
	if row.Populated {
		t.Fatalf("the nested copy is gone and was listed populated: %+v", row)
	}
	if row.URL != inner {
		t.Errorf("URL = %q, want the address its own parent records (%s)", row.URL, inner)
	}
}

// TestSubmoduleStatesReportsAGitlinkWithNoEntry reports a gitlink whose `.gitmodules` entry is gone, which has
// no address to fetch; the row says so, because a notice showing an empty address would still be clickable.
func TestSubmoduleStatesReportsAGitlinkWithNoEntry(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	project := unpopulatedSubRepo(t, upstream, "shared-modules", "build-aux/flatpak/shared-modules")
	runGit(t, project, "config", "-f", ".gitmodules", "--remove-section", "submodule.shared-modules")
	runGit(t, project, "add", ".gitmodules")
	runGit(t, project, append(testIdentity, "commit", "-qm", "drop the entry")...)

	states, err := SubmoduleStates(t.Context(), project, project, SubmoduleFetch{})
	if err != nil {
		t.Fatalf("SubmoduleStates: %v", err)
	}
	row := stateOf(t, states, "build-aux/flatpak/shared-modules")
	if row.Populated || row.URL != "" {
		t.Fatalf("a gitlink no entry names is listed as %s at %q", row.Path, row.URL)
	}
	if !strings.Contains(row.Note, gitmodulesFile) {
		t.Errorf("Note = %q, want it to name the file that has no entry for this path", row.Note)
	}
}
