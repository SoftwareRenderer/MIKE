package term

// One terminal's own state: the size every connected client agreed to, and the output it holds
// while nobody is watching.

import (
	"os"
	"os/exec"
	"sync"

	"mike/backend/sandbox"
	"mike/pkg/logging"

	"github.com/coder/websocket"
	"github.com/creack/pty"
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

// defaultRows and defaultCols are the fallback PTY size when no client has reported dimensions.
const (
	defaultRows = 40
	defaultCols = 120
)
