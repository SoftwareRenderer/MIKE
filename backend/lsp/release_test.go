package lsp

import (
	"testing"
	"time"

	"mike/backend/extensions"
	"mike/pkg/bridge"

	"github.com/coder/websocket"

	"mike/pkg/sandboxruntime"
)

// TestReleaseHandsTheConnectionBackOnlyToTheLastHolder guards the rule that keeps a turn's
// diagnostics pass from cutting the editor's language server out from under it: there is one
// connection per (workspace, language), every holder that can outlive a call takes a reference,
// and only the last one to hand it back starts its retirement.
//
// GetOrCreate does the counting on the live path; setting refs directly here stands in for the
// extension sandbox a real GetOrCreate would have to start.
func TestReleaseHandsTheConnectionBackOnlyToTheLastHolder(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, idleTTL: time.Hour}
	key := ProcessKey("/work/tree", "go")
	m.clients[key] = newSandboxClient(nil, "/work/tree", "go", "gopls", nil)

	m.mu.Lock()
	m.clients[key].refs = 2 // an editor WebSocket and one diagnostics pass
	m.mu.Unlock()

	m.Release("/work/tree", "go")
	m.mu.Lock()
	_, ok := m.clients[key]
	refs := m.clients[key].refs
	m.mu.Unlock()
	if !ok {
		t.Fatal("Release destroyed a connection another holder was still reading")
	}
	if refs != 1 {
		t.Errorf("refs = %d after one holder handed back, want 1", refs)
	}

	// The last one out starts the idle clock rather than destroying the server: the next file open takes
	// the one that already loaded the project.
	m.Release("/work/tree", "go")
	m.mu.Lock()
	kept := m.clients[key] != nil
	m.mu.Unlock()
	if !kept {
		t.Error("the last holder's Release destroyed the server the next file open would have taken")
	}
}

// TestIdleTTLRetiresTheServerNobodyHolds: the last holder leaves the language server up so the next open
// does not repay a cold start, and a server nobody comes back for still goes away, sandbox reference and
// all.
func TestIdleTTLRetiresTheServerNobodyHolds(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, idleTTL: 20 * time.Millisecond}
	key := ProcessKey("/work/tree", "go")
	m.clients[key] = newSandboxClient(&bridge.Client{}, "/work/tree", "go", "gopls", nil)

	m.Release("/work/tree", "go")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		_, ok := m.clients[key]
		m.mu.Unlock()
		if !ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("the connection nobody holds was never retired: its sandbox reference is stranded")
}

// TestAConnectionNobodyEverHeldIsNeverRetired: the agent's `lsp` tool attaches with no reference — a tool
// call has no lifetime to release one at — so the connection it published has no holder left to start its
// retirement. Unarmed, it keeps its bridge session and its ExtensionSandboxManager reference until the
// process ends, and that container is charged to the memory budget at its cap the whole time.
func TestAConnectionNobodyEverHeldIsNeverRetired(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, idleTTL: 20 * time.Millisecond}
	key := ProcessKey("/work/tree", "go")
	fresh := newSandboxClient(&bridge.Client{}, "/work/tree", "go", "gopls", nil)

	if stale, joined := m.installConnection(key, fresh, 0); stale != nil || joined != nil {
		t.Fatalf("stale=%v joined=%v, want the free key taken by the fresh connection", stale, joined)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		_, ok := m.clients[key]
		m.mu.Unlock()
		if !ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("the connection nobody ever held is still up: its container withholds its cap from every task the budget admits")
}

// TestAHolderArrivingAfterAConnectionWasPublishedUnheld: the retirement a tool call's connection carries is
// cancelled by the editor that opens the file, exactly as the one the last holder armed is — otherwise the
// reopen finds the server that loaded its project gone under it.
func TestAHolderArrivingAfterAConnectionWasPublishedUnheld(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, idleTTL: 20 * time.Millisecond}
	key := ProcessKey("/work/tree", "go")
	installed := newSandboxClient(&bridge.Client{}, "/work/tree", "go", "gopls", nil)
	m.installConnection(key, installed, 0) // published by a tool call, with no holder

	if m.liveClient(key, true) == nil {
		t.Fatal("the file the editor opened found no server to take")
	}

	time.Sleep(200 * time.Millisecond)
	m.mu.Lock()
	_, ok := m.clients[key]
	refs := installed.refs
	idle := installed.idle
	m.mu.Unlock()
	if !ok {
		t.Error("the holder that came back lost the server its workspace was published with")
	}
	if refs != 1 {
		t.Errorf("refs = %d, want the one holder that came back", refs)
	}
	if idle != nil {
		t.Error("the retirement the empty publication armed is still armed against a held connection")
	}
}

// TestIdleTTLIsCancelledByAHolder: a file reopened within the TTL takes the server that already loaded the
// project, and must not find it gone a moment later.
func TestIdleTTLIsCancelledByAHolder(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, idleTTL: 20 * time.Millisecond}
	key := ProcessKey("/work/tree", "go")
	installed := newSandboxClient(&bridge.Client{}, "/work/tree", "go", "gopls", nil)
	m.clients[key] = installed

	m.Release("/work/tree", "go") // the last holder out: retirement armed
	if m.liveClient(key, true) == nil {
		t.Fatal("the reopened file found no server to take")
	}

	time.Sleep(200 * time.Millisecond)
	m.mu.Lock()
	_, ok := m.clients[key]
	refs := installed.refs
	m.mu.Unlock()
	if !ok {
		t.Error("a holder that came back within the TTL lost the server anyway")
	}
	if refs != 1 {
		t.Errorf("refs = %d, want the one holder that came back", refs)
	}
}

// TestCloseStopsPendingIdleRetirements: Close retires every connection itself, so a retirement still armed
// at that moment would fire at a connection the manager had already handed back.
func TestCloseStopsPendingIdleRetirements(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, done: make(chan struct{}), idleTTL: time.Hour}
	key := ProcessKey("/work/tree", "go")
	sc := newSandboxClient(&bridge.Client{}, "/work/tree", "go", "gopls", nil)
	m.clients[key] = sc

	m.Release("/work/tree", "go")
	m.Close()

	m.mu.Lock()
	idle := sc.idle
	m.mu.Unlock()
	if idle != nil {
		t.Error("Close left an idle retirement armed for a connection it had already retired")
	}
}

func TestReleaseOfUnknownWorkspaceIsHarmless(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}}

	m.Release("/never/attached", "go") // must not panic on the missing entry

	if len(m.clients) != 0 {
		t.Errorf("clients = %v, want none", m.clients)
	}
}

// TestSessionsUsingLockedCountsSessionsNotChannels backs the editor's release decision. A
// session that subscribed three channels to one workspace holds it once, so a count of
// subscribes is a number nobody can ever get back to zero and the language server is never
// handed back.
func TestSessionsUsingLockedCountsSessionsNotChannels(t *testing.T) {
	const key = "some workspace key"
	h := &LSPHandler{
		clients:    map[*websocket.Conn]*ClientSession{},
		workspaces: map[string]*workspaceState{},
	}
	h.clients[&websocket.Conn{}] = newSessionUsing(key, key, key) // three channels of one editor
	h.clients[&websocket.Conn{}] = newSessionUsing(key)
	h.clients[&websocket.Conn{}] = newSessionUsing(ProcessKey("/other", "go"))

	if got := h.sessionsUsingLocked(key); got != 2 {
		t.Errorf("sessions using the workspace = %d, want 2 (channels a session subscribed do not add holders)", got)
	}
	if got := h.sessionsUsingLocked(ProcessKey("/untouched", "typescript")); got != 0 {
		t.Errorf("sessions using an untouched workspace = %d, want 0", got)
	}
}

func newSessionUsing(workspaceKeys ...string) *ClientSession {
	s := newClientSession(&websocket.Conn{}, 0, DefaultMaxQueuedFrames)
	for _, key := range workspaceKeys {
		s.uses(key)
	}
	return s
}

// TestRetireDropsADeadConnectionOnce: a connection that can no longer be used leaves the map,
// and only once. The second retire is what a stale SendToServer does after a Release already
// removed the client — handing the sandbox reference back twice would stop a container that
// another workspace is using.
func TestRetireDropsADeadConnectionOnce(t *testing.T) {
	sm := extensions.NewExtensionSandboxManager(nil, nil, sandboxruntime.Boot{})
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, extSandbox: sm}
	key := ProcessKey("/work/tree", "go")
	m.clients[key] = newSandboxClient(nil, "/work/tree", "go", "gopls", nil)

	m.retire(key, m.clients[key])
	if _, ok := m.clients[key]; ok {
		t.Fatal("retire left a dead connection in the map")
	}

	m.retire(key, newSandboxClient(nil, "/work/tree", "go", "gopls", nil))
	if running := sm.ListRunning(); len(running) != 0 {
		t.Errorf("running sandboxes = %v, want none started by a retire", running)
	}
}

// TestRetireLeavesTheConnectionThatTookItsPlaceAlone: when two attaches race a cold workspace,
// the one that loses must not delete the connection that won. The identity check is what makes
// that true, and it is also what keeps the winner's sandbox reference intact.
func TestRetireLeavesTheConnectionThatTookItsPlaceAlone(t *testing.T) {
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}}
	key := ProcessKey("/work/tree", "go")
	installed := newSandboxClient(nil, "/work/tree", "go", "gopls", nil)
	m.clients[key] = installed

	m.retire(key, newSandboxClient(nil, "/work/tree", "go", "gopls", nil))

	if m.clients[key] != installed {
		t.Error("retiring an orphaned connection removed the live one that had taken its place")
	}
}
