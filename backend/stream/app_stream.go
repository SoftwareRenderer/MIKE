// Package stream owns the WebSocket side of the app: the per-connection hub, per-task event
// channels, and the outbound frames (task events, diff stats, build progress) the browser
// renders. A turn's output goes here, never to an HTTP response.
package stream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/keylock"
	"mike/pkg/logging"
)

var toolCallMarker = []byte(`"event":"tool_call"`)

// toolResultMarker identifies frames reporting tool call results.
var toolResultMarker = []byte(`"event":"tool_result"`)

func filterInternalPathsFromHashes(hashes map[string]string) map[string]string {
	if len(hashes) == 0 {
		return nil
	}
	filtered := make(map[string]string, len(hashes))
	for path, hash := range hashes {
		if !git.IsInternalFile(path) {
			filtered[path] = hash
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func filterInternalPathsFromList(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(paths))
	for _, p := range paths {
		if !git.IsInternalFile(p) {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

const maxFrameBufferSize = 256 * 1024 // 256KB

const (
	// DefaultBufferSize and DefaultBufferBytes bound the task replay buffer and the connection send queue.
	// A frame count is the secondary bound, because a frame can reach maxFrameBufferSize.
	DefaultBufferSize  = 5000
	DefaultBufferBytes = 16 << 20

	// DefaultTaskBufferKeys is the maximum number of concurrent task replay buffers.
	DefaultTaskBufferKeys = 64

	// DefaultMaxConnections bounds live /api/stream sockets.
	DefaultMaxConnections = 256

	// defaultMaxTaskSubs and defaultMaxProjectSubs bound the subscriptions one connection holds.
	defaultMaxTaskSubs    = 1024
	defaultMaxProjectSubs = 256
)

// UserMessage carries a user message and optional model override.
type UserMessage struct {
	Content         string
	ModelName       string
	ServerURL       string
	ReasoningEffort string
	Attachments     string
	Regenerate      bool
	ContextChanged  bool
}

type clientState struct {
	conn       *websocket.Conn
	projectSub map[string]struct{}
	taskSub    map[string]struct{}
	// noRowsTask is the subset of taskSub whose tasks the client declared NoRows for; see DurableThrough().
	noRowsTask map[string]struct{}
	// writeMu synchronizes the sender goroutine and the keepalive pinger (httputil.Keepalive).
	writeMu sync.Mutex
	out     *sendQueue
	// traffic counts the frames sent per bucket, for the disconnect log.
	traffic *trafficLedger

	// One worker per connection fetches a project's initial data, in subscription order. initMu guards
	// initPending and initOrder.
	initMu      sync.Mutex
	initPending map[string]AppStreamSubscription
	initOrder   []string
	initRunning bool
}

// AppStreamMessage is the envelope for client-to-server messages.
type AppStreamMessage struct {
	Type string         `json:"type"`
	Data jsontext.Value `json:"data"`
}

// AppStreamSubscription is the data for subscribe/unsubscribe messages.
type AppStreamSubscription struct {
	ProjectID string `json:"project_id"`
	TaskID    string `json:"task_id,omitempty"`
	// KnownStats maps a done task ID to the updated_at timestamp the client holds. When task.UpdatedAt
	// matches it, the initial task_diff_stats frame is skipped, because the client's cache is current.
	KnownStats map[string]string `json:"known_stats,omitempty"`
	// NoRows says the client holds no stored conversation, so the task's replay buffer is kept whole
	// (DurableThrough()). The client drops the claim after its first successful read.
	NoRows bool `json:"no_rows,omitzero"`
}

// AppStreamManager manages the /api/stream WebSocket for all app events.
type AppStreamManager struct {
	mu          sync.RWMutex
	clients     map[*websocket.Conn]*clientState
	store       *store.Store
	worktreeMgr *git.WorktreeManager

	// watcher detects file changes in task worktrees.
	watcher *WorktreeWatcher

	// projectWatcher detects file create and delete events in project directories.
	projectWatcher *ProjectWatcher

	// branchWatcher watches .git/HEAD for branch switches.
	branchWatcher *BranchWatcher

	// taskBuffers is the per-task replay buffer a subscriber reads on subscribe: it carries the frames
	// (tokens, tool_calls) the client missed while disconnected.
	taskBufMu   sync.Mutex
	taskBuffers map[string][]taskFrame // task key -> ring buffer
	taskBufSize int
	// taskBufLoad is the byte size of each buffer. taskBufOrder holds the buffers in eviction order,
	// oldest first.
	taskBufLoad  map[string]int
	taskBufOrder []string
	// convRev counts durable conversation writes per task key; see ConversationRevision().
	convRev      map[string]uint64
	taskBufBound int // byte bound on one task's buffer
	taskBufKeys  int // how many tasks may hold one
	// queueFrames and queueBytes bound the connection outbound queue (sendQueue).
	queueFrames    int
	queueBytes     int
	maxConns       int
	maxTaskSubs    int
	maxProjectSubs int

	// sandboxStatsProvider supplies the latest known sandbox memory stats for a task.
	sandboxStatsProvider func(projectID, taskID string) *types.SandboxMemoryStats

	// storageProbe feeds storageUsageFrame; a nil probe sends nothing.
	storageProbe func() (fsutil.DiskUsage, bool)
	// taskSpaceProbe measures what one project's task worktrees hold. A nil probe sends no task figure.
	// The measurement is a tree walk, so it runs only through this cache and never while a frame is built.
	taskSpaceProbe func(projectID string) (git.TaskWorktreeUsage, bool)
	// taskSpace holds one figure per project a browser has open. An entry is made when the project is
	// first asked for and dropped when its last subscriber leaves, so the walk never covers a project
	// nobody is reading.
	taskSpace   map[string]*git.TaskWorktreeUsage
	taskSpaceAt map[string]time.Time
	// taskSpaceBusy is the single-flight latch, one entry per project. One walk of a project runs however
	// many readings ask at the same time, and a reading in the meantime sends the figure held.
	taskSpaceBusy map[string]bool

	// writeTimeout bounds the delivery of one frame (httputil.WriteTimeout).
	writeTimeout time.Duration
}

type taskFrame struct {
	data   []byte
	toolID string
	// settlesToolID names the tool call this frame reports the result of. The replay fold matches frames
	// by toolID, and a result's ID is held apart from it.
	settlesToolID string
	bucket        string
}

// NewAppStreamManager creates an AppStreamManager with filesystem watchers.
func NewAppStreamManager(store *store.Store, worktreeMgr *git.WorktreeManager) *AppStreamManager {
	asm := &AppStreamManager{
		clients:        make(map[*websocket.Conn]*clientState),
		store:          store,
		worktreeMgr:    worktreeMgr,
		taskBuffers:    make(map[string][]taskFrame),
		taskBufLoad:    make(map[string]int),
		taskSpace:      make(map[string]*git.TaskWorktreeUsage),
		taskSpaceAt:    make(map[string]time.Time),
		taskSpaceBusy:  make(map[string]bool),
		taskBufSize:    DefaultBufferSize,
		taskBufBound:   DefaultBufferBytes,
		taskBufKeys:    DefaultTaskBufferKeys,
		queueFrames:    DefaultBufferSize,
		queueBytes:     DefaultBufferBytes,
		maxConns:       DefaultMaxConnections,
		maxTaskSubs:    defaultMaxTaskSubs,
		maxProjectSubs: defaultMaxProjectSubs,
		writeTimeout:   httputil.WriteTimeout,
	}
	// Each watcher's event loop belongs to the process, not to a request: it runs until Close closes that
	// watcher's fsnotify set. A watcher that failed to be built stays absent, and the reads it would have
	// served answer from what is already stored.

	// SetDiffCacheUpdate sets the diff cache callback later, once GitHandler exists.
	var err error
	asm.watcher, err = NewWorktreeWatcher(worktreeMgr, asm.BroadcastDiffStats, nil, asm.BroadcastFsEvent)
	if err == nil {
		go asm.watcher.StartEventLoop()
	}

	asm.projectWatcher, err = NewProjectWatcher(asm.BroadcastFsEvent)
	if err == nil {
		go asm.projectWatcher.StartEventLoop()
	}

	asm.branchWatcher, err = NewBranchWatcher(asm.BroadcastBranch)
	if err == nil {
		go asm.branchWatcher.StartEventLoop()
	}

	return asm
}

// WatchWorktree starts filesystem monitoring for a task's worktree.
func (asm *AppStreamManager) WatchWorktree(taskID, projectID string) {
	if asm.watcher != nil {
		_ = asm.watcher.Watch(taskID, projectID)
	}
}

// UnwatchWorktree stops filesystem monitoring for a task's worktree.
func (asm *AppStreamManager) UnwatchWorktree(taskID string) {
	if asm.watcher != nil {
		asm.watcher.Unwatch(taskID)
	}
}

// Close stops all watchers and releases resources.
func (asm *AppStreamManager) Close() {
	if asm.watcher != nil {
		asm.watcher.Close()
	}
	if asm.projectWatcher != nil {
		asm.projectWatcher.Close()
	}
	if asm.branchWatcher != nil {
		asm.branchWatcher.Close()
	}
}

// -- Subscription management --

// subscribeProject adds a project subscription and reports whether it is new. A repeated subscription
// changes nothing, and an unsubscribe must follow to stop the watchers.
func (asm *AppStreamManager) subscribeProject(conn *websocket.Conn, projectID string) bool {
	asm.mu.Lock()
	client := asm.clients[conn]
	if client == nil {
		asm.mu.Unlock()
		return false
	}
	if client.projectSub == nil {
		client.projectSub = make(map[string]struct{})
	}
	if _, held := client.projectSub[projectID]; held {
		asm.mu.Unlock()
		return false
	}
	if len(client.projectSub) >= asm.maxProjectSubs {
		asm.mu.Unlock()
		logging.For(logging.Stream).With(logging.ProjectID, projectID).Warnf("refusing a project subscription: this connection already holds %d", asm.maxProjectSubs)
		return false
	}
	client.projectSub[projectID] = struct{}{}
	asm.mu.Unlock()

	// The project directory is watched for branch switches and file create and delete events.
	project, err := asm.store.GetProject(projectID)
	if err == nil && project != nil && project.Path != "" {
		if asm.branchWatcher != nil {
			_ = asm.branchWatcher.Watch(projectID, project.Path)
		}
		if asm.projectWatcher != nil {
			_ = asm.projectWatcher.Watch(projectID, project.Path)
		}
	}
	return true
}

// unsubscribeProject removes a project subscription.
func (asm *AppStreamManager) unsubscribeProject(conn *websocket.Conn, projectID string) {
	asm.mu.Lock()
	client := asm.clients[conn]
	if client != nil {
		delete(client.projectSub, projectID)
	}
	asm.mu.Unlock()

	asm.releaseProjectWatchers(projectID)
}

// subscribeTask adds a task subscription and replays buffered events if the subscription is new.
func (asm *AppStreamManager) subscribeTask(conn *websocket.Conn, projectID, taskID string, noRows bool) bool {
	key := projectID + ":" + taskID
	asm.mu.Lock()
	client := asm.clients[conn]
	if client == nil {
		asm.mu.Unlock()
		return false
	}
	if client.taskSub == nil {
		client.taskSub = make(map[string]struct{})
	}
	if _, held := client.taskSub[key]; held {
		// A second take of a key already held changes the claim and earns no replay.
		asm.settleTaskClaim(client, projectID, taskID, noRows)
		asm.mu.Unlock()
		return false
	}
	if len(client.taskSub) >= asm.maxTaskSubs {
		asm.mu.Unlock()
		logging.For(logging.Stream).With(logging.TaskID, taskID).With(logging.ProjectID, projectID).
			Warnf("refusing a task subscription: this connection already holds %d", asm.maxTaskSubs)
		return false
	}
	client.taskSub[key] = struct{}{}
	asm.settleTaskClaim(client, projectID, taskID, noRows)
	// The snapshot is read before the hub lock is released, so a frame being sent right now is either
	// already in it or will be delivered to this socket.
	frames := asm.taskBufferFrames(key)
	asm.mu.Unlock()

	// Joining one call's frames is a pass over the snapshot that parses JSON, so it runs after the hub
	// lock is gone; the snapshot, not the fold, decides what the connection is owed.
	buf := foldToolCallFrames(frames)
	// The latest sandbox stats follow, which the task view needs even when that buffer was cleared. One
	// batch keeps the stats after the replay they extend and inside its budget.
	if statsFrame := asm.latestSandboxStatsFrame(projectID, taskID); statsFrame != nil {
		buf = append(buf, *statsFrame)
	}
	if refused := client.out.pushReplay(buf); refused > 0 {
		logging.For(logging.Stream).With(logging.TaskID, taskID).With(logging.ProjectID, projectID).
			Warnf("replay trimmed to the connection's budget: %d frame(s) not sent", refused)
	}
	return true
}

// latestSandboxStatsFrame returns the task_event frame carrying the provider's latest known sandbox memory
// stats for the task, or nil when no provider is registered or it reports nothing.
func (asm *AppStreamManager) latestSandboxStatsFrame(projectID, taskID string) *outboundFrame {
	asm.mu.RLock()
	provider := asm.sandboxStatsProvider
	asm.mu.RUnlock()
	if provider == nil {
		return nil
	}
	stats := provider(projectID, taskID)
	if stats == nil {
		return nil
	}
	event := types.StreamEvent{Type: types.WSTypeSandboxStats, Data: stats}
	frame := TaskEventPayload(taskID, event)
	msg, err := json.Marshal(frame)
	if err != nil {
		return nil
	}
	return &outboundFrame{data: msg, bucket: string(event.Type)}
}

// SetSandboxStatsProvider registers the source of the latest known sandbox memory stats. The function runs
// on every subscribe_task; returning nil (unknown task) sends nothing.
func (asm *AppStreamManager) SetSandboxStatsProvider(fn func(projectID, taskID string) *types.SandboxMemoryStats) {
	asm.mu.Lock()
	asm.sandboxStatsProvider = fn
	asm.mu.Unlock()
}

// settleTaskClaim records or drops one connection's NoRows claim on a task it holds. The caller holds asm.mu
// for writing.
func (asm *AppStreamManager) settleTaskClaim(client *clientState, projectID, taskID string, noRows bool) {
	key := projectID + ":" + taskID
	_, claimed := client.noRowsTask[key]
	if noRows == claimed {
		return
	}
	if !noRows {
		delete(client.noRowsTask, key)
		return
	}
	client.noRowsTask[key] = struct{}{}
	logging.For(logging.Stream).With(logging.TaskID, taskID).With(logging.ProjectID, projectID).
		Warn("client has no conversation rows: owing it the whole replay buffer")
}

// unsubscribeTask releases the task; see subscribeTask for what a connection holds.
func (asm *AppStreamManager) unsubscribeTask(conn *websocket.Conn, projectID, taskID string) {
	asm.mu.Lock()
	client := asm.clients[conn]
	if client != nil {
		key := projectID + ":" + taskID
		delete(client.taskSub, key)
		delete(client.noRowsTask, key)
	}
	asm.mu.Unlock()
}

func (asm *AppStreamManager) hasProjectSubscribers(projectID string) bool {
	asm.mu.RLock()
	defer asm.mu.RUnlock()
	return len(asm.subscribers(projectSubs, projectID)) > 0
}

// releaseProjectWatchers stops a project's branch and filesystem watchers once no live connection holds the
// project, which is every client's count, not the caller's. The caller holds no lock and, when it is a
// connection leaving, has already removed its own entry: hasProjectSubscribers takes asm.mu as a reader.
func (asm *AppStreamManager) releaseProjectWatchers(projectID string) {
	if asm.hasProjectSubscribers(projectID) {
		return
	}
	asm.forgetTaskSpace(projectID)
	if asm.branchWatcher != nil {
		asm.branchWatcher.Unwatch(projectID)
	}
	if asm.projectWatcher != nil {
		asm.projectWatcher.Unwatch(projectID)
	}
}

// subField selects one of a client's subscription sets, so the fan-out helpers stay single-purpose.
type subField func(*clientState) map[string]struct{}

var (
	projectSubs subField = func(c *clientState) map[string]struct{} { return c.projectSub }
	taskSubs    subField = func(c *clientState) map[string]struct{} { return c.taskSub }
)

// subscribers returns the connected clients that hold key in the chosen subscription set. Callers hold at
// least asm.mu.RLock().
func (asm *AppStreamManager) subscribers(field subField, key string) []*clientState {
	targets := make([]*clientState, 0, len(asm.clients))
	for _, client := range asm.clients {
		if _, held := field(client)[key]; held {
			targets = append(targets, client)
		}
	}
	return targets
}

// allClients snapshots the connected clients, so per-client writes run outside the hub lock. Callers hold at
// least asm.mu.RLock().
func (asm *AppStreamManager) allClients() []*clientState {
	targets := make([]*clientState, 0, len(asm.clients))
	for _, client := range asm.clients {
		targets = append(targets, client)
	}
	return targets
}

// -- Broadcast methods --

func (asm *AppStreamManager) sendBoardPayload(projectID string, frame map[string]any) {
	asm.mu.RLock()
	targets := asm.subscribers(projectSubs, projectID)
	asm.mu.RUnlock()

	out, err := outboundFrameOf(frame)
	if err != nil {
		return
	}

	asm.deliver(targets, out.data, out.bucket)
}

// appFrame builds one app-stream frame. The "type" key and the event name are written here and nowhere else
// in this package: a name spelled inline is a second spelling of the types.WSType constant, and the parity
// rule that compares the vocabulary against what the browser reads sees only the constants. Map keys marshal
// sorted, so this changes no byte on the wire.
func appFrame(event types.WSMessageType, fields map[string]any) map[string]any {
	frame := make(map[string]any, len(fields)+1)
	frame["type"] = string(event)
	maps.Copy(frame, fields)
	return frame
}

// outboundFrameOf encodes one app-stream frame and names its bucket from the frame's own "type", so a
// builder states the event once.
func outboundFrameOf(frame map[string]any) (*outboundFrame, error) {
	msg, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	return &outboundFrame{data: msg, bucket: frameBucket(frame)}, nil
}

// TaskEventPayload builds the flat task_event envelope SendTaskEvent and the on-subscribe replay share, e.g.
// the latest sandbox stats.
func TaskEventPayload(taskID string, event types.StreamEvent) map[string]any {
	return appFrame(types.WSTypeTaskEvent, map[string]any{
		"task_id": taskID,
		"event":   string(event.Type),
		"data":    event.Data,
	})
}

// LockWaitNoticeEvery is how often a waiting caller repeats its notice.
const LockWaitNoticeEvery = 3 * time.Second

// LockWaitNotifier reports to a task's clients why they still wait for a lock and how the wait ended:
// acquired, or abandoned before it was. Only the caller knows which.
func (asm *AppStreamManager) LockWaitNotifier(projectID, taskID, domain string) keylock.WaitNotice {
	return func(waited time.Duration, outcome keylock.WaitOutcome) {
		data := map[string]any{
			"domain":         domain,
			"waited_seconds": int(waited.Seconds()),
			"acquired":       outcome == keylock.WaitAcquired,
		}
		if outcome == keylock.WaitAbandoned {
			data["withdrawn"] = true
		}
		asm.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeLockWait, Data: data})
	}
}

// SendTaskEvent sends a task-level event to all clients subscribed to the task.
func (asm *AppStreamManager) SendTaskEvent(projectID, taskID string, event types.StreamEvent) {
	asm.sendTaskPayload(projectID, taskID, TaskEventPayload(taskID, event))

	// The task buffer is cleared when a streaming turn ends, so a replay cannot resend a finished turn's
	// tokens.
	switch event.Type {
	case types.WSTypeStatus:
		status, ok := event.Data.(types.TurnStatus)
		if !ok {
			// A status frame that is not a types.TurnStatus is still delivered, but it cannot say whether the
			// turn ended.
			logging.For(logging.Stream).With(logging.TaskID, taskID).Warnf("status frame carrying %T instead of types.TurnStatus", event.Data)
			return
		}
		if terminalTurnStates[status.State] {
			asm.clearTaskBuffer(projectID + ":" + taskID)
		}
	case types.WSTypeComplete:
		asm.clearTaskBuffer(projectID + ":" + taskID)
	}
}

var terminalTurnStates = map[string]bool{
	"failed":    true,
	"completed": true,
	"idle":      true,
	"cancelled": true, // wire-only: a response replaced by a new message, not an execution state
	"paused":    true,
}

func (asm *AppStreamManager) sendTaskPayload(projectID, taskID string, frame map[string]any) {
	key := projectID + ":" + taskID
	out, err := outboundFrameOf(frame)
	if err != nil {
		return
	}
	// tool_id rides the buffered frame so a replay can collapse one call's frames. It is read here because
	// the hub lock taken below must not be held across JSON parsing. A result frame's id is held apart from
	// toolID, because the fold would otherwise let it replace the call's own frame.
	var toolID, settles string
	switch {
	case bytes.Contains(out.data, toolCallMarker):
		toolID = extractToolID(out.data)
	case bytes.Contains(out.data, toolResultMarker):
		settles = extractToolID(out.data)
	}

	// Handing the frame to the subscribers and adding it to the replay buffer are one step, as is taking
	// the task (see subscribeTask). A frame therefore reaches a connection exactly once: it was buffered
	// before that connection held the task, so the replay carries it, or it arrives over the socket.
	asm.mu.Lock()
	asm.deliver(asm.subscribers(taskSubs, key), out.data, out.bucket)
	asm.bufferTaskLocked(key, out.data, toolID, settles, out.bucket)
	asm.mu.Unlock()
}

// BroadcastAll sends a raw message to all connected clients.
func (asm *AppStreamManager) BroadcastAll(msg []byte, bucket string) {
	asm.mu.RLock()
	targets := asm.allClients()
	asm.mu.RUnlock()
	asm.deliver(targets, msg, bucket)
}

// projectCountsFrame builds the task counts frame, or nil when the manager has no store.
func (asm *AppStreamManager) projectCountsFrame() *outboundFrame {
	if asm.store == nil {
		return nil
	}
	counts := asm.store.GetAllProjectCounts()
	out, err := outboundFrameOf(appFrame(types.WSTypeProjectCounts, map[string]any{"data": counts}))
	if err != nil {
		return nil
	}
	return out
}

// BroadcastProjectCounts pushes task counts to every client. Each sidebar shows a badge for every project,
// so a count that moved changes what every client displays.
func (asm *AppStreamManager) BroadcastProjectCounts() {
	if frame := asm.projectCountsFrame(); frame != nil {
		asm.BroadcastAll(frame.data, frame.bucket)
	}
}

// -- One-shot event broadcasts: board, explorer, diff, extension --

// Broadcast sends a board_refresh event to a project and project_counts to all clients.
func (asm *AppStreamManager) Broadcast(projectID string) {
	asm.sendBoardPayload(projectID, appFrame(types.WSTypeBoardRefresh, nil))
	asm.BroadcastProjectCounts()
	// The storage reading follows every teardown step, so freed bytes are already counted.
	asm.broadcastStorageUsage()
	asm.broadcastProjectTaskSpace(projectID)
}

// SetStorageProbe registers the reading storageUsageFrame carries. An unwired probe and ok=false both
// mean no reading.
func (asm *AppStreamManager) SetStorageProbe(probe func() (fsutil.DiskUsage, bool)) {
	asm.mu.Lock()
	asm.storageProbe = probe
	asm.mu.Unlock()
}

// defaultTaskSpaceTTL is how long one project's task figure stays worth sending before its tree is
// walked again. A figure changes only when one of that project's worktrees is created or removed, and
// each of those moments pushes a reading of its own.
const defaultTaskSpaceTTL = 60 * time.Second

// SetTaskSpaceProbe registers the measurement a project's task figure is built from and clears what was
// cached. Like SetStorageProbe it is wired before any connection exists.
func (asm *AppStreamManager) SetTaskSpaceProbe(probe func(projectID string) (git.TaskWorktreeUsage, bool)) {
	asm.mu.Lock()
	asm.taskSpaceProbe = probe
	asm.taskSpace = make(map[string]*git.TaskWorktreeUsage)
	asm.taskSpaceAt = make(map[string]time.Time)
	asm.taskSpaceBusy = make(map[string]bool)
	asm.mu.Unlock()
}

// taskSpaceFigure returns the figure a project's frame is built with: the measurement last taken for that
// project, with a fresh walk started once its last attempt is older than the budget. A walk that fails leaves
// the previous figure in place.
func (asm *AppStreamManager) taskSpaceFigure(projectID string) *git.TaskWorktreeUsage {
	asm.mu.Lock()
	defer asm.mu.Unlock()
	if asm.taskSpaceProbe != nil && !asm.taskSpaceBusy[projectID] &&
		time.Since(asm.taskSpaceAt[projectID]) > defaultTaskSpaceTTL {
		asm.taskSpaceBusy[projectID] = true
		// The latch above admits one walk per project, and that walk's goroutine ends when the probe
		// returns: it holds no lock and is waited on by nobody.
		go asm.refreshTaskSpace(projectID, asm.taskSpaceProbe)
	}
	return asm.taskSpace[projectID]
}

// refreshTaskSpace takes one project's measurement and, when it succeeded, pushes that project's
// reading again: the frame that started this walk carried the older figure.
func (asm *AppStreamManager) refreshTaskSpace(projectID string, probe func(string) (git.TaskWorktreeUsage, bool)) {
	space, ok := probe(projectID)

	asm.mu.Lock()
	delete(asm.taskSpaceBusy, projectID)
	wanted := len(asm.subscribers(projectSubs, projectID)) > 0
	if wanted {
		// The stamp moves even when the walk failed, so a tree that cannot be priced is asked about
		// once per budget rather than once per frame.
		asm.taskSpaceAt[projectID] = time.Now()
		if ok {
			// A frame builds its numbers from this figure after the lock is released, so a published
			// figure is never written again.
			asm.taskSpace[projectID] = &space
		}
	} else {
		// The board closed during this walk. The stamp goes with the figure, so a reader that arrives later
		// starts a walk instead of trusting a figure that never existed.
		delete(asm.taskSpace, projectID)
		delete(asm.taskSpaceAt, projectID)
	}
	asm.mu.Unlock()

	if wanted && ok {
		asm.broadcastProjectTaskSpace(projectID)
	}
}

// forgetTaskSpace drops a project's cached figure once no connection holds the project. That keeps the walk
// to the projects a browser reads, and makes a reopened board measure again from nothing. The walk's latch
// belongs to the goroutine that set it, so a board reopened during a walk is served by the walk already
// running rather than by a second one.
func (asm *AppStreamManager) forgetTaskSpace(projectID string) {
	asm.mu.Lock()
	defer asm.mu.Unlock()
	delete(asm.taskSpace, projectID)
	delete(asm.taskSpaceAt, projectID)
}

// storageUsageFrame builds the storage_usage frame from the filesystem reading, or nil when there is
// none. The client divides by total_bytes, so a zero total sends nothing.
func (asm *AppStreamManager) storageUsageFrame() *outboundFrame {
	asm.mu.RLock()
	probe := asm.storageProbe
	asm.mu.RUnlock()
	if probe == nil {
		return nil
	}
	usage, ok := probe()
	if !ok || usage.TotalBytes == 0 {
		return nil
	}
	payload := map[string]any{
		"total_bytes": usage.TotalBytes,
		"avail_bytes": usage.AvailBytes,
	}
	out, err := outboundFrameOf(appFrame(types.WSTypeStorageUsage, payload))
	if err != nil {
		return nil
	}
	return out
}

// projectTaskSpaceFrame builds the frame carrying one project's task figure, or nil when that project was
// never measured. A frame of zeroes would read as a board with no tasks.
func (asm *AppStreamManager) projectTaskSpaceFrame(projectID string) *outboundFrame {
	space := asm.taskSpaceFigure(projectID)
	if space == nil {
		return nil
	}
	out, err := outboundFrameOf(appFrame(types.WSTypeStorageUsage, map[string]any{
		"project_id":  projectID,
		"tasks_bytes": space.Bytes,
		"tasks_count": space.Worktrees,
	}))
	if err != nil {
		return nil
	}
	return out
}

// broadcastProjectTaskSpace pushes one project's task figure to the connections holding that project. A
// browser reading another project never receives it.
func (asm *AppStreamManager) broadcastProjectTaskSpace(projectID string) {
	asm.mu.RLock()
	targets := asm.subscribers(projectSubs, projectID)
	asm.mu.RUnlock()
	if len(targets) == 0 {
		return
	}
	frame := asm.projectTaskSpaceFrame(projectID)
	if frame == nil {
		return
	}
	asm.deliver(targets, frame.data, frame.bucket)
}

// broadcastStorageUsage pushes the filesystem reading to every client; a push one client missed is covered by
// the next. docs/api-contract.md → The filesystem reading is pushed
func (asm *AppStreamManager) broadcastStorageUsage() {
	frame := asm.storageUsageFrame()
	if frame != nil {
		asm.BroadcastAll(frame.data, frame.bucket)
	}
}

// BroadcastCommitStatus sends a commit_status event to all clients of a project. `status` is `queued`,
// `processing` or `released`. Only `released` empties a client's commit slot, so the operation that fills
// one sends it from every path out.
// docs/api-contract.md → The commit slot is released by the server, not by the click.
func (asm *AppStreamManager) BroadcastCommitStatus(projectID, taskID, status string) {
	asm.sendBoardPayload(projectID, appFrame(types.WSTypeCommitStatus, map[string]any{
		"task_id": taskID,
		"status":  status,
	}))
}

// BroadcastBranch sends a project_branch event to all clients of a project.
func (asm *AppStreamManager) BroadcastBranch(projectID, branch string) {
	asm.sendBoardPayload(projectID, appFrame(types.WSTypeProjectBranch, map[string]any{
		"branch": branch,
	}))
}

// shouldSkipFsEvent reports whether an fs_event for the path is dropped: an internal file, an atomic
// temporary, or a git-ignored path.
func shouldSkipFsEvent(repoRoot, path string) bool {
	if git.IsInternalFile(path) {
		return true
	}
	if fsutil.IsAtomicTemp(path) {
		return true
	}
	return git.IsGitIgnored(repoRoot, path)
}

// BroadcastFsEvent sends an fs_event to all clients of a project. Internal files and
// git-ignored paths are dropped to avoid unnecessary explorer refreshes.
func (asm *AppStreamManager) BroadcastFsEvent(projectID, repoRoot, op, path string) {
	if shouldSkipFsEvent(repoRoot, path) {
		return
	}
	asm.sendBoardPayload(projectID, appFrame(types.WSTypeFsEvent, map[string]any{
		"op":   op,
		"path": path,
	}))
}

// SetDiffCacheUpdate sets a callback to update the GitHandler's diff cache.
func (asm *AppStreamManager) SetDiffCacheUpdate(fn func(taskID string, taskDiff *git.TaskDiff)) {
	if asm.watcher != nil {
		asm.watcher.updateCache = fn
	}
}

// SetWorktreeBusy tells the watcher how to ask whether a task's worktree is being rewritten.
func (asm *AppStreamManager) SetWorktreeBusy(fn func(taskID string) bool) {
	if asm.watcher == nil {
		return
	}
	asm.watcher.mu.Lock()
	asm.watcher.busy = fn
	asm.watcher.mu.Unlock()
}

// BroadcastDiffStats broadcasts compact diff stats. Produces frames from live diffs,
// initial loads, or stored snapshots.
func (asm *AppStreamManager) BroadcastDiffStats(event DiffStatsEvent) {
	fields := diffStatsKeys(event)
	fields["task_id"] = event.TaskID
	fields["removed_files"] = filterInternalPathsFromList(event.RemovedFiles)
	fields["already_merged"] = event.AlreadyMerged
	asm.sendBoardPayload(event.ProjectID, appFrame(types.WSTypeTaskDiffStats, fields))
}

// DiffHash is the hash a task_diff_stats frame carries for one computed diff.
func DiffHash(d *git.TaskDiff) string {
	var hashInput strings.Builder
	hashInput.WriteString(d.Diff)
	hashInput.WriteString("\x00committed:" + d.CommittedHalf())
	for _, u := range d.Untracked {
		hashInput.WriteString(u.Path + strings.Join(u.Lines, "\n"))
	}
	if d.StagedHash != "" {
		hashInput.WriteString("\x00staged:" + d.StagedHash)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(hashInput.String())))
}

// BroadcastTaskUpdated broadcasts a task update. The payload is a types.Task, which is the shape the client
// reads.
func (asm *AppStreamManager) BroadcastTaskUpdated(projectID string, task *types.Task) {
	asm.sendBoardPayload(projectID, appFrame(types.WSTypeTaskUpdated, map[string]any{
		"task": TaskForBrowser(task),
	}))
	asm.BroadcastProjectCounts()
	// Done is the status the reading measures.
	if task != nil && task.Status == types.StatusDone {
		asm.broadcastStorageUsage()
		asm.broadcastProjectTaskSpace(projectID)
	}
}

// BroadcastTaskDeleted drops the task's replay buffer and broadcasts deletion.
func (asm *AppStreamManager) BroadcastTaskDeleted(projectID, taskID string) {
	// A deleted task's frames are never replayed, and deletion bypasses the lifecycle clear.
	asm.clearTaskBuffer(projectID + ":" + taskID)
	asm.forgetConversationRevision(projectID, taskID)
	asm.sendBoardPayload(projectID, appFrame(types.WSTypeTaskDeleted, map[string]any{
		"task_id": taskID,
	}))
	asm.BroadcastProjectCounts()
}

// BroadcastProjectPorts sends a project_ports event to all clients of a project.
func (asm *AppStreamManager) BroadcastProjectPorts(projectID string, ports []types.AssignedPort) {
	asm.sendBoardPayload(projectID, appFrame(types.WSTypeProjectPorts, map[string]any{
		"ports": ports,
	}))
}

// BroadcastExtensionChange tells every client to reload its extensions and refresh the UI injection slots.
func (asm *AppStreamManager) BroadcastExtensionChange() {
	frame := appFrame(types.WSTypeExtensionChange, nil)
	msg, _ := json.Marshal(frame)
	asm.BroadcastAll(msg, frameBucket(frame))
}

// -- Task replay buffer --

// bufferContentFrames are events that form a conversation row; others are current state values.
var bufferContentFrames = map[string]bool{
	string(types.WSTypeToken):         true,
	string(types.WSTypeReasoning):     true,
	string(types.WSTypeToolCall):      true,
	string(types.WSTypeToolProgress):  true,
	string(types.WSTypeToolOutput):    true,
	string(types.WSTypeToolResult):    true,
	string(types.WSTypeUserMessage):   true,
	string(types.WSTypeSummarization): true,
	string(types.WSTypeAdvisory):      true,
	string(types.WSTypeError):         true,
}

// trimTaskBufferToUndurable keeps only undurable events and the latest state values.
func (asm *AppStreamManager) trimTaskBufferToUndurable(taskKey string) {
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	buf, held := asm.taskBuffers[taskKey]
	if !held {
		return
	}

	settled := make(map[string]bool)
	newestState := map[string]int{}
	for i, f := range buf {
		if f.settlesToolID != "" {
			settled[f.settlesToolID] = true
		}
		if !bufferContentFrames[f.bucket] {
			newestState[f.bucket] = i
		}
	}
	kept := make([]taskFrame, 0, len(buf))
	loaded := 0
	for i, f := range buf {
		running := f.toolID != "" && !settled[f.toolID]
		latestState := !bufferContentFrames[f.bucket] && newestState[f.bucket] == i
		if !running && !latestState {
			continue
		}
		kept = append(kept, f)
		loaded += len(f.data)
	}
	if len(kept) == 0 {
		// Nothing is owed but the rows, so this key gives up its buffer.
		asm.dropTaskBufferLocked(taskKey)
		return
	}
	asm.taskBuffers[taskKey] = kept
	asm.taskBufLoad[taskKey] = loaded
}

// holdsTaskWithoutRowsLocked reports whether any live connection holds this task while declaring it has no
// rows, which is what stops a trim. The caller holds at least asm.mu.
func (asm *AppStreamManager) holdsTaskWithoutRowsLocked(taskKey string) bool {
	for _, client := range asm.clients {
		if _, ok := client.noRowsTask[taskKey]; ok {
			return true
		}
	}
	return false
}

// conversationEpoch names this process. A revision restarts at zero with it, so the epoch is what turns "a
// process that forgot" into one re-read rather than a stale screen.
var conversationEpoch = strconv.FormatInt(time.Now().UnixNano(), 36)

// ConversationRevision counts the durable conversation writes this task has had in this process, which a client
// compares against the read it applied. It is a count, not a version: it restarts with the process and is
// dropped when the task is deleted, and a client that cannot match its cursor re-reads.
func (asm *AppStreamManager) ConversationRevision(projectID, taskID string) uint64 {
	key := projectID + ":" + taskID
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	return asm.convRev[key]
}

// ConversationEpoch is the value that tells a client whether the revisions it holds came from this process.
func (asm *AppStreamManager) ConversationEpoch() string { return conversationEpoch }

// TaskDiffDigest is what this process last learned about a task's diff. ok=false means it never computed one,
// which is an unknown and not "nothing changed".
func (asm *AppStreamManager) TaskDiffDigest(taskID string) (hash string, staged int, ok bool) {
	if asm.watcher == nil {
		return "", 0, false
	}
	return asm.watcher.DiffDigest(taskID)
}

// DurableThrough tells the hub that everything the task has said up to now is a conversation row, so its
// buffer keeps only what no row answers. The executor calls it where a row lands, never at the frame that
// precedes the row: a `tool_result` frame arrives before its row is written. A path that removes rows calls it
// too.
func (asm *AppStreamManager) DurableThrough(projectID, taskID string) {
	key := projectID + ":" + taskID
	// The conversation moved whether or not the buffer is trimmed next.
	asm.taskBufMu.Lock()
	if asm.convRev == nil {
		asm.convRev = make(map[string]uint64)
	}
	asm.convRev[key]++
	asm.taskBufMu.Unlock()
	asm.mu.RLock()
	owed := asm.holdsTaskWithoutRowsLocked(key)
	asm.mu.RUnlock()
	if owed {
		return
	}
	asm.trimTaskBufferToUndurable(key)
}

func (asm *AppStreamManager) bufferTaskLocked(taskKey string, frame []byte, toolID, settlesToolID, bucket string) {
	// A frame over the per-frame bound is not buffered.
	if len(frame) > maxFrameBufferSize {
		return
	}

	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	if _, fresh := asm.taskBuffers[taskKey]; !fresh {
		asm.makeRoomForTaskBufferLocked()
		asm.taskBufOrder = append(asm.taskBufOrder, taskKey)
	}

	// The buffer owns its copy, because the send queue holds the same bytes for the sender.
	frameCopy := make([]byte, len(frame))
	copy(frameCopy, frame)
	buf := append(asm.taskBuffers[taskKey], taskFrame{data: frameCopy, toolID: toolID, settlesToolID: settlesToolID, bucket: bucket})

	loaded := asm.taskBufLoad[taskKey] + len(frameCopy)
	for len(buf) > asm.taskBufSize || (loaded > asm.taskBufBound && len(buf) > 1) {
		loaded -= len(buf[0].data)
		buf = buf[1:]
	}
	asm.taskBuffers[taskKey] = buf
	asm.taskBufLoad[taskKey] = loaded
}

// makeRoomForTaskBufferLocked evicts the oldest task buffer to make room for a new one.
func (asm *AppStreamManager) makeRoomForTaskBufferLocked() {
	if len(asm.taskBufOrder) == 0 || len(asm.taskBufOrder) < asm.taskBufKeys {
		return
	}
	oldest := asm.taskBufOrder[0]
	asm.taskBufOrder = asm.taskBufOrder[1:]
	logging.For(logging.Stream).Warnf("task replay buffers at their limit of %d, dropping the oldest (task=%s)", asm.taskBufKeys, oldest)
	delete(asm.taskBuffers, oldest)
	delete(asm.taskBufLoad, oldest)
}

func extractToolID(frame []byte) string {
	var parsed struct {
		Data jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal(frame, &parsed); err != nil {
		return ""
	}
	var data struct {
		ToolID string `json:"tool_id"`
	}
	if err := json.Unmarshal(parsed.Data, &data); err != nil {
		return ""
	}
	return data.ToolID
}

// foldToolCallFrames collapses the streaming deltas of one tool call into a single frame for a subscriber. A
// frame carrying the whole args supersedes what was collected, because args only grow, and a delta is
// appended to the whole held so far. A delta with no whole before it, which is what a trimmed buffer head
// leaves, stays a delta: there is nothing to join it to, and dropping it would hide the call.
func foldToolCallFrames(buf []taskFrame) []outboundFrame {
	out := make([]outboundFrame, 0, len(buf))
	heldAt := map[string]int{}
	for _, f := range buf {
		if f.toolID == "" {
			out = append(out, outboundFrame{data: f.data, bucket: f.bucket})
			continue
		}
		at, seen := heldAt[f.toolID]
		if !seen {
			heldAt[f.toolID] = len(out)
			out = append(out, outboundFrame{data: f.data, bucket: f.bucket})
			continue
		}
		out[at].data = foldToolCall(out[at].data, f.data)
	}
	return out
}

func foldToolCall(held, next []byte) []byte {
	var envelope map[string]any
	if err := json.Unmarshal(next, &envelope); err != nil {
		return next
	}
	data, _ := envelope["data"].(map[string]any)
	delta, isDelta := data["raw_args_delta"].(string)
	if !isDelta {
		return next
	}
	whole, ok := toolCallArgs(held)["raw_args"].(string)
	if !ok {
		return next
	}
	data["raw_args"] = whole + delta
	delete(data, "raw_args_delta")
	merged, err := json.Marshal(envelope)
	if err != nil {
		return next
	}
	return merged
}

// toolCallArgs reads the payload of a buffered task_event frame, or nil when it does not read as
// an object payload.
func toolCallArgs(frame []byte) map[string]any {
	var envelope struct {
		Data jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil || len(envelope.Data) == 0 {
		return nil
	}
	var data map[string]any
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return nil
	}
	return data
}

// taskBufferFrames returns a snapshot of the task's replay buffer.
func (asm *AppStreamManager) taskBufferFrames(taskKey string) []taskFrame {
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	buf := asm.taskBuffers[taskKey]
	frames := make([]taskFrame, len(buf))
	copy(frames, buf)
	return frames
}

// dropTaskBufferLocked retires one task's buffer and removes it from the eviction order, whose keys are
// always exactly the buffers held. The caller holds asm.taskBufMu.
func (asm *AppStreamManager) dropTaskBufferLocked(taskKey string) {
	delete(asm.taskBuffers, taskKey)
	delete(asm.taskBufLoad, taskKey)
	for i, key := range asm.taskBufOrder {
		if key == taskKey {
			asm.taskBufOrder = append(asm.taskBufOrder[:i], asm.taskBufOrder[i+1:]...)
			break
		}
	}
}

func (asm *AppStreamManager) clearTaskBuffer(taskKey string) {
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	asm.dropTaskBufferLocked(taskKey)
}

// forgetConversationRevision removes the conversation revision for a deleted task.
func (asm *AppStreamManager) forgetConversationRevision(projectID, taskID string) {
	key := projectID + ":" + taskID
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	delete(asm.convRev, key)
}

// ClearTaskBuffer removes the per-task ring buffer.
func (asm *AppStreamManager) ClearTaskBuffer(projectID, taskID string) {
	asm.clearTaskBuffer(projectID + ":" + taskID)
}

// computeAlreadyMerged reports whether the task's branch commits are already merged into the target branch.
// It runs one git merge-base in the project repository and needs no worktree.
func (asm *AppStreamManager) computeAlreadyMerged(projectID string, task types.Task) bool {
	targetBranch, ok := CheckAlreadyMerged(task)
	if !ok {
		return false
	}
	project, err := asm.store.GetProject(projectID)
	if err != nil || project.Path == "" {
		return false
	}
	return asm.worktreeMgr.IsMergedInto(project.Path, task.Branch, targetBranch)
}

// sendDoneTaskInitialDiff sends the immutable diff stats for a done task from a stored snapshot.
func (asm *AppStreamManager) sendDoneTaskInitialDiff(client *clientState, projectID string, task types.Task, sub AppStreamSubscription) {
	d, err := MaterializeDoneTaskDiff(asm.store, asm.worktreeMgr, projectID, &task)
	if err != nil || d == nil || !d.HasChanges {
		return
	}
	// The client holds stats for this exact task state: updated_at is unchanged, so the refs and the
	// immutable diff are identical.
	if known, ok := sub.KnownStats[task.ID]; ok && known != "" && known == task.UpdatedAt.Format(time.RFC3339) {
		return
	}
	var statsFields map[string]any
	if err := json.Unmarshal([]byte(d.StatsJSON), &statsFields); err != nil {
		return
	}
	// already_merged is not snapshotted: the target branch can advance without the diff changing, so it is
	// recomputed.
	statsFields["already_merged"] = asm.computeAlreadyMerged(projectID, task)
	frame := appFrame(types.WSTypeTaskDiffStats, map[string]any{"task_id": task.ID})
	maps.Copy(frame, statsFields)
	msg, _ := json.Marshal(frame)
	client.out.push(msg, frameBucket(frame))
}

// HandleStream is the HTTP handler for the /api/stream WebSocket endpoint.
func (asm *AppStreamManager) HandleStream(w http.ResponseWriter, r *http.Request) {
	asm.mu.RLock()
	live := len(asm.clients)
	asm.mu.RUnlock()
	if live >= asm.maxConns {
		// A connection over the limit is refused before the upgrade. This reads a count only: connections
		// arrive during the gap before the slot is taken at registration below, which is the authoritative
		// bound.
		logging.For(logging.Stream).Warnf("refusing a connection: %d already live (limit %d)", live, asm.maxConns)
		http.Error(w, "too many live stream connections", http.StatusServiceUnavailable)
		return
	}

	conn, ok := httputil.AcceptWS(w, r, "app stream")
	if !ok {
		return
	}

	client := newClientState(conn, asm)

	asm.mu.Lock()
	// Counting and joining the map are one decision, so two handshakes that each read a free
	// slot cannot both take one.
	pastCap := len(asm.clients) >= asm.maxConns
	if !pastCap {
		asm.clients[conn] = client
	}
	total := len(asm.clients)
	asm.mu.Unlock()

	if pastCap {
		// The upgrade already happened, so the refusal is a close with a code that says retry.
		logging.For(logging.Stream).Warnf("refusing a connection after its upgrade: %d already live (limit %d)", total, asm.maxConns)
		_ = conn.Close(websocket.StatusTryAgainLater, "too many live stream connections")
		return
	}

	defer func() {
		asm.mu.Lock()
		delete(asm.clients, conn)
		asm.mu.Unlock()
		// The socket is going away whatever the close frame costs, and a peer that already stopped reading
		// cannot be asked to acknowledge it.
		_ = conn.Close(websocket.StatusNormalClosure, "closed")

		for projectID := range client.projectSub {
			asm.releaseProjectWatchers(projectID)
		}
		if frames, _ := client.traffic.totals(); frames > 0 {
			logging.For(logging.Stream).Debugf("connection closed: %s", client.traffic.report())
		}
	}()

	logging.For(logging.Stream).Infof("connection accepted (total: %d)", total)

	// A failed ping cancels the read context, which unblocks the Read loop below. The ping takes the write
	// lock because the sender goroutine writes this socket too.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Only this endpoint's client measures silence from onmessage, so only it gets the app frame.
	httputil.Keepalive(ctx, conn, &client.writeMu, cancel, httputil.WithAppFrame())
	go asm.runSender(ctx, client)

	// A new connection missed every push since the server booted. The open connections already hold those
	// values, so these two frames go to this connection alone: the task counts, and the reading the Done
	// column shows.
	for _, frame := range []*outboundFrame{asm.projectCountsFrame(), asm.storageUsageFrame()} {
		if frame != nil {
			client.out.push(frame.data, frame.bucket)
		}
	}

	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			break
		}

		var input AppStreamMessage
		if err := json.Unmarshal(msg, &input); err != nil {
			continue
		}

		switch input.Type {
		case "subscribe_project":
			var sub AppStreamSubscription
			if err := json.Unmarshal(input.Data, &sub); err == nil && sub.ProjectID != "" {
				if asm.subscribeProject(conn, sub.ProjectID) {
					logging.For(logging.Stream).With(logging.ProjectID, sub.ProjectID).Info("subscribed")
					// The pass is queued, because it must not block the read loop.
					asm.queueInitialProjectData(ctx, client, sub)
				}
			}

		case "unsubscribe_project":
			var sub AppStreamSubscription
			if err := json.Unmarshal(input.Data, &sub); err == nil && sub.ProjectID != "" {
				asm.unsubscribeProject(conn, sub.ProjectID)
				logging.For(logging.Stream).With(logging.ProjectID, sub.ProjectID).Info("unsubscribed")
			}

		case "subscribe_task":
			var sub AppStreamSubscription
			if err := json.Unmarshal(input.Data, &sub); err == nil && sub.ProjectID != "" && sub.TaskID != "" {
				if asm.subscribeTask(conn, sub.ProjectID, sub.TaskID, sub.NoRows) {
					logging.For(logging.Stream).With(logging.TaskID, sub.TaskID).With(logging.ProjectID, sub.ProjectID).
						Info("subscribed")
				}
			}

		case "unsubscribe_task":
			var sub AppStreamSubscription
			if err := json.Unmarshal(input.Data, &sub); err == nil && sub.ProjectID != "" && sub.TaskID != "" {
				asm.unsubscribeTask(conn, sub.ProjectID, sub.TaskID)
				logging.For(logging.Stream).With(logging.TaskID, sub.TaskID).With(logging.ProjectID, sub.ProjectID).
					Info("unsubscribed")
			}

		}
	}
}

// queueInitialProjectData asks for a project's initial data. One worker per connection takes the pending
// projects in arrival order, and a project already pending is not queued twice: a second pass would re-read
// the diffs and re-watch the worktrees the first pass already covers, and two passes writing at once would
// interleave their frames.
func (asm *AppStreamManager) queueInitialProjectData(ctx context.Context, client *clientState, sub AppStreamSubscription) {
	client.initMu.Lock()
	if _, pending := client.initPending[sub.ProjectID]; !pending {
		client.initOrder = append(client.initOrder, sub.ProjectID)
	}
	// The newest frame decides what the client still needs, so its known_stats wins.
	client.initPending[sub.ProjectID] = sub
	startWorker := !client.initRunning
	client.initRunning = true
	client.initMu.Unlock()

	if startWorker {
		go asm.initialProjectWorker(ctx, client)
	}
}

// initialProjectWorker runs the connection's queued initial-data passes, one at a time. It ends
// with the read loop's context, which is cancelled when the connection goes away.
func (asm *AppStreamManager) initialProjectWorker(ctx context.Context, client *clientState) {
	for {
		client.initMu.Lock()
		if len(client.initOrder) == 0 {
			client.initRunning = false
			client.initMu.Unlock()
			return
		}
		projectID := client.initOrder[0]
		client.initOrder = client.initOrder[1:]
		sub, pending := client.initPending[projectID]
		delete(client.initPending, projectID)
		client.initMu.Unlock()

		// A project the connection left while its pass waited is skipped: the frames would answer a
		// subscription that no longer exists.
		asm.mu.RLock()
		_, held := client.projectSub[projectID]
		asm.mu.RUnlock()

		if pending && held {
			asm.sendInitialProjectData(ctx, client, sub)
		}
	}
}

func (asm *AppStreamManager) sendInitialProjectData(ctx context.Context, client *clientState, sub AppStreamSubscription) {
	projectID := sub.ProjectID
	// The Done column's task line. This connection has missed every push for the board it just opened,
	// and the figure it is given may be the one the previous reading held; the walk that replaces it
	// pushes again. It is sent whether or not the diff burst below has anything to read.
	if frame := asm.projectTaskSpaceFrame(projectID); frame != nil {
		client.out.push(frame.data, frame.bucket)
	}

	if asm.store == nil || asm.worktreeMgr == nil {
		return
	}

	tasks, err := asm.store.GetTasksByProject(projectID)
	if err != nil {
		return
	}
	for _, task := range tasks {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if task.Status == types.StatusDone {
			// A done task is never watched and never reaches the worktree watcher's git baseline
			// resolution: its canonical diff (pinned BaseCommit..BranchTip) is immutable, so the stored
			// snapshot is the source of truth. A task that leaves Done is watched again.
			asm.sendDoneTaskInitialDiff(client, projectID, task, sub)
			continue
		}
		baseRef := asm.worktreeMgr.TaskDiffBaseline(&task)
		if task.Status == types.StatusInProgress || task.Status == types.StatusReview || task.Branch != "" {
			asm.WatchWorktree(task.ID, projectID)
		}
		if diffResult, err := asm.worktreeMgr.GetTaskDiff(task.ID, baseRef, ""); err == nil && diffResult.HasChanges() {
			event := BuildDiffStatsEvent(projectID, task.ID, diffResult)
			event.AlreadyMerged = asm.computeAlreadyMerged(projectID, task)
			fields := diffStatsKeys(event)
			fields["task_id"] = task.ID
			fields["already_merged"] = event.AlreadyMerged
			statsFrame := appFrame(types.WSTypeTaskDiffStats, fields)
			statsMsg, _ := json.Marshal(statsFrame)
			client.out.push(statsMsg, frameBucket(statsFrame))
			// No per-file task_diff manifest frame is sent: no component reads it, and the task detail view
			// fetches its data from the REST diff endpoint.
		}
	}

	branch, _ := asm.worktreeMgr.GitRunInProjectOutput(projectID, "rev-parse", "--abbrev-ref", "HEAD")
	branch = strings.TrimSpace(branch)
	if branch != "" {
		frame := appFrame(types.WSTypeProjectBranch, map[string]any{
			"branch": branch,
		})
		msg, _ := json.Marshal(frame)
		client.out.push(msg, frameBucket(frame))
	}
}
