package term

// The PTY's size: the smallest viewport among the connected clients is the shape the shell is given.

import (
	"testing"

	"mike/backend/types"

	"github.com/creack/pty"
)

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
