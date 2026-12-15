package main

import (
	"strings"
	"testing"
)

// --- envassign ---------------------------------------------------------------
//
// The scar behind this rule is real: `cmd.Env = os.Environ()` on an agent subprocess leaked
// MIKE_ENCRYPTION_KEY to an extension-supplied binary. The rule is a hard
// gate with an empty baseline, so both directions have to be proven.

func TestEnvAssign_CatchesAWholeEnvironment(t *testing.T) {
	root := writeTree(t, map[string]string{
		"backend/exec/leaky.go": `package exec

func run() {
	cmd.Env = os.Environ()
}
`,
	})
	findings, checked, err := scanEnvAssignment(root)
	if err != nil {
		t.Fatalf("scanEnvAssignment: %v", err)
	}
	if checked != 1 {
		t.Errorf("examined %d assignments, want 1", checked)
	}
	if len(findings) != 1 || !strings.Contains(findings[0].Detail, "os.Environ()") {
		t.Fatalf("a whole-environment assignment went unreported: %v", details(findings))
	}
}

// The sanctioned shapes must pass, including the ones that look like hand-built environments: git
// rebuilds its own for a clone, and the terminal widens deliberately.
func TestEnvAssign_AllowsTheAllowlistBuilders(t *testing.T) {
	root := writeTree(t, map[string]string{
		"backend/a/one.go":   "package a\n\nfunc f(c *exec.Cmd) {\n\tc.Env = Env(\"GIT_DIR=/x\")\n}\n",
		"backend/a/two.go":   "package a\n\nfunc g(c *exec.Cmd) {\n\tc.Env = git.CloneEnv()\n}\n",
		"backend/a/three.go": "package a\n\nfunc h(c *exec.Cmd) {\n\tc.Env = sandboxruntime.PodmanEnv()\n}\n",
		"backend/a/four.go":  "package a\n\nfunc i(c *exec.Cmd) {\n\tc.Env = agent.SafeAgentEnv(\"X=1\")\n}\n",
		"backend/a/five.go":  "package a\n\nfunc j(c *exec.Cmd) {\n\tc.Env = hostShellEnv()\n}\n",
		"backend/a/six.go":   "package a\n\nfunc k(c *exec.Cmd) {\n\tsubproc.Bind(c, PodmanEnv(), d)\n}\n",
	})
	findings, checked, err := scanEnvAssignment(root)
	if err != nil {
		t.Fatalf("scanEnvAssignment: %v", err)
	}
	// Five, not six: the `subproc.Bind` line assigns nothing at the call site, which is the reason
	// the helper exists — a caller that cannot name cmd.Env cannot drop the allowlist either.
	if checked != 5 {
		t.Errorf("examined %d assignments, want 5", checked)
	}
	if len(findings) != 0 {
		t.Errorf("a sanctioned builder was reported: %v", details(findings))
	}
}

// A rule whose matcher stopped matching prints the same clean line as a tree with no leaks.
func TestEnvAssign_RefusesToReportCleanWhenItSeesNothing(t *testing.T) {
	root := writeTree(t, map[string]string{"backend/a/quiet.go": "package a\n\nfunc f() {}\n"})
	if _, _, err := scanEnvAssignment(root); err == nil {
		t.Fatal("the rule reported clean over a tree with no cmd.Env assignment at all")
	}
}
