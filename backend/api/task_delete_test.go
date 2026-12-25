package api

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"mike/backend/types"
)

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

	h.broadcastTaskDeleted("p1", "root", []types.Task{{ID: "child", ProjectID: "p2"}})
	frame := readFrame("task_deleted")
	if frame["project_id"] != "p2" || frame["task_id"] != "child" {
		t.Errorf("task_deleted project/task = %v/%v, want p2/child", frame["project_id"], frame["task_id"])
	}
}
