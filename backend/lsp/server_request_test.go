package lsp

// A language server that asks something of its client waits for the answer. Dropping those asks is
// what stopped gopls reporting its load as `$/progress`, so the frames MIKE can answer are answered,
// and nothing else may be mistaken for one. What a server sends unasked is this file's other half:
// it reaches the host stamped with the connection that produced it, and only the sessions holding
// that workspace are shown it.

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"mike/pkg/bridge"
	"mike/pkg/bridge/protocol"
)

func TestServerRequestReply(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{"progress create is answered", `{"jsonrpc":"2.0","id":7,"method":"window/workDoneProgress/create","params":{"token":"1"}}`, true},
		{"capability registration is answered", `{"jsonrpc":"2.0","id":"a","method":"client/registerCapability"}`, true},
		{"capability unregistration is answered", `{"jsonrpc":"2.0","id":3,"method":"client/unregisterCapability"}`, true},
		// A request MIKE has no business serving stays dropped as it was, rather than getting a
		// success it did not earn.
		{"an ask MIKE does not serve is left alone", `{"jsonrpc":"2.0","id":4,"method":"window/showMessageRequest"}`, false},
		{"an answer is not a request", `{"jsonrpc":"2.0","id":7,"result":{"contents":{}}}`, false},
		{"an error answer is not a request", `{"jsonrpc":"2.0","id":7,"error":{"code":-32800,"message":"cancelled"}}`, false},
		{"a notification is not a request", `{"jsonrpc":"2.0","method":"textDocument/publishDiagnostics"}`, false},
		{"malformed is not a request", `{`, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reply, ok := serverRequestReply(jsontext.Value(tc.msg))
			if ok != tc.want {
				t.Fatalf("answered = %v, want %v", ok, tc.want)
			}
			if !ok {
				if reply != nil {
					t.Errorf("reply = %s for a frame that is not a request to answer", reply)
				}
				return
			}
			var frame struct {
				JSONRPC string         `json:"jsonrpc"`
				ID      jsontext.Value `json:"id"`
				Result  jsontext.Value `json:"result"`
			}
			if err := json.Unmarshal(reply, &frame); err != nil {
				t.Fatalf("reply is not JSON: %v", err)
			}
			if frame.JSONRPC != "2.0" {
				t.Errorf("jsonrpc = %q, want 2.0", frame.JSONRPC)
			}
			// The id goes back as the server wrote it: a number stays a number, a string stays a string.
			var original struct {
				ID jsontext.Value `json:"id"`
			}
			if err := json.Unmarshal(jsontext.Value(tc.msg), &original); err != nil || string(original.ID) != string(frame.ID) {
				t.Errorf("id = %s, want it back as it arrived", frame.ID)
			}
			if string(frame.Result) != "null" {
				t.Errorf("result = %q, want the JSON null", string(frame.Result))
			}
		})
	}
}

// TestForwardServerMessagesAnswersTheServersOwnRequests: the frames gopls asks of its client arrive
// unsolicited on the notification channel, where no request round trip can catch them, and the
// workspace load waits on those answers. Everything else still goes to the router untouched.
func TestForwardServerMessagesAnswersTheServersOwnRequests(t *testing.T) {
	agentRead, hostWrite := net.Pipe() // host → bridge (the manager's LSPWrite replies)
	agentWrite, hostRead := net.Pipe() // bridge → host (unsolicited frames)
	cl := bridge.NewClient(hostWrite, hostRead)
	m := &ExtensionLSPManager{
		clients:  map[string]*sandboxClient{},
		serverCh: make(chan ServerMessage, 8),
	}
	key := ProcessKey("/work/tree", "go")
	sc := newSandboxClient(cl, "/work/tree", "go", "ext-1", nil)
	m.clients[key] = sc
	go m.forwardServerMessages(key, sc)
	t.Cleanup(func() {
		_ = cl.Close()
		agentRead.Close()
		agentWrite.Close()
		hostRead.Close()
		hostWrite.Close()
	})

	ask := `{"jsonrpc":"2.0","id":7,"method":"window/workDoneProgress/create","params":{"token":"t"}}`
	foreign := `{"jsonrpc":"2.0","method":"textDocument/publishDiagnostics","params":{"textDocument":{"uri":"file:///elsewhere/x.go"},"diagnostics":[]}}`
	diag := `{"jsonrpc":"2.0","method":"textDocument/publishDiagnostics","params":{"textDocument":{"uri":"file:///work/tree/a.go"},"diagnostics":[]}}`
	for _, payload := range []string{ask, foreign, diag} {
		if err := protocol.WriteFrame(agentWrite, &protocol.Frame{
			MsgID: 0, Type: protocol.TypeNotification, Payload: []byte(payload),
		}); err != nil {
			t.Fatalf("deliver %s: %v", payload[:30], err)
		}
	}

	// The ask is answered over the bridge as an LSPWrite: a notification frame carrying the
	// [method][reserved][jsonLen] layout and result:null.
	replyFrame := readBridgeFrame(t, agentRead)
	if replyFrame.Type != protocol.TypeNotification || replyFrame.Payload[0] != 0x0A { // protocol.MethodLSP
		t.Fatalf("reply frame = type %d method %d, want an LSPWrite", replyFrame.Type, replyFrame.Payload[0])
	}
	var envelope struct {
		Raw struct {
			ID     jsontext.Value `json:"id"`
			Result jsontext.Value `json:"result"`
		} `json:"raw"`
	}
	body := replyFrame.Payload[6 : 6+int(uint32(replyFrame.Payload[2])<<24|uint32(replyFrame.Payload[3])<<16|uint32(replyFrame.Payload[4])<<8|uint32(replyFrame.Payload[5]))]
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("reply is not an LSPParams envelope: %v (%s)", err, body)
	}
	reply := envelope.Raw
	if reply.ID.String() != "7" || string(reply.Result) != "null" {
		t.Errorf("reply = id %s result %s, want id 7 and the JSON null", reply.ID, reply.Result)
	}

	// The ask and the foreign document never reach the browser; the workspace's own diagnostics do,
	// stamped with the connection that produced it.
	select {
	case got := <-m.serverCh:
		if got.WorkspaceKey != key {
			t.Errorf("frame stamped with workspace=%q, want the connection's own key %q", got.WorkspaceKey, key)
		}
		if !strings.Contains(string(got.Msg), "publishDiagnostics") {
			t.Errorf("router got %s before the diagnostics; the server's own request leaked to the browser", got.Msg)
		}
		if strings.Contains(string(got.Msg), "/elsewhere/") {
			t.Errorf("router got a document from outside the workspace: %s", got.Msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the diagnostics never reached the router")
	}
	select {
	case got := <-m.serverCh:
		t.Errorf("a second frame reached the router: %s", got.Msg)
	case <-time.After(200 * time.Millisecond):
	}
}

func readBridgeFrame(t *testing.T, r io.Reader) *protocol.Frame {
	t.Helper()
	type result struct {
		frame *protocol.Frame
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := protocol.ReadFrame(r)
		ch <- result{f, err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("read bridge frame: %v", got.err)
		}
		return got.frame
	case <-time.After(3 * time.Second):
		t.Fatal("the manager never wrote the reply it owes the language server")
		return nil
	}
}

// publishDiagnosticsFor is one server notification about one document of one workspace. A real
// publishDiagnostics body quotes the source it describes, which is why it is the frame whose audience
// matters.
func publishDiagnosticsFor(workspace, file, message string) jsontext.Value {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/publishDiagnostics",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": "file://" + workspace + "/" + file},
			"diagnostics":  []any{map[string]any{"severity": 1, "message": message}},
		},
	})
	return jsontext.Value(body)
}

// socketDelivers reports whether a frame arrives on the client's socket within the window. A frame that
// must never arrive is only provable by waiting for it.
func socketDelivers(t *testing.T, c *testClient, window time.Duration) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), window)
	defer cancel()
	_, _, err := c.conn.Read(ctx)
	return err == nil
}

// TestAServerNotificationReachesOnlyTheSessionsUsingItsWorkspace: one browser tab holds channels of
// several workspaces at once — a project's explorer and a task's worktree — so a frame of another
// workspace arriving on its socket puts the project boundary on the browser's side of the wire. The
// router knows which connection produced a frame and filters with that.
func TestAServerNotificationReachesOnlyTheSessionsUsingItsWorkspace(t *testing.T) {
	const (
		holding      = "/tmp/notif-holder"
		stranger     = "/tmp/notif-stranger"
		quote        = "declared and not used"
		strangerSays = "the other workspace's own text"
	)
	mgr := newGateManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	own := subscribeClientDefault(t, url, holding, "main.go")
	excluded := subscribeClientDefault(t, url, stranger, "main.go")

	mgr.deliver(wsKey(holding), publishDiagnosticsFor(holding, "main.go", quote))

	got := own.receive(t)
	if !strings.Contains(string(got), quote) {
		t.Fatalf("the session that holds the workspace received %s, want its own diagnostics", got)
	}

	// A read that runs out of its window hangs up the socket, so this is the last thing asked of
	// `excluded`, and the session proving that a workspace's own frames do arrive is another one.
	if socketDelivers(t, excluded, 300*time.Millisecond) {
		t.Fatal("a session holding only another workspace was sent this one's diagnostics")
	}

	witness := subscribeClientDefault(t, url, stranger, "main.go")
	mgr.deliver(wsKey(stranger), publishDiagnosticsFor(stranger, "main.go", strangerSays))
	if arrived := witness.receive(t); !strings.Contains(string(arrived), strangerSays) {
		t.Fatalf("the session of the other workspace received %s, want its own notification", arrived)
	}
}

// TestAServerNotificationNamesNoChannelSoItsSessionFansItOut: a notification names no document and no
// channel, so the browser delivers the one copy it gets to every channel of the session — a copy per
// channel would show the same sentence twice, and a copy narrowed to one channel leaves the other
// editor mute. Another session of the same workspace gets its own copy: the scoping is per session.
func TestAServerNotificationNamesNoChannelSoItsSessionFansItOut(t *testing.T) {
	const workspace = "/tmp/notif-two-channels"
	mgr := newGateManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)

	// One socket carrying two channels of one workspace: one tab with two editors open on it.
	shared := connectClient(t, url)
	for _, ch := range []int64{1, 2} {
		shared.send(t, map[string]any{
			"_ch":    ch,
			"method": "workspace/subscribe",
			"params": map[string]any{"workspace": workspace, "file": "main.go"},
		})
		shared.receiveJSON(t) // the $/lspReady this channel's subscribe answered with
	}
	also := subscribeClientDefault(t, url, workspace, "main.go")

	mgr.deliver(wsKey(workspace), publishDiagnosticsFor(workspace, "main.go", "missing return statement"))

	first := shared.receive(t)
	if !strings.Contains(string(first), "missing return statement") {
		t.Fatalf("the session holding two channels of the workspace received %s", first)
	}
	var frame map[string]any
	if err := json.Unmarshal(first, &frame); err != nil {
		t.Fatalf("the notification is not JSON: %v (%s)", err, first)
	}
	if _, named := frame["_ch"]; named {
		t.Errorf("the notification named channel %v: a frame every channel of the workspace must see names none", frame["_ch"])
	}
	if socketDelivers(t, shared, 300*time.Millisecond) {
		t.Error("the session was sent a copy per channel; the browser fans the one copy out itself")
	}
	if !socketDelivers(t, also, 2*time.Second) {
		t.Error("a second session of the same workspace got no copy of its notification")
	}
}
