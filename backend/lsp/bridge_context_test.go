package lsp

import (
	"context"
	"encoding/json/jsontext"
	"io"
	"net"
	"testing"
	"time"

	"mike/pkg/bridge"
	"mike/pkg/bridge/protocol"
)

// A bridge whose peer never reads is a language server that stopped answering. This pins that it is
// the caller's context, not a minted ceiling, that ends the call.

// wedgedBridge returns a live bridge client that will never make progress. Nothing drains the
// write half, so Write blocks; nothing writes to the read half, so the readLoop blocks and
// IsAlive stays true — which is what makes the caller's deadline the only thing that can end
// a call.
func wedgedBridge(t *testing.T) *bridge.Client {
	t.Helper()
	_, writeEnd := io.Pipe() // its reader never reads, so every Write blocks forever
	readEnd, _ := io.Pipe()  // nothing ever writes to it, so the readLoop blocks forever
	cl := bridge.NewClient(writeEnd, readEnd)
	t.Cleanup(func() {
		_ = writeEnd.Close()
		_ = readEnd.Close()
		cl.Close()
	})
	if !cl.IsAlive() {
		t.Fatal("wedged bridge fixture reports dead; the test would prove nothing")
	}
	return cl
}

func wedgedManager(t *testing.T) (*ExtensionLSPManager, *LSPProcess) {
	t.Helper()
	m := &ExtensionLSPManager{
		clients:  map[string]*sandboxClient{},
		serverCh: make(chan jsontext.Value, 1),
	}
	m.clients[processKey("/work/tree", "go")] = newSandboxClient(wedgedBridge(t), "/work/tree", "go", "ext-1", nil)
	return m, &LSPProcess{Workspace: "/work/tree", Language: "go"}
}

// TestSendToServerEndsAtTheCallersContext: a bridge that cannot answer must be ended by the caller,
// not by a ceiling this package mints — the caller is the task that is stopping or the hover whose
// wait was called off.
func TestSendToServerEndsAtTheCallersContext(t *testing.T) {
	initialize := jsontext.Value(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)

	t.Run("the caller's deadline ends the call", func(t *testing.T) {
		m, proc := wedgedManager(t)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		start := time.Now()
		err := m.SendToServer(ctx, proc, initialize)
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("SendToServer answered a bridge that can never answer; the wedged fixture is being bypassed")
		}
		if elapsed > 3*time.Second {
			t.Errorf("SendToServer took %v: the caller's 200ms deadline must end the call, not the %v ceiling", elapsed, lspSendTimeout)
		}
	})

	t.Run("a caller that already left ends it at once", func(t *testing.T) {
		m, proc := wedgedManager(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		done := make(chan error, 1)
		go func() { done <- m.SendToServer(ctx, proc, initialize) }()

		select {
		case err := <-done:
			if err == nil {
				t.Error("a call on an already-cancelled context reported success")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a call on an already-cancelled context is still waiting; stopping a task must end it at once")
		}
	})
}

// A slow language server is not a dead connection: only a fault the caller's context did not end
// retires one.

// silentBridge returns a live bridge client that drains every request and never answers: the caller's
// deadline is the only thing that can end a call, and IsAlive stays true.
func silentBridge(t *testing.T) *bridge.Client {
	t.Helper()
	hostSide, agentSide := net.Pipe()
	go func() {
		for {
			if _, err := protocol.ReadFrame(agentSide); err != nil {
				return
			}
		}
	}()
	silentRead, _ := io.Pipe() // nothing ever writes to it: the readLoop blocks, IsAlive stays true
	cl := bridge.NewClient(hostSide, silentRead)
	t.Cleanup(func() {
		hostSide.Close()
		agentSide.Close()
		silentRead.Close()
		cl.Close()
	})
	if !cl.IsAlive() {
		t.Fatal("silent bridge fixture reports dead; the test would prove nothing")
	}
	return cl
}

func managerWithBridge(t *testing.T, cl *bridge.Client) (*ExtensionLSPManager, *LSPProcess) {
	t.Helper()
	m := &ExtensionLSPManager{
		clients:  map[string]*sandboxClient{},
		serverCh: make(chan jsontext.Value, 1),
	}
	m.clients[processKey("/work/tree", "go")] = newSandboxClient(cl, "/work/tree", "go", "ext-1", nil)
	return m, &LSPProcess{Workspace: "/work/tree", Language: "go"}
}

func TestSendToServerLeavesASlowServerAlone(t *testing.T) {
	m, proc := managerWithBridge(t, silentBridge(t))
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	if err := m.SendToServer(ctx, proc, jsontext.Value(`{"jsonrpc":"2.0","id":1,"method":"textDocument/hover"}`)); err == nil {
		t.Fatal("a bridge that never answers must not answer")
	}
	m.mu.Lock()
	_, held := m.clients[processKey("/work/tree", "go")]
	m.mu.Unlock()
	if !held {
		t.Error("the slow language server was retired: the next request repays the whole cold load")
	}
}

// TestSendToServerRetiresWhatTheContextDidNotEnd: an answer from the other side that is a fault —
// here an Error frame, the shape a dead agent session arrives in — is not slowness. It retires, so
// the next call reconnects.
func TestSendToServerRetiresWhatTheContextDidNotEnd(t *testing.T) {
	hostSide, agentSide := net.Pipe()
	go func() {
		for {
			frame, err := protocol.ReadFrame(agentSide)
			if err != nil {
				return
			}
			_ = protocol.WriteFrame(agentSide, protocol.NewError(frame.MsgID, "lsp session closed"))
		}
	}()
	cl := bridge.NewClient(hostSide, hostSide)
	t.Cleanup(func() {
		hostSide.Close()
		agentSide.Close()
		cl.Close()
	})

	m, proc := managerWithBridge(t, cl)
	if err := m.SendToServer(t.Context(), proc, jsontext.Value(`{"jsonrpc":"2.0","id":1,"method":"textDocument/hover"}`)); err == nil {
		t.Fatal("an error frame must surface as an error")
	}
	m.mu.Lock()
	_, held := m.clients[processKey("/work/tree", "go")]
	m.mu.Unlock()
	if held {
		t.Error("a refused round trip left a dead-looking connection in the map")
	}
}
