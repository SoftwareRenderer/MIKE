package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"mike/pkg/bridge/protocol"
	"mike/pkg/logging"
)

// lspSession is one language server process started for this connection. The bridge speaks to it
// over its stdin and stdout with Content-Length framing, the standard LSP transport.
type lspSession struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	mu        sync.Mutex
	closed    bool
	pending   map[string]chan []byte // JSON-RPC id string -> response channel
	pendingMu sync.Mutex
	// outputCh carries the notifications the language server sends, such as publishDiagnostics, so
	// they can reach the host without waiting for a request.
	outputCh chan jsontext.Value
}

// isClosed reports whether the session has been closed.
func (s *lspSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// newLSPSession starts one language server process. The bridge speaks to it over its stdin and
// stdout with Content-Length framing. The process inherits the environment of the container: the
// environment of the image plus every `-e` the container was created with. A session has no
// environment of its own, because the host decided at container creation where the server reads its
// dependencies from, and because the environment check of the extension runs in the same container.
func newLSPSession(command string, args []string) (*lspSession, error) {
	cmd := exec.Command(command, args...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("lsp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("lsp stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("lsp stderr pipe: %w", err)
	}

	sess := &lspSession{
		cmd:      cmd,
		stdin:    stdin,
		stdout:   stdout,
		pending:  make(map[string]chan []byte),
		outputCh: make(chan jsontext.Value, 64),
	}

	// The bridge logs the stderr of the language server; it never reaches the host.
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			logging.For(logging.Bridge).Infof("lsp %s: %s", command, scanner.Text())
		}
	}()

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start lsp %s: %w", command, err)
	}

	go sess.readLoop()

	return sess, nil
}

// readLoop reads the JSON-RPC responses of the language server from its stdout, framed by
// Content-Length.
func (s *lspSession) readLoop() {
	defer func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.pendingMu.Lock()
		for id, ch := range s.pending {
			close(ch)
			delete(s.pending, id)
		}
		// Closing outputCh ends the goroutine that forwards the notifications of this session to the
		// host. Without it that goroutine waits on the channel for the life of the bridge: one leaked
		// goroutine and one unread buffer per language server ever started.
		close(s.outputCh)
		s.pendingMu.Unlock()
	}()

	reader := bufio.NewReader(s.stdout)
	for {
		contentLen := 0
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break // empty line marks end of headers
			}
			if strings.HasPrefix(line, "Content-Length: ") {
				fmt.Sscanf(line, "Content-Length: %d", &contentLen)
			}
		}
		if contentLen == 0 {
			continue
		}

		msg := make([]byte, contentLen)
		if _, err := io.ReadFull(reader, msg); err != nil {
			return
		}

		var envelope struct {
			ID     *jsontext.Value `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(msg, &envelope); err != nil {
			continue // malformed
		}
		if envelope.ID == nil || envelope.Method != "" {
			// A notification, or a request of the server's own: id with a method, which only the host
			// can answer. An id with no method that matches no pending request is a stale response,
			// and stays dropped.
			select {
			case s.outputCh <- msg:
			default:
				// The buffer is full: readLoop drops the notification and keeps reading.
				logging.For(logging.Bridge).Infof("lsp: notification output channel full")
			}
			continue
		}
		idKey := string(*envelope.ID)

		s.pendingMu.Lock()
		ch, ok := s.pending[idKey]
		if ok {
			delete(s.pending, idKey)
		}
		s.pendingMu.Unlock()

		if ok {
			select {
			case ch <- msg:
			default:
				// send() stopped waiting for this request, so nobody reads the response.
			}
		}
	}
}

// sendJSONRPC writes one JSON-RPC message with Content-Length framing. The caller holds s.mu:
// two concurrent writes would interleave into one unreadable stream.
func sendJSONRPC(w io.Writer, raw jsontext.Value) error {
	_, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
	return err
}

// send writes one JSON-RPC message to the language server and waits for the matching response.
func (s *lspSession) send(ctx context.Context, raw jsontext.Value) ([]byte, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errors.New("lsp session closed")
	}
	s.mu.Unlock()

	// The id correlates the response with this request.
	var envelope struct {
		ID *jsontext.Value `json:"id"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.ID == nil {
		// A notification expects no response, so the write's error has no reply to travel back on. A
		// dead server reports itself: the next send() fails, or readLoop closes the session.
		s.mu.Lock()
		_ = sendJSONRPC(s.stdin, raw)
		s.mu.Unlock()
		return nil, nil
	}
	idKey := string(*envelope.ID)

	ch := make(chan []byte, 1)
	s.pendingMu.Lock()
	s.pending[idKey] = ch
	s.pendingMu.Unlock()

	s.mu.Lock()
	err := sendJSONRPC(s.stdin, raw)
	s.mu.Unlock()
	if err != nil {
		s.pendingMu.Lock()
		delete(s.pending, idKey)
		s.pendingMu.Unlock()
		close(ch)
		return nil, fmt.Errorf("lsp send: %w", err)
	}

	// The context of the caller bounds the wait: a server that never answers cannot block this
	// goroutine forever.
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		s.pendingMu.Lock()
		delete(s.pending, idKey)
		s.pendingMu.Unlock()
		close(ch)
		return nil, ctx.Err()
	}
}

// write delivers one JSON-RPC message to the language server's stdin and waits for nothing. The
// notification path needs this rather than send(): a reply to a request the server made carries an `id`,
// and send() would register it as a pending request and wait for a response that a reply never causes.
func (s *lspSession) write(raw jsontext.Value) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("lsp session closed")
	}
	return sendJSONRPC(s.stdin, raw)
}

// close stops the language server process of this session.
func (s *lspSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	// Every step is best-effort: the server is being killed, so a close or a kill that fails names a
	// pipe or a process that is already gone, which is the outcome wanted.
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	if s.stdout != nil {
		_ = s.stdout.Close()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		s.cmd.Process.Wait() // the reap is the point; a killed server's exit status says nothing
	}
}

// lspState is the language server of one connection, with the command line it was started from.
type lspState struct {
	session *lspSession
	command string   // LSP server command this session was started with
	args    []string // LSP server args this session was started with
}

// lspSessionReplyTimeout bounds one request's wait for the language server's answer. It sits above the
// host's own ceiling (60s) so the host decides first: the host ends a slow call and keeps the server
// warm. This ceiling catches a session no host decision can reach.
const lspSessionReplyTimeout = 90 * time.Second

// handleLSP starts the language server of this connection when the request carries a Command, and
// otherwise forwards the raw JSON-RPC of the request to it.
func (h *handler) handleLSP(out io.Writer, req *protocol.Request) {
	defer h.recoverPanic(out, req.MsgID)
	var p protocol.LSPParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		_ = h.writeFrame(out, protocol.NewError(req.MsgID, fmt.Sprintf("parse lsp params: %v", err)))
		return
	}

	h.mu.Lock()
	lsp := h.lsp
	h.mu.Unlock()

	if p.Command != "" {
		// One session belongs to one connection: the same server again is idempotent, a different one
		// is refused. Replacing the server under the holder that ran the handshake with it leaves that
		// holder talking to a process that never saw `initialize`.
		if lsp != nil && lsp.session != nil && !lsp.session.isClosed() {
			if lsp.command == p.Command && slices.Equal(lsp.args, p.Args) {
				_ = h.writeFrame(out, protocol.NewResult(req.MsgID, jsontext.Value(`{"status":"started"}`)))
				return
			}
			_ = h.writeFrame(out, protocol.NewError(req.MsgID,
				fmt.Sprintf("lsp session on this connection is running %q; %q needs its own connection", lsp.command, p.Command)))
			return
		}

		sess, err := newLSPSession(p.Command, p.Args)
		if err != nil {
			_ = h.writeFrame(out, protocol.NewError(req.MsgID, err.Error()))
			return
		}

		h.mu.Lock()
		h.lsp = &lspState{session: sess, command: p.Command, args: p.Args}
		h.mu.Unlock()

		// Notifications such as publishDiagnostics reach the host through h.writeFrame(), like every
		// other writer: a raw protocol.WriteFrame() here can land inside a bash output frame.
		go func() {
			for notif := range sess.outputCh {
				_ = h.writeFrame(out, &protocol.Frame{
					MsgID:   0, // Notifications use MsgID 0
					Type:    protocol.TypeNotification,
					Payload: []byte(notif),
				})
			}
		}()

		result := protocol.NewResult(req.MsgID, jsontext.Value(`{"status":"started"}`))
		_ = h.writeFrame(out, result)
		return
	}

	if lsp == nil || lsp.session == nil || lsp.session.isClosed() {
		// Refuse rather than restart: a server started here never saw `initialize`, so it answers a
		// document with a warning about itself. Starting one is the decision of the host.
		_ = h.writeFrame(out, protocol.NewError(req.MsgID, "lsp server not started"))
		return
	}

	if len(p.Raw) == 0 {
		logging.For(logging.Bridge).Infof("lsp: raw JSON-RPC message required for MsgID=%d", req.MsgID)
		_ = h.writeFrame(out, protocol.NewError(req.MsgID, "raw JSON-RPC message required"))
		return
	}

	// handleConn dispatched this goroutine, so it is a root: nothing above it can call the wait off, and
	// the ceiling at lspSessionReplyTimeout is the only bound the request will ever have.
	ctx, cancel := context.WithTimeout(context.Background(), lspSessionReplyTimeout)
	defer cancel()
	resp, err := lsp.session.send(ctx, p.Raw)
	if err != nil {
		logging.For(logging.Bridge).Warnf("lsp: send error: %v", err)
		_ = h.writeFrame(out, protocol.NewError(req.MsgID, err.Error()))
		return
	}

	result := protocol.NewResult(req.MsgID, resp)
	_ = h.writeFrame(out, result)
}

// handleLSPWrite forwards one LSP message frame to the language server and answers nothing: the frame is
// a notification, or a reply to a request the server made itself.
func (h *handler) handleLSPWrite(frame *protocol.Frame) {
	defer h.recoverPanic(nil, 0)
	// The payload layout is [method:1][reserved:1][jsonLen:4][json:params].
	if len(frame.Payload) < 6 {
		logging.For(logging.Bridge).Infof("lsp: notification payload too short")
		return
	}
	jsonLen := binary.BigEndian.Uint32(frame.Payload[2:6])
	if uint32(len(frame.Payload)) < 6+jsonLen {
		logging.For(logging.Bridge).Infof("lsp: notification payload truncated")
		return
	}
	paramsJSON := frame.Payload[6 : 6+jsonLen]

	var p protocol.LSPParams
	if err := json.Unmarshal(paramsJSON, &p); err != nil {
		logging.For(logging.Bridge).Infof("lsp: parse notification params: %v", err)
		return
	}

	h.mu.Lock()
	lsp := h.lsp
	h.mu.Unlock()

	if lsp == nil || lsp.session == nil || lsp.session.isClosed() {
		logging.For(logging.Bridge).Infof("lsp: notification dropped — server not started")
		return
	}

	if len(p.Raw) == 0 {
		logging.For(logging.Bridge).Infof("lsp: raw JSON-RPC message required for notification")
		return
	}

	if err := lsp.session.write(p.Raw); err != nil {
		logging.For(logging.Bridge).Infof("lsp: write dropped: %v", err)
	}
}
