package server

import (
	"strings"
	"testing"

	"mike/backend/fsutil"
	"mike/backend/startup"
	"mike/pkg/logging"
)

// widenHostRoot swaps a server's jail to the widened one. Production decides the widening once, when the server
// is built; a test that pins both directions needs both constructions. This file is the only place that reaches
// the field, so production cannot widen a running server from the environment.
func widenHostRoot(s *Server) { s.hostRoot = fsutil.NewHostRoot(true) }

// The jail is invisible until it refuses something, so its misconfigurations get a startup line, as the login
// budget and the Host allowlist already do.

// TestStartupAnnouncesTheJailItRuns logs the widening decision. The ordinary state — a closed jail — says
// nothing about the widening variable; running without the jail is a decision the operator made, and it shows
// in the log instead of being discovered when something outside the jail answers.
func TestStartupAnnouncesTheJailItRuns(t *testing.T) {
	t.Run("a closed jail says nothing about the widening", func(t *testing.T) {
		s, _, _, _, _ := jailedHostRootServer(t)
		buf, restore := logging.TestSink()
		defer restore()

		s.logHostRootPolicy()
		if logged := strings.ReplaceAll(buf.String(), `\"`, `"`); strings.Contains(logged, fsutil.AllowRootFSEnv) {
			t.Errorf("a closed jail is the normal state and must not warn: %s", logged)
		}
	})

	t.Run("a widened jail names itself", func(t *testing.T) {
		s := testServer(t) // the suite's fixture is widened; its roots are every fixture's temp dir
		if !s.hostRoot.Unrestricted() {
			t.Fatal("precondition: the fixture server runs widened")
		}
		buf, restore := logging.TestSink()
		defer restore()

		s.logHostRootPolicy()
		if logged := buf.String(); !strings.Contains(logged, fsutil.AllowRootFSEnv) || !strings.Contains(logged, "any host path") {
			t.Errorf("running without the jail must be visible in the log: %s", logged)
		}
	})
}

// TestMistypedWideningIsReportedByResolution reports the classic typo ("true", "yes") as a value that does
// nothing, once, at boot, from the resolution that made the decision — not from a handler that noticed on the
// request that happened to look.
func TestMistypedWideningIsReportedByResolution(t *testing.T) {
	t.Setenv(startup.EnvEncryptionKey, "a-long-enough-test-key")
	for _, v := range []string{"true", "yes", "on", "0"} {
		t.Setenv(fsutil.AllowRootFSEnv, v)
		cfg, err := startup.Resolve(startup.Flags{})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		warned := strings.Contains(strings.Join(cfg.Warnings, "\n"), fsutil.AllowRootFSEnv+"="+`"`+v+`"`)
		// Any set value that is not the exact "1" is reported, "0" included: the boot names which variables
		// did nothing, instead of the operator guessing which one they mistyped.
		if want := true; warned != want {
			t.Errorf("%s=%q warned=%v, want %v (warnings: %v)", fsutil.AllowRootFSEnv, v, warned, want, cfg.Warnings)
		}
		if cfg.AllowRootFS {
			t.Errorf("%s=%q widened the jail; only the exact 1 does", fsutil.AllowRootFSEnv, v)
		}
	}
}

// TestStartupWarnsWhenTheJailResolvesToTheRoot warns when a home of "/" is a jail that lets everything through.
func TestStartupWarnsWhenTheJailResolvesToTheRoot(t *testing.T) {
	t.Setenv("HOME", "/")
	s := testServerWith(t, func(c *startup.Config) { c.AllowRootFS = false })
	if !s.hostRoot.HasUniversalRoot() {
		t.Fatalf("expected the jail to include the filesystem root; roots = %v", s.hostRoot.Roots())
	}

	buf, restore := logging.TestSink()
	defer restore()
	s.logHostRootPolicy()
	if logged := buf.String(); !strings.Contains(logged, "filesystem root") {
		t.Errorf("no warning about a jail rooted at /: %s", logged)
	}
}
