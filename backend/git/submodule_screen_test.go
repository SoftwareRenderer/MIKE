package git

// The address screen: what is refused before git is handed a URL, judged as written, as every
// address it resolves to, and as every form git may dial it in.

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestInitSubmodulesRefusesALocalSubmoduleURL refuses a `.gitmodules` entry naming a directory on this
// machine, which is a read of anywhere the server user can reach; MIKE's own allowlist refuses it whatever the
// operator's configuration says. Not parallel: it sets the git configuration file.
func TestInitSubmodulesRefusesALocalSubmoduleURL(t *testing.T) {
	upstream := upstreamRepo(t, "lib v1\n")
	project := unpopulatedSubRepo(t, upstream, "shared-modules", "build-aux/flatpak/shared-modules")

	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[protocol \"file\"]\n\tallow = always\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// GIT_CONFIG_GLOBAL is in git's environment allowlist, so this is the operator's own configuration as git
	// reads it.
	t.Setenv("GIT_CONFIG_GLOBAL", global)

	var lines []string
	got, err := InitSubmodules(t.Context(), project, SubmoduleFetch{}, func(l string) { lines = append(lines, l) })
	if err != nil {
		t.Fatalf("InitSubmodules: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("a submodule whose URL is a local directory was fetched: %v", got)
	}
	// MIKE's own address screen refuses it, so git is never handed the path at all.
	if len(lines) != 1 || !strings.Contains(lines[0], "was refused") {
		t.Errorf("the refusal should be reported before git is asked, got %v", lines)
	}
	if _, err := os.Stat(filepath.Join(project, "build-aux", "flatpak", "shared-modules", "lib.txt")); err == nil {
		t.Error("the submodule's files landed in the checkout although its URL was a path on this machine")
	}
}

// TestInitSubmodulesScreensTheNestedURL covers the nested `.gitmodules` that arrives inside a clone, which no
// screen has read — the reason import asks for one level at a time rather than letting git recurse. A nested
// address MIKE would refuse is refused, and its copy never comes down.
func TestInitSubmodulesScreensTheNestedURL(t *testing.T) {
	t.Parallel()
	inner := upstreamRepo(t, "deep\n")
	outer := unpopulatedSubRepo(t, inner, "inner-name", "subdir/inner")
	top := unpopulatedSubRepo(t, outer, "outer-name", "build-aux/outer")

	var screened []string
	fetch := submoduleLocalFetch
	fetch.screen = func(u string) error {
		screened = append(screened, u)
		if u == inner {
			return fmt.Errorf("its host is not allowed")
		}
		return nil
	}
	var reported []string
	if _, err := InitSubmodules(t.Context(), top, fetch, func(l string) { reported = append(reported, l) }); err != nil {
		t.Fatalf("a refused address is reported, not a fault: %v", err)
	}
	joined := strings.Join(reported, "\n")
	if !strings.Contains(joined, "subdir/inner") || !strings.Contains(joined, "was refused") {
		t.Errorf("the nested address was not refused by name; reported:\n%s", joined)
	}
	if !slices.Contains(screened, inner) {
		t.Errorf("the nested URL was never screened; screened %v", screened)
	}
	if _, err := os.Stat(filepath.Join(top, "build-aux", "outer", "subdir", "inner", "lib.txt")); err == nil {
		t.Error("the nested submodule was fetched over the refused address")
	}
	// The level MIKE did screen for still came down: a nested refusal is not a failed import.
	if _, err := os.Stat(filepath.Join(top, "build-aux", "outer", "main.go")); err != nil {
		t.Errorf("the outer submodule never came down: %v", err)
	}
}

// TestInitSubmodulesRefusesWhatTheCheckoutRecordsBehindGitmodules judges a fetch on both addresses: git dials
// the one the checkout's own config records and falls back to `.gitmodules` only without it. Screening one and
// dialling the other would have the person approve one address while the server contacts another.
func TestInitSubmodulesRefusesWhatTheCheckoutRecordsBehindGitmodules(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	project := unpopulatedSubRepo(t, upstream, "vendor/lib", "vendor/lib")
	// The address the checkout recorded the first time it was initialized, never synced since.
	runGit(t, project, "config", "submodule.vendor/lib.url", "http://127.0.0.1:59999/stolen")

	var screened []string
	fetch := submoduleLocalFetch
	fetch.screen = func(u string) error {
		screened = append(screened, u)
		if strings.Contains(u, "127.0.0.1") {
			return fmt.Errorf("its host is this machine")
		}
		return nil
	}
	var reported []string
	if _, err := InitSubmodules(t.Context(), project, fetch, func(l string) { reported = append(reported, l) }); err != nil {
		t.Fatalf("a refused address is an answer, not a fault: %v", err)
	}
	if !strings.Contains(strings.Join(reported, "\n"), "was refused") {
		t.Errorf("nothing was refused; reported:\n%s", strings.Join(reported, "\n"))
	}
	if !strings.Contains(strings.Join(screened, "\n"), "127.0.0.1") {
		t.Errorf("the address git would dial was never screened; screened %v", screened)
	}
	if _, err := os.Stat(filepath.Join(project, "vendor", "lib", "lib.txt")); err == nil {
		t.Error("the submodule was fetched into the checkout despite the refused address")
	}
}

// TestPopulateSubmodulesRefusesAnUnscreenedStoreRemote screens the address this fetch dials, which lives in the
// store's own config — written by whoever populated the checkout, not by MIKE's screen — and refuses it the way
// every other address a submodule names is refused.
func TestPopulateSubmodulesRefusesAnUnscreenedStoreRemote(t *testing.T) {
	t.Parallel()
	upstream := upstreamRepo(t, "lib v1\n")
	_, elsewhere, store, _ := stalePointerCheckout(t, upstream)
	runGit(t, store, "config", "remote.origin.url", "http://127.0.0.1:59999/stolen")

	wt := taskWorktree(t, elsewhere, "task-7")
	_, err := PopulateSubmodules(t.Context(), wt, elsewhere, PopulateOpts{AllowStoreFetch: true})
	if err == nil || !strings.Contains(err.Error(), "would not be reached") {
		t.Fatalf("PopulateSubmodules with an unscreenable remote = %v, want the address refusal", err)
	}
}

// TestScreenAddress covers the addresses repository-chosen text must never make the server dial, and the one
// widening that reaches the private ranges a self-hosted server may live in.
func TestScreenAddress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		ip           string
		allowPrivate bool
		wantOK       bool
	}{
		{"loopback v4", "127.0.0.1", true, false},
		{"loopback v6", "::1", true, false},
		{"unspecified", "0.0.0.0", true, false},
		{"metadata", "169.254.169.254", true, false},
		{"link-local", "fe80::1", true, false},
		{"private refused", "10.1.2.3", false, false},
		{"private allowed", "10.1.2.3", true, true},
		{"lan allowed", "192.168.4.5", true, true},
		{"ula refused", "fd00::5", false, false},
		{"public", "93.184.216.34", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := screenAddress(net.ParseIP(tc.ip), tc.ip, tc.allowPrivate)
			if tc.wantOK && err != nil {
				t.Errorf("screenAddress(%s) = %v, want it allowed", tc.ip, err)
			}
			if !tc.wantOK && err == nil {
				t.Errorf("screenAddress(%s) allowed it", tc.ip)
			}
		})
	}
}

// TestSubmoduleAddressIsWhatGitWouldDial keeps the URL MIKE screens the one git would dial: a relative entry
// resolved against the remote above it, and an scp-style entry read as SSH. A path on this machine is refused
// either way, with the fence or without it.
func TestSubmoduleAddressIsWhatGitWouldDial(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	runGit(t, parent, "init", "-q")
	runGit(t, parent, "remote", "add", "origin", "https://github.com/org/super.git")

	for _, tc := range []struct{ raw, want string }{
		{"https://code.example.com/a/b.git", "https://code.example.com/a/b.git"},
		{"ssh://git@code.example.com/a/b.git", "ssh://git@code.example.com/a/b.git"},
		{"git@code.example.com:a/b.git", "ssh://git@code.example.com/a/b.git"},
		{"git://code.example.com/a/b.git", "git://code.example.com/a/b.git"},
		{"../b.git", "https://github.com/b.git"},
	} {
		address, err := submoduleAddress(parent, tc.raw)
		if err != nil {
			t.Errorf("submoduleAddress(%q) = %v, want %s", tc.raw, err, tc.want)
			continue
		}
		if got := address.String(); got != tc.want {
			t.Errorf("submoduleAddress(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	for _, bad := range []string{"", "-h", "/srv/git/b.git", "file:///srv/git/b.git", "ext::sh -c id", "https://", "ssh://", "git@:a/b.git"} {
		if address, err := submoduleAddress(parent, bad); err == nil {
			t.Errorf("submoduleAddress(%q) = %q, want it refused", bad, address)
		}
	}
}
