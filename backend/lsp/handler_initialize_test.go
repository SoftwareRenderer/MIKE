package lsp

// The initialize handshake shared by every client of a workspace: forwarded once, replayed to
// the rest, and never forwarded twice while the first answer is still in flight.
import (
	"encoding/json/v2"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestInitializeIsForwardedOnceAndReplayedToEveryClient: one language server per workspace, so one
// initialize ever reaches it. The first client is answered when the server answers; every client
// after that is answered from the cached reply, under its own id and on its own channel, and each
// client is told $/lspReady — the signal the editor waits for before asking about a document.
func TestInitializeIsForwardedOnceAndReplayedToEveryClient(t *testing.T) {
	const workspace = "/tmp/test-project"
	mgr := newMockProcessManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	first := subscribeClientDefault(t, url, workspace, "main.go")

	first.sendLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"rootUri": "file://" + workspace, "capabilities": map[string]any{}},
	})
	backendID := awaitSentMethodID(t, mgr, "initialize")
	if got := countSentMethods(mgr.SentMessages(), "initialize"); got != 1 {
		t.Fatalf("%d initialize requests reached the language server, want 1", got)
	}

	mgr.Deliver(wsKey(workspace), mustMarshal(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      backendID,
		"result": map[string]any{
			"capabilities": map[string]any{
				"textDocumentSync":   1,
				"completionProvider": map[string]any{"resolveProvider": true},
			},
			"serverInfo": map[string]any{"name": "gopls", "version": "v1.0"},
		},
	}))
	receiveResponseFor(t, first, "1", 1)

	// The client's own `initialized` reaches the server, and the handler signals readiness back.
	first.sendLSP(t, map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})
	awaitSentMethod(t, mgr, "initialized", 1)
	if ready := first.receiveJSON(t); ready.Method != "$/lspReady" {
		t.Fatalf("after initialized the client got method=%s, want $/lspReady", ready.Method)
	}

	second := subscribeClient(t, url, 2, workspace, "main.go", "go")
	second.sendLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "initialize",
		"params":  map[string]any{"rootUri": "file://" + workspace, "capabilities": map[string]any{}},
	})
	cached := receiveResponseFor(t, second, "2", 2)
	var result map[string]any
	if err := json.Unmarshal(cached.Result, &result); err != nil {
		t.Fatalf("the cached answer is not JSON: %v", err)
	}
	if caps, ok := result["capabilities"].(map[string]any); !ok || caps["textDocumentSync"].(float64) != 1 {
		t.Errorf("the cached answer lost the server's capabilities: %s", cached.Result)
	}
	if ready := second.receiveJSON(t); ready.Method != "$/lspReady" {
		t.Fatalf("the second client got method=%s, want $/lspReady", ready.Method)
	}
	if got := countSentMethods(mgr.SentMessages(), "initialize"); got != 1 {
		t.Errorf("%d initialize requests reached the language server, want 1 — this workspace has its server already", got)
	}
}

// TestSecondInitializeDuringFirstResponseRouting: one client's initialize response is being routed
// while other clients' initialize requests are being handled on their own connections, against one
// workspace entry. Across that overlap exactly one initialize reaches the language server, and
// every client gets a response with its own id and channel back. Rounds because the overlap is a
// goroutine handoff wide.
func TestSecondInitializeDuringFirstResponseRouting(t *testing.T) {
	const (
		workspace = "/tmp/test-project"
		rounds    = 24
		racers    = 3 // sessions whose initialize arrives while the first response is in flight
	)
	initResponse := func(backendID any) []byte {
		return mustMarshal(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      backendID,
			"result": map[string]any{
				"capabilities": map[string]any{"textDocumentSync": 1},
				"serverInfo":   map[string]any{"name": "gopls", "version": "v1.0"},
			},
		})
	}

	for round := 1; round <= rounds; round++ {
		t.Run(fmt.Sprintf("round-%d", round), func(t *testing.T) {
			mgr := newMockProcessManager()
			handler := NewLSPHandler(newTestRegistry(), mgr)
			defer handler.Close()

			url := startTestServer(t, handler)
			first := subscribeRaceChannel(t, url, 1, workspace, "main.go", "go")
			racing := make([]*testClient, 0, racers)
			for ch := int64(2); ch <= racers+1; ch++ {
				racing = append(racing, subscribeRaceChannel(t, url, ch, workspace, "main.go", "go"))
			}

			// The first initialize is forwarded and left unanswered.
			sendInit(t, first, 1, workspace, "main.go")
			backendID := awaitSentMethodID(t, mgr, "initialize")
			response := initResponse(backendID)

			// Released together: the router caches and replays the response while the other
			// clients' initialize requests are handled on their connections' goroutines.
			start := make(chan struct{})
			var both sync.WaitGroup
			writeErr := make(chan error, len(racing))
			for i, c := range racing {
				both.Add(1)
				go func(c *testClient, id int) {
					defer both.Done()
					<-start
					writeErr <- writeInit(t, c, id, workspace, "main.go")
				}(c, i+2)
			}
			both.Go(func() {
				<-start
				mgr.Deliver(wsKey(workspace), response)
			})
			close(start)
			both.Wait()
			close(writeErr)
			for err := range writeErr {
				if err != nil {
					t.Fatalf("an initialize could not be sent: %v", err)
				}
			}

			receiveResponseFor(t, first, "1", 1)
			for i, c := range racing {
				receiveResponseFor(t, c, fmt.Sprint(i+2), int64(i+2))
			}

			// A client that decided it was first forwards its own initialize only after the
			// response cleared the pending marker, so give it that same grace.
			time.Sleep(20 * time.Millisecond)
			if got := countSentMethods(mgr.SentMessages(), "initialize"); got != 1 {
				t.Errorf("%d initialize requests reached the language server, want exactly 1", got)
			}
		})
	}
}
