package lsp

// What an editor meets when the language server behind its channel stops existing. A workspace entry is
// created only by a subscribe or an initialize, so a refusal the browser cannot act on leaves the file dead
// until a person reopens it by hand.

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"
)

// answerError pushes one server refusal onto the stream the handler routes from, under the id the request
// was given.
func (m *gateManager) answerError(workspaceKey, serverID, message string) {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      jsontext.Value(serverID),
		"error":   map[string]any{"code": -32602, "message": message},
	})
	m.deliver(workspaceKey, body)
}

func sendInitializeTo(t *testing.T, c *testClient, id int, root string) {
	t.Helper()
	c.sendLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  initMethod,
		"params": map[string]any{
			"processId":    1,
			"rootUri":      "file://" + root,
			"capabilities": map[string]any{},
		},
	})
}

// eventually waits for a condition the handler's own goroutines satisfy, failing after 5s.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// queuedInitializes is how many initialize requests one workspace holds behind the one in flight. A test
// that answers before the second arrives would send it to the server instead of queueing it.
func queuedInitializes(t *testing.T, h *LSPHandler, workspacePath string) int {
	t.Helper()
	ws, ok := h.lookupWorkspace(ProcessKey(workspacePath, "go"))
	if !ok {
		return -1
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return len(ws.queuedInitialize)
}

// entryDetached reports whether the workspace's entry has outlived its last session and handed its
// reference back.
func entryDetached(t *testing.T, h *LSPHandler, workspacePath string) bool {
	t.Helper()
	ws, ok := h.lookupWorkspace(ProcessKey(workspacePath, "go"))
	return ok && ws.isDetached()
}

// initCapabilities is the answer a server gives an initialize: capabilities, or the wait never settles.
func initCapabilities(backendID any) jsontext.Value {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      jsontext.Value(fmt.Sprint(backendID)),
		"result": map[string]any{
			"capabilities": map[string]any{"textDocumentSync": 1},
		},
	})
	return body
}

// TestARequestOnADroppedWorkspaceIsRefusedAsAServerThatWentAway: the entry goes away under a request in
// flight, and every request after it meets the same fault. A refusal the browser cannot act on leaves the
// opened file dead until a person closes and reopens it.
func TestARequestOnADroppedWorkspaceIsRefusedAsAServerThatWentAway(t *testing.T) {
	mgr := newMockProcessManager()
	// The real manager wraps the sentinel when the bridge outlived the server; the double has to send
	// the same shape.
	mgr.goStale(fmt.Errorf("sandbox client %w for workspace=/tmp/wt lang=go", errStaleClient))
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, "/tmp/wt", "main.go")

	sendHoverWithID(t, client, 1)
	first := client.receiveJSON(t)
	if first.ID == nil || first.ID.String() != "1" {
		t.Fatalf("the first hover was answered under id=%v, want the browser's own 1", first.ID)
	}
	if first.Error == nil || first.Error.Code != serverGoneCode {
		t.Fatalf("the first hover was refused as %+v, want error code %d", first.Error, serverGoneCode)
	}
	if strings.Contains(first.Error.Message, "reopen") {
		t.Errorf("the refusal tells the person to reopen the file (%q); the editor does that", first.Error.Message)
	}

	// The refusal above dropped the entry, so this one meets the fault on the other side of it.
	sendHoverWithID(t, client, 2)
	second := client.receiveJSON(t)
	if second.Error == nil || second.Error.Code != serverGoneCode {
		t.Fatalf("the second hover was refused as %+v, want the same code %d as the first", second.Error, serverGoneCode)
	}
	if second.Error.Message != first.Error.Message {
		t.Errorf("the same fault answered two sentences: %q then %q", first.Error.Message, second.Error.Message)
	}

	// A tab that opens the file again asks for a new server, which is what the browser's reconnect does: its
	// subscribe registers a fresh entry.
	mgr.goHealthy()
	reopened := subscribeClientDefault(t, url, "/tmp/wt", "main.go")
	sendHoverWithID(t, reopened, 1)
	eventually(t, "the reopened file's hover to reach the language server", func() bool {
		return countSentMethods(mgr.SentMessages(), "textDocument/hover") == 2
	})
}

// TestARefusedInitializationAnswersEveryoneWaitingBehindIt: a server that refuses its initialization said
// why, and whoever queued behind it must hear it. An initialization left in flight is never answered, so a
// queue that keeps waiting for it strands every editor that opens the workspace afterwards.
func TestARefusedInitializationAnswersEveryoneWaitingBehindIt(t *testing.T) {
	const refusal = `Invalid settings: setting option "codeLens": unexpected setting`
	mgr := newGateManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, "/tmp/wt-init", "main.go")

	sendInitializeTo(t, first, 1, "/tmp/wt-init")
	mgr.waitUntilFinished(t, initMethod, "the first initialize reached the server")

	// A second editor opens a file in the same workspace while that request is still outstanding.
	second := subscribeClientDefault(t, url, "/tmp/wt-init", "helpers_test.go")
	sendInitializeTo(t, second, 9, "/tmp/wt-init")
	eventually(t, "the second initialize to queue behind the first", func() bool {
		return queuedInitializes(t, handler, "/tmp/wt-init") == 1
	})

	mgr.answerError(wsKey("/tmp/wt-init"), mgr.lastIDOf(t, initMethod), refusal)

	owner := first.receiveJSON(t)
	if owner.ID == nil || owner.ID.String() != "1" || owner.Error == nil {
		t.Fatalf("the initialize in flight was answered as %+v, want id=1 refused", owner.ID)
	}

	waited := second.receiveJSON(t)
	if waited.ID == nil || waited.ID.String() != "9" || waited.Error == nil {
		t.Fatalf("the initialize queued behind it was answered as %+v, want id=9 refused", waited.ID)
	}
	if waited.Error.Message != refusal {
		t.Errorf("the queue was refused with %q, want the server's own words %q", waited.Error.Message, refusal)
	}
	// A refused initialization is not a server that went away: reconnecting would re-send the same refused
	// parameters, so the code stays one the browser only reads.
	if waited.Error.Code == serverGoneCode {
		t.Errorf("a refused initialization carried the reconnect code; the editor would ask forever")
	}

	// The workspace is not left claiming an initialization is still in flight: the next editor's reaches the
	// server instead of queueing behind a request nobody will answer.
	third := subscribeClientDefault(t, url, "/tmp/wt-init", "main.go")
	sendInitializeTo(t, third, 4, "/tmp/wt-init")
	eventually(t, "an initialize after the refusal to reach the server", func() bool {
		return mgr.countOf(initMethod) == 2
	})
}

// TestAnUnusableInitializationAnswerEndsTheWaitToo: a frame that is neither a refusal nor a result with
// capabilities is no initialization either, and waiting behind it is the same dead end.
func TestAnUnusableInitializationAnswerEndsTheWaitToo(t *testing.T) {
	mgr := newGateManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, "/tmp/wt-empty", "main.go")
	sendInitializeTo(t, first, 1, "/tmp/wt-empty")
	mgr.waitUntilFinished(t, initMethod, "the initialize reached the server")

	second := subscribeClientDefault(t, url, "/tmp/wt-empty", "main.go")
	sendInitializeTo(t, second, 2, "/tmp/wt-empty")
	eventually(t, "the second initialize to queue behind the first", func() bool {
		return queuedInitializes(t, handler, "/tmp/wt-empty") == 1
	})

	mgr.deliver(wsKey("/tmp/wt-empty"), []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))

	if owner := first.receiveJSON(t); owner.Error != nil {
		t.Fatalf("the initialize in flight was refused %+v, want its (empty) result", owner.Error)
	}
	waited := second.receiveJSON(t)
	if waited.Error == nil {
		t.Fatalf("the queued initialize was answered as %+v, want a refusal", waited)
	}
	if !strings.Contains(waited.Error.Message, "initialization") {
		t.Errorf("the queue was refused with %q, want a sentence naming the initialization", waited.Error.Message)
	}
}

// TestADroppedWorkspaceHandsItsServerReferenceBack: one registered entry is one reference. A count that
// never reaches zero is a language server, and the sandbox behind it, that is never retired.
func TestADroppedWorkspaceHandsItsServerReferenceBack(t *testing.T) {
	mgr := newMockProcessManager()
	mgr.goStale(fmt.Errorf("sandbox client %w for workspace=/tmp/wt-refs lang=go", errStaleClient))
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, "/tmp/wt-refs", "main.go")
	sendHoverWithID(t, client, 1)
	client.receiveJSON(t) // the refusal that dropped the entry

	// The browser's recovery: hand the channel back and ask for the file on a new server.
	reopened := subscribeClientDefault(t, url, "/tmp/wt-refs", "main.go")

	eventually(t, "the reopened workspace to be registered", func() bool { return mgr.ProcessCount() == 1 })

	_ = client.conn.CloseNow()
	_ = reopened.conn.CloseNow()
	eventually(t, "every holder of the language server to be handed back", func() bool {
		return mgr.ProcessCount() == 0
	})
}

// TestReopeningAFileDoesNotInitializeTheServerAgain: when the last socket of a workspace closes, the
// handler's entry goes with it, but the manager keeps the language server warm for the next open. A
// browser that opens the file inside that hold must get the initialize the server already gave: a
// second one is refused ("initialize called while server in initialized state") and leaves the file
// dead.
func TestReopeningAFileDoesNotInitializeTheServerAgain(t *testing.T) {
	const workspace = "/tmp/wt-reopen"
	mgr := newMockProcessManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, first, 1, workspace)
	backendID := awaitSentMethodID(t, mgr, initMethod)
	mgr.Deliver(wsKey(workspace), mustMarshal(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      backendID,
		"result": map[string]any{
			"capabilities": map[string]any{"textDocumentSync": 1},
		},
	}))
	receiveResponseFor(t, first, "1", 1)

	if _, ok := mgr.InitReply(workspace, "go"); !ok {
		t.Errorf("the handler never recorded the initialize answer on the connection; a later turn on the same server will initialize it a second time")
	}

	// The tab closes. The entry no longer goes with its last socket: it stays detached, holding the
	// answer, while the registration's reference goes back to the manager.
	_ = first.conn.CloseNow()
	eventually(t, "the entry to detach from its last session", func() bool {
		return entryDetached(t, handler, workspace)
	})

	// The file is opened again while the manager still holds that same server.
	second := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, second, 2, workspace)
	receiveResponseFor(t, second, "2", 1)
	if ready := second.receiveJSON(t); ready.Method != "$/lspReady" {
		t.Fatalf("the reopened editor got method=%s, want $/lspReady after its initialization", ready.Method)
	}
	if got := countSentMethods(mgr.SentMessages(), initMethod); got != 1 {
		t.Errorf("%d initialize requests reached the language server, want the 1 the first editor got; the reopen re-initialized a server that had already answered", got)
	}
}

// TestInitializeOnAConnectionTheAgentAlreadyInitializedIsReplayed: the agent's tools shake the
// connection's own initialize handshake, and the editor then opens the workspace on that connection.
// The server has answered its one initialize; the browser must get that answer, not a refusal of a
// second one.
func TestInitializeOnAConnectionTheAgentAlreadyInitializedIsReplayed(t *testing.T) {
	const workspace = "/tmp/wt-agent-init"
	mgr := newMockProcessManager()
	mgr.seedInitReply(workspace, "go", jsontext.Value(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"textDocumentSync":1}}}`))
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, client, 7, workspace)
	receiveResponseFor(t, client, "7", 1)
	if got := countSentMethods(mgr.SentMessages(), initMethod); got != 0 {
		t.Errorf("%d initialize requests reached the language server, want 0 — the agent's handshake already answered it", got)
	}
}

// TestAnInitializeSurvivesItsEditorWhileTheServerLoads: the editor that started the initialization can
// close its socket while the cold server is still loading. The entry must outlive that socket with its
// in-flight state, the next editor must queue behind the one request the server will answer, and the
// answer must not be discarded with the vanished session — an editor that reopens the file is waiting
// on it. This is the churn that used to produce "initialize called while server in initializing state".
func TestAnInitializeSurvivesItsEditorWhileTheServerLoads(t *testing.T) {
	const workspace = "/tmp/wt-load"
	mgr := newGateManager()
	mgr.hold(initMethod)
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, first, 1, workspace)
	mgr.waitArrived(t, initMethod) // in flight, and staying there

	_ = first.conn.CloseNow()
	eventually(t, "the reference to come back when the entry detached", func() bool {
		return mgr.releasesCount() == 1
	})

	second := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, second, 2, workspace)
	eventually(t, "the second initialize to queue behind the first", func() bool {
		return queuedInitializes(t, handler, workspace) == 1
	})

	// The server finishes loading and answers — to a request whose session is gone. The entry it
	// belonged to still waits on it.
	mgr.release(initMethod)
	mgr.deliver(wsKey(workspace), initCapabilities(mgr.lastIDOf(t, initMethod)))

	receiveResponseFor(t, second, "2", 1)
	if ready := second.receiveJSON(t); ready.Method != "$/lspReady" {
		t.Fatalf("the reopened editor got method=%s, want $/lspReady after the inherited initialization", ready.Method)
	}
	if got := mgr.sentCount(initMethod); got != 1 {
		t.Errorf("%d initialize requests reached the language server, want 1 — the churned socket made the handler re-initialize a server that was still answering the first", got)
	}
	if _, ok := mgr.InitReply(workspace, "go"); !ok {
		t.Errorf("the inherited answer never reached the connection; the next editor would initialize the same server again")
	}
}

// TestRetriedInitializesQueueBehindTheLoad: an editor that retries its initialize while the server is
// still loading must not fold the server under a storm of duplicates. Each retry queues behind the one
// request in flight, and the single answer settles them all.
func TestRetriedInitializesQueueBehindTheLoad(t *testing.T) {
	const workspace = "/tmp/wt-storm"
	mgr := newGateManager()
	mgr.hold(initMethod)
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, client, 1, workspace)
	mgr.waitArrived(t, initMethod)
	sendInitializeTo(t, client, 2, workspace)
	sendInitializeTo(t, client, 3, workspace)
	eventually(t, "both retries to queue behind the one in flight", func() bool {
		return queuedInitializes(t, handler, workspace) == 2
	})
	if got := mgr.sentCount(initMethod); got != 1 {
		t.Fatalf("%d initialize requests reached the language server, want 1 — every retry must queue, none may re-initialize the loading server", got)
	}

	mgr.release(initMethod)
	mgr.deliver(wsKey(workspace), initCapabilities(mgr.lastIDOf(t, initMethod)))
	for _, id := range []string{"1", "2", "3"} {
		receiveResponseFor(t, client, id, 1)
	}
}

// TestAConnectionTheAgentInitializedAnswersAReattachedEditor: the last editor leaves, the agent's tools
// initialize the warm connection behind the handler's back, and a new editor attaches. The connection's
// answer is the truth the re-attached entry must adopt — forwarding a fresh initialize would meet a
// server that has already answered one.
func TestAConnectionTheAgentInitializedAnswersAReattachedEditor(t *testing.T) {
	const workspace = "/tmp/wt-agent-detach"
	mgr := newMockProcessManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, workspace, "main.go")
	_ = first.conn.CloseNow()
	eventually(t, "the entry to detach after its only session", func() bool {
		return entryDetached(t, handler, workspace)
	})

	mgr.seedInitReply(workspace, "go", jsontext.Value(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"textDocumentSync":1}}}`))

	second := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, second, 4, workspace)
	receiveResponseFor(t, second, "4", 1)
	if got := countSentMethods(mgr.SentMessages(), initMethod); got != 0 {
		t.Errorf("%d initialize requests reached the language server, want 0 — the agent's handshake on the warm connection already answered it", got)
	}
}

// entryReapArmed reports whether a workspace's entry carries a pending retirement.
func entryReapArmed(t *testing.T, h *LSPHandler, workspacePath string) bool {
	t.Helper()
	ws, ok := h.lookupWorkspace(ProcessKey(workspacePath, "go"))
	if !ok {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return ws.reap != nil
}

// TestAWorkspaceNobodyOpensAgainIsNotServedForever: the last socket leaving detaches the entry rather than
// dropping it, because its initialization state belongs to the warm connection underneath. Once that hold
// is over the entry is a writer goroutine, a 128-slot queue and a cached initialize answer that nothing can
// reach again — and a task worktree is a fresh key per task, so the entries accumulate across every task the
// person opens.
func TestAWorkspaceNobodyOpensAgainIsNotServedForever(t *testing.T) {
	const workspace = "/tmp/wt-reap"
	mgr := newGateManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	handler.reapTTL = 20 * time.Millisecond
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, client, 1, workspace)
	mgr.waitUntilFinished(t, initMethod, "the initialize reached the server")
	mgr.deliver(wsKey(workspace), initCapabilities(mgr.lastIDOf(t, initMethod)))
	receiveResponseFor(t, client, "1", 1)

	key := ProcessKey(workspace, "go")
	ws, ok := handler.lookupWorkspace(key)
	if !ok {
		t.Fatal("the subscribed workspace has no entry")
	}

	_ = client.conn.CloseNow()
	eventually(t, "the entry to detach from its last session", func() bool {
		return entryDetached(t, handler, workspace)
	})
	eventually(t, "the detached entry to be reaped", func() bool {
		_, ok := handler.lookupWorkspace(key)
		return !ok
	})

	select {
	case <-ws.quit:
	default:
		t.Error("the reaped entry's writer was never told to stop: its goroutine and its queue are still live")
	}
	if ws.enqueueWrite(&writeJob{}) {
		t.Error("the reaped entry still takes messages for a server nobody is waiting on")
	}
	if got := mgr.releasesCount(); got != 1 {
		t.Errorf("the manager's reference was handed back %d times, want the one the detach paid — a second is a count the next holder cannot see", got)
	}
}

// TestReattachingInsideTheReapHoldKeepsTheEntryAndItsAnswer: the hold a reap waits out is the hold the
// manager keeps the language server for, so a file reopened inside it must find the same entry — the one
// that already holds the initialize answer. Re-initializing a server that answered one is the failure
// invariant 14 exists to stop.
func TestReattachingInsideTheReapHoldKeepsTheEntryAndItsAnswer(t *testing.T) {
	const workspace = "/tmp/wt-reap-reattach"
	mgr := newMockProcessManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	handler.reapTTL = 300 * time.Millisecond
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, first, 1, workspace)
	backendID := awaitSentMethodID(t, mgr, initMethod)
	mgr.Deliver(wsKey(workspace), initCapabilities(backendID))
	receiveResponseFor(t, first, "1", 1)

	key := ProcessKey(workspace, "go")
	ws, ok := handler.lookupWorkspace(key)
	if !ok {
		t.Fatal("the subscribed workspace has no entry")
	}

	_ = first.conn.CloseNow()
	eventually(t, "the entry to detach from its last session", func() bool {
		return entryDetached(t, handler, workspace)
	})
	if !entryReapArmed(t, handler, workspace) {
		t.Error("a detached entry carries no retirement")
	}

	second := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, second, 2, workspace)
	receiveResponseFor(t, second, "2", 1)

	if got := countSentMethods(mgr.SentMessages(), initMethod); got != 1 {
		t.Errorf("%d initialize requests reached the language server, want the 1 the first editor got; the reopen re-initialized a server that had already answered", got)
	}
	if again, ok := handler.lookupWorkspace(key); !ok || again != ws {
		t.Error("the editor that came back did not find the entry that held the answer")
	}
	if entryReapArmed(t, handler, workspace) {
		t.Error("the re-attach left a retirement armed against an entry its editor is using")
	}
	if mgr.ProcessCount() != 1 {
		t.Errorf("the re-attached entry holds %d language servers, want the one it retakes on re-attach", mgr.ProcessCount())
	}

	time.Sleep(5 * handler.reapTTL)
	if _, ok := handler.lookupWorkspace(key); !ok {
		t.Error("the entry was reaped under the editor that re-attached to it")
	}
}

// TestAReapNeverDropsAnEntryWhoseInitializationIsStillBeingWorkedOn: the in-flight initialize is the reason
// the entry outlived its editor — its answer settles whoever queued behind it, and the entry is the only
// place that queue and that flag live. Once the server has answered, the same entry goes.
func TestAReapNeverDropsAnEntryWhoseInitializationIsStillBeingWorkedOn(t *testing.T) {
	const workspace = "/tmp/wt-reap-loading"
	mgr := newGateManager()
	mgr.hold(initMethod)
	handler := NewLSPHandler(newTestRegistry(), mgr)
	handler.reapTTL = 20 * time.Millisecond
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, first, 1, workspace)
	mgr.waitArrived(t, initMethod)

	_ = first.conn.CloseNow()
	eventually(t, "the reference to come back when the entry detached", func() bool {
		return mgr.releasesCount() == 1
	})

	time.Sleep(10 * handler.reapTTL)
	if _, ok := handler.lookupWorkspace(ProcessKey(workspace, "go")); !ok {
		t.Fatal("the reaper took an entry while the server was still answering its initialization")
	}

	// The next editor of that workspace queues behind the request in flight, exactly as it would have
	// had its predecessor's socket stayed open.
	second := subscribeClientDefault(t, url, workspace, "main.go")
	sendInitializeTo(t, second, 2, workspace)
	eventually(t, "the second initialize to queue behind the first", func() bool {
		return queuedInitializes(t, handler, workspace) == 1
	})
	if got := mgr.sentCount(initMethod); got != 1 {
		t.Errorf("%d initialize requests reached the language server, want 1", got)
	}

	mgr.release(initMethod)
	mgr.deliver(wsKey(workspace), initCapabilities(mgr.lastIDOf(t, initMethod)))
	receiveResponseFor(t, second, "2", 1)

	// With the answer in, the entry is nothing but a writer and a cache again, and it goes on the next
	// hold — the reap is not lost by having declined once.
	_ = second.conn.CloseNow()
	eventually(t, "the entry to detach from its last session", func() bool {
		return entryDetached(t, handler, workspace)
	})
	eventually(t, "the entry to be reaped once its initialization had settled", func() bool {
		_, ok := handler.lookupWorkspace(ProcessKey(workspace, "go"))
		return !ok
	})
}
