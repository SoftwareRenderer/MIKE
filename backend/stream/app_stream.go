// Package stream owns the WebSocket side of the app: the per-connection hub, per-task event
// channels, and the outbound frames (task events, diff stats, build progress) the browser
// renders. A turn's output goes here, never to an HTTP response.
package stream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"maps"
	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/keylock"
	"mike/pkg/logging"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// defaultBufferSize and defaultBufferBytes bound the task replay buffer and the connection send queue.
	// A frame count is the secondary bound, because a frame can reach maxFrameBufferSize.
	defaultBufferSize  = 5000
	defaultBufferBytes = 16 << 20

	// DefaultTaskBufferKeys is the maximum number of concurrent task replay buffers.
	DefaultTaskBufferKeys = 64

	// DefaultMaxConnections bounds live /api/stream sockets.
	DefaultMaxConnections = 256

	// defaultMaxTaskSubs and defaultMaxProjectSubs bound the subscriptions one connection holds.
	defaultMaxTaskSubs    = 1024
	defaultMaxProjectSubs = 256
)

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
	// sandboxNetProvider supplies the latest known sandbox network stats for a task.
	sandboxNetProvider func(projectID, taskID string) *types.SandboxNetworkStats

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
		taskBufSize:    defaultBufferSize,
		taskBufBound:   defaultBufferBytes,
		taskBufKeys:    DefaultTaskBufferKeys,
		queueFrames:    defaultBufferSize,
		queueBytes:     defaultBufferBytes,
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

// latestSandboxNetworkStatsFrame returns the task_event frame carrying the provider's latest known
// sandbox network stats for the task, or nil when there is none to send.
func (asm *AppStreamManager) latestSandboxNetworkStatsFrame(projectID, taskID string) *outboundFrame {
	asm.mu.RLock()
	provider := asm.sandboxNetProvider
	asm.mu.RUnlock()
	if provider == nil {
		return nil
	}
	stats := provider(projectID, taskID)
	if stats == nil {
		return nil
	}
	event := types.StreamEvent{Type: types.WSTypeSandboxNetStats, Data: stats}
	frame := TaskEventPayload(taskID, event)
	msg, err := json.Marshal(frame)
	if err != nil {
		return nil
	}
	return &outboundFrame{data: msg, bucket: string(event.Type)}
}

// SetSandboxNetworkStatsProvider registers the source of the latest known sandbox network stats.
func (asm *AppStreamManager) SetSandboxNetworkStatsProvider(fn func(projectID, taskID string) *types.SandboxNetworkStats) {
	asm.mu.Lock()
	asm.sandboxNetProvider = fn
	asm.mu.Unlock()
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
	counts := asm.store.AllProjectCounts()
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

// TaskDiffDigest is what this process last learned about a task's diff. ok=false means it never computed one,
// which is an unknown and not "nothing changed".
func (asm *AppStreamManager) TaskDiffDigest(taskID string) (hash string, staged int, ok bool) {
	if asm.watcher == nil {
		return "", 0, false
	}
	return asm.watcher.DiffDigest(taskID)
}

// computeAlreadyMerged reports whether the task's branch commits are already merged into the target branch.
// It runs one git merge-base in the project repository and needs no worktree.
func (asm *AppStreamManager) computeAlreadyMerged(projectID string, task types.Task) bool {
	targetBranch, ok := CheckAlreadyMerged(task)
	if !ok {
		return false
	}
	project, err := asm.store.Project(projectID)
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

	tasks, err := asm.store.TasksByProject(projectID)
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
		if diffResult, err := asm.worktreeMgr.Diff(task.ID, baseRef, ""); err == nil && diffResult.HasChanges() {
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
