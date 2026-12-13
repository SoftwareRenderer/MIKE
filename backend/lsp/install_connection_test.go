package lsp

// The install decision: a fresh connection joins a usable incumbent and displaces an unusable one.
// The displaced one is returned rather than dropped silently — its own relay's retire matches on
// identity and finds the key taken over, so a caller that does not release it strands the bridge
// session and the sandbox reference that came with it.

import (
	"io"
	"testing"

	"mike/pkg/bridge"
)

func liveBridgeClient(t *testing.T) *bridge.Client {
	t.Helper()
	_, stdin := io.Pipe()
	stdout, stdoutWrite := io.Pipe()
	t.Cleanup(func() {
		stdin.Close()
		stdoutWrite.Close()
	})
	return bridge.NewClient(stdin, stdout)
}

func TestInstallConnectionOnAFreeKeyInstalls(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}}
	fresh := newSandboxClient(liveBridgeClient(t), "/w", "go", "ext", nil)

	stale, joined := m.installConnection("k", fresh, 1)

	if joined != nil || stale != nil {
		t.Errorf("a free key joined %v and displaced %v, want neither", joined, stale)
	}
	if m.clients["k"] != fresh {
		t.Error("the fresh connection was not installed")
	}
}

func TestInstallConnectionJoinsAUsableIncumbentAndHoldsIt(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}}
	incumbent := newSandboxClient(liveBridgeClient(t), "/w", "go", "ext", nil)
	incumbent.refs = 2
	m.clients["k"] = incumbent
	challenger := newSandboxClient(liveBridgeClient(t), "/w", "go", "ext", nil)

	stale, joined := m.installConnection("k", challenger, 1)

	if joined != incumbent || stale != nil {
		t.Errorf("stale=%v joined=%v, want the incumbent joined and nothing displaced", stale, joined)
	}
	if m.clients["k"] != incumbent {
		t.Error("a usable incumbent was replaced")
	}
	if incumbent.refs != 3 {
		t.Errorf("refs = %d, want the holder counted", incumbent.refs)
	}

	// A tool call that cannot hand a reference back must not be counted.
	if _, joined := m.installConnection("k", challenger, 0); joined != incumbent || incumbent.refs != 3 {
		t.Errorf("a tool call took a reference it cannot release (refs=%d)", incumbent.refs)
	}
}

func TestInstallConnectionDisplacesAnUnusableIncumbent(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}}
	incumbent := newSandboxClient(liveBridgeClient(t), "/w", "go", "ext", nil)
	incumbent.dead.Store(true)
	m.clients["k"] = incumbent
	fresh := newSandboxClient(liveBridgeClient(t), "/w", "go", "ext", nil)

	stale, joined := m.installConnection("k", fresh, 1)

	if joined != nil {
		t.Error("a dead incumbent was joined instead of displaced")
	}
	if stale != incumbent {
		t.Errorf("stale=%v, want the dead incumbent named for release — dropping it here leaks its bridge session", stale)
	}
	if m.clients["k"] != fresh {
		t.Error("the fresh connection was not installed over the dead one")
	}
}
