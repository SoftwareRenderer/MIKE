package term

// The terminal tests' own world: a sandbox that answers without podman, a store, a config
// store, and the socket a test drives the manager through.

import (
	"bufio"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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
	conn, _, err := websocket.Dial(t.Context(), u.String(), nil)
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
