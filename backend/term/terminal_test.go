package term

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"mike/backend/config"
	"mike/backend/sandbox"
	"mike/backend/store"
	"mike/backend/testutil/teststore"
	"mike/backend/types"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

// newTestConn makes a real websocket.Conn for a test. Each call returns a distinct connection, so one
// works as a map key.
func newTestConn(t *testing.T) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusInternalError, "")
		for {
			_, _, err := conn.Read(r.Context())
			if err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	u, _ := url.Parse(server.URL)
	u.Scheme = "ws"
	conn, _, err := websocket.Dial(context.Background(), u.String(), nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusInternalError, "") })
	return conn
}

// mockSandbox implements sandboxOps for testing without gVisor.
type mockSandbox struct {
	mu        sync.Mutex
	available bool
	shells    map[string]*mockShell // taskID -> mockShell
	stopped   map[string]bool       // taskIDs that had Stop() called
	stopMu    sync.Mutex
	// imageErr, when set, is what EnsureImageForProject reports.
	imageErr      error
	ensureCalls   int
	startShellErr error
	// imageLines is what a build prints, reported as building lines the way the real build reports them.
	imageLines []string
	// lastOpts is what the most recent StartShell was asked to create its container with, the only way
	// to see whether the configuration assembled for a shell is the configuration it gets.
	lastOpts sandbox.SandboxOpts
}

type mockShell struct {
	cmd  *exec.Cmd
	ptmx *os.File
}

func newMockSandbox(t *testing.T) *mockSandbox {
	m := &mockSandbox{
		available: true,
		shells:    make(map[string]*mockShell),
		stopped:   make(map[string]bool),
	}
	t.Cleanup(func() {
		m.mu.Lock()
		for _, sh := range m.shells {
			sh.ptmx.Close()
			sh.cmd.Process.Kill()
			sh.cmd.Wait()
		}
		m.mu.Unlock()
	})
	return m
}

func (m *mockSandbox) IsAvailable() bool { return m.available }

// EnsureImageForProject stands in for the shared build/pull step: it reports imageErr when set, counts calls
// so a test can assert the image is prepared once per session, and reports the lines staged in imageLines.
func (m *mockSandbox) EnsureImageForProject(project *types.Project, onProgress func(types.SandboxImageStatus)) (string, error) {
	m.mu.Lock()
	m.ensureCalls++
	err := m.imageErr
	lines := append([]string(nil), m.imageLines...)
	m.mu.Unlock()
	image := sandbox.ProjectImageName(project.Name)
	if onProgress != nil {
		onProgress(types.SandboxImageStatus{Phase: types.SandboxImagePhaseBuilding, Image: image})
		for _, line := range lines {
			onProgress(types.SandboxImageStatus{Phase: types.SandboxImagePhaseBuilding, Image: image, Line: line})
		}
		// Exactly one of these ends a preparation. The terminal prints neither: the failure notice is the
		// caller's.
		if err != nil {
			onProgress(types.SandboxImageStatus{Phase: types.SandboxImagePhaseFailed, Image: image, Error: err.Error()})
		} else {
			onProgress(types.SandboxImageStatus{Phase: types.SandboxImagePhaseDone, Image: image})
		}
	}
	if err != nil {
		return "", err
	}
	return image, nil
}

func (m *mockSandbox) StartShell(taskID, worktreePath string, project *types.Project, opts sandbox.SandboxOpts) (*sandbox.ShellProcess, []types.AssignedPort, error) {
	if m.startShellErr != nil {
		return nil, nil, m.startShellErr
	}
	// A real PTY, so the read loop runs against it.
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell)
	cmd.Dir = worktreePath
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	m.shells[taskID] = &mockShell{cmd: cmd, ptmx: ptmx}
	m.lastOpts = opts
	m.mu.Unlock()
	return &sandbox.ShellProcess{Cmd: cmd, Ptmx: ptmx}, nil, nil
}

func (m *mockSandbox) Stop(taskID string) error {
	m.stopMu.Lock()
	m.stopped[taskID] = true
	m.stopMu.Unlock()
	// The PTY and the process are left alone: the test or the read loop handles them. This mock only
	// tracks whether Stop was called.
	return nil
}

func (m *mockSandbox) GetContainerPorts(string) ([]types.AssignedPort, error) { return nil, nil }

func (m *mockSandbox) wasStopped(taskID string) bool {
	m.stopMu.Lock()
	defer m.stopMu.Unlock()
	return m.stopped[taskID]
}

// newTestStore creates a temporary SQLite store for testing.
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	s := teststore.StoreIn(t, dbPath)
	return s
}

// newTestConfigStore makes a temporary store and config store, so a test can set config values.
func newTestConfigStore(t *testing.T) (*store.Store, *config.ConfigStore) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "config.db")
	s := newTestStore(t)
	cs := teststore.ConfigStore(t, s, dbPath)
	cs.SetWorkspaceDirOverride(dir)
	return s, cs
}

// dangerZoneForTest is the grant a terminal test runs under: the host terminal's environment is the
// operator's own, which is what the suite exercises. The refusal branch is pinned in
// host_shell_env_test.go.
var dangerZoneForTest = sandbox.DangerZone(true)

// A sandbox terminal must not open on a missing image: the reader would get an empty shell whose every
// command fails, so the failure is reported instead.
func TestTerminalReportsImageFailure(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	imageErr := errors.New("project Dockerfile /srv/Dockerfile is not readable: no such file or directory")
	mock.imageErr = imageErr
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	proj := &types.Project{ID: "test-proj-image", Name: "Image Project", Path: dir, SandboxEnabled: true}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	sessionKey := "proj:" + proj.ID
	sess, err := tm.getOrCreate(sessionKey, sessionKey, dir, proj.ID)
	if err == nil {
		t.Fatal("getOrCreate must fail when the project's sandbox image cannot be prepared")
	}
	if sess != nil {
		t.Error("no session may be returned when the image failed")
	}
	if !strings.Contains(err.Error(), "not readable") {
		t.Errorf("error = %v, want it to carry the image failure for the user", err)
	}
	if mock.ensureCalls != 1 {
		t.Errorf("EnsureImageForProject called %d times, want 1", mock.ensureCalls)
	}
	mock.mu.Lock()
	shells := len(mock.shells)
	mock.mu.Unlock()
	if shells != 0 {
		t.Errorf("StartShell was attempted %d times despite the image failure", shells)
	}

	tm.mu.RLock()
	_, registered := tm.sessions[sessionKey]
	tm.mu.RUnlock()
	if registered {
		t.Error("no session may be registered when the image failed")
	}
}

func TestProjectTerminalStopsContainerOnExit(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	projID := "test-proj-stop"
	proj := &types.Project{
		ID:             projID,
		Name:           "Test Project",
		Path:           dir,
		SandboxEnabled: true,
	}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	sessionKey := "proj:" + projID
	sess, err := tm.getOrCreate(sessionKey, sessionKey, dir, projID)
	if err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	tm.mu.RLock()
	_, ok := tm.sessions[sessionKey]
	tm.mu.RUnlock()
	if !ok {
		t.Fatal("session should exist after creation")
	}

	// Closing the PTY stands in for the shell exiting.
	sess.mu.Lock()
	if sess.shell != nil {
		sess.shell.Ptmx.Close()
		sess.shell.Cmd.Process.Kill()
		sess.shell.Cmd.Wait()
	} else {
		sess.ptmx.Close()
		sess.cmd.Process.Kill()
		sess.cmd.Wait()
	}
	sess.mu.Unlock()

	// Both the session removal and the Stop() call are waited for: they happen in sequence inside
	// onExit, and reading only one of them races the other.
	done := make(chan struct{})
	go func() {
		for {
			tm.mu.RLock()
			_, ok := tm.sessions[sessionKey]
			tm.mu.RUnlock()
			if !ok && mock.wasStopped(sessionKey) {
				close(done)
				return
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for session removal and container stop")
	}
}

// TestMultiClientResizeSmallestConnectedClientWins: every client of one shell shares the one PTY, so the
// size it takes is the smallest among the connections reading it. Anything else clips a client that asked
// for less and cannot scroll. As the smallest client leaves, the shell hands over to the next smallest,
// and with no reader left it returns to the size the session was opened at.
func TestMultiClientResizeSmallestConnectedClientWins(t *testing.T) {
	t.Run("two clients", func(t *testing.T) {
		sess := resizeSession(t, "resize-task")
		assertPtySize(t, sess, 40, 120, "the size the session opened at")

		desktop, phone := newTestConn(t), newTestConn(t)

		sess.handleResize(desktop, 80, 200)
		assertPtySize(t, sess, 80, 200, "after the desktop resize")

		// Smaller on both axes, so the shell takes the phone's shape.
		sess.handleResize(phone, 30, 100)
		assertPtySize(t, sess, 30, 100, "after the phone resize")

		// The larger client growing further changes nothing: the smallest reader still clips it.
		sess.handleResize(desktop, 50, 300)
		assertPtySize(t, sess, 30, 100, "after the desktop grew past the phone")

		sess.removeConnSize(phone)
		assertPtySize(t, sess, 50, 300, "once the phone left, the desktop's own size")

		sess.removeConnSize(desktop)
		assertPtySize(t, sess, 40, 120, "with no client left, the size the session opened at")
	})

	t.Run("three clients", func(t *testing.T) {
		sess := resizeSession(t, "multi-task")

		desktop, tablet, phone := newTestConn(t), newTestConn(t), newTestConn(t)
		sess.handleResize(desktop, 40, 120)
		sess.handleResize(tablet, 30, 80)
		sess.handleResize(phone, 20, 40)
		assertPtySize(t, sess, 20, 40, "with three clients connected")

		sess.removeConnSize(phone)
		assertPtySize(t, sess, 30, 80, "once the phone left, the tablet's size")

		sess.removeConnSize(tablet)
		assertPtySize(t, sess, 40, 120, "once the tablet left, the desktop's size")

		sess.removeConnSize(desktop)
		assertPtySize(t, sess, 40, 120, "with no client left, the size the session opened at")
	})
}

// resizeSession opens a task's terminal over the mock sandbox, whose shell starts at 120x40 so every
// resize below is a change the test can see.
func resizeSession(t *testing.T, taskID string) *taskTerminal {
	t.Helper()
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	tm := NewTerminalManager(s, cs, newMockSandbox(t), nil, dangerZoneForTest)

	const projID = "resize-proj"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "Resize Project", Path: dir, SandboxEnabled: true}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	sess, err := tm.getOrCreate(taskID, taskID, dir, projID)
	if err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}
	return sess
}

func assertPtySize(t *testing.T, sess *taskTerminal, wantRows, wantCols int, what string) {
	t.Helper()
	rows, cols, err := pty.Getsize(sess.ptmx)
	if err != nil {
		t.Fatalf("get winsize: %v", err)
	}
	if rows != wantRows || cols != wantCols {
		t.Fatalf("%s: size = %d rows x %d cols, want %d x %d", what, rows, cols, wantRows, wantCols)
	}
}

func TestClampDim(t *testing.T) {
	cases := []struct {
		in   int
		want uint16
	}{
		{-5, 1}, // negative wraps through uint16 — clamp up
		{0, 1},  // zero is invalid for a PTY dimension
		{1, 1},
		{80, 80},
		{1000, 1000},
		{1001, 1000}, // oversized — clamp down
		{65535, 1000},
	}
	for _, c := range cases {
		if got := clampDim(c.in); got != c.want {
			t.Errorf("clampDim(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestTaskTerminalDoesNotStopContainerOnExit(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	projID := "test-proj-no-stop"
	proj := &types.Project{
		ID:             projID,
		Name:           "Test Project",
		Path:           dir,
		SandboxEnabled: true,
	}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	taskID := "test-task-no-stop"

	sess, err := tm.getOrCreate(taskID, taskID, dir, projID)
	if err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	// Closing the PTY stands in for the shell exiting.
	sess.mu.Lock()
	if sess.shell != nil {
		sess.shell.Ptmx.Close()
		sess.shell.Cmd.Process.Kill()
		sess.shell.Cmd.Wait()
	} else {
		sess.ptmx.Close()
		sess.cmd.Process.Kill()
		sess.cmd.Wait()
	}
	sess.mu.Unlock()

	// The delay lets onExit finish: removal happens before the Stop decision.
	done := make(chan struct{})
	go func() {
		for {
			tm.mu.RLock()
			_, ok := tm.sessions[taskID]
			tm.mu.RUnlock()
			if !ok {
				time.Sleep(100 * time.Millisecond)
				close(done)
				return
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for session to be removed")
	}

	// The task executor owns a task container's lifecycle, not the terminal.
	if mock.wasStopped(taskID) {
		t.Error("expected Stop to NOT be called for task-level terminal session")
	}
}

func TestHandleTerminal_RejectsUnknownOrTraversalTask(t *testing.T) {
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	// A non-existent task, path-traversal strings included, is answered with 404 before any shell or
	// websocket is created, so a traversal taskID cannot open a shell with a cwd outside the workspace.
	for _, taskID := range []string{"../../../../etc", "no-such-task", "../other"} {
		req := httptest.NewRequest(http.MethodGet, "/api/projects/p1/tasks/"+taskID+"/terminal", nil)
		req.SetPathValue("projectID", "p1")
		req.SetPathValue("taskID", taskID)
		w := httptest.NewRecorder()
		tm.HandleTerminal(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("taskID %q: status = %d, want 404", taskID, w.Code)
		}
	}
}

func TestHandleTerminal_RejectsTaskFromAnotherProject(t *testing.T) {
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	// A task that exists but belongs to a different project is rejected.
	projID := "project-a"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "A", Path: t.TempDir(), SandboxEnabled: true}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	taskID := "real-task"
	now := time.Now().UTC()
	if err := s.CreateTask(&types.Task{
		ID:             taskID,
		ProjectID:      projID,
		Status:         types.StatusBacklog,
		ExecutionState: types.ExecStateIdle,
		CreatedAt:      now,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/projects/other/tasks/"+taskID+"/terminal", nil)
	req.SetPathValue("projectID", "other")
	req.SetPathValue("taskID", taskID)
	w := httptest.NewRecorder()
	tm.HandleTerminal(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("cross-project task: status = %d, want 404", w.Code)
	}
}

// wsUpgradeStatus performs a raw WebSocket upgrade handshake against urlStr and returns the HTTP status
// the server answered with; 101 means accepted. The Origin header is set verbatim when non-empty, so the
// test observes exactly what the library's same-host Origin verification does.
func wsUpgradeStatus(t *testing.T, urlStr, origin string) int {
	t.Helper()

	u, err := url.Parse(urlStr)
	if err != nil {
		t.Fatalf("parse %q: %v", urlStr, err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatalf("dial %s: %v", u.Host, err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodGet, urlStr, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")))
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if err := req.Write(conn); err != nil {
		t.Fatalf("write handshake: %v", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatalf("read handshake response: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// TestHandleTerminal_OriginVerification: the endpoint that hands out a shell verifies the WebSocket
// Origin, so a cross-site page cannot use the session cookie to reach a shell. No cookie is involved
// here: this pins the Origin check on its own.
func TestHandleTerminal_OriginVerification(t *testing.T) {
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	projID := "origin-proj"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "OriginProj", Path: t.TempDir(), SandboxEnabled: true}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	taskID := "origin-task"
	now := time.Now().UTC()
	if err := s.CreateTask(&types.Task{
		ID: taskID, ProjectID: projID, Status: types.StatusInProgress,
		ExecutionState: types.ExecStateIdle, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	// The terminal's cwd must exist for the mock shell to start.
	cfg, err := cs.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.WorkspaceDir, projID, taskID), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("projectID", projID)
		r.SetPathValue("taskID", taskID)
		tm.HandleTerminal(w, r)
	}))
	t.Cleanup(srv.Close)

	t.Run("same-host origin is accepted", func(t *testing.T) {
		if code := wsUpgradeStatus(t, srv.URL, srv.URL); code != http.StatusSwitchingProtocols {
			t.Errorf("same-host origin: status = %d, want 101", code)
		}
	})

	t.Run("cross-site origin is rejected", func(t *testing.T) {
		for _, origin := range []string{"http://evil.example", "https://evil.example", "http://localhost:1234", "null"} {
			if code := wsUpgradeStatus(t, srv.URL, origin); code != http.StatusForbidden {
				t.Errorf("origin %q: status = %d, want 403", origin, code)
			}
		}
	})
}

// TestTerminalShellOptsCarryTheProjectConfiguration: what a sandboxed shell's container is created with
// is the project's own Sandbox Configuration — image, isolation, mounts, envs. It is not a place an
// install-wide grant gets grafted on: a directory handed to an LSP extension is bound into that
// extension's own sandbox and nowhere else, and a shell that needs the same folder gets it the way a
// task does, from the project's own mount list.
func TestTerminalShellOptsCarryTheProjectConfiguration(t *testing.T) {
	proj := &types.Project{
		ID: "test-proj-shell-opts", Name: "Shell Opts Project", Path: t.TempDir(), SandboxEnabled: true,
		SandboxEnvs:             []types.SandboxEnv{{Key: "GOFLAGS", Value: "-mod=mod"}},
		SandboxMounts:           []types.SandboxMount{{HostPath: "/tmp/data", ContainerPath: "/data", Mode: "ro"}},
		SandboxMemoryLimit:      2048,
		SandboxNetworkIsolation: true,
	}

	tm := NewTerminalManager(nil, nil, nil, nil, dangerZoneForTest)
	got := tm.shellSandboxOpts("localhost/sandbox-example.com", proj, nil)

	if got.BaseImage != "localhost/sandbox-example.com" {
		t.Errorf("BaseImage = %q, want the image the caller passed in", got.BaseImage)
	}
	if !got.NetworkIsolation || got.MemoryLimit != 2048 {
		t.Errorf("isolation/limit = %v/%d, want the project's settings", got.NetworkIsolation, got.MemoryLimit)
	}
	if len(got.SandboxEnvs) != 1 || got.SandboxEnvs[0].Key != "GOFLAGS" {
		t.Errorf("SandboxEnvs = %v, want the project's envs", got.SandboxEnvs)
	}
	if len(got.SandboxMounts) != 1 || got.SandboxMounts[0].ContainerPath != "/data" {
		t.Errorf("SandboxMounts = %+v, want the project's mounts", got.SandboxMounts)
	}
}

// TestTerminalManagerClose: after Close both the session registry and the child processes are gone, so
// shutdown does not leave host shells running.
func TestTerminalManagerClose(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	tm := NewTerminalManager(s, cs, newMockSandbox(t), nil, dangerZoneForTest)
	projID := "close-proj"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "Close Project", Path: dir}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	taskIDs := []string{"close-task-1", "close-task-2"}
	pids := make([]int, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		sess, err := tm.getOrCreate(taskID, taskID, dir, projID)
		if err != nil {
			t.Fatalf("getOrCreate %s: %v", taskID, err)
		}
		if sess.cmd == nil || sess.cmd.Process == nil {
			t.Fatalf("session %s has no host process to kill", taskID)
		}
		pids = append(pids, sess.cmd.Process.Pid)
	}
	for _, taskID := range taskIDs {
		if !tm.HasSession(taskID) {
			t.Fatalf("session %s is not registered before Close", taskID)
		}
	}

	tm.Close()

	for _, taskID := range taskIDs {
		if tm.HasSession(taskID) {
			t.Errorf("session %s is still registered after Close", taskID)
		}
	}
	// A killed-but-unwaited process is still a live process to anything that looks, and readLoop is what
	// reaps it, so this polls for a moment instead of asserting immediately.
	deadline := time.Now().Add(3 * time.Second)
	for _, pid := range pids {
		for {
			proc, err := os.FindProcess(pid)
			if err != nil {
				break // reaped
			}
			if err := proc.Signal(syscall.Signal(0)); err != nil { // signal 0 probes, it does not kill
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("pid %d is still alive after Close — the shell outlived the shutdown", pid)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Shutdown calls Close twice: the signal path and then the deferred cleanup.
	tm.Close()
}

// TestAttachRefusesAClosingSession: getOrCreate can hand out a session that is already closing. A client
// registered with it would hear nothing, and its connection map is the one the exit path drops.
func TestAttachRefusesAClosingSession(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	projID := "test-proj-attach"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "Attach", Path: dir, SandboxEnabled: true}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	sess, err := tm.getOrCreate("attach-task", "attach-task", dir, projID)
	if err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	if live, _ := sess.attach(newTestConn(t)); !live {
		t.Fatal("a live session refused its first connection")
	}

	sess.close()

	live, backlog := sess.attach(newTestConn(t))
	if live {
		t.Fatal("a closing session accepted a new connection")
	}
	if backlog != nil {
		t.Fatalf("a closing session handed back %d buffered frames", len(backlog))
	}

	// The maps stay usable: a client leaving a closed session is routine.
	sess.removeConnSize(newTestConn(t))
}

// A session with nobody connected still holds its container: a closed tab is not permission to kill the
// process inside it.
func TestHasSessionHoldsAClosedTerminal(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	const projID = "test-proj-hold"
	if err := s.CreateProject(&types.Project{
		ID: projID, Name: "Hold Project", Path: dir, SandboxEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	key := "proj:" + projID
	if _, err := tm.getOrCreate(key, key, dir, projID); err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	if !tm.HasSession(key) {
		t.Error("a session with no connected client must still report itself")
	}
	if tm.HasSession("task-nobody") {
		t.Error("a key with no session must report nothing")
	}

	tm.RemoveSession(key)
	if tm.HasSession(key) {
		t.Error("a removed session stops holding the container")
	}
}
