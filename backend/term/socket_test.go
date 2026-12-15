package term

// Who may open a terminal socket: the task it names must exist, belong to the project it claims, and the
// Origin must be this install's own.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mike/backend/types"
)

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
