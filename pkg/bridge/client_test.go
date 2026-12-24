package bridge

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"mike/pkg/bridge/protocol"
)

// pumpFrames stands in for a bridge's read side: it reads frames off the agent's end of the request
// pipe until that pipe closes, and hands each one to answer. Every mock bridge here needs this loop and
// differs only in what it answers.
func pumpFrames(agentRead io.Reader, answer func(*protocol.Frame)) {
	go func() {
		for {
			frame, err := protocol.ReadFrame(agentRead)
			if err != nil {
				return // pipe closed
			}
			answer(frame)
		}
	}()
}

// newDeadClient wires a client to a bridge whose answer pipe is already closed — the state a bridge
// dying without Client.Close() leaves — and waits in the synctest bubble until readLoop has exited.
// The returned io.Closer is the agent's end of the request pipe, for the caller to close at the end;
// closing the client stays the caller's, so it happens inside the same bubble.
func newDeadClient(t *testing.T) (*Client, io.Closer) {
	t.Helper()
	agentReadPr, agentReadPw := io.Pipe()   // client → agent
	clientReadPr, clientReadPw := io.Pipe() // agent → client
	client := NewClient(agentReadPw, clientReadPr)
	clientReadPw.Close()
	// The bubble says the readLoop is finished: nothing of the client is running or blocked, so
	// IsAlive has its final answer rather than one the test guessed a deadline for.
	synctest.Wait()
	if client.IsAlive() {
		t.Fatal("readLoop did not exit after pipe close")
	}
	return client, agentReadPr
}

// TestBashContextCancellation: cancelling the context sends a cancel frame naming the bash request it
// cancels.
func TestBashContextCancellation(t *testing.T) {
	agentReadPr, agentReadPw := io.Pipe()   // client → test (frames sent by client)
	clientReadPr, clientReadPw := io.Pipe() // agent → client (responses)

	client := NewClient(agentReadPw, clientReadPr)

	received := make(chan *protocol.Frame, 4)
	pumpFrames(agentReadPr, func(frame *protocol.Frame) {
		select {
		case received <- frame:
		default:
		}
	})

	ctx, cancelCtx := context.WithCancel(t.Context())
	cancelCtx()

	holder, err := client.Bash(ctx, "sleep 10", 300)
	if err != nil {
		t.Fatalf("Bash: %v", err)
	}

	// First frame: bash request
	bashFrame := waitForFrame(t, received, "bash request")
	bashReq, err := protocol.ParseRequest(bashFrame)
	if err != nil {
		t.Fatalf("parse bash request: %v", err)
	}
	if bashReq.Method != protocol.MethodBash {
		t.Fatalf("expected MethodBash, got %v", bashReq.Method)
	}
	bashMsgID := bashReq.MsgID

	// Second frame: cancel request
	cancelFrame := waitForFrame(t, received, "cancel request")
	params, err := protocol.ParseBashCancelParams(cancelFrame)
	if err != nil {
		t.Fatalf("parse cancel: %v", err)
	}
	if params.TargetMsgID != bashMsgID {
		t.Errorf("cancel targets MsgID %d, want %d", params.TargetMsgID, bashMsgID)
	}

	// Send result so client goroutine exits
	result := protocol.NewResult(bashMsgID, protocol.NewBashResult(137, []byte(`{"cancelled":true}`)))
	_ = protocol.WriteFrame(clientReadPw, result)

	exitCode := <-holder.ExitCode()
	if exitCode != 137 {
		t.Errorf("exit code = %d, want 137", exitCode)
	}
	client.Close()
}

// TestIsAliveFalseAfterClose pins what SandboxManager.Client and recoverBridge read before reusing a
// stored client: a client that Close() marked closed must report itself dead at once. A client that
// answers alive in that window is swapped back in by the recovery, the retry fails, and every later tool
// call reports "read: client closed".
func TestIsAliveFalseAfterClose(t *testing.T) {
	agentReadPr, agentReadPw := io.Pipe()   // client → agent
	clientReadPr, clientReadPw := io.Pipe() // agent → client
	defer clientReadPw.Close()

	client := NewClient(agentReadPw, clientReadPr)
	if !client.IsAlive() {
		t.Fatal("expected IsAlive() true before Close")
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Immediately after Close the client must report not alive, even though the
	// readLoop goroutine may not have exited yet.
	if client.IsAlive() {
		t.Fatal("IsAlive() returned true after Close — client is closed and unusable")
	}

	_, _, err := client.ReadFile(t.Context(), "x")
	if !errors.Is(err, ErrClientClosed) || !IsTransportError(err) {
		t.Fatalf("ReadFile on closed client: err=%v, want ErrClientClosed transport error", err)
	}
	_ = agentReadPr.Close()
}

func TestTransportErrorClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		cause error
		want  error
	}{
		{name: "closed pipe", cause: io.ErrClosedPipe, want: ErrBrokenPipe},
		{name: "EOF", cause: io.EOF, want: ErrConnectionClosed},
		{name: "other write failure", cause: errors.New("write failed"), want: ErrTransport},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := transportError(tc.cause)
			if !errors.Is(err, tc.want) {
				t.Errorf("transportError(%v) = %v, want it to wrap %v", tc.cause, err, tc.want)
			}
			if !IsTransportError(err) {
				t.Errorf("IsTransportError(%v) = false", err)
			}
		})
	}
	if IsTransportError(errors.New("application refusal")) {
		t.Error("an application refusal must not be classified as a transport error")
	}
	if err := transportError(nil); err != nil {
		t.Errorf("transportError(nil) = %v, want nil", err)
	}
}

func TestBashDispatchErrorMarkers(t *testing.T) {
	t.Parallel()
	t.Run("registration refusal", func(t *testing.T) {
		requestRead, requestWrite := io.Pipe()
		responseRead, responseWrite := io.Pipe()
		client := NewClient(requestWrite, responseRead)
		t.Cleanup(func() {
			_ = client.Close()
			_ = requestRead.Close()
			_ = requestWrite.Close()
			_ = responseRead.Close()
			_ = responseWrite.Close()
		})
		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		_, err := client.Bash(t.Context(), "echo hello", 5)
		if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, ErrClientClosed) {
			t.Errorf("Bash error = %v, want ErrNotDispatched and ErrClientClosed", err)
		}
		if errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("Bash error = %v, must not mark a refused registration as unknown", err)
		}
	})

	t.Run("write after registration", func(t *testing.T) {
		requestRead, requestWrite := io.Pipe()
		responseRead, responseWrite := io.Pipe()
		_ = requestWrite.Close()
		client := NewClient(requestWrite, responseRead)
		t.Cleanup(func() {
			_ = client.Close()
			_ = requestRead.Close()
			_ = requestWrite.Close()
			_ = responseRead.Close()
			_ = responseWrite.Close()
		})
		_, err := client.Bash(t.Context(), "echo hello", 5)
		if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrBrokenPipe) {
			t.Errorf("Bash error = %v, want ErrOutcomeUnknown and ErrBrokenPipe", err)
		}
		if errors.Is(err, ErrNotDispatched) {
			t.Errorf("Bash error = %v, a failed write must not claim pre-dispatch", err)
		}
	})
}

func TestBashReportsTerminalTransportError(t *testing.T) {
	t.Parallel()
	requestRead, requestWrite := io.Pipe()
	responseRead, responseWrite := io.Pipe()
	client := NewClient(requestWrite, responseRead)
	t.Cleanup(func() {
		_ = client.Close()
		_ = requestRead.Close()
		_ = requestWrite.Close()
		_ = responseRead.Close()
		_ = responseWrite.Close()
	})
	go func() {
		if _, err := protocol.ReadFrame(requestRead); err == nil {
			_ = responseWrite.Close()
		}
	}()

	holder, err := client.Bash(t.Context(), "echo hello", 5)
	if err != nil {
		t.Fatalf("Bash: %v", err)
	}
	_, _ = io.Copy(io.Discard, holder.Output())
	if code := <-holder.ExitCode(); code != 1 {
		t.Errorf("exit code = %d, want 1 after transport failure", code)
	}
	if !errors.Is(holder.Err(), ErrConnectionClosed) || !errors.Is(holder.Err(), ErrOutcomeUnknown) {
		t.Errorf("holder.Err() = %v, want ErrConnectionClosed and ErrOutcomeUnknown", holder.Err())
	}
}

// askDeadClient asks a client whose readLoop has exited to do one thing, and holds the claim both
// dead-connection tests make: the answer comes back with the synctest bubble unmoved, because a call
// that waits for a bridge that cannot answer is the one that stalls an LLM turn. An empty want asks
// only that the call fails.
func askDeadClient(t *testing.T, do func(*Client, context.Context) error, want string) {
	t.Helper()
	client, agentReadPr := newDeadClient(t)
	defer client.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	err := do(client, ctx)
	if err == nil {
		t.Fatal("the call succeeded on a dead connection, want an error")
	}
	if want != "" && !strings.Contains(err.Error(), want) {
		t.Fatalf("unexpected error: %v, want %q", err, want)
	}
	if elapsed := time.Since(start); elapsed != 0 {
		t.Fatalf("the call did not fail fast: the bubble advanced %v before answering", elapsed)
	}
	_ = agentReadPr.Close()
}

// TestReadFileFailsFastWhenReadLoopExits: a request made after readLoop has exited answers "connection
// closed" at once, the answer that lets the caller trigger bridge recovery instead of waiting out the
// whole LLM turn.
func TestReadFileFailsFastWhenReadLoopExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		askDeadClient(t, func(c *Client, ctx context.Context) error {
			_, _, err := c.ReadFile(ctx, "x")
			return err
		}, "connection closed")
	})
}

// TestPing: a responsive bridge answers, even with an error frame, so Ping succeeds; a dead connection
// fails quickly.
func TestPing(t *testing.T) {
	t.Run("responsive bridge", func(t *testing.T) {
		agentReadPr, agentReadPw := io.Pipe()   // client → agent
		clientReadPr, clientReadPw := io.Pipe() // agent → client
		defer agentReadPr.Close()
		defer clientReadPw.Close()

		client := NewClient(agentReadPw, clientReadPr)
		defer client.Close()

		// Mock bridge: reply to every request with an error frame (proving the
		// transport works — a TypeError still counts as a successful ping).
		pumpFrames(agentReadPr, func(frame *protocol.Frame) {
			_ = protocol.WriteFrame(clientReadPw, protocol.NewError(frame.MsgID, "probe error"))
		})

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if err := client.Ping(ctx); err != nil {
			t.Fatalf("Ping on responsive bridge: %v", err)
		}
	})

	t.Run("dead connection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			askDeadClient(t, func(c *Client, ctx context.Context) error {
				return c.Ping(ctx)
			}, "")
		})
	})
}

// TestConcurrentWritesNoCorruption holds what writeFrame's serialization buys: the payloads here are larger
// than PIPE_BUF, so one frame spans several Write calls on the underlying pipe, and two goroutines without
// the write lock would interleave bytes and corrupt both frames.
//
// The frames are bash requests (JSON params), which ParseRequest also validates — a torn frame fails JSON
// parsing before the payload check, so corruption is caught even earlier.
func TestConcurrentWritesNoCorruption(t *testing.T) {
	agentReadPr, agentReadPw := io.Pipe() // client → reader (frames written by client)
	clientReadPr, _ := io.Pipe()          // reader → client (responses; unused here)

	client := NewClient(agentReadPw, clientReadPr)
	defer client.Close()

	const goroutines = 16
	const payloadSize = 8 * 1024 // larger than PIPE_BUF so frames span multiple Write calls

	seen := make(map[string]bool)
	var seenMu sync.Mutex
	var wg sync.WaitGroup

	// Reader: parse every frame and record which payloads arrived intact.
	recvErr := make(chan error, 1)
	go func() {
		for {
			frame, err := protocol.ReadFrame(agentReadPr)
			if err != nil {
				return // pipe closed
			}
			req, err := protocol.ParseRequest(frame)
			if err != nil {
				recvErr <- fmt.Errorf("corrupted/parse error frame: %v", err)
				return
			}
			var p struct {
				Payload string `json:"payload"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				recvErr <- fmt.Errorf("corrupted params frame: %v", err)
				return
			}
			seenMu.Lock()
			seen[p.Payload] = true
			seenMu.Unlock()
		}
	}()

	// Every writer waits on start, so the writes reach the pipe at the same time.
	start := make(chan struct{})
	for i := range goroutines {
		wg.Go(func() {
			<-start
			payload := strings.Repeat(string(rune('a'+i%26)), payloadSize)
			body, err := json.Marshal(map[string]string{"payload": payload})
			if err != nil {
				return
			}
			frame := protocol.NewRequest(uint32(i+1), protocol.MethodBash, body)
			_ = client.writeFrame(frame)
		})
	}
	close(start)
	wg.Wait()

	// Give the reader a moment to drain the pipe.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-recvErr:
			t.Fatalf("reader reported corruption: %v", err)
		default:
		}
		seenMu.Lock()
		n := len(seen)
		seenMu.Unlock()
		if n >= goroutines {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	seenMu.Lock()
	defer seenMu.Unlock()
	if len(seen) != goroutines {
		t.Fatalf("received %d/%d intact frames; protocol corrupted or frames lost", len(seen), goroutines)
	}

	_ = agentReadPw.Close() // end the reader goroutine
}

// TestReadFileCancelDuringChunkFlood holds the atomicity the readLoop needs: cleanup() closes a pending
// request's chunk channel while holding c.mu, so the lookup of that request and the send to its chunkCh
// must be one step with that lock held — otherwise a send lands on a closed channel and panics the server.
// The mock agent floods chunks and the context is cancelled mid-flood, so cleanup() runs while the readLoop
// is still dispatching. -race is what reports the two steps landing apart.
func TestReadFileCancelDuringChunkFlood(t *testing.T) {
	const iterations = 400
	const chunksPerFlood = 4000

	for range iterations {
		agentReadPr, agentReadPw := io.Pipe()   // client → agent
		clientReadPr, clientReadPw := io.Pipe() // agent → client

		client := NewClient(agentReadPw, clientReadPr)

		// Mock agent: reply to each request by flooding chunks then a result.
		go func() {
			for {
				frame, err := protocol.ReadFrame(agentReadPr)
				if err != nil {
					return
				}
				msgID := frame.MsgID
				for range chunksPerFlood {
					if err := protocol.WriteFrame(clientReadPw, protocol.NewChunk(msgID, []byte("x"))); err != nil {
						return
					}
				}
				if err := protocol.WriteFrame(clientReadPw, protocol.NewResult(msgID, protocol.NewUint64Result(uint64(len("x"))*chunksPerFlood))); err != nil {
					return
				}
			}
		}()

		// Cancel the context shortly after the request is sent, mid-flood, so
		// waitForCtx runs cleanup() while the readLoop is still dispatching
		// chunks for the same request.
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			// The package source, not a local *rand.Rand: one is shared by every iteration's
			// goroutine, and two of them overlap once a ReadFile returns early.
			time.Sleep(time.Duration(rand.IntN(2000)) * time.Microsecond)
			cancel()
		}()

		// Must not panic. Either result is acceptable: the request can succeed
		// if the result wins the race, or fail with the cancellation error.
		_, _, _ = client.ReadFile(ctx, "x")

		client.Close()
		_ = agentReadPr.Close()
		_ = clientReadPw.Close()
	}
}

// waitForFrame returns the next frame the peer sent, and names label in its failure.
func waitForFrame(t *testing.T, ch <-chan *protocol.Frame, label string) *protocol.Frame {
	t.Helper()
	select {
	case frame, ok := <-ch:
		if !ok {
			t.Fatalf("channel closed waiting for %s", label)
		}
		return frame
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for %s", label)
	}
	return nil // unreachable
}

// withShortLSPRoundTrip lowers maxLSPRoundTrip and restores it when the test ends.
func withShortLSPRoundTrip(t *testing.T, d time.Duration) {
	t.Helper()
	prev := maxLSPRoundTrip
	maxLSPRoundTrip = d
	t.Cleanup(func() { maxLSPRoundTrip = prev })
}

// wedgedBridge returns a client whose peer neither reads nor writes, so no send can finish.
func wedgedBridge(t *testing.T) *Client {
	t.Helper()
	unread, clientWrite := io.Pipe() // never drained
	bridgeRead, _ := io.Pipe()       // never written
	t.Cleanup(func() {
		_ = unread.Close()
		_ = bridgeRead.Close()
	})
	return NewClient(clientWrite, bridgeRead)
}

// TestLSPWriteAbandonsWedgedWrite: LSPWrite honours its context, so a bridge that stops reading cannot
// park the task's executor goroutine.
func TestLSPWriteAbandonsWedgedWrite(t *testing.T) {
	withShortLSPRoundTrip(t, 50*time.Millisecond)
	client := wedgedBridge(t)

	raw := jsontext.Value(`{"jsonrpc":"2.0","method":"textDocument/didOpen"}`)
	call := make(chan error, 1)
	ctx := t.Context()
	go func() { call <- client.LSPWrite(ctx, raw) }()

	var err error
	select {
	case err = <-call:
	case <-time.After(5 * time.Second):
		t.Fatal("LSPWrite never returned: a wedged bridge parks the caller forever")
	}

	if !errors.Is(err, ErrWriteStalled) {
		t.Errorf("LSPWrite() error = %v, want it to wrap ErrWriteStalled", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("LSPWrite() error = %v, want it to wrap context.DeadlineExceeded", err)
	}
	// It must not close itself: see `writeFrameCtx()`.
	if !client.IsAlive() {
		t.Error("IsAlive() = false after a stalled write; the client must not close itself")
	}
}

// TestLSPWriteCancellationKeepsClientUsable: a caller walking away is not a broken bridge.
func TestLSPWriteCancellationKeepsClientUsable(t *testing.T) {
	prev := maxLSPRoundTrip
	maxLSPRoundTrip = time.Hour // so only cancellation can end this
	t.Cleanup(func() { maxLSPRoundTrip = prev })
	client := wedgedBridge(t)

	ctx, cancel := context.WithCancel(t.Context())
	call := make(chan error, 1)
	go func() { call <- client.LSPWrite(ctx, jsontext.Value(`{"jsonrpc":"2.0","method":"x"}`)) }()

	time.Sleep(50 * time.Millisecond) // let the write get stuck
	cancel()

	var err error
	select {
	case err = <-call:
	case <-time.After(5 * time.Second):
		t.Fatal("LSPWrite ignored cancellation")
	}

	if !errors.Is(err, context.Canceled) {
		t.Errorf("LSPWrite() error = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrWriteStalled) {
		t.Error("a cancelled caller was reported as ErrWriteStalled; that error means the bridge stopped reading")
	}
	if !client.IsAlive() {
		t.Error("IsAlive() = false after the caller cancelled; cancellation does not retire the bridge")
	}
}

// TestLSPStartBoundedWithoutCallerDeadline: the client bounds the round trip itself, so a bridge that never
// answers is bounded even when the caller passed no deadline.
func TestLSPStartBoundedWithoutCallerDeadline(t *testing.T) {
	withShortLSPRoundTrip(t, 100*time.Millisecond)

	agentRead, clientWrite := io.Pipe() // read by the peer, never answered
	bridgeRead, bridgeWrite := io.Pipe()
	client := NewClient(clientWrite, bridgeRead)
	t.Cleanup(func() {
		client.Close()
		_ = agentRead.Close()
		_ = bridgeWrite.Close()
	})
	go func() {
		for {
			if _, err := protocol.ReadFrame(agentRead); err != nil {
				return
			}
		}
	}()

	call := make(chan error, 1)
	ctx := t.Context()
	go func() {
		call <- client.LSPStart(ctx, "typescript-language-server", nil)
	}()

	var err error
	select {
	case err = <-call:
	case <-time.After(5 * time.Second):
		t.Fatal("LSPStart(t.Context()) waited forever on a silent bridge")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("LSPStart() error = %v, want it to wrap context.DeadlineExceeded", err)
	}
}

// TestLSPCallCtx: a tighter caller deadline survives, a looser or absent one gets the client's bound.
func TestLSPCallCtx(t *testing.T) {
	withShortLSPRoundTrip(t, time.Minute)

	t.Run("tighter caller deadline wins", func(t *testing.T) {
		ctx, cancel := lspCallCtx(deadlineCtx(t, 10*time.Millisecond))
		defer cancel()
		dl, ok := ctx.Deadline()
		if !ok || time.Until(dl) > 50*time.Millisecond {
			t.Errorf("deadline = %v (ok=%v), want the caller's ~10ms", time.Until(dl), ok)
		}
	})

	t.Run("no deadline gets the floor", func(t *testing.T) {
		ctx, cancel := lspCallCtx(t.Context())
		defer cancel()
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("no deadline; an unbounded caller could hang forever")
		}
		if left := time.Until(dl); left > time.Minute || left < 500*time.Millisecond {
			t.Errorf("deadline = %v, want ~%v", left, maxLSPRoundTrip)
		}
	})

	t.Run("looser caller deadline is pulled in", func(t *testing.T) {
		ctx, cancel := lspCallCtx(deadlineCtx(t, time.Hour))
		defer cancel()
		if dl, _ := ctx.Deadline(); time.Until(dl) > time.Minute {
			t.Errorf("deadline = %v, want the %v floor", time.Until(dl), maxLSPRoundTrip)
		}
	})
}

// deadlineCtx returns a context with a deadline, cancelled on cleanup.
func deadlineCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}
