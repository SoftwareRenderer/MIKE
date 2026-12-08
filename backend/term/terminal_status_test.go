package term

// The terminal prints a sandbox image build onto a channel that is not a PTY, so the line endings of that
// text are this package's job — `termStatusMessage`. These tests read the frames off the wire, not the helper
// that builds them.

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mike/backend/sandbox"
	"mike/backend/types"

	"github.com/coder/websocket"
)

// assertWholeRows fails when status text would leave the reader mid-row.
func assertWholeRows(t *testing.T, what, data string) {
	t.Helper()
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' && (i == 0 || data[i-1] != '\r') {
			t.Errorf("%s has a bare LF at byte %d, so the next line starts at the column this one ended in: %q",
				what, i, data)
			return
		}
	}
	if data != "" && !strings.HasSuffix(data, "\r\n") {
		t.Errorf("%s does not end on a fresh row, so whatever is written next lands on the end of it: %q", what, data)
	}
}

// readTerminalStatuses returns each status frame's text, in order, stopping at the notice that the sandbox
// container is starting: the last thing the terminal prints for itself.
func readTerminalStatuses(t *testing.T, ctx context.Context, ws *websocket.Conn) []string {
	t.Helper()
	var statuses []string
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("read terminal frame: %v", err)
		}
		var msg types.TerminalMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("decode terminal frame %q: %v", data, err)
		}
		switch msg.Type {
		case "status":
			statuses = append(statuses, msg.Data)
			if strings.Contains(msg.Data, "Starting sandbox container") {
				return statuses
			}
		case "closed":
			t.Fatalf("the terminal closed before the shell was announced; statuses so far: %q", statuses)
		}
	}
}

// TestTerminalStatusLinesStartAtColumnZero: the lines a sandbox image build prints are the reader's only view
// of the build, written one frame each onto a blank terminal. Each must start at column 0, and the block must
// end there too, so the shell's first prompt is not appended to the build's last line.
func TestTerminalStatusLinesStartAtColumnZero(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	// Uneven widths: a missing carriage return is only visible after a long line.
	mock.imageLines = []string{
		"STEP 1/3: FROM alpine:3.20",
		"STEP 2/3: RUN apk add --no-cache curl && ln -s /usr/libexec/very/long/path/to/the/tool /usr/local/bin/curl",
		"STEP 3/3: COMMIT localhost/sandbox-status",
	}
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)
	t.Cleanup(tm.Close)

	projID := "status-proj"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "Status Project", Path: dir, SandboxEnabled: true}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("projectID", projID)
		tm.HandleProjectTerminal(w, r)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+srv.Listener.Addr().String()+"/", nil)
	if err != nil {
		t.Fatalf("dial the terminal: %v", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "test over")

	statuses := readTerminalStatuses(t, ctx, ws)

	// The content is pinned first, so an empty or truncated block cannot pass the row check.
	lines := append([]string{"Building sandbox image " + sandbox.ProjectImageName("Status Project") + "..."}, mock.imageLines...)
	want := strings.Join(append(lines, "Starting sandbox container..."), "\r\n") + "\r\n"
	block := strings.Join(statuses, "")
	if block != want {
		t.Errorf("status block = %q, want %q", block, want)
	}
	assertWholeRows(t, "the status block as xterm.js receives it", block)
}

// TestTerminalStatusTextNeverLeavesTheCursorMidRow: whatever break status text arrives with, the reader is
// left at the start of a row.
func TestTerminalStatusTextNeverLeavesTheCursorMidRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"multi-line cause", "Failed to prepare sandbox image: step 1 failed\nexit status 1",
			"Failed to prepare sandbox image: step 1 failed\r\nexit status 1\r\n"},
		{"no break at all", "Starting sandbox container...", "Starting sandbox container...\r\n"},
		{"already terminated", "Pulling alpine:3.20...\r\n", "Pulling alpine:3.20...\r\n"},
		{"podman progress kept", "Copying blob 50%\rCopying blob 100%\n", "Copying blob 50%\rCopying blob 100%\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var msg types.TerminalMessage
			if err := json.Unmarshal(termStatusMessage(tc.in), &msg); err != nil {
				t.Fatalf("decode status frame: %v", err)
			}
			if msg.Type != "status" {
				t.Fatalf("frame type = %q, want a status frame", msg.Type)
			}
			if msg.Data != tc.want {
				t.Errorf("status data = %q, want %q", msg.Data, tc.want)
			}
		})
	}
}
