package startup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunscPathLadder: the pin reaches Config from MIKE_RUNSC_PATH, an unset or empty value means
// "search PATH once" (the empty string), and a configured pin that is not an executable file stops
// startup naming the variable — silently running a different runtime is the defect the pin exists to kill.
func TestRunscPathLadder(t *testing.T) {
	t.Run("unset is the PATH search", func(t *testing.T) {
		clearResolverEnv(t)
		if got := mustResolve(t, Flags{}).RunscPath; got != "" {
			t.Errorf("RunscPath = %q, want empty (PATH search)", got)
		}
	})

	t.Run("empty is unset", func(t *testing.T) {
		clearResolverEnv(t)
		t.Setenv(EnvRunscPath, "")
		if got := mustResolve(t, Flags{}).RunscPath; got != "" {
			t.Errorf("RunscPath = %q, want empty", got)
		}
	})

	t.Run("an executable pin is kept", func(t *testing.T) {
		clearResolverEnv(t)
		bin := filepath.Join(t.TempDir(), "runsc")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvRunscPath, bin)
		if got := mustResolve(t, Flags{}).RunscPath; got != bin {
			t.Errorf("RunscPath = %q, want %q", got, bin)
		}
	})

	for _, tt := range []struct {
		name  string
		write func(t *testing.T) string
	}{
		{"missing file", func(t *testing.T) string { return filepath.Join(t.TempDir(), "no-runsc-here") }},
		{"a directory", func(t *testing.T) string { return t.TempDir() }},
		{"a non-executable file", func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "runsc")
			if err := os.WriteFile(p, []byte("not a binary"), 0o644); err != nil {
				t.Fatal(err)
			}
			return p
		}},
	} {
		t.Run(tt.name+" stops startup naming the variable", func(t *testing.T) {
			clearResolverEnv(t)
			// The key is what every boot requires; without it its refusal fires first and the
			// runsc-path refusal under test never speaks.
			t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
			t.Setenv(EnvRunscPath, tt.write(t))
			_, err := Resolve(Flags{})
			if err == nil {
				t.Fatal("Resolve = nil error, want a refusal naming the variable")
			}
			if !strings.Contains(err.Error(), EnvRunscPath) {
				t.Errorf("Resolve error %q does not name %s", err, EnvRunscPath)
			}
		})
	}
}
