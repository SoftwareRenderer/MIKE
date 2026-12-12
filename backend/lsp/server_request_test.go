package lsp

// A language server that asks something of its client waits for the answer. Dropping those asks is
// what stopped gopls reporting its load as `$/progress`, so the frames MIKE can answer are answered,
// and nothing else may be mistaken for one.

import (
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
		serverCh: make(chan jsontext.Value, 8),
	}
	key := processKey("/work/tree", "go")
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

	// The ask and the foreign document never reach the browser; the workspace's own diagnostics do.
	select {
	case got := <-m.serverCh:
		if !strings.Contains(string(got), "publishDiagnostics") {
			t.Errorf("router got %s before the diagnostics; the server's own request leaked to the browser", got)
		}
		if strings.Contains(string(got), "/elsewhere/") {
			t.Errorf("router got a document from outside the workspace: %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the diagnostics never reached the router")
	}
	select {
	case got := <-m.serverCh:
		t.Errorf("a second frame reached the router: %s", got)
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
