package api

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/exec"
	"mike/backend/testutil/testgit"

	"github.com/coder/websocket"
)

// These tests read the commit_status frames a board receives. The browser that shows the commit badge is
// not always the one that clicked, so every path out of the click must announce the release.

// watchProject subscribes one real client to the project's board stream and waits for the initial-data
// burst that says the subscription landed. Frames arrive in order, so a broadcast made after this returns
// reaches the client.
func watchProject(t *testing.T, h *TaskHandler, projectID string) chan map[string]any {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(h.boardStreamMgr.HandleStream))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial app stream: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })

	frames := make(chan map[string]any, 256)
	go func() {
		defer close(frames)
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame map[string]any
			if json.Unmarshal(raw, &frame) == nil {
				frames <- frame
			}
		}
	}()

	sub, err := json.Marshal(map[string]any{
		"type": "subscribe_project",
		"data": map[string]any{"project_id": projectID},
	})
	if err != nil {
		t.Fatalf("marshal subscription: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, sub); err != nil {
		t.Fatalf("subscribe to project: %v", err)
	}
	awaitFrameOfType(t, frames, "project_branch", "project subscriber initial data")
	return frames
}

// awaitFrameOfType waits for a frame of `typ` and fails the test when none arrives within 5s.
func awaitFrameOfType(t *testing.T, frames chan map[string]any, typ, what string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatalf("%s: the stream closed", what)
			}
			if frame["type"] == typ {
				return
			}
		case <-deadline:
			t.Fatalf("%s: no %s frame within 5s", what, typ)
		}
	}
}

// commitStatuses reads the task's commit_status frames in the order they arrived, and stops at `want` of
// them or when the window runs out. The release comes from a defer, so it arrives after the response.
func commitStatuses(t *testing.T, frames chan map[string]any, taskID string, want int, window time.Duration) []string {
	t.Helper()
	var got []string
	deadline := time.After(window)
	for len(got) < want {
		select {
		case frame, ok := <-frames:
			if !ok {
				return got
			}
			if frame["type"] != "commit_status" || frame["task_id"] != taskID {
				continue
			}
			status, _ := frame["status"].(string)
			got = append(got, status)
		case <-deadline:
			return got
		}
	}
	return got
}

// TestCommitAndDoneAnnouncesTheCommitSlotReleased: a board that never hears the release spins its commit
// button over a task that finished.
func TestCommitAndDoneAnnouncesTheCommitSlotReleased(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()
	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatal(err)
	}
	parent, _ := parentWithStagedWork(t, h, projID, proj.Path, "parent-released")

	frames := watchProject(t, h, projID)

	if rr := postCommitAndDone(t, h, projID, parent.ID); rr.Code != http.StatusOK {
		t.Fatalf("commit and done: %d %s", rr.Code, rr.Body.String())
	}

	got := commitStatuses(t, frames, parent.ID, 3, 5*time.Second)
	if want := "queued,processing,released"; strings.Join(got, ",") != want {
		t.Errorf("commit_status = %q, want %q", strings.Join(got, ","), want)
	}
}

// TestCommitAndDoneReleasesTheSlotWhenGitRefusesTheCommit: a refused commit that keeps the slot leaves
// every browser spinning over a task that never left Review.
func TestCommitAndDoneReleasesTheSlotWhenGitRefusesTheCommit(t *testing.T) {
	h, s, projID := newTaskHandlerWithExecutor(t)
	h.commitQueue = exec.NewCommitQueue()
	proj, err := s.GetProject(projID)
	if err != nil {
		t.Fatal(err)
	}
	parent, _ := parentWithStagedWork(t, h, projID, proj.Path, "parent-refused")
	wtPath, err := h.worktreeMgr.WorktreePath(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	wtName := filepath.Base(strings.TrimSpace(testgit.GitOutput(t, wtPath, "rev-parse", "--git-dir")))
	lock := filepath.Join(proj.Path, ".git", "worktrees", wtName, "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(lock) })

	frames := watchProject(t, h, projID)

	if rr := postCommitAndDone(t, h, projID, parent.ID); rr.Code == http.StatusOK {
		t.Fatal("a refused commit answered OK")
	}

	got := commitStatuses(t, frames, parent.ID, 3, 5*time.Second)
	if want := "queued,processing,released"; strings.Join(got, ",") != want {
		t.Errorf("commit_status after a refused commit = %q, want %q", strings.Join(got, ","), want)
	}
}
