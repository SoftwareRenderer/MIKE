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
func (m *gateManager) answerError(serverID, message string) {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      jsontext.Value(serverID),
		"error":   map[string]any{"code": -32602, "message": message},
	})
	m.replies <- body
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
	ws, ok := h.lookupWorkspace(processKey(workspacePath, "go"))
	if !ok {
		return -1
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return len(ws.queuedInitialize)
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

	mgr.answerError(mgr.lastIDOf(t, initMethod), refusal)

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

	mgr.replies <- []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)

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
