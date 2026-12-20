package server

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"mike/backend/sandbox"
	"mike/backend/startup"
	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
)

// TestTaskCreateTitlesTheTask fixes the title a created task carries: the title the person typed, or the
// first line of the prompt when they typed none. The board has no other name to show.
func TestTaskCreateTitlesTheTask(t *testing.T) {
	rows := []struct {
		name string
		body map[string]any
		want string
	}{
		{"a prompt names it", map[string]any{"prompt": "Add login feature"}, "Add login feature"},
		{"its first line, when the prompt has more", map[string]any{
			"prompt": "Add login feature\nwith oauth and a session store"}, "Add login feature"},
		{"a typed title wins", map[string]any{
			"prompt": "Add login feature", "title": "Custom Title"}, "Custom Title"},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)

			rr := testResponseAuth(t, s, testRequest("POST", "/api/projects/"+projID+"/tasks", tc.body))
			if rr.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
			}
			result := mustJSON[map[string]any](t, rr.Body)
			if result["title"] != tc.want {
				t.Fatalf("title = %v, want %q", result["title"], tc.want)
			}
			if result["id"] == "" || result["id"] == nil {
				t.Fatal("task ID should not be empty")
			}
			if result["status"] != "backlog" {
				t.Fatalf("expected status=backlog, got %s", result["status"])
			}
			if result["project_id"] != projID {
				t.Fatalf("wrong project_id: %s", result["project_id"])
			}
		})
	}
}

// TestTaskRequestErrors covers the rejection set of the task API: a body that is not JSON, a task that
// does not exist, and a subtask naming a parent that does not exist. Each answer carries a status the SPA
// branches on. A create that accepted a dangling parent_task_id would leave a subtask no one can reach.
func TestTaskRequestErrors(t *testing.T) {
	cases := []struct {
		name   string
		method string
		// path builds the route once the project id is known.
		path func(projID string) string
		body any
		want int
	}{
		{
			name: "malformed JSON body", method: "POST",
			path: func(p string) string { return "/api/projects/" + p + "/tasks" },
			body: "not json", want: http.StatusBadRequest,
		},
		{
			name: "unknown task", method: "GET",
			path: func(p string) string { return "/api/projects/" + p + "/tasks/nonexistent" },
			want: http.StatusNotFound,
		},
		{
			name: "subtask with a missing parent", method: "POST",
			path: func(p string) string { return "/api/projects/" + p + "/tasks" },
			body: map[string]any{"prompt": "Child with missing parent", "parent_task_id": "nonexistent-parent"},
			want: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)

			rr := testResponseAuth(t, s, testRequest(tc.method, tc.path(projID), tc.body))
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d; body: %s", rr.Code, tc.want, rr.Body.String())
			}
		})
	}
}

// TestTaskParentValidation keeps a parent in any column accepting children: the column decides where the
// new card lands, not whether it may exist. TestTaskRequestErrors holds the refusals.
func TestTaskParentValidation(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)

	parentID := createTestTask(t, s, projID, "Parent task")

	if id := createTestSubtask(t, s, projID, parentID, "Child task"); id == "" {
		t.Fatal("expected a child id")
	}

	for _, status := range []string{"in_progress", "review", "done"} {
		updateTask(t, s, projID, parentID, map[string]any{"status": status, "execution_state": "idle"})
		child := map[string]any{"prompt": "Child of a " + status + " parent", "parent_task_id": parentID}
		req := testRequest("POST", "/api/projects/"+projID+"/tasks", child)
		rr := testResponseAuth(t, s, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("parent in %s: expected 201, got %d: %s", status, rr.Code, rr.Body.String())
		}
	}
}

// createTestTaskWithLLM creates a task carrying the LLM configuration a start needs.
func createTestTaskWithLLM(t *testing.T, s *Server, projectID string, prompt string) string {
	t.Helper()
	task := map[string]any{
		"prompt":           prompt,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}

// createTestSubtask creates a subtask of parentTaskID through the API.
func createTestSubtask(t *testing.T, s *Server, projectID string, parentTaskID string, prompt string) string {
	t.Helper()
	task := map[string]any{
		"prompt":         prompt,
		"parent_task_id": parentTaskID,
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create subtask: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}

// createTestSubtaskWithLLM creates a subtask carrying the LLM configuration a start needs.
func createTestSubtaskWithLLM(t *testing.T, s *Server, projectID string, parentTaskID string, prompt string) string {
	t.Helper()
	task := map[string]any{
		"prompt":           prompt,
		"parent_task_id":   parentTaskID,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create subtask with LLM: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}

// Both readers below read one task with getTask and return one field of it.

// getTaskStatus returns the status of one task.
func getTaskStatus(t *testing.T, s *Server, projectID string, taskID string) string {
	t.Helper()
	return getTask(t, s, projectID, taskID)["status"].(string)
}

// getTaskExecutionState returns the execution_state of one task, or an empty string when it has none.
func getTaskExecutionState(t *testing.T, s *Server, projectID string, taskID string) string {
	t.Helper()
	if ss, ok := getTask(t, s, projectID, taskID)["execution_state"].(string); ok {
		return ss
	}
	return ""
}

// moveTask moves a task to a status through the move endpoint.
func moveTask(t *testing.T, s *Server, projectID string, taskID string, status string) {
	t.Helper()
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks/"+taskID+"/move", map[string]any{
		"status": status,
	})
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("move task to %s: %d %s", status, rr.Code, rr.Body.String())
	}
}

// updateTask writes fields through the task PUT endpoint, which applies neither the move rules nor a
// start.
func updateTask(t *testing.T, s *Server, projectID string, taskID string, updates map[string]any) {
	t.Helper()
	req := testRequest("PUT", "/api/projects/"+projectID+"/tasks/"+taskID, updates)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("update task: %d %s", rr.Code, rr.Body.String())
	}
}

// TestCreateSubtaskWithLLM answers a created child with both its parent and the model fields it was
// given.
func TestCreateSubtaskWithLLM(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	parentID := createTestTask(t, s, projID, "parent-llm")

	req := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{
		"prompt":           "subtask with llm",
		"parent_task_id":   parentID,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
	})
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create subtask with LLM: %d %s", rr.Code, rr.Body.String())
	}

	result := mustJSON[map[string]any](t, rr.Body)
	if result["parent_task_id"] != parentID {
		t.Fatalf("expected parent_task_id=%s, got %s", parentID, result["parent_task_id"])
	}
	if result["llama_server_url"] != "http://localhost:9999/v1" {
		t.Fatalf("expected llama_server_url, got %s", result["llama_server_url"])
	}
}

// getTask returns one task as the map the API answers with.
func getTask(t *testing.T, s *Server, projectID string, taskID string) map[string]any {
	t.Helper()
	req := testRequest("GET", "/api/projects/"+projectID+"/tasks/"+taskID, nil)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("get task: %d %s", rr.Code, rr.Body.String())
	}
	return mustJSON[map[string]any](t, rr.Body)
}

func TestTaskOperatingModeRemount(t *testing.T) {
	// The relay child is a mode of the server binary; this test binary has no main flags, so the
	// relay runs from the built ./mike beside the repo root. Without it the create refuses — the
	// prerequisite the skip names.
	relay, err := filepath.Abs(filepath.Join("..", "..", "mike"))
	if err != nil || fileExecutable(relay) != nil {
		t.Skipf("no built relay helper at ../../mike — run `make build` first (%v)", err)
	}
	s := testServerWith(t, func(c *startup.Config) { c.NetrelayPath = relay })
	sandboxcheck.Require(t, sandbox.BaseImage)
	projID := createTestProject(t, s)

	cookie, csrfToken := loginTestCSRF(t, s)
	reqEnable := testRequest(http.MethodPut, "/api/projects/"+projID, map[string]any{
		"sandbox_enabled": true,
	})
	withAuthCSRF(reqEnable, cookie, csrfToken)
	rrEnable := testResponse(t, s, reqEnable)
	if rrEnable.Code != http.StatusOK {
		t.Fatalf("enable sandbox: %d %s", rrEnable.Code, rrEnable.Body.String())
	}

	taskID := createTestTaskWithAgent(t, s, projID, "Test mode remount", "http://localhost:9999/v1")

	t.Run("remounts when not running", func(t *testing.T) {
		reqStart := testRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+taskID+"/start", nil)
		rrStart := testResponseAuth(t, s, reqStart)
		if rrStart.Code != http.StatusOK {
			t.Fatalf("start task failed: %d %s", rrStart.Code, rrStart.Body.String())
		}

		// The container appears asynchronously in the executor goroutine, and parallel runs contend on
		// podman, so the wait is long.
		for i := 0; i < 100; i++ {
			if s.sandboxMgr.ContainerIsRunning(taskID) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to be created after start")
		}

		// A stop leaves the container running and sets the row idle.
		reqStop := testRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+taskID+"/stop", nil)
		rrStop := testResponseAuth(t, s, reqStop)
		if rrStop.Code != http.StatusOK {
			t.Fatalf("stop task failed: %d %s", rrStop.Code, rrStop.Body.String())
		}

		// The row stops reporting running only after the executor goroutine exits and its deferred
		// cleanup writes the database.
		for i := 0; i < 100; i++ {
			task, _ := s.store.Task(projID, taskID)
			if task != nil && task.ExecutionState != types.ExecStateRunning {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		reqMode := testRequest(http.MethodPut, "/api/projects/"+projID+"/tasks/"+taskID, map[string]any{
			"operating_mode": "plan",
		})
		rrMode := testResponseAuth(t, s, reqMode)
		if rrMode.Code != http.StatusOK {
			t.Fatalf("update mode failed: %d %s", rrMode.Code, rrMode.Body.String())
		}

		if s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to be stopped after mode change")
		}
	})

	t.Run("does not remount when running", func(t *testing.T) {
		reqStart := testRequest(http.MethodPost, "/api/projects/"+projID+"/tasks/"+taskID+"/start", nil)
		rrStart := testResponseAuth(t, s, reqStart)
		if rrStart.Code != http.StatusOK {
			t.Fatalf("start task failed: %d %s", rrStart.Code, rrStart.Body.String())
		}

		for i := 0; i < 100; i++ {
			if s.sandboxMgr.ContainerIsRunning(taskID) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to be created after start")
		}

		reqMode := testRequest(http.MethodPut, "/api/projects/"+projID+"/tasks/"+taskID, map[string]any{
			"operating_mode": "act", // switch back to act
		})
		rrMode := testResponseAuth(t, s, reqMode)
		if rrMode.Code != http.StatusOK {
			t.Fatalf("update mode failed: %d %s", rrMode.Code, rrMode.Body.String())
		}

		// A mode switch while the task runs stops the container and creates another one in the
		// executor loop, so the wait is for the new container.
		for i := 0; i < 100; i++ {
			if s.sandboxMgr.ContainerIsRunning(taskID) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !s.sandboxMgr.ContainerIsRunning(taskID) {
			t.Fatal("expected sandbox to remain active while task is running")
		}
	})
}
