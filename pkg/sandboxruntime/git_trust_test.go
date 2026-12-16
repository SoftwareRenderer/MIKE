package sandboxruntime

// The grant that keeps a task container's git from refusing the worktree it was given.

import (
	"reflect"
	"strings"
	"testing"
)

// argsOf pulls the KEY=VALUE strings out of the -e pairs, in order.
func argsOf(t *testing.T, args []string) []string {
	t.Helper()
	if len(args)%2 != 0 {
		t.Fatalf("an -e argument needs a value beside it: %v", args)
	}
	var out []string
	for i := 0; i < len(args); i += 2 {
		if args[i] != "-e" {
			t.Fatalf("expected -e at %d, got %q: %v", i, args[i], args)
		}
		out = append(out, args[i+1])
	}
	return out
}

// TestGitTrustArgsGrantsTheWorktreeItWasGiven: git names one directory when it refuses a repository, so the
// grant names that one, in the numbered form git reads, with a count that matches.
func TestGitTrustArgsGrantsTheWorktreeItWasGiven(t *testing.T) {
	got := argsOf(t, mustGitTrustArgs(t, nil, "/home/sandbox/my-project"))
	want := []string{
		"GIT_CONFIG_KEY_0=safe.directory",
		"GIT_CONFIG_VALUE_0=/home/sandbox/my-project",
		"GIT_CONFIG_COUNT=1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("grant = %v, want %v", got, want)
	}
}

// TestGitTrustArgsContinuesTheOperatorsOwnNumbering: restarting the numbering at zero overwrites the
// project's first key — podman takes the last -e for a name — and git reads only what survived.
func TestGitTrustArgsContinuesTheOperatorsOwnNumbering(t *testing.T) {
	configured := []string{"PATH", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_KEY_1", "GIT_CONFIG_VALUE_1"}
	got := argsOf(t, mustGitTrustArgs(t, configured, "/home/sandbox/my-project"))
	want := []string{
		"GIT_CONFIG_KEY_2=safe.directory",
		"GIT_CONFIG_VALUE_2=/home/sandbox/my-project",
		"GIT_CONFIG_COUNT=3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("grant = %v, want %v", got, want)
	}
}

// TestGitTrustArgsRefusesANumberingItCannotRead: guessing where the operator's entries end costs either
// their keys or this grant.
func TestGitTrustArgsRefusesANumberingItCannotRead(t *testing.T) {
	for _, configured := range [][]string{{"GIT_CONFIG_KEY_zero"}, {"GIT_CONFIG_KEY_-1"}} {
		if _, err := GitTrustArgs(configured, "/home/sandbox/my-project"); err == nil {
			t.Errorf("configured %v was accepted; the container must be refused", configured)
		} else if !strings.Contains(err.Error(), "GIT_CONFIG_KEY_") {
			t.Errorf("error = %q, want it to name the variable", err)
		}
	}
}

// TestGitTrustArgsRefusesAnEmptyDirectory: an empty path is neither the worktree nor a refusal.
func TestGitTrustArgsRefusesAnEmptyDirectory(t *testing.T) {
	if _, err := GitTrustArgs(nil, ""); err == nil {
		t.Error("an empty directory was accepted as a grant")
	}
}

func mustGitTrustArgs(t *testing.T, configuredNames []string, path string) []string {
	t.Helper()
	args, err := GitTrustArgs(configuredNames, path)
	if err != nil {
		t.Fatalf("GitTrustArgs(%v, %q): %v", configuredNames, path, err)
	}
	return args
}
