package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/config"
	"mike/backend/store"
	"mike/backend/types"
)

// storedTask reads a row back, failing the test when it is not there.
func storedTask(t *testing.T, s *store.Store, id string) *types.Task {
	t.Helper()
	task, err := s.TaskByID(id)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	return task
}

// lockHandlerProviderFile puts a one-provider file in force on the handler's config store.
func lockHandlerProviderFile(t *testing.T, h *TaskHandler, listedURL string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "providers.json")
	body := `[{"url":"` + listedURL + `","models":["test-model"]}]`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write provider file: %v", err)
	}
	pf, err := config.LoadProviderFile(path, true, nil, nil)
	if err != nil {
		t.Fatalf("load provider file: %v", err)
	}
	h.configStore = config.NewConfigStore(h.store, "", "test", nil, config.Restrictions{})
	h.configStore.SetProviderFile(pf)
}

// taskProject seeds the project and row one task-PUT test needs; the handler's third fixture value is the
// worktrees dir, so a task's project belongs to the test.
func taskProject(t *testing.T, s *store.Store, id string) *types.Task {
	t.Helper()
	if err := s.CreateProject(&types.Project{ID: id, Name: id, Path: t.TempDir()}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &types.Task{ID: id + "-task", ProjectID: id, Title: "t", Prompt: "p",
		Status: types.StatusBacklog, ExecutionState: types.ExecStateIdle,
		LlamaServerURL: "http://localhost:8080", ModelName: "test-model"}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task
}

func TestTaskPUTRefusesAnEndpointTheProviderFileDoesNotList(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	task := taskProject(t, s, "prov-lock-proj")
	lockHandlerProviderFile(t, h, "http://localhost:8080")
	mux := newTaskMux(h)
	path := "/api/projects/" + task.ProjectID + "/tasks/" + task.ID

	if rr := doTaskRequest(t, mux, "PUT", path, map[string]any{"llama_server_url": "http://elsewhere/v1"}); rr.Code != 403 {
		t.Errorf("status = %d, want 403: %s", rr.Code, rr.Body.String())
	}
	if stored := storedTask(t, s, task.ID); stored.LlamaServerURL != "http://localhost:8080" {
		t.Errorf("the refused write landed: row holds %q", stored.LlamaServerURL)
	}

	// The listed endpoint, and the empty value that asks for the worker default, stay writable. The
	// trailing slash is not part of an endpoint's identity.
	if rr := doTaskRequest(t, mux, "PUT", path, map[string]any{"llama_server_url": "http://localhost:8080/"}); rr.Code != 200 {
		t.Errorf("the listed endpoint was refused: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doTaskRequest(t, mux, "PUT", path, map[string]any{"llama_server_url": ""}); rr.Code != 200 {
		t.Errorf("clearing the endpoint was refused: %d %s", rr.Code, rr.Body.String())
	}
}

// Unlocked, the same write is accepted: the 403 above is the file, not a field that stopped working.
func TestTaskPUTAcceptsAnyEndpointUnlocked(t *testing.T) {
	h, s, _ := newTestTaskHandler(t)
	task := taskProject(t, s, "prov-open-proj")
	task.LlamaServerURL = ""
	if err := s.UpdateTask(task); err != nil {
		t.Fatalf("clear the row: %v", err)
	}

	rr := doTaskRequest(t, newTaskMux(h), "PUT", "/api/projects/"+task.ProjectID+"/tasks/"+task.ID,
		map[string]any{"llama_server_url": "http://elsewhere/v1"})
	if rr.Code != 200 {
		t.Errorf("status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if stored := storedTask(t, s, task.ID); !strings.HasSuffix(stored.LlamaServerURL, "elsewhere/v1") {
		t.Errorf("row holds %q, want the endpoint the request sent", stored.LlamaServerURL)
	}
}
