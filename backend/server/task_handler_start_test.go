package server

import (
	"net/http"
	"strings"
	"testing"

	"mike/backend/types"
)

// TestStartedTaskLandsInProgress covers both ways a task starts: the move endpoint auto-starts, and the
// start endpoint is the play button of the board. Both leave the row in_progress.
func TestStartedTaskLandsInProgress(t *testing.T) {
	rows := []struct {
		name  string
		start func(t *testing.T, s *Server, projID, taskID string) map[string]any
	}{
		{"moved to in_progress", func(t *testing.T, s *Server, projID, taskID string) map[string]any {
			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]any{"status": "in_progress"}))
			if rr.Code != http.StatusOK {
				t.Fatalf("move: %d %s", rr.Code, rr.Body.String())
			}
			return mustJSON[map[string]any](t, rr.Body)
		}},
		{"started", func(t *testing.T, s *Server, projID, taskID string) map[string]any {
			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/start", nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("start: %d %s", rr.Code, rr.Body.String())
			}
			return mustJSON[map[string]any](t, rr.Body)
		}},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)
			taskID := createTestTaskWithLLM(t, s, projID, "start-me")

			// Both starts begin from the backlog.
			if got := getTaskStatus(t, s, projID, taskID); got != "backlog" {
				t.Fatalf("expected backlog, got %s", got)
			}
			result := tc.start(t, s, projID, taskID)
			if result["status"] != "in_progress" {
				t.Fatalf("the answer says status=%s, want in_progress", result["status"])
			}
			if got := getTaskStatus(t, s, projID, taskID); got != "in_progress" {
				t.Fatalf("the row says %s, want in_progress", got)
			}
		})
	}
}

// TestTaskMoveAutoStartFailReverts returns the row to the backlog when the start a move to in_progress
// asks for cannot run, and answers the click with the failure rather than the reverted row — the board
// learns the revert from the broadcast.
func TestTaskMoveAutoStartFailReverts(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	// No LLM config, so the auto-start cannot run.
	taskID := createTestTask(t, s, projID, "No LLM task")

	req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]any{
		"status": "in_progress",
	})
	rr := testResponseAuth(t, s, req)
	if rr.Code == http.StatusOK {
		t.Fatalf("a start that never began answered 200: %s", rr.Body.String())
	}

	if got := getTaskStatus(t, s, projID, taskID); got != "backlog" {
		t.Fatalf("expected status=backlog (reverted on auto-start failure), got %s", got)
	}
	if got := getTaskExecutionState(t, s, projID, taskID); got != "idle" {
		t.Fatalf("expected execution_state=idle, got %s", got)
	}
}

// TestStartAnswersNetworkIsolationByProviderKind decides a start from the pair (provider kind, network
// isolation). An agent provider is the one kind that cannot live behind isolation: the agent binary runs
// on the host and answers over the network. A refusal is a 409 naming what the person has to change, not
// a server fault.
func TestStartAnswersNetworkIsolationByProviderKind(t *testing.T) {
	rows := []struct {
		name       string
		kind       string
		url        string
		isolation  bool
		wantCode   int
		wantStatus string
		denyStatus string
		wantBody   string
	}{
		{name: "an agent under isolation is refused", kind: "agent", url: "agent://test-agent",
			isolation: true, wantCode: http.StatusConflict, wantStatus: "backlog",
			wantBody: "agent requires network to be enabled"},
		{name: "an agent without isolation starts", kind: "agent", url: "agent://test-agent-2",
			isolation: false, wantCode: http.StatusOK, denyStatus: "backlog"},
		{name: "an LLM under isolation starts", kind: "llm", url: "http://localhost:9999/v1",
			isolation: true, wantCode: http.StatusOK, wantStatus: "in_progress"},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)

			cfg, err := s.configStore.Config()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			cfg.Providers = append(cfg.Providers, types.Provider{
				Name: "test-" + tc.kind, Kind: tc.kind, URL: tc.url, Concurrency: 1,
			})
			if err := s.configStore.UpdateConfig(cfg); err != nil {
				t.Fatalf("update config: %v", err)
			}
			if err := s.store.UpdateProjectSandboxNetworkIsolation(projID, tc.isolation); err != nil {
				t.Fatalf("set network isolation: %v", err)
			}

			var taskID string
			if tc.kind == "llm" {
				taskID = createTestTaskWithLLM(t, s, projID, "llm-task")
			} else {
				taskID = createTestTaskWithAgent(t, s, projID, "agent-task", tc.url)
			}

			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/start", nil))
			if rr.Code != tc.wantCode {
				t.Fatalf("expected %d, got %d: %s", tc.wantCode, rr.Code, rr.Body.String())
			}
			if tc.wantBody != "" && !strings.Contains(rr.Body.String(), tc.wantBody) {
				t.Fatalf("expected the sentence the person can act on (%q), got: %s", tc.wantBody, rr.Body.String())
			}
			status := getTaskStatus(t, s, projID, taskID)
			if tc.wantStatus != "" && status != tc.wantStatus {
				t.Fatalf("task status = %s, want %s", status, tc.wantStatus)
			}
			// A missing agent binary lands the task in review. The isolation check never puts it
			// back in the backlog.
			if tc.denyStatus != "" && status == tc.denyStatus {
				t.Fatalf("task was blocked by the network-isolation check, got status %s", status)
			}
		})
	}
}

// createTestTaskWithAgent creates a task whose llama_server_url names an agent provider.
func createTestTaskWithAgent(t *testing.T, s *Server, projectID string, prompt string, serverURL string) string {
	t.Helper()
	task := map[string]any{
		"prompt":           prompt,
		"llama_server_url": serverURL,
		"model_name":       "agent-model",
	}
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", task)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create task with agent: %d %s", rr.Code, rr.Body.String())
	}
	result := mustJSON[map[string]any](t, rr.Body)
	return result["id"].(string)
}
