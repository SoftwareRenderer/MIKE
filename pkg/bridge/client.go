// Package bridge is the host-side client of the sandbox-bridge protocol. It wraps the stdin and stdout of
// one "podman exec ... /sandbox-bridge" process and issues tool calls over it: no dial, no port, and one
// bridge serves every tool call of a task.
package bridge

import (
	"context"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"mike/pkg/bridge/protocol"
	"mike/pkg/logging"
)

// pipeConn is the pair of podman exec pipes, spoken to as a stream: the host writes requests to the
// bridge's stdin and reads its answers from its stdout. It is not a net.Conn: the bridge has no address
// and no deadlines, so a SetDeadline that reported success while doing nothing would mislead a caller
// that trusted it.
type pipeConn struct {
	reader io.ReadCloser
	writer io.WriteCloser
}

func (c *pipeConn) Read(b []byte) (int, error)  { return c.reader.Read(b) }
func (c *pipeConn) Write(b []byte) (int, error) { return c.writer.Write(b) }
func (c *pipeConn) Close() error                { return c.reader.Close() }

// Client is one connection to a sandbox bridge. It correlates each request with its answer and streams
// chunked results.
type Client struct {
	mu      sync.Mutex
	writeMu sync.Mutex // serializes writes to conn (see writeFrame)
	conn    io.ReadWriteCloser
	nextID  atomic.Uint32
	pending map[uint32]*pendingReq

	readDone chan struct{}
	closed   bool
	// lspNotificationCh is what LSPNotificationCh hands out; readLoop is the only writer.
	lspNotificationCh chan jsontext.Value
}

// pendingReq is one request that is waiting for its answer.
type pendingResult struct {
	frame *protocol.Frame
	err   error
}

type pendingReq struct {
	chunkCh   chan *protocol.Frame // chunk frames arrive here
	done      chan pendingResult   // result/error frame or terminal transport error arrives here
	chunkOnce sync.Once            // prevent double-close
	doneOnce  sync.Once            // prevent double-close
}

// closeChunk closes the chunk channel, once.
func (p *pendingReq) closeChunk() {
	p.chunkOnce.Do(func() { close(p.chunkCh) })
}

// closeDone closes the done channel, once.
func (p *pendingReq) closeDone() {
	p.doneOnce.Do(func() { close(p.done) })
}

// BashResultHolder carries one streaming bash run: its output as it arrives, then its exit code.
type BashResultHolder struct {
	outputCh chan []byte
	exitCode chan int32
	errMu    sync.Mutex
	err      error
}

// Err reports a terminal transport error after the output and exit-code streams end.
func (b *BashResultHolder) Err() error {
	b.errMu.Lock()
	defer b.errMu.Unlock()
	return b.err
}

func (b *BashResultHolder) setErr(err error) {
	b.errMu.Lock()
	b.err = err
	b.errMu.Unlock()
}

// NewClient creates a Client over the two pipes of a "podman exec" of the bridge: requests go to stdin,
// answers come from stdout. It starts the readLoop.
func NewClient(stdin io.WriteCloser, stdout io.ReadCloser) *Client {
	conn := &pipeConn{reader: stdout, writer: stdin}
	c := &Client{
		conn:              conn,
		pending:           make(map[uint32]*pendingReq),
		readDone:          make(chan struct{}),
		lspNotificationCh: make(chan jsontext.Value, 64),
	}
	c.nextID.Store(1)
	go c.readLoop()
	return c
}

// IsAlive reports whether the client can still be used: not closed, and its readLoop still running. The
// closed flag matters because Close() marks the client closed before readLoop notices the closed pipe and
// exits; in that window a readDone-only check reports true while every request fails with "client closed".
func (c *Client) IsAlive() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return false
	}
	return !c.readDoneClosed()
}

// readDoneClosed reports whether the readLoop has exited. It is called with c.mu held: readLoop closes
// readDone while holding c.mu, after delivering errors to pending requests, so the answer cannot race a
// request registration.
func (c *Client) readDoneClosed() bool {
	select {
	case <-c.readDone:
		return true
	default:
		return false
	}
}

// LSPNotificationCh returns the channel that receives LSP server notifications, such as
// publishDiagnostics, forwarded from the sandbox bridge.
func (c *Client) LSPNotificationCh() <-chan jsontext.Value {
	return c.lspNotificationCh
}

// nextMsgID returns the next message ID. IDs start at 1, so MsgID 0 stays free for the frames that
// answer no request.
func (c *Client) nextMsgID() uint32 {
	return c.nextID.Add(1) - 1
}

// maxLSPRoundTrip bounds every LSP call and notification write, even when the caller passes a context
// with no deadline. A language server in the sandbox that stops answering would otherwise park the caller
// forever, and the turn-boundary diagnostics pass runs on the task's executor goroutine — so a parked
// call leaves the task "running" with nothing left to cancel. A variable so a test can shrink it.
var maxLSPRoundTrip = 60 * time.Second

// lspCallCtx bounds one LSP call. A caller deadline that is already tighter is kept.
func lspCallCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= maxLSPRoundTrip {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, maxLSPRoundTrip)
}

// writeFrame serializes writes to the underlying connection.
func (c *Client) writeFrame(frame *protocol.Frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return transportError(protocol.WriteFrame(c.conn, frame))
}

// Transport errors distinguish bridge failures from application refusals.
var (
	ErrTransport        = errors.New("bridge transport error")
	ErrClientClosed     = errors.New("client closed")
	ErrConnectionClosed = errors.New("connection closed")
	ErrBrokenPipe       = errors.New("broken pipe")
	// ErrWriteStalled reports that a frame could not be handed to the bridge before the deadline.
	ErrWriteStalled = errors.New("bridge write stalled past its deadline")
)

// Dispatch markers distinguish unsent requests from unknown outcomes.
var (
	ErrNotDispatched  = errors.New("bridge request not dispatched")
	ErrOutcomeUnknown = errors.New("bridge outcome unknown")
)

// IsTransportError reports whether err identifies a bridge transport failure.
func IsTransportError(err error) bool {
	return errors.Is(err, ErrTransport) ||
		errors.Is(err, ErrClientClosed) ||
		errors.Is(err, ErrConnectionClosed) ||
		errors.Is(err, ErrBrokenPipe) ||
		errors.Is(err, ErrWriteStalled)
}

func transportError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, io.ErrClosedPipe), errors.Is(err, syscall.EPIPE):
		return fmt.Errorf("%w: %w", ErrBrokenPipe, err)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return fmt.Errorf("%w: %w", ErrConnectionClosed, err)
	default:
		return fmt.Errorf("%w: %w", ErrTransport, err)
	}
}

// errStreamOverflow reports that frames arrived faster than this process could queue them. The lost bytes
// cannot be recovered, so the request fails; a short body is not an answer.
var errStreamOverflow = errors.New("bridge stream overflowed the client buffer")

// writeFrameCtx writes one frame, giving up when ctx is done. Giving up does not close the connection,
// even though the abandoned Write holds writeMu until the peer drains: closing would let a task sandbox
// build a second client over the same pipes and interleave frames mid-frame, and EOF on the bridge's
// stdin kills the `podman exec` that nothing restarts. A caller that can reconnect — an extension
// sandbox, whose Start spawns a fresh bridge — retires the client on ErrWriteStalled itself.
func (c *Client) writeFrameCtx(ctx context.Context, frame *protocol.Frame) error {
	if ctx.Done() == nil {
		return c.writeFrame(frame)
	}
	done := make(chan error, 1)
	go func() { done <- c.writeFrame(frame) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrWriteStalled, ctx.Err())
		}
		return ctx.Err()
	}
}

// readLoop reads frames from the connection and dispatches them to pending requests and to the LSP
// notification channel.
func (c *Client) readLoop() {
	var readErr error
	defer func() {
		if readErr == nil {
			readErr = io.ErrUnexpectedEOF
		}
		terminal := transportError(readErr)
		c.mu.Lock()
		// The connection is marked dead before the errors are delivered: a request that arrives after
		// this point fails fast (see `waitForCtx()`) instead of being registered as pending and waiting
		// for a reader that no longer exists.
		close(c.readDone)
		for _, p := range c.pending {
			select {
			case p.done <- pendingResult{err: terminal}:
			default:
			}
			p.closeChunk()
			p.closeDone()
		}
		c.mu.Unlock()
	}()

	for {
		frame, err := protocol.ReadFrame(c.conn)
		if err != nil {
			readErr = err
			return
		}

		c.mu.Lock()

		p, isPending := c.pending[frame.MsgID]

		if isPending {
			switch frame.Type {
			case protocol.TypeChunk:
				select {
				case p.chunkCh <- frame:
				default:
					logging.For(logging.Bridge).Warnf("chunk channel full for MsgID=%d, failing the request", frame.MsgID)
					p.closeChunk()
					select {
					case p.done <- pendingResult{frame: protocol.NewError(frame.MsgID, errStreamOverflow.Error())}:
					default:
					}
					delete(c.pending, frame.MsgID)
				}
			case protocol.TypeResult, protocol.TypeError:
				p.closeChunk()
				select {
				case p.done <- pendingResult{frame: frame}:
				default:
				}
			}
			c.mu.Unlock()
			continue
		}

		if frame.Type == protocol.TypeNotification && frame.MsgID == 0 {
			select {
			case c.lspNotificationCh <- frame.Payload:
			default:
				logging.For(logging.Bridge).Info("lsp notification channel full")
			}
			c.mu.Unlock()
			continue
		}
		c.mu.Unlock()

		logging.For(logging.Bridge).Infof("unhandled frame MsgID=%d Type=%s", frame.MsgID, protocol.MessageTypeName(frame.Type))
	}
}

func (c *Client) waitForCtx(ctx context.Context, frame *protocol.Frame, timeout time.Duration) (*protocol.Frame, []*protocol.Frame, error) {
	msgID := frame.MsgID

	p, err := c.register(msgID)
	if err != nil {
		return nil, nil, err
	}

	if err := c.writeFrameCtx(ctx, frame); err != nil {
		c.cleanup(msgID)
		return nil, nil, fmt.Errorf("send request: %w", err)
	}

	var chunks []*protocol.Frame
	chunkBytes := 0

	// A timeout of 0 means block indefinitely, and a receive from a nil channel blocks forever, so one
	// select answers both cases.
	var timeoutC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutC = timer.C
	}

	for {
		select {
		case chunk, ok := <-p.chunkCh:
			if !ok {
				goto waitDone
			}
			chunks = append(chunks, chunk)
			// Counted as a chunk arrives: a total checked at assembly has already cost the host the whole
			// response. Read is the only method that streams through this path.
			chunkBytes += len(chunk.Payload)
			if chunkBytes > protocol.MaxReadBytes {
				c.cleanup(msgID)
				return nil, nil, fmt.Errorf("%w: stream carried %d bytes, limit %d",
					protocol.ErrResponseTooLarge, chunkBytes, protocol.MaxReadBytes)
			}
		case result, ok := <-p.done:
			// readLoop closes the chunk channel before it answers, so a chunk still queued here belongs to
			// this body: returning on the answer alone can hand back a prefix of a streamed file as a
			// success.
			var queued int
			chunks, queued = drainQueued(p.chunkCh, chunks)
			if chunkBytes += queued; chunkBytes > protocol.MaxReadBytes {
				c.cleanup(msgID)
				return nil, nil, fmt.Errorf("%w: stream carried %d bytes, limit %d",
					protocol.ErrResponseTooLarge, chunkBytes, protocol.MaxReadBytes)
			}
			final, err := pendingFrame(result, ok)
			c.cleanup(msgID)
			if err != nil {
				return nil, chunks, err
			}
			return final, chunks, nil
		case <-timeoutC:
			c.cleanup(msgID)
			return nil, chunks, errors.New("timeout waiting for result")
		case <-ctx.Done():
			c.cleanup(msgID)
			return nil, chunks, ctx.Err()
		}
	}

waitDone:
	// The chunk stream ended with no answer; wait for the result alone. Chunks are dropped on
	// cancellation here and never returned, which is what the caller wants: a cancelled call has nothing
	// downstream that reads a partial stream.
	select {
	case result, ok := <-p.done:
		final, err := pendingFrame(result, ok)
		c.cleanup(msgID)
		if err != nil {
			return nil, chunks, err
		}
		return final, chunks, nil
	case <-timeoutC:
		c.cleanup(msgID)
		return nil, chunks, errors.New("timeout waiting for result")
	case <-ctx.Done():
		c.cleanup(msgID)
		return nil, nil, ctx.Err()
	}
}

func pendingFrame(result pendingResult, ok bool) (*protocol.Frame, error) {
	if result.err != nil {
		return nil, result.err
	}
	if !ok || result.frame == nil {
		return nil, ErrConnectionClosed
	}
	return result.frame, nil
}

// drainQueued collects the frames a chunk channel still holds. Receiving from a closed channel yields its
// buffered frames first, and the default branch keeps this from waiting on a stream that has not been
// closed.
func drainQueued(ch chan *protocol.Frame, into []*protocol.Frame) ([]*protocol.Frame, int) {
	total := 0
	for {
		select {
		case chunk, ok := <-ch:
			if !ok {
				return into, total
			}
			into = append(into, chunk)
			total += len(chunk.Payload)
		default:
			return into, total
		}
	}
}

// register puts a pending request into the table under msgID, refusing when nothing could ever answer
// it. Both refusals say the same thing to the caller: a request registered now would wait for a reply
// that can no longer arrive — for an LSP call up to its round-trip bound, for bash up to the whole
// command timeout — so each one is a fast error that lets the caller trigger bridge recovery instead of
// waiting.
func (c *Client) register(msgID uint32) (*pendingReq, error) {
	p := &pendingReq{
		chunkCh: make(chan *protocol.Frame, 64),
		done:    make(chan pendingResult, 1),
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClientClosed
	}
	if c.readDoneClosed() {
		return nil, ErrConnectionClosed
	}
	c.pending[msgID] = p
	return p, nil
}

func (c *Client) cleanup(msgID uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pending[msgID]; ok {
		p.closeChunk()
		p.closeDone()
		delete(c.pending, msgID)
	}
}

// ReadFile reads a file from the sandbox and returns its content and its total size.
func (c *Client) ReadFile(ctx context.Context, path string) (string, int64, error) {
	params, _ := json.Marshal(protocol.ReadParams{Path: path})
	frame := protocol.NewRequest(c.nextMsgID(), protocol.MethodRead, params)

	final, chunks, err := c.waitForCtx(ctx, frame, 0)
	if err != nil {
		return "", 0, err
	}
	if final.Type == protocol.TypeError {
		return "", 0, errors.New(final.ErrorMsg())
	}

	var content []byte
	for _, chunk := range chunks {
		content = append(content, chunk.Payload...)
	}

	size, err := protocol.Uint64Result(final.Payload)
	if err != nil {
		return "", 0, fmt.Errorf("parse read result: %w", err)
	}

	return string(content), int64(size), nil
}

// sendUint64 sends a request and returns the uint64 in its Result payload. op names the operation in an
// error, as in "write" or "edit".
func (c *Client) sendUint64(ctx context.Context, op string, method uint8, params any) (int64, error) {
	payload, _ := json.Marshal(params)
	frame := protocol.NewRequest(c.nextMsgID(), method, payload)

	final, _, err := c.waitForCtx(ctx, frame, 0)
	if err != nil {
		return 0, err
	}
	if final.Type == protocol.TypeError {
		return 0, errors.New(final.ErrorMsg())
	}

	size, err := protocol.Uint64Result(final.Payload)
	if err != nil {
		return 0, fmt.Errorf("parse %s result: %w", op, err)
	}
	return int64(size), nil
}

// WriteFile writes content to a file in the sandbox and returns the number of bytes written.
func (c *Client) WriteFile(ctx context.Context, path, content string) (int64, error) {
	return c.sendUint64(ctx, "write", protocol.MethodWrite, protocol.WriteParams{Path: path, Content: content})
}

// EditFile applies text replacements to a file in the sandbox and returns the number of bytes written.
func (c *Client) EditFile(ctx context.Context, path string, edits []protocol.Edit) (int64, error) {
	return c.sendUint64(ctx, "edit", protocol.MethodEdit, protocol.EditParams{Path: path, Edits: edits})
}

// Output returns an io.Reader that yields bash output as it arrives. The pump ends when the request's
// cleanup closes outputCh.
func (b *BashResultHolder) Output() io.Reader {
	pr, pw := io.Pipe()
	go func() {
		for data := range b.outputCh {
			// A write fails only because the reader went away, and there is then nobody left to report
			// to: the rest of the stream is of no use to a caller that stopped reading.
			_, _ = pw.Write(data)
		}
		pw.Close() // ends the reader's Read with io.EOF, which is how the stream is known to be over
	}()
	return pr
}

// ExitCode returns a channel that receives the exit code when the command completes.
func (b *BashResultHolder) ExitCode() <-chan int32 {
	return b.exitCode
}

// Bash runs a shell command in the sandbox and streams its output. When ctx is cancelled, the agent kills
// the running command.
func (c *Client) Bash(ctx context.Context, command string, timeout int64) (*BashResultHolder, error) {
	if timeout <= 0 {
		timeout = 5
	}
	if timeout > 300 {
		timeout = 300
	}

	params, _ := json.Marshal(protocol.BashParams{Command: command, Timeout: timeout})
	frame := protocol.NewRequest(c.nextMsgID(), protocol.MethodBash, params)

	holder := &BashResultHolder{
		outputCh: make(chan []byte, 64),
		exitCode: make(chan int32, 1),
	}

	msgID := frame.MsgID
	p, err := c.register(msgID)
	if err != nil {
		// Both halves of the holder close even on this early exit: a caller that got no result must see
		// the end of the output rather than wait on a channel nobody writes.
		close(holder.outputCh)
		close(holder.exitCode)
		return nil, fmt.Errorf("%w: %w", ErrNotDispatched, err)
	}

	if err := c.writeFrame(frame); err != nil {
		c.cleanup(msgID)
		close(holder.outputCh)
		close(holder.exitCode)
		return nil, fmt.Errorf("send bash request: %w: %w", ErrOutcomeUnknown, err)
	}

	// The agent kills the command only when it receives this frame, and nothing waits for the answer.
	cancelled := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			cancelFrame := protocol.NewBashCancelRequest(c.nextMsgID(), msgID)
			// Nothing waits for this frame and nothing can act on a failed write: the caller has already
			// left, and a bridge that will not take it is a bridge whose pipes are gone.
			_ = c.writeFrame(cancelFrame)
		case <-cancelled:
		}
	}()

	go func() {
		defer func() {
			close(cancelled) // signal the cancel goroutine to exit
			c.cleanup(msgID)
			close(holder.outputCh)
			close(holder.exitCode)
		}()

		timeoutDur := time.Duration(timeout+30) * time.Second
		timer := time.NewTimer(timeoutDur)
		defer timer.Stop()

		for {
			select {
			case chunk, ok := <-p.chunkCh:
				if !ok {
					select {
					case result, ok := <-p.done:
						final, err := pendingFrame(result, ok)
						if err != nil {
							holder.setErr(fmt.Errorf("%w: %w", ErrOutcomeUnknown, err))
							holder.exitCode <- 1
							return
						}
						if final.Type == protocol.TypeResult {
							result, err := protocol.ParseBashResult(final.Payload)
							if err != nil {
								holder.exitCode <- 1
								return
							}
							holder.exitCode <- result.ExitCode
						} else {
							holder.exitCode <- 1
						}
						return
					case <-timer.C:
						holder.exitCode <- 124
						return
					}
				}
				chunkData, err := protocol.ParseBashChunk(chunk.Payload)
				if err != nil {
					continue
				}
				select {
				case holder.outputCh <- chunkData.Data:
				case <-timer.C:
					holder.exitCode <- 124
					return
				}
			case <-timer.C:
				holder.exitCode <- 124
				return
			}
		}
	}()

	return holder, nil
}

// LSPSend sends one raw JSON-RPC message to the LSP server and returns the raw JSON-RPC answer.
func (c *Client) LSPSend(ctx context.Context, raw jsontext.Value) ([]byte, error) {
	return c.lspRoundTrip(ctx, protocol.LSPParams{Raw: raw})
}

// lspRoundTrip sends one LSP request and waits for the single answer the bridge owes it. The wait is
// bounded by lspCallCtx rather than the caller's context, because a wedged language server would
// otherwise hold the caller's request goroutine with it. An error frame is an answer, so it comes back as
// an error.
func (c *Client) lspRoundTrip(ctx context.Context, params protocol.LSPParams) ([]byte, error) {
	ctx, cancel := lspCallCtx(ctx)
	defer cancel()

	payload, _ := json.Marshal(params)
	frame := protocol.NewRequest(c.nextMsgID(), protocol.MethodLSP, payload)

	final, _, err := c.waitForCtx(ctx, frame, 0)
	if err != nil {
		return nil, err
	}
	if final.Type == protocol.TypeError {
		return nil, errors.New(final.ErrorMsg())
	}
	return final.Payload, nil
}

// LSPWrite delivers one raw JSON-RPC message to the language server and waits for nothing back. Two
// shapes arrive here: a notification (`initialized`, `didOpen`), which carries no `id`, and a reply to a
// request the server itself made, which carries one but still owes the bridge nothing. Waiting on either
// would hang the caller for the whole timeout, so this writes and returns. ctx bounds the write, the only
// part of this that can block.
func (c *Client) LSPWrite(ctx context.Context, raw jsontext.Value) error {
	ctx, cancel := lspCallCtx(ctx)
	defer cancel()

	params, _ := json.Marshal(protocol.LSPParams{Raw: raw})
	// Same payload format as NewRequest: [method:1][reserved:1][jsonLen:4][json:params]
	payload := make([]byte, 2+4+len(params))
	payload[0] = protocol.MethodLSP
	payload[1] = 0 // reserved
	binary.BigEndian.PutUint32(payload[2:6], uint32(len(params)))
	copy(payload[6:], params)
	frame := &protocol.Frame{MsgID: 0, Type: protocol.TypeNotification, Payload: payload}
	return c.writeFrameCtx(ctx, frame)
}

// LSPStart starts the LSP server process inside the sandbox.
//
// There is no environment parameter: the server's environment is the container's, set at creation, which
// is also what the extension's own environment check sees.
func (c *Client) LSPStart(ctx context.Context, command string, args []string) error {
	_, err := c.lspRoundTrip(ctx, protocol.LSPParams{Command: command, Args: args})
	return err
}

// Ping performs one round-trip to ask whether the bridge is responsive. Any answer proves the bridge
// answered, including an error frame, so a TypeError still counts as a successful ping. Bridge recovery
// calls it, because a client whose pipes are dead must not be declared usable. Its own 3s timeout bounds
// the call, so a caller may pass a longer-lived context.
func (c *Client) Ping(ctx context.Context) error {
	params, _ := json.Marshal(protocol.ReadParams{Path: "."})
	frame := protocol.NewRequest(c.nextMsgID(), protocol.MethodRead, params)
	_, _, err := c.waitForCtx(ctx, frame, 3*time.Second)
	return err
}

// Close ends the client. readLoop's own shutdown delivers an error to every request still in flight, so
// Close only marks the client closed, which makes a later request fail fast, and drops the pipes.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.conn.Close()
}
