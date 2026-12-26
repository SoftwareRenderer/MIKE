package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"mike/backend/store"
	"mike/pkg/logging"
)

func TestTaskDeleteReportsRowRefusal(t *testing.T) {
	sink, restore := logging.TestSink()
	defer restore()
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "row refusal")
	_, err := s.store.Exec(fmt.Sprintf(`CREATE TRIGGER abort_task_delete BEFORE DELETE ON tasks
WHEN OLD.id = '%s'
BEGIN SELECT RAISE(ABORT, 'injected task row refusal'); END`, taskID))
	if err != nil {
		t.Fatalf("install task-delete trigger: %v", err)
	}

	rr := testResponseAuth(t, s, testRequest(http.MethodDelete, "/api/projects/"+projID+"/tasks/"+taskID, nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("delete task = %d, want 500: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(sink.String(), "injected task row refusal") {
		t.Errorf("delete log does not carry the injected refusal: %s", sink.String())
	}
	if _, err := s.store.Task(projID, taskID); err != nil {
		t.Errorf("task row was deleted after its delete was refused: %v", err)
	}
}

func TestTaskDeleteReportsDiffSnapshotRefusal(t *testing.T) {
	sink, restore := logging.TestSink()
	defer restore()
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "snapshot refusal")
	if err := s.store.UpsertTaskDiffSnapshot(&store.TaskDiffSnapshot{TaskID: taskID, ProjectID: projID}); err != nil {
		t.Fatalf("seed diff snapshot: %v", err)
	}
	_, err := s.store.Exec(fmt.Sprintf(`CREATE TRIGGER abort_diff_snapshot_delete BEFORE DELETE ON task_diff_snapshots
WHEN OLD.task_id = '%s'
BEGIN SELECT RAISE(ABORT, 'injected diff snapshot refusal'); END`, taskID))
	if err != nil {
		t.Fatalf("install diff-snapshot trigger: %v", err)
	}

	rr := testResponseAuth(t, s, testRequest(http.MethodDelete, "/api/projects/"+projID+"/tasks/"+taskID, nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("delete task = %d, want 500: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(sink.String(), "injected diff snapshot refusal") {
		t.Errorf("delete log does not carry the injected refusal: %s", sink.String())
	}
}
