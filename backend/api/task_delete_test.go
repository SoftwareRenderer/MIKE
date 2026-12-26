package api

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"mike/backend/term"
	"mike/backend/types"
)

func TestDeleteTaskTreesReportsDescendantReadFailure(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	t.Cleanup(h.boardStreamMgr.Close)
	h.worktreeMgr = nil
	const projectID = "delete-fault-project"
	const taskID = "delete-fault-task"
	if err := s.CreateProject(&types.Project{ID: projectID, Name: "fault", Path: t.TempDir()}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(&types.Task{ID: taskID, ProjectID: projectID, Title: "fault", Status: types.StatusBacklog}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := s.Exec("ALTER TABLE tasks RENAME TO tasks_backup"); err != nil {
		t.Fatalf("make the descendant query unreadable: %v", err)
	}

	err := h.deleteTaskTrees(projectID, taskID)
	if err == nil || !strings.Contains(err.Error(), "list descendants") {
		t.Errorf("deleteTaskTrees error = %v, want the descendant read failure", err)
	}
	var count int
	if err := s.QueryRow("SELECT COUNT(*) FROM tasks_backup", func(row *sql.Row) error {
		return row.Scan(&count)
	}); err != nil {
		t.Fatalf("read preserved task rows: %v", err)
	}
	if count != 1 {
		t.Errorf("preserved task rows = %d, want 1", count)
	}
}

func TestDeleteTaskTreesDoesNotBroadcastRefusedRow(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	t.Cleanup(h.boardStreamMgr.Close)
	h.worktreeMgr = nil
	h.terminalMgr = term.NewTerminalManager(s, h.configStore, nil, nil, false)
	const projectID = "delete-refused-project"
	const taskID = "delete-refused-task"
	if err := s.CreateProject(&types.Project{ID: projectID, Name: "refused", Path: t.TempDir()}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(&types.Task{ID: taskID, ProjectID: projectID, Title: "refused", Status: types.StatusBacklog}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	frames := watchProject(t, h, projectID)
	if _, err := s.Exec(`CREATE TRIGGER abort_task_delete BEFORE DELETE ON tasks
WHEN OLD.id = 'delete-refused-task'
BEGIN SELECT RAISE(ABORT, 'injected delete refusal'); END`); err != nil {
		t.Fatalf("install task-delete trigger: %v", err)
	}

	if err := h.deleteTaskTrees(projectID, taskID); err == nil {
		t.Fatal("deleteTaskTrees error = nil, want the row delete refusal")
	}
	deadline := time.After(250 * time.Millisecond)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatal("stream closed before the deletion assertion")
			}
			if frame["type"] == "task_deleted" && frame["task_id"] == taskID {
				t.Errorf("task_deleted broadcast for a row that survived: %v", frame)
				return
			}
		case <-deadline:
			return
		}
	}
}

func TestBroadcastTaskDeletedUsesDescendantProject(t *testing.T) {
	h, _, _ := newTestTaskHandler(t)
	asm := h.boardStreamMgr
	t.Cleanup(asm.Close)

	// Connect with a task-only subscription in p2, not the parent's project p1.
	asm.SendTaskEvent("p2", "probe", types.StreamEvent{
		Type: types.WSTypeToken,
		Data: map[string]string{"text": "warm"},
	})
	srv := httptest.NewServer(http.HandlerFunc(asm.HandleStream))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial stream: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"subscribe_task","data":{"project_id":"p2","task_id":"probe"}}`)); err != nil {
		t.Fatalf("subscribe task: %v", err)
	}

	readFrame := func(wantType string) map[string]any {
		t.Helper()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("read %s frame: %v", wantType, err)
			}
			var frame map[string]any
			if json.Unmarshal(raw, &frame) != nil || frame["type"] != wantType {
				continue
			}
			return frame
		}
	}
	// The replay acknowledges the subscription before the deletion broadcast.
	readFrame("task_event")

	h.broadcastTaskDeleted(types.Task{ID: "child", ProjectID: "p2"}, types.Task{ID: "root", ProjectID: "p1"})
	frame := readFrame("task_deleted")
	if frame["project_id"] != "p2" || frame["task_id"] != "child" {
		t.Errorf("task_deleted project/task = %v/%v, want p2/child", frame["project_id"], frame["task_id"])
	}
}
