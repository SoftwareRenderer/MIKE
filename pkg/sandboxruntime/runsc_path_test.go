package sandboxruntime

import (
	"path/filepath"
	"testing"
)

// TestRunscPathIsTheBootDecision: the resolved binary is Boot's decision, read once. A configured pin
// wins verbatim; without one, one PATH search answers; with nothing on PATH either, the bare name —
// which the version probe then refuses by name.
func TestRunscPathIsTheBootDecision(t *testing.T) {
	if got := NewRuntimeWithBoot(Boot{RunscPath: "/opt/gvisor-bin/runsc"}).RunscPath(); got != "/opt/gvisor-bin/runsc" {
		t.Errorf("RunscPath() = %q, want the configured pin verbatim", got)
	}

	bin := t.TempDir()
	stub := filepath.Join(bin, "runsc")
	writeStub(t, stub, "#!/bin/sh\n")
	t.Setenv("PATH", bin)
	if got := NewRuntimeWithBoot(Boot{}).RunscPath(); got != stub {
		t.Errorf("RunscPath() = %q, want the PATH answer %q", got, stub)
	}

	// The pin also wins over PATH.
	if got := NewRuntimeWithBoot(Boot{RunscPath: "/opt/gvisor-bin/runsc"}).RunscPath(); got != "/opt/gvisor-bin/runsc" {
		t.Errorf("RunscPath() with PATH present = %q, want the pin", got)
	}

	empty := t.TempDir()
	t.Setenv("PATH", empty)
	if got := NewRuntimeWithBoot(Boot{}).RunscPath(); got != "runsc" {
		t.Errorf("RunscPath() with no runsc anywhere = %q, want the bare name", got)
	}
}

// TestGVisorCreateArgsPinsTheRuntimePair: --runtime carries exactly the resolved path, so the binary
// MIKE probed and the binary podman execs cannot drift apart; an empty path (no startup decision to
// carry) keeps the bare name podman looks up.
func TestGVisorCreateArgsPinsTheRuntimePair(t *testing.T) {
	args := GVisorCreateArgs("kanban-sandbox-task-1", "/opt/gvisor-bin/runsc", "")
	if !hasArgPair(args, "--runtime", "/opt/gvisor-bin/runsc") {
		t.Errorf("args %v do not carry the pinned runtime path", args)
	}
	if hasArgPair(args, "--runtime", "runsc") {
		t.Errorf("args %v still carry the bare name beside the pin", args)
	}
	if !hasArgPair(GVisorCreateArgs("kanban-sandbox-task-1", "", ""), "--runtime", "runsc") {
		t.Error("an empty path must keep the bare name")
	}
}

// TestGVisorIsolationForCapsRuntimeForms: a pinned absolute path to a binary named runsc is the
// isolation a capability grant assumes; a relative path (whose binary depends on podman's working
// directory), a different binary by path, and the bare name's absences all refuse.
func TestGVisorIsolationForCapsRuntimeForms(t *testing.T) {
	accept := [][]string{
		{"create", "--runtime", "runsc", "--cap-drop", "ALL"},
		{"create", "--runtime", "/opt/gvisor-bin/runsc", "--cap-drop", "ALL"},
	}
	for _, args := range accept {
		if err := GVisorIsolationForCaps(args); err != nil {
			t.Errorf("GVisorIsolationForCaps(%v) = %v, want nil", args, err)
		}
	}
	refuse := map[string][]string{
		"relative pin":     {"create", "--runtime", "./runsc", "--cap-drop", "ALL"},
		"another binary":   {"create", "--runtime", "/usr/local/bin/runsc-old", "--cap-drop", "ALL"},
		"crun by path":     {"create", "--runtime", "/usr/bin/crun", "--cap-drop", "ALL"},
		"empty runtime":    {"create", "--runtime", "", "--cap-drop", "ALL"},
		"name as path-ish": {"create", "--runtime", "runsc/", "--cap-drop", "ALL"},
	}
	for name, args := range refuse {
		if err := GVisorIsolationForCaps(args); err == nil {
			t.Errorf("%s: GVisorIsolationForCaps(%v) = nil, want a refusal", name, args)
		}
	}
}
