package stream

// The subscription index: which connection holds which project or task, and the fan-out that reads it.
// A subscription is what a watcher is owed — releasing the last one for a project stops its watcher — so
// every add here pairs with the drop in unsubscribe*.

import (
	"github.com/coder/websocket"

	"mike/pkg/logging"
)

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
	project, err := asm.store.Project(projectID)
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
	if netFrame := asm.latestSandboxNetworkStatsFrame(projectID, taskID); netFrame != nil {
		buf = append(buf, *netFrame)
	}
	if refused := client.out.pushReplay(buf); refused > 0 {
		logging.For(logging.Stream).With(logging.TaskID, taskID).With(logging.ProjectID, projectID).
			Warnf("replay trimmed to the connection's budget: %d frame(s) not sent", refused)
	}
	return true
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
