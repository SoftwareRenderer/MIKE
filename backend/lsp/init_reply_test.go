package lsp

// The connection is the home of the initialize answer: the agent's handshake and the editor's
// channels share it, and the language server answers one initialize ever. These tests drive the
// real manager over a fake bridge, so the sharing is proved where the answer is kept, not only in
// the handler's use of it.

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"mike/pkg/bridge"
	"mike/pkg/bridge/protocol"
)

func TestTheConnectionAnswersInitializeOnceForEveryConsumer(t *testing.T) {
	agentRead, hostWrite := net.Pipe() // host → bridge
	agentWrite, hostRead := net.Pipe() // bridge → host
	cl := bridge.NewClient(hostWrite, hostRead)
	m := &ExtensionLSPManager{
		clients:  map[string]*sandboxClient{},
		serverCh: make(chan jsontext.Value, 16),
	}
	const workspace = "/work/tree"
	sc := newSandboxClient(cl, workspace, "go", "ext-1", nil)
	m.clients[processKey(workspace, "go")] = sc

	var initSends atomic.Int32
	go func() {
		for {
			f, err := protocol.ReadFrame(agentRead)
			if err != nil {
				return
			}
			if f.Type != protocol.TypeRequest {
				continue // the `initialized` notification needs no answer
			}
			req, err := protocol.ParseRequest(f)
			if err != nil || req.Method != protocol.MethodLSP {
				continue
			}
			var p protocol.LSPParams
			if err := json.Unmarshal(req.Params, &p); err != nil {
				continue
			}
			answer := []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)
			if bytes.Contains(p.Raw, []byte(`"initialize"`)) {
				initSends.Add(1)
				answer = []byte(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"textDocumentSync":1}}}`)
			}
			if err := protocol.WriteFrame(agentWrite, protocol.NewResult(req.MsgID, answer)); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = cl.Close()
		agentRead.Close()
		agentWrite.Close()
		hostRead.Close()
		hostWrite.Close()
	})

	cfg := &ServerConfig{Command: "gopls", Language: "go"}
	if err := m.EnsureInitialized(context.Background(), workspace, cfg); err != nil {
		t.Fatalf("the agent handshake failed: %v", err)
	}
	if got := initSends.Load(); got != 1 {
		t.Fatalf("%d initialize requests reached the server, want 1", got)
	}

	reply, ok := m.InitReply(workspace, "go")
	if !ok {
		t.Fatal("the connection kept no initialize answer after a completed handshake")
	}
	if !strings.Contains(string(reply), "textDocumentSync") {
		t.Errorf("the cached answer lost the server's capabilities: %s", reply)
	}

	// The second consumer shakes no second hand: the flag lives on the connection.
	if err := m.EnsureInitialized(context.Background(), workspace, cfg); err != nil {
		t.Fatalf("the second handshake failed: %v", err)
	}
	if got := initSends.Load(); got != 1 {
		t.Errorf("%d initialize requests reached the server, want the 1 the first handshake got", got)
	}

	// The editor's own answer replaces the connection's, so a channel registering later replays
	// what the server answered its own kind.
	editorAnswer := jsontext.Value(`{"jsonrpc":"2.0","id":9,"result":{"capabilities":{"textDocumentSync":2}}}`)
	m.RecordInitReply(workspace, "go", editorAnswer)
	got, ok := m.InitReply(workspace, "go")
	if !ok || string(got) != string(editorAnswer) {
		t.Errorf("InitReply after RecordInitReply = %s (ok=%v), want the editor's answer", got, ok)
	}
}
