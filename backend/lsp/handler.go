// Package lsp connects the editor to language servers running in extension sandboxes: a
// browser JSON-RPC WebSocket bridged onto the sandbox-bridge passthrough, the agent-facing
// LSP tools, and extension-driven server discovery.
// One language server per (workspace, language): a server has one root and only answers
// about documents opened on its own connection.
package lsp

import (
	"container/list"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"mike/backend/httputil"
	"mike/backend/types"
	"mike/pkg/logging"
)

// JSONRPCMessage is the routing view of a JSON-RPC 2.0 message. Only id, method,
// result, and error are read; others are forwarded unchanged.
type JSONRPCMessage struct {
	ID     *jsontext.Value `json:"id,omitzero"`
	Method string          `json:"method,omitempty"`
	Result jsontext.Value  `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitzero"`
}

// RPCError is a JSON-RPC error object. The code is read because one refusal is a contract the browser acts
// on, not a sentence it only shows: see serverGoneCode.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type SubscribeParams struct {
	Workspace string `json:"workspace"`
	File      string `json:"file"`
}

// The handler's bounds are counts, not deadlines: nothing here waits on a language server.
const (
	// DefaultMaxSessions bounds live /api/lsp sockets.
	DefaultMaxSessions = 64

	// DefaultMaxPendingRequests bounds the requests one session has waiting for an answer, and so
	// the goroutines waiting with them.
	DefaultMaxPendingRequests = 256

	// DefaultMaxQueuedInitializes bounds the initialize requests waiting behind the one in flight.
	DefaultMaxQueuedInitializes = 64

	// DefaultMaxQueuedMessages bounds one workspace's queue in front of its language server's
	// stdin. A full queue means the server has stopped reading.
	DefaultMaxQueuedMessages = 128

	// DefaultMaxQueuedFrames bounds one browser's outbound queue. Overflow ends the socket, so a
	// browser that cannot drain reconnects rather than losing an answer.
	DefaultMaxQueuedFrames = 128
)

// ClientSession is one WebSocket client of the LSP handler. Workspace and language are tracked
// per-channel via _workspace/_lang hints, not per-session.
type ClientSession struct {
	conn     *websocket.Conn
	clientID uint64
	// mu protects session maps and pending order.
	mu sync.Mutex
	// backendRequestID → clientRequestID for incoming responses.
	incomingIDs map[string]string
	// backendRequestID → channelID for multiplex routing.
	channelIDs map[string]int64
	// backendRequestID → workspaceKey for per-language routing.
	workspaceKeys map[string]string
	// backendRequestID → the method it asked for. A response names no method, so this is how the router
	// tells an initialize answer from any other.
	methods map[string]string
	// pendingOrder holds backend IDs in order of forwarding; pendingElems
	// indexes them for fast bound checks.
	pendingOrder *list.List
	pendingElems map[string]*list.Element
	// activeWorkspaces is the set of workspace keys this session talks to;
	// used to route notifications and decide when to release a server.
	activeWorkspaces map[string]struct{}
	// frames is the outbound queue; quit stops the session's single writer goroutine.
	frames chan []byte
	quit   chan struct{}
	// done closes when the writer returns, ensuring all queued writes are attempted.
	done chan struct{}
	// stopped makes stop idempotent; once set, deliver refuses.
	stopped bool
}

// deliver queues a frame for the browser without blocking. When the bound is reached the socket is
// ended, so a browser that cannot drain degrades to a reconnect instead of delaying traffic. ok is false
// once a frame has been refused.
func (s *ClientSession) deliver(frame []byte) bool {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return false
	}
	select {
	case s.frames <- frame:
		s.mu.Unlock()
		return true
	default:
		s.mu.Unlock()
	}
	logging.For(logging.LSP).Warnf("client %d: %d frames already queued, ending the socket", s.clientID, cap(s.frames))
	s.stop(websocket.StatusTryAgainLater, "the browser stopped reading")
	return false
}

// stop ends the writer and the socket. It uses CloseNow because a peer that stopped reading will not
// answer a close handshake.
func (s *ClientSession) stop(status websocket.StatusCode, reason string) {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.quit)
		logging.For(logging.LSP).Debugf("client %d: ending the socket (%d): %s", s.clientID, int(status), reason)
	}
	s.mu.Unlock()
	s.conn.CloseNow()
}

// uses records that this session talks to a workspace; used for reference counting.
func (s *ClientSession) uses(workspaceKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeWorkspaces[workspaceKey] = struct{}{}
}

func newClientSession(conn *websocket.Conn, clientID uint64, frameBound int) *ClientSession {
	return &ClientSession{
		conn:             conn,
		clientID:         clientID,
		incomingIDs:      make(map[string]string),
		channelIDs:       make(map[string]int64),
		workspaceKeys:    make(map[string]string),
		methods:          make(map[string]string),
		pendingOrder:     list.New(),
		pendingElems:     make(map[string]*list.Element),
		activeWorkspaces: map[string]struct{}{},
		frames:           make(chan []byte, frameBound),
		quit:             make(chan struct{}),
		done:             make(chan struct{}),
	}
}

// serve is the session's sole writer of application frames; the connection's pinger is the other writer
// to this socket. A failed write ends the session.
func (s *ClientSession) serve() {
	defer close(s.done)
	for {
		select {
		case <-s.quit:
			return
		case frame := <-s.frames:
			if err := httputil.WriteText(context.Background(), s.conn, frame, httputil.WriteTimeout); err != nil {
				logging.For(logging.LSP).Debugf("client %d: write failed, ending the socket: %v", s.clientID, err)
				s.stop(websocket.StatusTryAgainLater, "the write failed")
			}
		}
	}
}

// droppedReq is a forwarded request dropped by a bound overflow, carrying what the failure response
// needs.
type droppedReq struct {
	backendID   string
	clientReqID string
	channelID   int64
}

// track records a request's return path and its method, and returns the oldest outstanding request when
// the bound is exceeded. The caller answers what it returns.
func (s *ClientSession) track(backendID, clientReqID string, channelID int64, workspaceKey, method string, bound int) *droppedReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.incomingIDs[backendID] = clientReqID
	s.channelIDs[backendID] = channelID
	s.workspaceKeys[backendID] = workspaceKey
	s.methods[backendID] = method
	s.activeWorkspaces[workspaceKey] = struct{}{}
	s.pendingElems[backendID] = s.pendingOrder.PushBack(backendID)
	if len(s.incomingIDs) <= bound {
		return nil
	}
	oldest := s.pendingOrder.Front()
	if oldest == nil {
		return nil
	}
	return s.dropLocked(oldest.Value.(string))
}

// forget removes a request's mappings once it is answered or its send fails.
func (s *ClientSession) forget(backendID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(backendID)
}

func (s *ClientSession) backendIDFor(clientReqID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for backendID, client := range s.incomingIDs {
		if client == clientReqID {
			return backendID, true
		}
	}
	return "", false
}

// dropLocked removes a request's mappings and returns the data an answer needs. The caller holds s.mu.
func (s *ClientSession) dropLocked(backendID string) *droppedReq {
	elem, ok := s.pendingElems[backendID]
	if !ok {
		return nil
	}
	req := &droppedReq{
		backendID:   backendID,
		clientReqID: s.incomingIDs[backendID],
		channelID:   s.channelIDs[backendID],
	}
	delete(s.pendingElems, backendID)
	s.pendingOrder.Remove(elem)
	delete(s.incomingIDs, backendID)
	delete(s.channelIDs, backendID)
	delete(s.workspaceKeys, backendID)
	delete(s.methods, backendID)
	return req
}

// queuedInit holds a pending initialize request waiting for the server response.
type queuedInit struct {
	session     *ClientSession
	clientReqID string
	channelID   int64
}

// workspaceState holds the state of one workspace and language pair in the handler.
type workspaceState struct {
	process *LSPProcess
	cfg     *ServerConfig
	// mu guards the state fields; the lock order is h.mu → mu → ClientSession.mu.
	mu sync.Mutex
	// initialized is set once the first initialize has succeeded; later channels use initResponse.
	initialized  bool
	initResponse jsontext.Value
	// pendingInitialize is set while an initialize is in flight.
	pendingInitialize bool
	// initBackendID is the forwarded request the in-flight initialization waits for. The session
	// that sent it can vanish while the server loads; the entry outlives it, and routeResponse uses
	// this to settle the queue the answer belongs to.
	initBackendID    string
	queuedInitialize []*queuedInit
	// sentInitialized is set once the first "initialized" notification was sent.
	sentInitialized bool
	// detached is set when the last session left: the entry keeps its initialization state for the
	// next editor, and the registration's reference is with the manager until a session returns.
	detached bool
	// reap is the retirement armed when the last session left and stopped when one comes back. Guarded
	// by the handler's mutex, which its callback takes like any other caller's.
	reap *time.Timer
	// writes is the queue for the server's stdin. It is never closed: an enqueue onto a closed
	// channel panics.
	writes chan *writeJob
	quit   chan struct{}
	closed bool
}

// writeJob is a message waiting for the server's stdin, with the context needed to answer a failure.
// clientReqID is empty for a notification.
type writeJob struct {
	ctx          context.Context
	msg          jsontext.Value
	method       string
	process      *LSPProcess
	workspaceKey string
	session      *ClientSession
	clientReqID  string
	channelID    int64
	backendID    string
}

func (ws *workspaceState) enqueueWrite(job *writeJob) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.closed {
		return false
	}
	select {
	case ws.writes <- job:
		return true
	default:
		return false
	}
}

func (ws *workspaceState) closeWrites() {
	ws.mu.Lock()
	if !ws.closed {
		ws.closed = true
		close(ws.quit)
	}
	ws.mu.Unlock()
}

func (ws *workspaceState) markInitializedSent() bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.sentInitialized {
		return false
	}
	ws.sentInitialized = true
	return true
}

func (ws *workspaceState) isDetached() bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.detached
}

// detach marks the entry detached and reports whether this call is the one that detaches it:
// whoever turns true owns the reference to hand back to the manager.
func (ws *workspaceState) detach() bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.detached {
		return false
	}
	ws.detached = true
	return true
}

// clearDetached reports whether the entry was detached, and marks it held again. Whoever turns the
// answer true owns the reference a re-attach took.
func (ws *workspaceState) clearDetached() bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	was := ws.detached
	ws.detached = false
	return was
}

// forceInit adopts the connection's initialize answer wholesale. On a re-attach the connection is
// the only truth about whether its server has been initialized — the entry's own cache can be from
// a server that has since been retired.
func (ws *workspaceState) forceInit(reply jsontext.Value) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.initialized = true
	ws.initResponse = reply
}

// forgetInit drops what this entry remembered about initialization: the connection behind it has
// answered nothing, so the next initialize must reach the server. An in-flight initialization keeps
// its state; the send's own failure ends its wait.
func (ws *workspaceState) forgetInit() {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.pendingInitialize {
		return
	}
	ws.initialized = false
	ws.initResponse = nil
	ws.sentInitialized = false
	ws.initBackendID = ""
}

// recordInitForward remembers which forwarded request the in-flight initialization waits for.
func (ws *workspaceState) recordInitForward(backendID string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.pendingInitialize {
		ws.initBackendID = backendID
	}
}

// awaitsInit reports whether this entry's initialization waits on the answer to that request.
func (ws *workspaceState) awaitsInit(backendID string) bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.pendingInitialize && backendID != "" && ws.initBackendID == backendID
}

// reapable reports whether the entry may be dropped: detached, and with nothing waiting on an
// initialization. An entry with one in flight or queued is the only place those requests live, and the
// answer to the one in flight settles all of them. Called with h.mu held, which is the documented order
// for taking ws.mu.
func (ws *workspaceState) reapable() bool {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.detached && !ws.pendingInitialize && ws.initBackendID == "" && len(ws.queuedInitialize) == 0
}

// label names the entry the way its log lines do.
func (ws *workspaceState) label() string {
	if ws.process == nil {
		return "(no process)"
	}
	return ProcessKey(ws.process.Workspace, ws.process.Language)
}

// seedInit adopts an initialize answer the connection already gave. The connection outlives the entry:
// the last socket leaving drops this state, while the manager keeps the server for the next open, and
// that server answers one initialize ever. Only an entry with no answer of its own and none in flight
// takes one.
func (ws *workspaceState) seedInit(reply jsontext.Value) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.initialized || ws.pendingInitialize || len(reply) == 0 {
		return
	}
	ws.initialized = true
	ws.initResponse = reply
}

// initDecision is the result of an initialize request check.
type initDecision int

const (
	initCached   initDecision = iota // answer it from the cached response
	initQueued                       // it waits on the response to the request in flight
	initFirst                        // this caller owns the forward to the server
	initOverflow                     // too many are already waiting; the queue is failed, not grown
)

func (ws *workspaceState) decideInitialize(session *ClientSession, clientReqID string, channelID int64, bound int) (initDecision, jsontext.Value) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	switch {
	case ws.initialized:
		// initialized is set together with its response, so an initialized entry has one.
		return initCached, remapResponseIDWithChannel(ws.initResponse, clientReqID, channelID)
	case ws.pendingInitialize:
		if len(ws.queuedInitialize) >= bound {
			return initOverflow, nil
		}
		ws.queuedInitialize = append(ws.queuedInitialize, &queuedInit{
			session:     session,
			clientReqID: clientReqID,
			channelID:   channelID,
		})
		return initQueued, nil
	default:
		ws.pendingInitialize = true
		return initFirst, nil
	}
}

// cacheInitResponse records the answer to a workspace's initialize and returns the requests that queued
// behind it, with the sentence that refuses them when the frame is no answer at all: an error frame, a
// result with no capabilities, or an unreadable frame. Whoever queued is always answered here. Left
// waiting, they would sit behind a pendingInitialize that no later request clears.
func (ws *workspaceState) cacheInitResponse(serverMsg jsontext.Value) (queued []*queuedInit, refusal string) {
	var rpc JSONRPCMessage
	var result struct {
		Capabilities jsontext.Value `json:"capabilities"`
	}
	usable := json.Unmarshal(serverMsg, &rpc) == nil && rpc.Error == nil && rpc.Result != nil &&
		json.Unmarshal(rpc.Result, &result) == nil && len(result.Capabilities) > 0

	ws.mu.Lock()
	defer ws.mu.Unlock()

	queued, ws.queuedInitialize = ws.queuedInitialize, nil
	ws.initBackendID = ""
	if !usable {
		ws.pendingInitialize = false
		return queued, initRefusalSentence(rpc)
	}
	if !ws.initialized {
		ws.initialized = true
		ws.pendingInitialize = false
		ws.initResponse = serverMsg
	}
	return queued, ""
}

// initRefusalSentence is what everyone waiting on a failed initialize is told. The server's own words are
// used when it sent them; a frame that is no answer gets MIKE's sentence and its cause goes to the log.
func initRefusalSentence(rpc JSONRPCMessage) string {
	if rpc.Error != nil {
		if message := strings.TrimSpace(rpc.Error.Message); message != "" {
			return message
		}
	}
	return "the language server answered its initialization with nothing usable"
}

func (ws *workspaceState) abandonInitialize() []*queuedInit {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	queued := ws.queuedInitialize
	ws.queuedInitialize = nil
	ws.pendingInitialize = false
	ws.initBackendID = ""
	return queued
}

// serveWorkspaceWrites writes messages to the server's stdin. A notification is written inline, so its
// order is kept; a request runs in its own goroutine, so it cannot hold up the queue.
func (h *LSPHandler) serveWorkspaceWrites(ws *workspaceState) {
	defer h.wg.Done()
	for {
		// Checked first, without waiting: a dropped entry takes no more messages, so what is still
		// queued is answered instead.
		select {
		case <-ws.quit:
			h.abandonQueued(ws)
			return
		default:
		}
		select {
		case <-ws.quit:
			h.abandonQueued(ws)
			return
		case job := <-ws.writes:
			if job.clientReqID == "" {
				h.writeNotification(job)
				continue
			}
			go h.writeRequest(job)
		}
	}
}

// writeRequest is one request's round trip. A failure is answered: the browser waiting on this id must
// be notified.
func (h *LSPHandler) writeRequest(job *writeJob) {
	ctx := job.ctx
	if job.method == initMethod {
		// The answer belongs to the entry and to everyone queued behind it, not only to the socket
		// that forwarded it: closing that socket while the server loads must not cancel the forward
		// the workspace now waits on, or the next editor re-initializes a loading server.
		ctx = context.WithoutCancel(ctx)
	}
	err := h.manager.SendToServer(ctx, job.process, job.msg)
	if err == nil {
		return
	}
	job.session.forget(job.backendID)
	// failInitialize finds the entry by key, so it runs before the entry is dropped.
	if job.method == initMethod {
		h.failInitialize(job.workspaceKey, err)
	}
	if errors.Is(err, errStaleClient) {
		h.dropWorkspace(job.workspaceKey)
		h.answerGone(job.session, job.clientReqID, job.channelID)
	} else {
		h.answerError(job.session, job.clientReqID, job.channelID, requestNotAnsweredMessage)
	}
	logging.For(logging.LSP).Warnf("client %d: workspace=%s: %s not answered: %v",
		job.session.clientID, job.workspaceKey, job.method, err)
}

// writeNotification is the serialized half of the writer: it returns once the language server has
// taken the message, so nothing overtakes a document change.
func (h *LSPHandler) writeNotification(job *writeJob) {
	err := h.manager.SendToServer(job.ctx, job.process, job.msg)
	if err == nil {
		return
	}
	if errors.Is(err, errStaleClient) {
		h.dropWorkspace(job.workspaceKey)
	}
	// A notification has no id to answer, so the log is the only report of its unknown document state.
	logging.For(logging.LSP).Warnf("workspace=%s: %s notification not written: %v (the server's copy of that document is unknown)",
		job.workspaceKey, job.method, err)
}

// abandonQueued answers everything still queued for an entry that was dropped.
func (h *LSPHandler) abandonQueued(ws *workspaceState) {
	for {
		select {
		case job := <-ws.writes:
			if job.clientReqID == "" {
				continue
			}
			job.session.forget(job.backendID)
			h.answerError(job.session, job.clientReqID, job.channelID, requestNotAnsweredMessage)
		default:
			return
		}
	}
}

// lspRegistry defines the operations the LSP handler needs from the registry.
type lspRegistry interface {
	Lookup(fileOrPath string) *ServerConfig
}

// lspManager defines the operations the LSP handler needs from the process manager.
type lspManager interface {
	GetOrCreate(ctx context.Context, workspacePath, language string) (*LSPProcess, error)
	Release(workspacePath, language string)
	SendToServer(ctx context.Context, process *LSPProcess, msg jsontext.Value) error
	ServerMessageCh() <-chan ServerMessage
	SandboxMemory(workspacePath, filePath string) *types.LSPSandboxMemory
	// InitReply answers whether the workspace's connection has already been initialized and what it
	// answered; RecordInitReply hands back the answer the handler's own initialize earned.
	InitReply(workspacePath, language string) (jsontext.Value, bool)
	RecordInitReply(workspacePath, language string, reply jsontext.Value)
}

// LSPHandler bridges frontend LSP clients to backend-managed language server processes.
// It handles request ID remapping so multiple clients can share a single language server.
type LSPHandler struct {
	manager    lspManager
	registry   lspRegistry
	mu         sync.Mutex
	clients    map[*websocket.Conn]*ClientSession
	workspaces map[string]*workspaceState
	// Each bound is a field so a test can shrink it rather than open hundreds of sockets. No
	// environment variable reaches them.
	maxSessions       int
	maxPendingReqs    int
	maxQueuedInit     int
	maxQueuedMessages int
	maxQueuedFrames   int
	// reapTTL is how long a workspace entry outlives its last session. It is LSPIdleTTL, held here so a
	// test can watch an entry be reaped.
	reapTTL time.Duration
	// validateWorkspace restricts which workspace paths a client may subscribe to; nil means no
	// restriction.
	validateWorkspace func(workspace string) bool
	nextID            atomic.Uint64
	nextBackendID     atomic.Int64
	serverRouterDone  chan struct{}
	wg                sync.WaitGroup
}

// NewLSPHandler returns a handler with the default bounds and its server router running.
func NewLSPHandler(reg lspRegistry, mgr lspManager) *LSPHandler {
	h := &LSPHandler{
		registry:          reg,
		manager:           mgr,
		clients:           make(map[*websocket.Conn]*ClientSession),
		workspaces:        make(map[string]*workspaceState),
		serverRouterDone:  make(chan struct{}),
		maxSessions:       DefaultMaxSessions,
		maxPendingReqs:    DefaultMaxPendingRequests,
		maxQueuedInit:     DefaultMaxQueuedInitializes,
		maxQueuedMessages: DefaultMaxQueuedMessages,
		maxQueuedFrames:   DefaultMaxQueuedFrames,
		reapTTL:           LSPIdleTTL,
	}
	h.wg.Add(1)
	go h.serverMessageRouter()
	return h
}

// SetWorkspaceValidator sets the callback that decides which workspace paths a client may subscribe to.
// When it is not set, any workspace is allowed.
func (h *LSPHandler) SetWorkspaceValidator(fn func(workspace string) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.validateWorkspace = fn
}

// Close stops the handler's background goroutines. Workspace writers go first, so an abandoned queue
// is answered rather than left.
func (h *LSPHandler) Close() {
	h.mu.Lock()
	for key, ws := range h.workspaces {
		h.stopReapLocked(ws)
		h.dropWorkspaceLocked(key)
	}
	h.mu.Unlock()
	close(h.serverRouterDone)
	h.wg.Wait()
}

// HandleSandboxMemory serves GET /api/lsp/memory: the cgroup memory usage of the sandbox
// running the language server for a workspace+file (query params: workspace, file).
func (h *LSPHandler) HandleSandboxMemory(w http.ResponseWriter, r *http.Request) {

	workspace := r.URL.Query().Get("workspace")
	file := r.URL.Query().Get("file")
	if workspace == "" || file == "" {
		httputil.JSONError(w, http.StatusBadRequest, "workspace and file query params are required")
		return
	}

	// validateWorkspace is written once at startup, so it is read without the lock, as in
	// handleSubscription.
	if h.validateWorkspace != nil && !h.validateWorkspace(workspace) {
		httputil.JSONError(w, http.StatusForbidden, "workspace not allowed")
		return
	}

	httputil.JSONResponse(w, http.StatusOK, h.manager.SandboxMemory(workspace, file))
}

// HandleLSP is the HTTP handler for the LSP WebSocket endpoint at /api/lsp.
func (h *LSPHandler) HandleLSP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	live := len(h.clients)
	h.mu.Unlock()
	if live >= h.maxSessions {
		// Refused before the upgrade, so the browser is not handed a connection it must diagnose.
		logging.For(logging.LSP).Warnf("refusing a session: %d already live (limit %d)", live, h.maxSessions)
		http.Error(w, "too many live LSP sessions", http.StatusServiceUnavailable)
		return
	}

	// Origin checking lives in httputil.AcceptWS.
	conn, ok := httputil.AcceptWS(w, r, "lsp")
	if !ok {
		return
	}

	clientID := h.nextID.Add(1)
	session := newClientSession(conn, clientID, h.framesBound())

	h.mu.Lock()
	// Counting and joining are one decision, so two handshakes cannot both take the last slot.
	pastCap := len(h.clients) >= h.maxSessions
	if !pastCap {
		h.clients[conn] = session
	}
	h.mu.Unlock()

	if pastCap {
		// The upgrade already happened, so the refusal is a close with a code that says retry.
		logging.For(logging.LSP).Warnf("refusing a session after its upgrade: %d already live (limit %d)", h.maxSessions, h.maxSessions)
		_ = conn.Close(websocket.StatusTryAgainLater, "too many live LSP sessions")
		return
	}

	defer func() {
		// Snapshot the keys under the session lock; the handler lock is taken second.
		session.mu.Lock()
		wkKeys := make([]string, 0, len(session.activeWorkspaces))
		for wk := range session.activeWorkspaces {
			wkKeys = append(wkKeys, wk)
		}
		session.mu.Unlock()

		h.mu.Lock()
		delete(h.clients, conn)

		// The server is handed back when no session uses its entry. Sessions are counted, not
		// subscribes: two channels of one editor are one holder. The entry itself survives: its
		// initialization state belongs to the connection the manager keeps warm, and dropping it here
		// is what made a reopened file re-initialize a server that had already answered.
		for _, wk := range wkKeys {
			ws, ok := h.workspaces[wk]
			if !ok {
				continue
			}
			if held := h.sessionsUsingLocked(wk); held > 0 {
				logging.For(logging.LSP).Infof("workspace=%s lang=%s still used by %d session(s), keeping the server", ws.process.Workspace, ws.process.Language, held)
				continue
			}
			if !ws.detach() {
				continue // already detached: the reference is already back with the manager
			}
			h.armReapLocked(wk, ws)
			if ws.process != nil {
				h.manager.Release(ws.process.Workspace, ws.process.Language)
			}
			logging.For(logging.LSP).Infof("last editor left workspace=%s (the entry keeps its initialization while the manager holds the server)", ws.label())
		}
		h.mu.Unlock()

		session.stop(websocket.StatusNormalClosure, "closed")
		<-session.done
		logging.For(logging.LSP).Infof("client %d disconnected", clientID)
	}()

	logging.For(logging.LSP).Infof("client %d connected", clientID)
	go session.serve()

	// A failed ping cancels the read context: a peer that stopped talking never closes the connection.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	httputil.Keepalive(ctx, conn, nil, cancel)

	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			break
		}

		h.handleClientMessage(ctx, session, msg)
	}
}

// serverMessageRouter is the one goroutine that reads every language server's messages, which is what
// lets extension_manager's send wait for room instead of dropping an answer.
func (h *LSPHandler) serverMessageRouter() {
	defer h.wg.Done()

	for {
		select {
		case <-h.serverRouterDone:
			return
		case serverMsg, ok := <-h.manager.ServerMessageCh():
			if !ok {
				return
			}
			h.routeServerMessage(serverMsg)
		}
	}
}

// handleClientMessage processes one WebSocket message: workspace/subscribe registers a channel's
// workspace, and a JSON-RPC message must carry the _workspace hint.
func (h *LSPHandler) handleClientMessage(ctx context.Context, session *ClientSession, msg jsontext.Value) {
	var sub struct {
		Method string `json:"method"`
	}
	if err := json.Unmarshal(msg, &sub); err == nil && sub.Method == "workspace/subscribe" {
		// Off the read goroutine, bounded by the socket's context: GetOrCreate can wait seconds on a
		// startSession join, and a blocked read starves every other channel on this socket. An
		// initialize that overtakes this goroutine registers the workspace itself
		// (lazyCreateWorkspace) and joins the same process, so the order still holds.
		go h.handleSubscription(ctx, session, msg)
		return
	}

	channelID, workspace, lang, file, stripped := extractHints(msg)

	var rpc JSONRPCMessage
	if err := json.Unmarshal(stripped, &rpc); err != nil {
		logging.For(logging.LSP).Warnf("client %d: invalid JSON: %v", session.clientID, err)
		return
	}

	if workspace == "" {
		logging.For(logging.LSP).Warnf("client %d: message missing _workspace hint", session.clientID)
		return
	}

	// The _lang hint picks which server answers; the path alone does not.
	routingLang := lang
	workspaceKey := ProcessKey(workspace, routingLang)

	if rpc.Method == initMethod && rpc.ID != nil {
		h.handleInitialize(ctx, session, stripped, rpc.ID.String(), channelID, workspace, workspaceKey, file)
		return
	}

	if rpc.Method == "initialized" && rpc.ID == nil {
		ws, ok := h.lookupWorkspace(workspaceKey)
		if ok && ws.markInitializedSent() {
			h.forwardRaw(ctx, session, stripped, rpc.Method, workspaceKey)
			h.sendLSPReady(session, channelID)
		}
		// A duplicate is dropped without a second $server/lspReady.
		return
	}

	if rpc.ID != nil && rpc.Method != "" {
		h.forwardRequest(ctx, session, stripped, rpc.Method, rpc.ID.String(), channelID, workspaceKey)
		return
	}

	// $/cancelRequest is the one notification whose params carry a request id, so it is the one
	// message the ID remapping has to follow into.
	if rpc.Method == cancelMethod {
		h.forwardCancel(ctx, session, stripped, workspaceKey)
		return
	}

	h.forwardRaw(ctx, session, stripped, rpc.Method, workspaceKey)
}

// cancelMethod is the JSON-RPC request-cancel notification. Its params name a request by the id the
// browser used, not the one this handler sent.
const cancelMethod = "$/cancelRequest"

// initMethod is the one request whose answer a workspace remembers: it is forwarded once, cached, and
// replayed to whoever queues behind it. The router reads it off the tracked request, because a response
// names no method.
const initMethod = "initialize"

// forwardCancel forwards a cancel that still names work the server is doing, with the id the server
// knows. The two sides number requests independently, so the browser's number is never passed through.
func (h *LSPHandler) forwardCancel(ctx context.Context, session *ClientSession, msg jsontext.Value, workspaceKey string) {
	rewritten, ok := rewriteCancelID(msg, session)
	if !ok {
		return
	}
	h.forwardRaw(ctx, session, rewritten, cancelMethod, workspaceKey)
}

// rewriteCancelID replaces params.id with the backend id mapped from the browser's. It reports false
// for anything that names no outstanding request, including params that are absent or carry no id.
func rewriteCancelID(msg jsontext.Value, session *ClientSession) (jsontext.Value, bool) {
	var envelope struct {
		Params *struct {
			ID *jsontext.Value `json:"id"`
		} `json:"params"`
	}
	if err := json.Unmarshal(msg, &envelope); err != nil || envelope.Params == nil || envelope.Params.ID == nil {
		return nil, false
	}
	backendID, ok := session.backendIDFor(envelope.Params.ID.String())
	if !ok {
		return nil, false
	}
	var msgMap map[string]any
	if err := json.Unmarshal(msg, &msgMap); err != nil {
		return nil, false
	}
	params, ok := msgMap["params"].(map[string]any)
	if !ok {
		return nil, false
	}
	// The id goes back as a bare number, as it arrived.
	params["id"] = jsontext.Value(backendID)
	out, err := json.Marshal(msgMap)
	if err != nil {
		return nil, false
	}
	return out, true
}

// extractHints pulls _ch, _workspace, _lang and _file out of a message and returns them with
// the message stripped of those fields, or (0, "", "", "", msg) when there is no _ch.
func extractHints(msg jsontext.Value) (int64, string, string, string, jsontext.Value) {
	var msgMap map[string]any
	if err := json.Unmarshal(msg, &msgMap); err != nil {
		return 0, "", "", "", msg
	}
	chRaw, ok := msgMap["_ch"]
	if !ok {
		return 0, "", "", "", msg
	}
	v, ok := chRaw.(float64)
	if !ok {
		return 0, "", "", "", msg
	}
	channelID := int64(v)
	delete(msgMap, "_ch")
	workspace, _ := msgMap["_workspace"].(string)
	delete(msgMap, "_workspace")
	lang, _ := msgMap["_lang"].(string)
	delete(msgMap, "_lang")
	file, _ := msgMap["_file"].(string)
	delete(msgMap, "_file")
	result, err := json.Marshal(msgMap)
	if err != nil {
		return 0, "", "", "", msg
	}
	return channelID, workspace, lang, file, result
}

// allowWorkspace is the one answer to "may this client work in this directory?". Every path that creates
// a workspace asks it; a nil validator means no constraint.
func (h *LSPHandler) allowWorkspace(session *ClientSession, workspace string) bool {
	if h.validateWorkspace == nil || h.validateWorkspace(workspace) {
		return true
	}
	logging.For(logging.LSP).Debugf("client %d: workspace %q not allowed", session.clientID, workspace)
	return false
}

// reattach adopts an entry whose last session left while its server stayed warm. The registration's
// reference was handed back at the detach, so exactly one re-attach retakes it; a session that loses
// that race hands its own back. The entry's initialization state then follows the connection, which
// is the only thing that knows whether its server has answered an initialize.
func (h *LSPHandler) reattach(ctx context.Context, ws *workspaceState, workspacePath, language string) {
	if !ws.isDetached() {
		return
	}
	if _, err := h.manager.GetOrCreate(ctx, workspacePath, language); err != nil {
		// The server could not be held again; the entry keeps its answers and every send against it
		// meets the stale path, which recycles the entry.
		logging.For(logging.LSP).Warnf("workspace=%s: could not retake the language server on re-attach: %v", ws.label(), err)
		return
	}
	if !ws.clearDetached() {
		// Another session re-attached while this one was spawning; its hold covers the entry.
		h.manager.Release(workspacePath, language)
		return
	}
	h.stopReap(ws)
	if registered, ok := h.lookupWorkspace(ProcessKey(workspacePath, language)); !ok || registered != ws {
		// The entry was reaped while the server was being taken; a dropped entry has no holder this
		// reference belongs to, so it goes straight back.
		h.manager.Release(workspacePath, language)
		return
	}
	if reply, ok := h.manager.InitReply(workspacePath, language); ok {
		ws.forceInit(reply)
	} else {
		ws.forgetInit()
	}
}

// handleSubscription processes a workspace/subscribe message. One session may subscribe to several
// workspaces, one per channel.
func (h *LSPHandler) handleSubscription(ctx context.Context, session *ClientSession, msg jsontext.Value) {
	var sub struct {
		ChannelID int64           `json:"_ch"`
		Params    SubscribeParams `json:"params"`
	}
	if err := json.Unmarshal(msg, &sub); err != nil {
		logging.For(logging.LSP).Warnf("client %d: invalid subscribe message: %v", session.clientID, err)
		session.stop(websocket.StatusProtocolError, "invalid subscribe message")
		return
	}

	if sub.Params.Workspace == "" {
		logging.For(logging.LSP).Warnf("client %d: subscribe missing workspace", session.clientID)
		session.stop(websocket.StatusProtocolError, "missing workspace")
		return
	}

	if !h.allowWorkspace(session, sub.Params.Workspace) {
		session.stop(websocket.StatusProtocolError, "workspace not allowed")
		return
	}

	cfg := h.registry.Lookup(sub.Params.File)
	if cfg == nil {
		// A directory hint alone still names a server.
		cfg = h.registry.Lookup(sub.Params.Workspace)
	}
	if cfg == nil {
		logging.For(logging.LSP).Debugf("client %d: no language server config for file %s", session.clientID, sub.Params.File)
		session.stop(websocket.StatusProtocolError, "no language server config for file")
		return
	}

	workspaceKey := ProcessKey(sub.Params.Workspace, cfg.Language)

	if existing, exists := h.lookupWorkspace(workspaceKey); exists {
		h.reattach(ctx, existing, sub.Params.Workspace, cfg.Language)
	} else {
		// Spawning happens outside h.mu: it can take seconds.
		process, err := h.manager.GetOrCreate(ctx, sub.Params.Workspace, cfg.Language)
		if err != nil {
			logging.For(logging.LSP).Warnf("client %d: failed to spawn process: %v", session.clientID, err)
			session.stop(websocket.StatusInternalError, fmt.Sprintf("spawn failed: %v", err))
			return
		}
		if _, won := h.registerWorkspace(workspaceKey, process, cfg); !won {
			// Another session won the entry, so this call's own reference goes back.
			h.manager.Release(sub.Params.Workspace, cfg.Language)
		}
	}
	session.uses(workspaceKey)
	logging.For(logging.LSP).Debugf("client %d ch=%d subscribed to workspace=%s lang=%s", session.clientID, sub.ChannelID, sub.Params.Workspace, cfg.Language)

	h.sendLSPReady(session, sub.ChannelID)
}

// handleInitialize intercepts initialize: the first channel's request reaches the server, later
// ones get the cached response, and those arriving while it is in flight are queued and replayed.
// No branch holds a lock across the forward.
func (h *LSPHandler) handleInitialize(ctx context.Context, session *ClientSession, msg jsontext.Value, clientReqID string, channelID int64, workspacePath, workspaceKey, filePath string) {
	// This path creates a workspace from a client-supplied hint, with no subscribe first.
	if !h.allowWorkspace(session, workspacePath) {
		// Answer the request rather than closing: this socket carries every other editor.
		h.answerError(session, clientReqID, channelID, "workspace not allowed")
		return
	}

	if _, ok := h.lookupWorkspace(workspaceKey); !ok {
		if !h.lazyCreateWorkspace(ctx, session, clientReqID, channelID, workspacePath, workspaceKey, filePath) {
			return // the client's request was already answered
		}
	}

	ws, ok := h.lookupWorkspace(workspaceKey)
	if !ok {
		// Released by a disconnect between the create above and this lookup.
		h.answerError(session, clientReqID, channelID, "language server went away before it initialized")
		return
	}

	// The entry may be newer than its server, or its editor may have churned while the server loaded:
	// the connection owns both the answer and the in-flight state, and the entry follows it.
	h.reattach(ctx, ws, workspacePath, ws.process.Language)
	if reply, ok := h.manager.InitReply(workspacePath, ws.process.Language); ok {
		ws.seedInit(reply)
	}

	decision, cachedResponse := ws.decideInitialize(session, clientReqID, channelID, h.queuedInitBound())
	switch decision {
	case initCached:
		if cachedResponse != nil {
			session.deliver(cachedResponse)
		}
		h.sendLSPReady(session, channelID)
		return
	case initQueued:
		// A first initialize is in flight; routeResponse replays its answer to this request.
		return
	case initOverflow:
		// The whole queue is failed, exactly as a send failure fails it; the next initialize is the one
		// that reaches the server.
		cause := fmt.Errorf("too many initialize requests are already waiting (%d)", h.queuedInitBound())
		logging.For(logging.LSP).Warnf("client %d: workspace=%s has %d initialize requests waiting, failing the queue",
			session.clientID, workspaceKey, h.queuedInitBound())
		h.failInitialize(workspaceKey, cause)
		h.answerError(session, clientReqID, channelID, initFailureMessage(cause))
		return
	}

	merged := mergeInitParams(msg, ws.cfg)
	if err := h.forwardRequest(ctx, session, merged, initMethod, clientReqID, channelID, workspaceKey); err != nil {
		// forwardRequest already answered what it never handed over.
		h.failInitialize(workspaceKey, err)
	}
}

// lookupWorkspace returns the state registered for a workspace key. The lock is not held on return, so
// "found" is not "held".
func (h *LSPHandler) lookupWorkspace(workspaceKey string) (*workspaceState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ws, ok := h.workspaces[workspaceKey]
	return ws, ok
}

// registerWorkspace publishes a spawned server under its key and gives it its writer. won is false when
// another spawn took the key first, leaving this caller's process to hand back.
func (h *LSPHandler) registerWorkspace(workspaceKey string, process *LSPProcess, cfg *ServerConfig) (ws *workspaceState, won bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.workspaces[workspaceKey]; ok {
		return existing, false
	}
	ws = &workspaceState{
		process: process,
		cfg:     cfg,
		writes:  make(chan *writeJob, DefaultMaxQueuedMessages),
		quit:    make(chan struct{}),
	}
	h.workspaces[workspaceKey] = ws
	h.wg.Add(1)
	go h.serveWorkspaceWrites(ws)
	return ws, true
}

// dropWorkspace removes an entry and ends its writer. Every removal goes through here, so a dropped
// entry's queue is answered rather than left.
func (h *LSPHandler) dropWorkspace(workspaceKey string) *workspaceState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dropWorkspaceLocked(workspaceKey)
}

// reapTTLOrDefault is how long a detached entry is kept. A handler built without the constructor (a test)
// gets the production hold rather than an instant reap.
func (h *LSPHandler) reapTTLOrDefault() time.Duration {
	if h.reapTTL > 0 {
		return h.reapTTL
	}
	return LSPIdleTTL
}

// armReapLocked retires an entry its last session left. Such an entry keeps its initialization state only
// while the connection underneath it is warm, and the manager retires that on the same clock; past it the
// entry is a writer goroutine, a queue and a cached answer nothing can reach again — and a task worktree,
// which is a fresh key per task, so nothing reaps them but this. handleInitialize rebuilds a reaped entry
// and seeds it from the connection's InitReply (invariant 14), so dropping one costs a registration, never
// an answer. The reference goes back through dropWorkspaceLocked's own detachment guard, so a reap and the
// detach that armed it cannot hand the manager the same reference twice. Called with h.mu held; the
// callback takes h.mu like any other caller's.
func (h *LSPHandler) armReapLocked(workspaceKey string, ws *workspaceState) {
	h.stopReapLocked(ws)
	ws.reap = time.AfterFunc(h.reapTTLOrDefault(), func() { h.reapWhenDue(workspaceKey, ws) })
}

// reapWhenDue is the armed retirement's decision: drop the entry, or ask again after another hold. It
// takes h.mu like any other caller's.
func (h *LSPHandler) reapWhenDue(workspaceKey string, ws *workspaceState) {
	h.mu.Lock()
	if h.workspaces[workspaceKey] != ws {
		// An editor came back to another entry, or this one is already gone.
		h.mu.Unlock()
		return
	}
	if !ws.reapable() {
		// The initialization this entry exists to answer is still being worked on. Ask again after
		// another hold, rather than leaving the entry with no retirement armed once it settles.
		h.armReapLocked(workspaceKey, ws)
		h.mu.Unlock()
		return
	}
	ws.reap = nil
	h.mu.Unlock()
	h.dropWorkspace(workspaceKey)
	logging.For(logging.LSP).Infof("reaped the detached workspace=%s (the connection answers its initialization)", ws.label())
}

// stopReapLocked cancels a pending reap. Called with h.mu held.
func (h *LSPHandler) stopReapLocked(ws *workspaceState) {
	if ws.reap == nil {
		return
	}
	ws.reap.Stop()
	ws.reap = nil
}

// stopReap cancels a pending reap from outside the handler lock.
func (h *LSPHandler) stopReap(ws *workspaceState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopReapLocked(ws)
}

// dropWorkspaceLocked is dropWorkspace with h.mu held, which the declared lock order allows. It is where a
// registration ends, so it is also where that registration's reference on its server goes back. A holder
// the manager still counts keeps the server, and the sandbox behind it, from ever being retired.
func (h *LSPHandler) dropWorkspaceLocked(workspaceKey string) *workspaceState {
	ws, ok := h.workspaces[workspaceKey]
	if !ok {
		return nil
	}
	delete(h.workspaces, workspaceKey)
	if ws.process != nil && !ws.isDetached() {
		h.manager.Release(ws.process.Workspace, ws.process.Language)
	}
	ws.closeWrites()
	return ws
}

// lazyCreateWorkspace registers a workspace that no workspace/subscribe brought. It spawns outside h.mu
// and re-checks the key; ok is false once the client's request has been answered.
func (h *LSPHandler) lazyCreateWorkspace(ctx context.Context, session *ClientSession, clientReqID string, channelID int64, workspacePath, workspaceKey, filePath string) bool {
	logging.For(logging.LSP).Debugf("client %d: workspaceKey=%s not found, lazy init", session.clientID, workspaceKey)
	cfg := h.registry.Lookup(filePath)
	if cfg == nil {
		cfg = h.registry.Lookup(workspacePath)
	}
	if cfg == nil {
		logging.For(logging.LSP).Warnf("client %d: no language server config for file %s (lazy init failed)", session.clientID, filePath)
		h.answerError(session, clientReqID, channelID, "no language server for this file")
		return false
	}
	// The workspace is already allowed: this is the call that bind-mounts it into the extension sandbox
	// (see SetWorkspaceValidator).
	process, err := h.manager.GetOrCreate(ctx, workspacePath, cfg.Language)
	if err != nil {
		logging.For(logging.LSP).Warnf("client %d: failed to spawn process for lazy init: %v", session.clientID, err)
		h.answerError(session, clientReqID, channelID, fmt.Sprintf("failed to start language server: %v", err))
		return false
	}
	if _, won := h.registerWorkspace(workspaceKey, process, cfg); won {
		session.uses(workspaceKey)
		logging.For(logging.LSP).Debugf("client %d: lazy-created workspace=%s lang=%s", session.clientID, workspacePath, cfg.Language)
		return true
	}
	// Another entry already covers this server, so this call's reference goes back.
	h.manager.Release(workspacePath, cfg.Language)
	session.uses(workspaceKey)
	return true
}

// failInitialize unwinds a first initialize that never reached the server, so later initializes do not
// queue behind a failed request.
func (h *LSPHandler) failInitialize(workspaceKey string, cause error) {
	ws, ok := h.lookupWorkspace(workspaceKey)
	if !ok {
		return
	}
	queued := ws.abandonInitialize()

	message := initFailureMessage(cause)
	for _, q := range queued {
		h.answerError(q.session, q.clientReqID, q.channelID, message)
	}
}

// initFailureMessage is what an initialize that will never be answered is answered with.
func initFailureMessage(cause error) string {
	return fmt.Sprintf("language server unreachable: %v", cause)
}

// boundFloor is the floor every queue bound in this file carries. A limit below one would reject the
// request arriving right now, so no bound is smaller than one.
func boundFloor(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

// pendingBound is the outstanding-request bound of one session.
func (h *LSPHandler) pendingBound() int { return boundFloor(h.maxPendingReqs) }

// queuedInitBound is the bound on initialize requests waiting behind the one in flight.
func (h *LSPHandler) queuedInitBound() int { return boundFloor(h.maxQueuedInit) }

// pendingOverflowMessage answers a request that crossed the session's bound. The bound is named because
// the editor shows the sentence to a person.
func pendingOverflowMessage(bound int) string {
	return fmt.Sprintf("too many requests waiting for the language server (%d); this one was dropped", bound)
}

// requestNotAnsweredMessage answers a forwarded request whose write or answer never happened. The cause
// goes to the log; this is the sentence a person reads.
const requestNotAnsweredMessage = "the language server did not answer this request"

// serverGoneMessage is the one sentence for the fault "this channel has no language server", whether the
// server died under a request in flight or its entry was already gone. It names no chore: the editor opens
// the file on a new server itself.
const serverGoneMessage = "the language server for this file stopped; the editor is opening it on a new one"

// serverGoneCode is the refusal code the browser acts on: it hands the channel back and asks for a new one.
// Its twin is LSP_SERVER_GONE_CODE in frontend/src/lib/utils/lsp-connection-manager.ts. The number is a
// contract between the two languages, and sits outside LSP's -320xx and -328xx ranges.
const serverGoneCode = -32999

// refusalCode is the code of every refusal the person only reads.
const refusalCode = -32000

// notReadingMessage answers a message refused by a full queue, which means the server stopped
// reading its stdin.
func notReadingMessage(bound int) string {
	return fmt.Sprintf("the language server is not reading (%d messages waiting); this one was not sent", bound)
}

// framesBound is how many frames one browser may leave unread before its socket is ended.
func (h *LSPHandler) framesBound() int { return boundFloor(h.maxQueuedFrames) }

// messageBound is how far one workspace may fall behind its server.
func (h *LSPHandler) messageBound() int { return boundFloor(h.maxQueuedMessages) }

// forwardRequest remaps the request id and hands the message to its workspace's writer; channelID routes
// the answer back. ctx is the connection's. The error it returns means the request never reached the
// writer, and the caller unwinds whatever waited on it.
func (h *LSPHandler) forwardRequest(ctx context.Context, session *ClientSession, msg jsontext.Value, method, clientReqID string, channelID int64, workspaceKey string) error {
	backendID := h.nextBackendID.Add(1)
	backendIDStr := strconv.FormatInt(backendID, 10)

	// Record the mapping, and answer whatever this push put over the session's bound.
	bound := h.pendingBound()
	if evicted := session.track(backendIDStr, clientReqID, channelID, workspaceKey, method, bound); evicted != nil {
		logging.For(logging.LSP).Warnf("client %d: %d requests already waiting for workspace=%s, dropping the oldest (client id=%s backend id=%s)",
			session.clientID, bound, workspaceKey, evicted.clientReqID, evicted.backendID)
		h.answerError(session, evicted.clientReqID, evicted.channelID, pendingOverflowMessage(bound))
	}

	// turnBack answers a request the writer never took, so its mapping holds no slot for an answer that
	// will not be sent.
	turnBack := func(message string) error {
		session.forget(backendIDStr)
		h.answerError(session, clientReqID, channelID, message)
		return errors.New(message)
	}

	// turnBackGone unwinds a request the workspace can never answer.
	turnBackGone := func() error {
		session.forget(backendIDStr)
		h.answerGone(session, clientReqID, channelID)
		return errors.New(serverGoneMessage)
	}

	remapped := remapRequestID(msg, backendID)
	if remapped == nil {
		logging.For(logging.LSP).Warnf("client %d: failed to remap request id=%s", session.clientID, clientReqID)
		return turnBack(fmt.Sprintf("could not forward request id=%s", clientReqID))
	}

	h.mu.Lock()
	ws, ok := h.workspaces[workspaceKey]
	h.mu.Unlock()
	if !ok || ws.process == nil {
		// Absent means never created, or removed when its server went away. Both are the same fault to the
		// person reading it.
		logging.For(logging.LSP).Debugf("client %d: workspaceKey=%s not found or process nil (ok=%v)", session.clientID, workspaceKey, ok)
		return turnBackGone()
	}

	job := &writeJob{
		ctx:          ctx,
		msg:          remapped,
		method:       method,
		process:      ws.process,
		workspaceKey: workspaceKey,
		session:      session,
		clientReqID:  clientReqID,
		channelID:    channelID,
		backendID:    backendIDStr,
	}
	if ws.enqueueWrite(job) {
		if method == initMethod {
			// So the answer can settle this entry even when the sending session is gone.
			ws.recordInitForward(backendIDStr)
		}
		return nil
	}
	logging.For(logging.LSP).Warnf("client %d: workspace=%s has %d messages waiting, refusing %s",
		session.clientID, workspaceKey, h.messageBound(), method)
	return turnBack(notReadingMessage(h.messageBound()))
}

// answerError replies to a client request that will never reach the language server, so the
// editor is not left waiting on a server that is already gone.
func (h *LSPHandler) answerError(session *ClientSession, clientReqID string, channelID int64, message string) {
	h.answerRefusal(session, clientReqID, channelID, refusalCode, message)
}

// answerGone refuses a request whose channel has no language server.
func (h *LSPHandler) answerGone(session *ClientSession, clientReqID string, channelID int64) {
	h.answerRefusal(session, clientReqID, channelID, serverGoneCode, serverGoneMessage)
}

func (h *LSPHandler) answerRefusal(session *ClientSession, clientReqID string, channelID int64, code int, message string) {
	// The id goes back as the JSON the client sent (see remapResponseIDWithChannel); a request whose
	// id never arrived is answered with null, which is what JSON-RPC asks for.
	id := jsontext.Value(clientReqID)
	if !id.IsValid() {
		id = jsontext.Value("null")
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"_ch":     channelID,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
	if err != nil {
		return
	}
	// The answer is queued without a context, so a request that was cancelled still gets it.
	if !session.deliver(payload) {
		logging.For(logging.LSP).Debugf("client %d: the failure of request %s had nowhere to go", session.clientID, clientReqID)
	}
}

// forwardRaw hands one message to the workspace's writer without id remapping. A refused message is
// logged rather than answered: it has no id.
func (h *LSPHandler) forwardRaw(ctx context.Context, session *ClientSession, msg jsontext.Value, method, workspaceKey string) {
	h.mu.Lock()
	ws, ok := h.workspaces[workspaceKey]
	h.mu.Unlock()

	if !ok || ws.process == nil {
		return
	}
	session.uses(workspaceKey)

	job := &writeJob{
		ctx:          ctx,
		msg:          msg,
		method:       method,
		process:      ws.process,
		workspaceKey: workspaceKey,
		session:      session,
	}
	if ws.enqueueWrite(job) {
		return
	}
	logging.For(logging.LSP).Warnf("client %d: workspace=%s refused %s (closed or %d messages waiting): the server's copy of that document is unknown",
		session.clientID, workspaceKey, method, h.messageBound())
}

// routeServerMessage sends a message from a language server to the client that needs it: an answer goes
// by its id to one session, a notification to every session holding the workspace that produced it.
func (h *LSPHandler) routeServerMessage(serverMsg ServerMessage) {
	var rpc JSONRPCMessage
	if err := json.Unmarshal(serverMsg.Msg, &rpc); err != nil {
		logging.For(logging.LSP).Warnf("invalid server message: %v", err)
		return
	}

	if rpc.ID != nil && rpc.Method == "" {
		h.routeResponse(serverMsg.Msg, rpc.ID.String())
		return
	}

	if rpc.ID == nil && rpc.Method != "" {
		h.routeNotification(serverMsg)
		return
	}

	// A server request (id and method), such as window/workDoneProgress, is unhandled and dropped.
	if rpc.ID != nil && rpc.Method != "" {
		return
	}

	// Neither id nor method: usually a truncated body read during teardown.
}

// routeNotification delivers a server notification to the sessions that hold the workspace its server
// serves; the frame's own document, when it names one, means nothing to the delivery — a `$/progress`
// report names no document at all. The client-side dispatcher still picks the channels of that session.
func (h *LSPHandler) routeNotification(serverMsg ServerMessage) {
	h.mu.Lock()
	clients := make([]*ClientSession, 0, len(h.clients))
	for _, s := range h.clients {
		s.mu.Lock()
		_, holds := s.activeWorkspaces[serverMsg.WorkspaceKey]
		s.mu.Unlock()
		if holds {
			clients = append(clients, s)
		}
	}
	h.mu.Unlock()

	for _, s := range clients {
		s.deliver(serverMsg.Msg)
	}
}

// routeResponse sends a server answer back to its client: the id is remapped to the browser's own, and _ch
// names the virtual transport the browser routes it to.
func (h *LSPHandler) routeResponse(serverMsg jsontext.Value, backendID string) {
	h.mu.Lock()
	var targetSession *ClientSession
	var originalClientID string
	var channelID int64
	var workspaceKey string
	var targetWorkspace *workspaceState
	var answeredMethod string
	for _, s := range h.clients {
		s.mu.Lock()
		if clientID, ok := s.incomingIDs[backendID]; ok {
			targetSession = s
			originalClientID = clientID
			channelID = s.channelIDs[backendID]
			workspaceKey = s.workspaceKeys[backendID]
			answeredMethod = s.methods[backendID]
			s.dropLocked(backendID)
		}
		s.mu.Unlock()
		if targetSession != nil {
			break
		}
	}
	if targetSession != nil {
		targetWorkspace = h.workspaces[workspaceKey]
	}
	h.mu.Unlock()

	if targetSession == nil {
		// The session that forwarded this answer is gone: its editor closed the socket while the
		// server was still loading. The entry it belonged to outlives its last session, and whoever
		// opens the file next queues behind this very answer — settle that entry rather than discard
		// the one answer the server will ever give.
		if h.settleOrphanedInit(backendID, serverMsg) {
			return
		}
		logging.For(logging.LSP).Infof("no client found for backend response id=%s", backendID)
		return
	}

	remapped := remapResponseIDWithChannel(serverMsg, originalClientID, channelID)
	if remapped != nil {
		targetSession.deliver(remapped)
	}

	// The entry's own lock orders this against an initialize on another connection.
	if targetWorkspace != nil && answeredMethod == initMethod {
		h.settleInitialization(targetWorkspace, serverMsg)
	}
}

// settleOrphanedInit finds the entry whose initialization waits on the vanished session's forwarded
// request, and settles it as the normal route would. It reports whether the frame settled an entry.
func (h *LSPHandler) settleOrphanedInit(backendID string, serverMsg jsontext.Value) bool {
	h.mu.Lock()
	var target *workspaceState
	for _, ws := range h.workspaces {
		if ws.awaitsInit(backendID) {
			target = ws
			break
		}
	}
	h.mu.Unlock()
	if target == nil {
		return false
	}
	h.settleInitialization(target, serverMsg)
	return true
}

// settleInitialization records the server's initialize answer on both homes it has: the entry, whose
// queue it drains, and the connection, whose later entries replay it instead of initializing the
// server a second time. A refusal is the server's own sentence, and it ends the wait it was owed.
func (h *LSPHandler) settleInitialization(ws *workspaceState, serverMsg jsontext.Value) {
	queued, refusal := ws.cacheInitResponse(serverMsg)
	if refusal == "" && ws.process != nil {
		h.manager.RecordInitReply(ws.process.Workspace, ws.process.Language, serverMsg)
	}
	if refusal != "" {
		logging.For(logging.LSP).Warnf("workspace=%s: its language server refused initialization: %s (%d waiting)",
			ws.label(), refusal, len(queued))
		for _, q := range queued {
			h.answerError(q.session, q.clientReqID, q.channelID, refusal)
		}
		return
	}
	for _, q := range queued {
		if qremapped := remapResponseIDWithChannel(serverMsg, q.clientReqID, q.channelID); qremapped != nil {
			q.session.deliver(qremapped)
		}
		h.sendLSPReady(q.session, q.channelID)
	}
}

// mergeInitParams merges the config's InitParamsOverride into an initialize request and makes sure
// workspaceFolders is set from rootUri, which gopls v0.23+ requires.
func mergeInitParams(msg jsontext.Value, cfg *ServerConfig) jsontext.Value {
	var msgMap map[string]any
	if err := json.Unmarshal(msg, &msgMap); err != nil {
		return msg // malformed, forward as-is
	}

	paramsRaw, ok := msgMap["params"]
	if !ok {
		return msg // no params field, forward as-is
	}

	var params map[string]any
	switch p := paramsRaw.(type) {
	case map[string]any:
		params = p
	case string:
		// Some clients send params as an encoded JSON string.
		if err := json.Unmarshal([]byte(p), &params); err != nil {
			return msg
		}
	case nil:
		return msg
	default:
		return msg // unexpected type, forward as-is
	}

	// gopls v0.23+ wants workspaceFolders set and advertised. "rootUri" is the wire spelling; only the
	// Go local is rootURI.
	if rootURI, ok := params["rootUri"]; ok && rootURI != nil && rootURI != "" {
		if _, hasFolders := params["workspaceFolders"]; !hasFolders {
			params["workspaceFolders"] = []map[string]any{
				{"uri": rootURI, "name": "workspace"},
			}
		}
		if caps, ok := params["capabilities"].(map[string]any); ok {
			if wsCaps, ok := caps["workspace"].(map[string]any); ok {
				wsCaps["workspaceFolders"] = true
			} else {
				caps["workspace"] = map[string]any{"workspaceFolders": true}
			}
		}
	}

	if cfg != nil && len(cfg.InitParamsOverride) > 0 {
		for k, v := range cfg.InitParamsOverride {
			if existing, ok := params[k]; ok {
				// A map override replaces its own keys, not the whole map.
				if existingMap, ok := existing.(map[string]any); ok {
					if overrideMap, ok := v.(map[string]any); ok {
						maps.Copy(existingMap, overrideMap)
						continue
					}
				}
			}
			params[k] = v
		}
	}

	msgMap["params"] = params
	result, err := json.Marshal(msgMap)
	if err != nil {
		return msg // marshal failed, forward original
	}
	return result
}

// remapRequestID replaces the "id" field of a JSON-RPC request with a new backend id.
func remapRequestID(msg jsontext.Value, backendID int64) jsontext.Value {
	var msgMap map[string]any
	if err := json.Unmarshal(msg, &msgMap); err != nil {
		return nil
	}
	msgMap["id"] = backendID
	result, err := json.Marshal(msgMap)
	if err != nil {
		return nil
	}
	return result
}

// remapResponseIDWithChannel replaces the "id" field, and when channelID is above 0 it adds {"_ch": n} so
// the browser routes the answer to the right virtual transport.
//
// clientID is the raw JSON of the id the client sent, so it goes back as a jsontext.Value: JSON-RPC allows
// a number or a string, and a client that sent 5 must get 5, not "5".
func remapResponseIDWithChannel(msg jsontext.Value, clientID string, channelID int64) jsontext.Value {
	var msgMap map[string]any
	if err := json.Unmarshal(msg, &msgMap); err != nil {
		return nil
	}
	msgMap["id"] = jsontext.Value(clientID)
	if channelID > 0 {
		msgMap["_ch"] = channelID
	}
	result, err := json.Marshal(msgMap)
	if err != nil {
		return nil
	}
	return result
}

// sessionsUsingLocked counts the connected sessions that still reference workspaceKey. Callers hold h.mu
// and take each session's lock second.
func (h *LSPHandler) sessionsUsingLocked(workspaceKey string) int {
	used := 0
	for _, s := range h.clients {
		s.mu.Lock()
		_, ok := s.activeWorkspaces[workspaceKey]
		s.mu.Unlock()
		if ok {
			used++
		}
	}
	return used
}

// sendLSPReady tells the client its server is up, with a _ch hint when channelID > 0.
func (h *LSPHandler) sendLSPReady(session *ClientSession, channelID int64) {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  "$/lspReady",
	}
	if channelID > 0 {
		msg["_ch"] = channelID
	}
	data, _ := json.Marshal(msg)
	session.deliver(data)
}

// BroadcastLSPReset sends $server/lspReset to every session, which tells the browser to clear stale
// channels.
func (h *LSPHandler) BroadcastLSPReset() {
	msg, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "$/lspReset",
	})
	h.mu.Lock()
	clients := make([]*ClientSession, 0, len(h.clients))
	for _, s := range h.clients {
		clients = append(clients, s)
	}
	h.mu.Unlock()

	for _, s := range clients {
		s.deliver(msg)
	}
}
