package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"

	"mike/pkg/bridge/protocol"
	"mike/pkg/logging"
	"mike/pkg/procterm"
)

// handler dispatches the requests of one bridge connection.
type handler struct {
	mu        sync.Mutex
	bashProcs map[uint32]*bashProc // msgID → running bash process
	lsp       *lspState            // LSP server state (one per connection)
	writeMu   sync.Mutex           // serializes all writes to the connection's write end (bash streaming + dispatch + read loop)
	closed    atomic.Bool          // set true when connection is torn down (atomic: accessed from readLoop + close)
	fileLocks sync.Map             // path → *sync.Mutex, prevents concurrent read-modify-write on same file
}

// toolParams decodes the parameters of a file tool and refuses an empty path. pathOf points at the
// path of the decoded parameters, because a generic cannot name a field of a struct.
func toolParams[T any](req *protocol.Request, name string, pathOf func(*T) string) (T, error) {
	var p T
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return p, fmt.Errorf("parse %s params: %w", name, err)
	}
	if pathOf(&p) == "" {
		return p, errors.New("path is required")
	}
	return p, nil
}

// lockFile returns the lock of one file path and its unlock function, so one
// read-modify-write cycle (handleEdit, for example) runs per file at a time.
func (h *handler) lockFile(path string) func() {
	lock, _ := h.fileLocks.LoadOrStore(path, &sync.Mutex{})
	mtx := lock.(*sync.Mutex)
	mtx.Lock()
	return func() { mtx.Unlock() }
}

// bashProc tracks a running bash command so bash_cancel can kill it.
type bashProc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when the process exits (normal, killed, or cancelled)

	// reaped is set once cmd.Wait() has returned. Signalling the process group is safe only while
	// the leader is alive: after the reap its pid, which is the group id, can be recycled by an
	// unrelated process.
	reaped atomic.Bool

	// mu guards cmd, because cmd.Start() writes cmd.Process while a bash_cancel may be reading it,
	// and, together with finished, orders the output frames: no Chunk may follow the Result frame,
	// because the client drops it.
	mu       sync.Mutex
	finished bool
}

// kill stops the whole process group of the command. The reaped guard is the business of this
// caller; procterm.KillGroup() holds why. Its error is dropped because the decision is already made:
// KillGroup falls back to the direct child, and procterm.Drain bounds the output whether the signal
// landed or not.
func (bp *bashProc) kill() {
	if bp.cmd == nil {
		return
	}
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.reaped.Load() {
		return
	}
	_ = procterm.KillGroup(bp.cmd.Process)
}

// pid returns the pid of the command, or 0 before it started.
func (bp *bashProc) pid() int {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.cmd == nil || bp.cmd.Process == nil {
		return 0
	}
	return bp.cmd.Process.Pid
}

func newHandler() *handler {
	h := &handler{
		bashProcs: make(map[uint32]*bashProc),
	}
	h.closed.Store(true) // set to false by caller when connection is ready
	return h
}

// recoverPanic turns a panic in a handler goroutine into an Error frame for the host.
func (h *handler) recoverPanic(out io.Writer, msgID uint32) {
	if r := recover(); r != nil {
		logging.For(logging.Bridge).Warnf("agent: recovered panic (MsgID=%d): %v", msgID, r)
		// The error goes to the host so the pending request resolves rather than waiting for a
		// timeout. A notification (msgID 0) has no pending request to resolve.
		if msgID != 0 {
			_ = h.writeFrame(out, protocol.NewError(msgID, fmt.Sprintf("agent panic: %v", r)))
		}
	}
}

// errHandlerClosed is what writeFrame() returns once the handler is closed.
var errHandlerClosed = errors.New("handler closed")

// writeFrame sends one frame to out under the write lock. A caller that has nothing left to do when the
// write fails discards the error: these pipes are the only channel to the host, so one failed write means
// every later one fails the same way, and the host ends the task when its read loop sees the EOF. A
// caller that does have a decision to make — handleBash, which answers the request — returns it instead.
func (h *handler) writeFrame(out io.Writer, frame *protocol.Frame) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	if h.closed.Load() {
		return errHandlerClosed
	}
	return protocol.WriteFrame(out, frame)
}

func (h *handler) close() {
	h.closed.Store(true) // prevent readLoop from writing to closed connection
	h.mu.Lock()
	for id, bp := range h.bashProcs {
		bp.kill()
		delete(h.bashProcs, id)
	}
	// The language server belongs to this connection too. Otherwise every dropped bridge — a
	// retired workspace, a closed editor, a finished turn — orphans a server in the sandbox until
	// the container itself stops.
	if h.lsp != nil && h.lsp.session != nil {
		h.lsp.session.close()
		h.lsp = nil
	}
	h.mu.Unlock()
}

// handleConn reads frames from in and dispatches them to out: a binary method (bash_cancel) is
// answered synchronously on this goroutine, a JSON method on its own goroutine.
func (h *handler) handleConn(in io.Reader, out io.Writer) error {
	for {
		frame, err := protocol.ReadFrame(in)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil // clean disconnect
			}
			return fmt.Errorf("read frame: %w", err)
		}

		// The method byte decides which parser runs, so handleConn reads it before parsing the payload.
		if len(frame.Payload) < 1 {
			continue
		}
		method := frame.Payload[0]

		switch frame.Type {
		case protocol.TypeNotification:
			// A notification carries no request to answer, for example an LSP initialized or didOpen,
			// or a reply to a request the language server made.
			if method == protocol.MethodLSP {
				go h.handleLSPWrite(frame)
			}
			continue

		case protocol.TypeRequest:
			// A binary method is parsed from the frame itself, with no JSON check.
			switch method {
			case protocol.MethodLSP:
				req, err := protocol.ParseRequest(frame)
				if err != nil {
					logging.For(logging.Bridge).Infof("agent: parse request MsgID %d: %v", frame.MsgID, err)
					_ = h.writeFrame(out, protocol.NewError(frame.MsgID, err.Error()))
					continue
				}
				go h.handleLSP(out, req)
				continue
			case protocol.MethodBashCancel:
				h.handleBashCancel(frame)
				continue
			}

			req, err := protocol.ParseRequest(frame)
			if err != nil {
				logging.For(logging.Bridge).Infof("agent: parse request MsgID %d: %v", frame.MsgID, err)
				_ = h.writeFrame(out, protocol.NewError(frame.MsgID, err.Error()))
				continue
			}

			go h.dispatch(out, req)
		}
	}
}

// dispatch runs one request handler and reports its error to the host.
func (h *handler) dispatch(out io.Writer, req *protocol.Request) {
	defer h.recoverPanic(out, req.MsgID)
	var err error
	switch req.Method {
	case protocol.MethodRead:
		err = handleRead(h, out, req)
	case protocol.MethodWrite:
		err = handleWrite(h, out, req)
	case protocol.MethodEdit:
		err = handleEdit(h, out, req)
	case protocol.MethodBash:
		err = handleBash(h, out, req)
	default:
		_ = h.writeFrame(out, protocol.NewError(req.MsgID, fmt.Sprintf("unknown method: %s", req.MethodString())))
		return
	}

	if err != nil {
		logging.For(logging.Bridge).Warnf("agent: MsgID %d method %s error: %v", req.MsgID, req.MethodString(), err)
		_ = h.writeFrame(out, protocol.NewError(req.MsgID, err.Error()))
	}
}

// handleBashCancel kills a running bash command by its message ID. No response frame is sent.
func (h *handler) handleBashCancel(frame *protocol.Frame) {
	params, err := protocol.ParseBashCancelParams(frame)
	if err != nil {
		logging.For(logging.Bridge).Warnf("agent: bash_cancel parse error: %v", err)
		return
	}

	h.mu.Lock()
	bp, ok := h.bashProcs[params.TargetMsgID]
	if ok {
		delete(h.bashProcs, params.TargetMsgID)
	}
	h.mu.Unlock()

	if !ok {
		logging.For(logging.Bridge).Infof("agent: bash_cancel MsgID=%d not found (already completed)", params.TargetMsgID)
		return
	}

	if pid := bp.pid(); pid > 0 {
		logging.For(logging.Bridge).Infof("agent: bash_cancel MsgID=%d killing process group pgid=%d", params.TargetMsgID, pid)
	}
	bp.kill()
	// Closing done releases the handleBash goroutine that waits on it.
	select {
	case <-bp.done:
		// handleBash closed it already
	default:
		close(bp.done)
	}
}
