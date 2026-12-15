// Package term implements interactive terminals: a podman exec (or a host shell for the
// rare unsandboxed project) on a host-side PTY, piped to the browser over a WebSocket.
// Terminals bypass the sandbox bridge, and the endpoint checks Origin as well as the
// session cookie, because it hands out a shell.
package term

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"mike/backend/agent"
	"mike/backend/config"
	"mike/backend/httputil"
	"mike/backend/sandbox"
	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/logging"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

const (
	// terminalBufferSize is the max number of output frames to keep when no clients are connected.
	terminalBufferSize = 4096

	// DefaultMaxConnections bounds live terminal sockets across every session. Sessions are per
	// task or project and reused, so connections are what a client can multiply: each one costs a
	// read loop and a pinger.
	DefaultMaxConnections = 64
)

// connSize tracks the terminal dimensions reported by a connected client.
type connSize struct {
	rows uint16
	cols uint16
}

// taskTerminal holds a persistent PTY session for a single task.
type taskTerminal struct {
	cmd       *exec.Cmd
	ptmx      *os.File
	shell     *sandbox.ShellProcess // non-nil when running in sandbox
	mu        sync.Mutex
	conns     map[*websocket.Conn]bool
	connSizes map[*websocket.Conn]connSize // per-client terminal dimensions
	buf       [][]byte
	onExit    func() // called when shell process exits, to remove session from manager
	// closed says the shell is gone. The connection maps stay valid either way.
	closed bool
}

// attach registers a connection and returns what the shell has already printed. It reports false for a
// closing session: the manager can still hand one out until its PTY is killed, and a client registered
// with it would hear nothing at all.
func (t *taskTerminal) attach(conn *websocket.Conn) (live bool, backlog [][]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false, nil
	}
	t.conns[conn] = true
	backlog = make([][]byte, len(t.buf))
	copy(backlog, t.buf)
	return true, backlog
}

// defaultRows and defaultCols are the fallback PTY size when no client has reported dimensions.
const (
	defaultRows = 40
	defaultCols = 120
)

// minSize returns the smallest rows and cols across connected clients, or the defaults when none has
// reported any. The PTY is sized so it fits inside every client's viewport.
func (t *taskTerminal) minSize() (rows, cols uint16) {
	minRows, minCols := uint16(0), uint16(0)
	for _, sz := range t.connSizes {
		if sz.rows == 0 || sz.cols == 0 {
			continue
		}
		if minRows == 0 || sz.rows < minRows {
			minRows = sz.rows
		}
		if minCols == 0 || sz.cols < minCols {
			minCols = sz.cols
		}
	}
	if minRows == 0 {
		minRows = defaultRows
	}
	if minCols == 0 {
		minCols = defaultCols
	}
	return minRows, minCols
}

// clampDim bounds a client-reported dimension to 1..1000, so a malformed value cannot wrap through
// uint16.
func clampDim(v int) uint16 {
	return uint16(min(max(v, 1), 1000))
}

// applySize sets the PTY to the given rows and cols when they differ from its current size. The lock is
// held across the ioctls: close() drops the PTY under it, and an ioctl on a file another goroutine is
// closing races os.File.Fd against os.File.Close.
func (t *taskTerminal) applySize(rows, cols uint16) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return // the PTY is already gone
	}
	curRows, curCols, err := pty.Getsize(t.ptmx)
	if err != nil {
		logging.For(logging.Terminal).Warnf("terminal getsz error: %v", err)
		return
	}
	if uint16(curRows) == rows && uint16(curCols) == cols {
		return
	}
	if err := pty.Setsize(t.ptmx, &pty.Winsize{Rows: rows, Cols: cols}); err != nil {
		logging.For(logging.Terminal).Warnf("terminal resize error: %v", err)
	}
}

// hostShellEnv is the environment of a host terminal — the one terminal outside a container, for a
// project with sandboxing disabled. DANGER_ZONE=1 also means "this is the operator's own shell", so that
// shell gets the operator's environment, credentials included. Without the flag it gets SafeAgentEnv,
// because a project row is not a grant of MIKE_ENCRYPTION_KEY to a shell.
func hostShellEnv(dz sandbox.DangerZone) []string {
	if dz.Allows() {
		return append(os.Environ(), "TERM=xterm-256color")
	}
	return agent.SafeAgentEnv("TERM=xterm-256color")
}

// handleResize records a client's size and applies the smallest rows and cols across all connected
// clients, so a narrow device decides the PTY size.
func (t *taskTerminal) handleResize(conn *websocket.Conn, rows, cols uint16) {
	t.mu.Lock()
	t.connSizes[conn] = connSize{rows: rows, cols: cols}
	r, c := t.minSize()
	t.mu.Unlock()
	t.applySize(r, c)
}

// removeConnSize drops a client's size and re-applies the smallest among the remaining clients.
func (t *taskTerminal) removeConnSize(conn *websocket.Conn) {
	t.mu.Lock()
	delete(t.conns, conn)
	delete(t.connSizes, conn)
	rows, cols := t.minSize()
	t.mu.Unlock()
	t.applySize(rows, cols)
}

// sandboxOps exists so tests can mock the sandbox without depending on gVisor.
type sandboxOps interface {
	IsAvailable() bool
	EnsureImageForProject(project *types.Project, onProgress func(types.SandboxImageStatus)) (string, error)
	StartShell(taskID, worktreePath string, project *types.Project, opts sandbox.SandboxOpts) (*sandbox.ShellProcess, []types.AssignedPort, error)
	Stop(taskID string) error
	GetContainerPorts(taskID string) ([]types.AssignedPort, error)
}

// TerminalManager manages per-task persistent terminal sessions.
type TerminalManager struct {
	mu       sync.RWMutex
	sessions map[string]*taskTerminal
	// maxConns bounds live terminal sockets over every session. It is a field so a test can shrink it
	// rather than open hundreds of sockets, and no environment variable reaches it.
	maxConns               int
	store                  *store.Store
	cfgStore               *config.ConfigStore
	sandboxMgr             sandboxOps
	dangerZone             sandbox.DangerZone
	agentRegistry          *agent.AgentRegistry
	onPortsAssigned        func(taskID, projectID string, ports []types.AssignedPort) // callback when task ports are assigned
	onProjectPortsAssigned func(projectID string, ports []types.AssignedPort)         // callback when project-level terminal ports are assigned
}

// NewTerminalManager returns a manager holding no sessions and the default connection cap.
func NewTerminalManager(store *store.Store, cfgStore *config.ConfigStore, sandboxMgr sandboxOps, agentRegistry *agent.AgentRegistry, dangerZone sandbox.DangerZone) *TerminalManager {
	return &TerminalManager{
		sessions:      make(map[string]*taskTerminal),
		maxConns:      DefaultMaxConnections,
		store:         store,
		cfgStore:      cfgStore,
		sandboxMgr:    sandboxMgr,
		dangerZone:    dangerZone,
		agentRegistry: agentRegistry,
	}
}

// SetAgentRegistry sets the agent registry after creation, because the registry is built after the
// terminal manager.
func (tm *TerminalManager) SetAgentRegistry(ar *agent.AgentRegistry) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.agentRegistry = ar
}

// shellSandboxOpts is what a sandboxed shell's container is created with, kept in step with the task
// container's own options. A dependency directory granted to an LSP extension is not in it: a shell sees
// the host only through the project's Sandbox Configuration mounts, like every other container here.
func (tm *TerminalManager) shellSandboxOpts(image string, proj *types.Project, agentSandbox *types.AgentSandbox) sandbox.SandboxOpts {
	opts := sandbox.ProjectOpts(proj)
	opts.BaseImage = image
	opts.AgentSandbox = agentSandbox
	return opts
}

// agentGrantForShell is the agent sandbox a shell is given. A project-level terminal has no task, so it
// gets no folders.
func (tm *TerminalManager) agentGrantForShell(projectID, taskID string) *types.AgentSandbox {
	if tm.agentRegistry == nil || sandbox.IsProjectKey(taskID) {
		return nil
	}
	task, err := tm.store.GetTask(projectID, taskID)
	if err != nil {
		return nil
	}
	return tm.agentRegistry.AgentSandboxForURL(task.LlamaServerURL)
}

// SetOnPortsAssigned sets a callback invoked when sandbox ports are assigned during terminal shell creation.
func (tm *TerminalManager) SetOnPortsAssigned(fn func(taskID, projectID string, ports []types.AssignedPort)) {
	tm.onPortsAssigned = fn
}

// SetOnProjectPortsAssigned sets a callback invoked when project-level terminal ports are assigned.
func (tm *TerminalManager) SetOnProjectPortsAssigned(fn func(projectID string, ports []types.AssignedPort)) {
	tm.onProjectPortsAssigned = fn
}

// termStatusMessage encodes status text for the terminal's WebSocket channel with CR-LF line breaks, and
// terminates it. This channel is not a PTY, so nothing applies the ONLCR the shell's own bytes get, and
// xterm.js reads a lone LF as "down one row, same column".
func termStatusMessage(data string) []byte {
	msg, _ := json.Marshal(types.TerminalMessage{Type: "status", Data: statusLines(data)})
	return msg
}

// statusLines puts status text on whole rows. A lone CR is left as written: podman uses one to rewrite its
// own progress line in place.
func statusLines(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
	if !strings.HasSuffix(s, "\r\n") {
		s += "\r\n"
	}
	return s
}

// termClosedMessage tells a client its shell is gone.
func termClosedMessage() []byte {
	msg, _ := json.Marshal(types.TerminalMessage{Type: "closed"})
	return msg
}

// imageStatusLabel names what an image-preparation event is doing, for the terminal's text channel, or
// reports false when the event carries nothing the reader needs, such as the completion marker or a
// failure the caller reports itself.
func imageStatusLabel(status types.SandboxImageStatus) (string, bool) {
	switch status.Phase {
	case types.SandboxImagePhaseBuilding:
		if status.Line != "" {
			return status.Line, true
		}
		return "Building sandbox image " + status.Image + "...", true
	case types.SandboxImagePhasePulling:
		if status.Line != "" {
			return status.Line, true
		}
		return "Pulling " + status.Image + "...", true
	}
	return "", false
}

// GetProjectPorts returns the assigned ports for a project-level terminal, if active.
// Queries podman on demand for live port mappings.
func (tm *TerminalManager) GetProjectPorts(projectID string) []types.AssignedPort {
	if tm.sandboxMgr == nil {
		return nil
	}
	ports, _ := tm.sandboxMgr.GetContainerPorts(sandbox.ProjectKey(projectID))
	return ports
}

// getOrCreate returns an existing session or creates a new one for the task.
func (tm *TerminalManager) getOrCreate(sessionKey string, taskID string, worktreePath string, projectID string) (*taskTerminal, error) {
	tm.mu.RLock()
	session, ok := tm.sessions[sessionKey]
	tm.mu.RUnlock()
	if ok {
		return session, nil
	}

	tm.mu.Lock()
	defer tm.mu.Unlock()

	if session, ok = tm.sessions[sessionKey]; ok {
		return session, nil
	}

	sandboxEnabled := false
	var proj *types.Project
	if projectID != "" {
		var err error
		proj, err = tm.store.GetProject(projectID)
		if err != nil {
			return nil, fmt.Errorf("get project for sandbox check: %w", err)
		}
		sandboxEnabled = proj.SandboxEnabled
	}

	var sess *taskTerminal
	if sandboxEnabled {
		// A sandboxed project has no host fallback.
		if tm.sandboxMgr == nil {
			return nil, fmt.Errorf("sandbox manager not configured")
		}
		if !tm.sandboxMgr.IsAvailable() {
			return nil, fmt.Errorf("gVisor (runsc) is not installed — sandbox cannot be used")
		}
		// The image must exist before a container runs from it. It is asked for again here rather than
		// passed down: this is the function that creates the container, so it cannot depend on its caller
		// having prepared the image. This session has no stream to report progress on.
		imageToUse, imgErr := tm.sandboxMgr.EnsureImageForProject(proj, nil)
		if imgErr != nil {
			return nil, fmt.Errorf("sandbox not available: %w", imgErr)
		}
		agentSandbox := tm.agentGrantForShell(projectID, taskID)
		// The container is created on demand: a terminal may be opened before the task starts.
		// Only .git/ is mounted for a task-level container, never for a project-level terminal.
		shellProject := proj
		if sandbox.IsProjectKey(taskID) {
			shellProject = &types.Project{ID: proj.ID, Name: proj.Name}
		}
		shell, assignedPorts, err := tm.sandboxMgr.StartShell(taskID, worktreePath, shellProject, tm.shellSandboxOpts(imageToUse, proj, agentSandbox))
		if err != nil {
			logging.For(logging.Terminal).Warnf("%s sandbox shell start failed: %v", sessionKey, err)
			return nil, fmt.Errorf("sandbox not available: %w", err)
		}
		if len(assignedPorts) > 0 {
			if !sandbox.IsProjectKey(taskID) && tm.onPortsAssigned != nil {
				tm.onPortsAssigned(taskID, projectID, assignedPorts)
			} else if sandbox.IsProjectKey(taskID) && tm.onProjectPortsAssigned != nil {
				tm.onProjectPortsAssigned(projectID, assignedPorts)
			}
		}
		sess = &taskTerminal{
			cmd:       shell.Cmd,
			ptmx:      shell.Ptmx,
			shell:     shell,
			conns:     make(map[*websocket.Conn]bool),
			connSizes: make(map[*websocket.Conn]connSize),
		}
		logging.For(logging.Terminal).Infof("%s started sandbox shell with image %s", sessionKey, imageToUse)
	}

	if sess == nil {
		// Direct shell (sandbox not enabled for this project): the project row is the operator's
		// own decision, made where a project is created or switched, so it is not re-checked here.
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}

		cmd := exec.Command(shell)
		cmd.Dir = worktreePath
		cmd.Env = hostShellEnv(tm.dangerZone)

		ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
		if err != nil {
			return nil, err
		}

		sess = &taskTerminal{
			cmd:       cmd,
			ptmx:      ptmx,
			conns:     make(map[*websocket.Conn]bool),
			connSizes: make(map[*websocket.Conn]connSize),
		}
	}

	sess.onExit = func() {
		tm.mu.Lock()
		delete(tm.sessions, sessionKey)
		tm.mu.Unlock()
		logging.For(logging.Terminal).Infof("removed session %s after shell exit", sessionKey)
		// A project-level sandbox terminal stops its container when the shell exits. A task-level
		// container is managed by the task executor lifecycle.
		if sandbox.IsProjectKey(sessionKey) && sandboxEnabled && tm.sandboxMgr != nil {
			tm.sandboxMgr.Stop(sessionKey)
		}
	}
	tm.sessions[sessionKey] = sess
	go sess.readLoop()

	return sess, nil
}

// RemoveSession kills the PTY for a task; the task deletion path calls it.
func (tm *TerminalManager) RemoveSession(taskID string) {
	tm.mu.Lock()
	session, ok := tm.sessions[taskID]
	delete(tm.sessions, taskID)
	tm.mu.Unlock()
	if ok {
		session.close()
		logging.For(logging.Terminal).Infof("terminal: removed session for task %s", taskID)
	}
}

// HasSession reports whether a terminal session is registered for this task or project key. A session with
// no connected client still counts.
func (tm *TerminalManager) HasSession(key string) bool {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	_, ok := tm.sessions[key]
	return ok
}

// liveConns counts the sockets attached to any session, the count the admission cap is measured
// against. It takes tm.mu and then a session's own lock, the only nesting of the two.
func (tm *TerminalManager) liveConns() int {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	conns := 0
	for _, session := range tm.sessions {
		session.mu.Lock()
		conns += len(session.conns)
		session.mu.Unlock()
	}
	return conns
}

// Close terminates every live terminal session. Each holds a PTY and a child shell that would otherwise
// outlive shutdown, and Server.Shutdown calls it before sandbox cleanup so the kill lands while the
// container can still receive it. Detach under the lock and close outside it: close waits on the read
// loop, which calls back into RemoveSession and takes this same lock.
func (tm *TerminalManager) Close() {
	tm.mu.Lock()
	sessions := make([]*taskTerminal, 0, len(tm.sessions))
	for key, session := range tm.sessions {
		sessions = append(sessions, session)
		delete(tm.sessions, key)
	}
	tm.mu.Unlock()

	for _, session := range sessions {
		session.close()
	}
	if len(sessions) > 0 {
		logging.For(logging.Terminal).Infof("terminal: closed %d session(s) on shutdown", len(sessions))
	}
}

// RemoveProjectSessions closes every terminal session of every task in a project, plus the project-level
// one. The caller of a sandbox settings change calls it. Container cleanup is the caller's, in
// StopProjectContainers, so containers stop even when no terminal session is live.
func (tm *TerminalManager) RemoveProjectSessions(projectID string) {
	tasks, _ := tm.store.GetTasksByProject(projectID)
	for _, task := range tasks {
		tm.RemoveSession(task.ID)
	}
	tm.RemoveSession(sandbox.ProjectKey(projectID))
}

// readLoop reads from the PTY, buffers every output frame, and broadcasts to connected clients. When the
// shell process exits it sends a "closed" message to every client and cleans up.
func (t *taskTerminal) readLoop() {
	buf := make([]byte, 32768)
	for {
		n, err := t.ptmx.Read(buf)
		if err != nil {
			// The shell process exited.
			closedMsg := termClosedMessage()
			t.mu.Lock()
			conns := make([]*websocket.Conn, 0, len(t.conns))
			for c := range t.conns {
				conns = append(conns, c)
			}
			t.closed = true
			t.mu.Unlock()

			ctx := context.Background()
			for _, c := range conns {
				_ = httputil.WriteText(ctx, c, closedMsg, httputil.WriteTimeout)
				// A close frame that cannot be written is the peer already being gone, which is the
				// state this loop is announcing.
				_ = c.Close(websocket.StatusNormalClosure, "shell exited")
			}
			logging.For(logging.Terminal).Infof("shell exited, notified %d client(s)", len(conns))
			if t.onExit != nil {
				t.onExit()
			}
			return
		}
		data := types.TerminalMessage{Type: "output", Data: string(buf[:n])}
		encoded, _ := json.Marshal(data)

		t.mu.Lock()
		t.buf = append(t.buf, encoded)
		if len(t.buf) > terminalBufferSize {
			t.buf = t.buf[len(t.buf)-terminalBufferSize:]
		}
		conns := make([]*websocket.Conn, 0, len(t.conns))
		for c := range t.conns {
			conns = append(conns, c)
		}
		t.mu.Unlock()

		if len(conns) > 0 {
			ctx := context.Background()
			for _, c := range conns {
				if err := httputil.WriteText(ctx, c, encoded, httputil.WriteTimeout); err != nil {
					// The write deadline closed that connection. Retire it: this loop is the only
					// thing draining the PTY.
					t.removeConnSize(c)
				}
			}
		}
	}
}

// close kills the PTY and releases the session's clients.
func (t *taskTerminal) close() {
	t.mu.Lock()
	for c := range t.conns {
		_ = c.Close(websocket.StatusNormalClosure, "closed")
	}
	// Dropping the clients here keeps the read loop's own exit path from announcing connections that
	// are already hung up.
	clear(t.conns)
	clear(t.connSizes)
	t.closed = true
	// The fd goes away under the lock that guards the resize ioctls, so a client leaving at this
	// moment cannot size a PTY that is gone. The sandbox path closes it again through shell.Close,
	// which an os.File answers as already closed.
	if t.ptmx != nil {
		_ = t.ptmx.Close()
	}
	t.mu.Unlock()

	if t.shell != nil {
		_ = t.shell.Close()
	} else if t.cmd != nil && t.cmd.Process != nil {
		// The host shell is this process's own child, so a kill that fails leaves a shell alive on
		// the operator's machine. The leftover is reported by name, as the sandbox path reports its own.
		if err := t.cmd.Process.Kill(); err != nil {
			logging.For(logging.Terminal).Warnf("host shell pid %d survived the session close: %v", t.cmd.Process.Pid, err)
		}
		if err := t.cmd.Wait(); err != nil && t.cmd.ProcessState == nil {
			logging.For(logging.Terminal).Warnf("host shell pid %d was never reaped: %v", t.cmd.Process.Pid, err)
		}
	}
}

// HandleTerminal handles WebSocket connections for a task terminal.
func (tm *TerminalManager) HandleTerminal(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")

	cfg, err := tm.cfgStore.GetConfig()
	if err != nil {
		httputil.JSONError(w, http.StatusInternalServerError, "failed to get config")
		return
	}
	worktreesDir := cfg.WorkspaceDir

	// The worktree path comes from the task record.
	task, err := tm.store.GetTask(projectID, taskID)
	if err != nil {
		httputil.Fail(w, err, "get task", "task not found")
		return
	}
	if task.ProjectID != projectID {
		httputil.JSONError(w, http.StatusNotFound, "task not found")
		return
	}
	worktreePath := filepath.Join(worktreesDir, task.ProjectID, taskID)

	tm.handleTerminalWSWithSetup(w, r, taskID, taskID, worktreePath, projectID)
}

// HandleProjectTerminal handles WebSocket connections for a project-level terminal.
func (tm *TerminalManager) HandleProjectTerminal(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")

	project, ok := httputil.ResolveProjectID(w, tm.store, projectID)
	if !ok {
		return
	}

	sessionKey := sandbox.ProjectKey(projectID)
	tm.handleTerminalWSWithSetup(w, r, sessionKey, sessionKey, project.Path, projectID)
}

// handleTerminalWSWithSetup upgrades the WebSocket before it creates the terminal session, so status
// messages such as an image pull reach the browser before the shell is ready.
func (tm *TerminalManager) handleTerminalWSWithSetup(w http.ResponseWriter, r *http.Request, sessionKey, taskID, worktreePath, projectID string) {
	if live := tm.liveConns(); live >= tm.maxConns {
		// The refusal is answered before the upgrade, so the browser sees a refusal rather than a shell
		// that never prints.
		logging.For(logging.Terminal).Warnf("refusing a terminal connection: %d already live (limit %d)", live, tm.maxConns)
		http.Error(w, "too many live terminal connections", http.StatusServiceUnavailable)
		return
	}

	// Origin checking lives in httputil.AcceptWS: the second lock on an endpoint that hands out a
	// shell.
	conn, ok := httputil.AcceptWS(w, r, "terminal")
	if !ok {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "closed")

	ctx := context.Background()

	write := func(frame []byte) error {
		return httputil.WriteText(ctx, conn, frame, httputil.WriteTimeout)
	}

	// This is the terminal's own progress channel. The image is prepared before the shell starts, so its
	// output is what the reader sees while the terminal is still blank.
	var sandboxProject *types.Project
	if projectID != "" {
		if proj, err := tm.store.GetProject(projectID); err == nil && proj.SandboxEnabled {
			sandboxProject = proj
		}
	}
	sandboxEnabled := sandboxProject != nil
	if sandboxEnabled && tm.sandboxMgr != nil {
		_, imgErr := tm.sandboxMgr.EnsureImageForProject(sandboxProject, func(status types.SandboxImageStatus) {
			if line, ok := imageStatusLabel(status); ok {
				write(termStatusMessage(line))
			}
		})
		if imgErr != nil {
			write(termStatusMessage("Failed to prepare sandbox image: " + imgErr.Error()))
			write(termClosedMessage())
			return
		}
	}

	// Creating the container can take several seconds, so the start is announced first.
	if sandboxEnabled {
		write(termStatusMessage("Starting sandbox container..."))
	}

	session, err := tm.getOrCreate(sessionKey, taskID, worktreePath, projectID)
	if err != nil {
		logging.For(logging.Terminal).Warnf("terminal pty error for %s: %v", sessionKey, err)
		write(termStatusMessage("Failed to start terminal: " + err.Error()))
		write(termClosedMessage())
		return
	}

	// The session may already be closing, in which case this client is told the shell is gone instead of
	// being registered with it.
	live, bufCopy := session.attach(conn)
	if !live {
		write(termClosedMessage())
		return
	}

	defer session.removeConnSize(conn)

	for _, frame := range bufCopy {
		if write(frame) != nil {
			return
		}
	}

	// A failed ping cancels the read context, which unblocks the Read loop below.
	ctxRead, cancelRead := context.WithCancel(context.Background())
	defer cancelRead()
	httputil.Keepalive(ctxRead, conn, nil, cancelRead)

	for {
		msgType, data, err := conn.Read(ctxRead)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			continue
		}

		var msg types.TerminalMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}

		switch msg.Type {
		case "input":
			// A write that fails is a keystroke the shell never saw, which the browser cannot tell
			// from a shell that ignored it. The read loop reports the shell's own exit; this is the
			// only place the other direction can fail quietly.
			if _, err := session.ptmx.Write([]byte(msg.Data)); err != nil {
				logging.For(logging.Terminal).Warnf("terminal input for %s dropped: %v", sessionKey, err)
			}
		case "resize":
			session.handleResize(conn, clampDim(msg.Rows), clampDim(msg.Cols))
		}
	}
}
