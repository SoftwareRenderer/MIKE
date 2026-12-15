package lsp

// The socket's own contract: one connection may hold several workspaces, a subscription is
// answered only for a workspace the caller was allowed, and an origin that is not the host's is
// refused before the upgrade.
import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDisconnectCleanup(t *testing.T) {
	mgr := newMockProcessManager()
	reg := newTestRegistry()
	handler := NewLSPHandler(reg, mgr)
	defer handler.Close()

	url := startTestServer(t, handler)

	client := subscribeClientDefault(t, url, "/tmp/test-project", "main.go")

	if mgr.ProcessCount() != 1 {
		t.Errorf("expected 1 process, got %d", mgr.ProcessCount())
	}

	client.conn.Close(websocket.StatusNormalClosure, "done")

	// Cleanup is asynchronous, so it is polled to an answer rather than given a guessed grace period.
	deadline := time.Now().Add(2 * time.Second)
	for mgr.ProcessCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	if mgr.ProcessCount() != 0 {
		t.Errorf("expected 0 processes after disconnect, got %d", mgr.ProcessCount())
	}
}

func TestTwoClientsSameWorkspace(t *testing.T) {
	mgr := newMockProcessManager()
	reg := newTestRegistry()
	handler := NewLSPHandler(reg, mgr)
	defer handler.Close()

	url := startTestServer(t, handler)

	client1 := subscribeClient(t, url, 1, "/tmp/test-project", "main.go", "go")
	client2 := subscribeClient(t, url, 2, "/tmp/test-project", "main.go", "go")

	client1.sendLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      100,
		"method":  "textDocument/completion",
		"params":  map[string]any{},
	})

	sent := waitForSentMessages(t, mgr, 1)
	if len(sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(sent))
	}

	var m map[string]any
	json.Unmarshal(sent[0], &m)
	response := map[string]any{
		"jsonrpc": "2.0",
		"id":      m["id"],
		"result":  map[string]any{"items": []any{}},
	}
	respData, _ := json.Marshal(response)
	mgr.Deliver(wsKey("/tmp/test-project"), respData)

	resp := client1.receiveJSON(t)
	if resp.ID == nil || resp.ID.String() != "100" {
		t.Errorf("client1: expected id 100, got %v", resp.ID)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, _, err := client2.conn.Read(ctx)
	if err == nil {
		t.Error("client2 should not have received the response")
	}
}

func TestMultiWorkspaceSingleConnection(t *testing.T) {
	// Two channels on one connection: a request reaches its own workspace and the answer
	// its own channel.
	mgr := newMockProcessManager()
	reg := newTestRegistry()
	handler := NewLSPHandler(reg, mgr)
	defer handler.Close()

	url := startTestServer(t, handler)

	client := connectClient(t, url)

	client.channelID = 1
	client.workspace = "/tmp/project-a"
	client.language = "go"
	client.send(t, map[string]any{
		"_ch":    1,
		"method": "workspace/subscribe",
		"params": map[string]any{
			"workspace": "/tmp/project-a",
			"file":      "main.go",
		},
	})

	client.channelID = 2
	client.workspace = "/tmp/project-b"
	client.language = "go"
	client.send(t, map[string]any{
		"_ch":    2,
		"method": "workspace/subscribe",
		"params": map[string]any{
			"workspace": "/tmp/project-b",
			"file":      "main.go",
		},
	})

	time.Sleep(50 * time.Millisecond)

	client.receiveJSON(t) // ch=1 ready
	client.receiveJSON(t) // ch=2 ready

	if mgr.ProcessCount() != 2 {
		t.Errorf("expected 2 processes, got %d", mgr.ProcessCount())
	}

	client.channelID = 1
	client.workspace = "/tmp/project-a"
	client.language = "go"
	client.sendLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      100,
		"method":  "textDocument/completion",
		"params":  map[string]any{},
	})

	sent := waitForSentMessages(t, mgr, 1)
	if len(sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(sent))
	}

	var m map[string]any
	json.Unmarshal(sent[0], &m)
	response := map[string]any{
		"jsonrpc": "2.0",
		"id":      m["id"],
		"result":  map[string]any{"items": []any{"from-a"}},
	}
	respData, _ := json.Marshal(response)
	mgr.Deliver(wsKey(client.workspace), respData)

	resp := client.receiveJSON(t)
	if resp.ID == nil || resp.ID.String() != "100" {
		t.Errorf("expected id 100, got %v", resp.ID)
	}

	client.channelID = 2
	client.workspace = "/tmp/project-b"
	client.language = "go"
	client.sendLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      200,
		"method":  "textDocument/completion",
		"params":  map[string]any{},
	})

	sent2 := waitForSentMessages(t, mgr, 2)
	if len(sent2) != 2 {
		t.Fatalf("expected 2 sent messages, got %d", len(sent2))
	}

	var m2 map[string]any
	json.Unmarshal(sent2[1], &m2)
	response2 := map[string]any{
		"jsonrpc": "2.0",
		"id":      m2["id"],
		"result":  map[string]any{"items": []any{"from-b"}},
	}
	respData2, _ := json.Marshal(response2)
	mgr.Deliver(wsKey(client.workspace), respData2)

	resp2 := client.receiveJSON(t)
	if resp2.ID == nil || resp2.ID.String() != "200" {
		t.Errorf("expected id 200, got %v", resp2.ID)
	}
}

// TestRouteDropsFramesItCannotDispatch: a server request (id and method), a frame with neither, and
// an empty object have no destination: they reach no client and do not stop the router. The
// notification sent last is the observable half — a session receives the notification of a workspace
// it holds, so it is the only frame this client may get.
func TestRouteDropsFramesItCannotDispatch(t *testing.T) {
	mgr := newMockProcessManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, "/tmp/test-project", "main.go")

	for _, frame := range []jsontext.Value{
		jsontext.Value(`{"jsonrpc":"2.0","id":99,"method":"window/workDoneProgress","params":{"token":"abc"}}`),
		jsontext.Value(`{"jsonrpc":"2.0","result":{}}`),
		jsontext.Value(`{}`),
	} {
		mgr.Deliver(wsKey("/tmp/test-project"), frame)
	}

	mgr.Deliver(wsKey("/tmp/test-project"), jsontext.Value(`{"jsonrpc":"2.0","method":"window/logMessage","params":{"type":3,"message":"probe"}}`))

	first := client.receive(t)
	if !strings.Contains(string(first), "window/logMessage") {
		t.Errorf("first frame after the undeliverable ones = %s, want the probe notification", first)
	}
}

func TestUnknownExtensionRejected(t *testing.T) {
	mgr := newMockProcessManager()
	reg := newTestRegistry()
	handler := NewLSPHandler(reg, mgr)
	defer handler.Close()

	url := startTestServer(t, handler)

	client := connectClient(t, url)
	client.send(t, map[string]any{
		"method": "workspace/subscribe",
		"params": map[string]any{
			"workspace": "/tmp/test-project",
			"file":      "file.unknown",
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, _, err := client.conn.Read(ctx)
	if err == nil {
		t.Error("expected connection to be closed for unknown extension")
	}
}

// TestSubscriptionHonoursTheWorkspaceValidator: the workspace a browser names is the client's, and a
// subscribed workspace is bind-mounted into the extension sandbox — so a refused workspace spawns
// nothing and ends the connection, and an accepted one spawns exactly the one server it asked for.
func TestSubscriptionHonoursTheWorkspaceValidator(t *testing.T) {
	allowed := "/tmp/test-project"
	validator := func(ws string) bool { return ws == allowed }

	t.Run("refused spawns nothing", func(t *testing.T) {
		mgr := newMockProcessManager()
		handler := NewLSPHandler(newTestRegistry(), mgr)
		handler.SetWorkspaceValidator(validator)
		defer handler.Close()

		client := connectClient(t, startTestServer(t, handler))
		client.channelID = 1
		client.workspace = "/etc"
		client.language = "go"
		client.send(t, map[string]any{
			"_ch":    1,
			"method": "workspace/subscribe",
			"params": map[string]any{"workspace": "/etc", "file": "main.go"},
		})

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, _, err := client.conn.Read(ctx); err == nil {
			t.Fatal("a disallowed workspace was subscribed anyway")
		}
		if got := mgr.ProcessCount(); got != 0 {
			t.Fatalf("a refused workspace spawned %d server(s)", got)
		}
	})

	t.Run("accepted spawns one", func(t *testing.T) {
		mgr := newMockProcessManager()
		handler := NewLSPHandler(newTestRegistry(), mgr)
		handler.SetWorkspaceValidator(validator)
		defer handler.Close()

		subscribeClientDefault(t, startTestServer(t, handler), allowed, "main.go")
		if got := mgr.ProcessCount(); got != 1 {
			t.Fatalf("an allowed workspace spawned %d servers, want 1", got)
		}
	})
}

// TestWebSocketOriginIsPinnedToTheHost: the socket serves this install's own page and nobody else's.
func TestWebSocketOriginIsPinnedToTheHost(t *testing.T) {
	mgr := newMockProcessManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()
	url := startTestServer(t, handler)

	t.Run("another origin is refused", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, _, err := websocket.Dial(ctx, url+"/api/lsp", &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{"https://evil.example.com"}},
		})
		if err == nil {
			t.Fatal("a cross-origin WebSocket handshake was accepted")
		}
	})

	t.Run("the page's own origin is accepted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, url+"/api/lsp", &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{url}},
		})
		if err != nil {
			t.Fatalf("the same-origin handshake failed: %v", err)
		}
		defer conn.CloseNow()
	})
}
