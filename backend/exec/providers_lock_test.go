package exec

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/config"
	"mike/backend/types"
	"mike/pkg/logging"
)

// lockExecutorProviderFile puts a one-provider file in force on the executor's config store.
func lockExecutorProviderFile(t *testing.T, te *TaskExecutor, listedURL string) {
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
	te.configStore.SetProviderFile(pf)
}

func sendRaw(t *testing.T, te *TaskExecutor, projectID, taskID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks/"+taskID+"/send",
		bytes.NewBufferString(body))
	req.SetPathValue("projectID", projectID)
	req.SetPathValue("taskID", taskID)
	rec := httptest.NewRecorder()
	te.HandleSend(rec, req)
	return rec
}

func TestSendRefusesAnEndpointTheProviderFileDoesNotList(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	lockExecutorProviderFile(t, te, "http://localhost:8080/v1")
	seedReviewTask(t, te, projectID, "task-1", "thread-1")

	rr := sendRaw(t, te, projectID, "task-1", `{"content":"hi","llama_server_url":"http://elsewhere/v1"}`)
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403: %s", rr.Code, rr.Body.String())
	}
	if n := countUserMessages(t, te, "task-1", "thread-1", "hi"); n != 0 {
		t.Errorf("the refused message was stored anyway: %d rows", n)
	}
}

// The listed endpoint (trailing slash aside) and no endpoint at all stay sendable: the lock is about the
// endpoint, not about sending.
func TestSendAcceptsTheEndpointsTheProviderFileLists(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	lockExecutorProviderFile(t, te, "http://localhost:8080/v1")
	seedReviewTask(t, te, projectID, "task-1", "thread-1")

	for _, body := range []string{
		`{"content":"listed","llama_server_url":"http://localhost:8080/v1/"}`,
		`{"content":"no pair"}`,
	} {
		if rr := sendRaw(t, te, projectID, "task-1", body); rr.Code == http.StatusForbidden {
			t.Errorf("%s was refused: %d %s", body, rr.Code, rr.Body.String())
		}
	}
}

// An agent:// endpoint comes from the enabled extensions, which the file says nothing about, so the fence
// lets it through: refusing one would strand every agent task.
func TestSendAcceptsAnAgentEndpointTheFileDoesNotList(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	lockExecutorProviderFile(t, te, "http://localhost:8080/v1")
	seedReviewTask(t, te, projectID, "task-1", "thread-1")

	if rr := sendRaw(t, te, projectID, "task-1", `{"content":"agent turn","llama_server_url":"agent://pi"}`); rr.Code == http.StatusForbidden {
		t.Errorf("an agent send was refused by the provider file: %d %s", rr.Code, rr.Body.String())
	}
}

// A row written before the file arrived is refused at start, and so is the subtask row that inherited it:
// neither is silently re-pointed at the worker default, and neither is claimed on the way to the refusal.
func TestStartRefusesARowTheProviderFileDoesNotList(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	lockExecutorProviderFile(t, te, "http://listed.example/v1")
	seedReviewTask(t, te, projectID, "task-1", "thread-1")
	child := &types.Task{
		ID: "task-2", ProjectID: projectID, ParentTaskID: "task-1",
		Prompt: "inherited pair", Status: types.StatusReview, ExecutionState: types.ExecStateIdle,
		LlamaServerURL: "http://localhost:8080/v1", ModelName: "test-model", CurrentThreadID: "thread-2",
	}
	if err := te.store.CreateTask(child); err != nil {
		t.Fatalf("create the inheriting task: %v", err)
	}
	if err := te.store.CreateThread(&types.TaskThread{ID: "thread-2", TaskID: "task-2", IsActive: true}); err != nil {
		t.Fatalf("create the inheriting thread: %v", err)
	}

	for _, row := range []struct{ id, thread, prompt string }{
		{"task-1", "thread-1", "Test task"},
		{"task-2", "thread-2", "inherited pair"},
	} {
		if err := te.StartTask(projectID, row.id, StartedByPerson); !errors.Is(err, config.ErrProvidersLocked) {
			t.Errorf("start of %s = %v, want the provider-file refusal", row.id, err)
		}
		task, err := te.store.Task(projectID, row.id)
		if err != nil {
			t.Fatalf("read %s: %v", row.id, err)
		}
		if task.ExecutionState != types.ExecStateIdle {
			t.Errorf("%s was claimed on the way to the refusal: state %q", row.id, task.ExecutionState)
		}
		if n := countUserMessages(t, te, row.id, row.thread, row.prompt); n != 0 {
			t.Errorf("%s stored its prompt anyway: %d rows", row.id, n)
		}
	}
}

// A run may not move itself onto an endpoint the file does not list: the switch is declined, the pair
// falls back to what the run holds, and the foreign address is never dialed.
func TestModelSwitchToAnEndpointTheFileDoesNotListKeepsItsClient(t *testing.T) {
	buf, restore := logging.TestSink()
	defer restore()

	listed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer listed.Close()
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the declined switch dialed the endpoint the file does not list")
	}))
	defer foreign.Close()

	te, _, projectID, _ := setupExecutorWithGit(t)
	lockExecutorProviderFile(t, te, listed.URL)
	mc := &modelConfig{serverURL: listed.URL, modelName: "test-model"}
	task := &types.Task{ID: "task-1", ProjectID: projectID, ModelName: "test-model"}

	res := te.applyModelSwitch(mc, task, projectID, foreign.URL, "other-model", switchWithinRun, nil)
	if want := te.configStore.ProviderIDByURL(listed.URL); want == "" || res.providerName != want {
		t.Errorf("the switch kept provider %q, want the run's own %q", res.providerName, want)
	}
	if got := buf.String(); !strings.Contains(got, foreign.URL) {
		t.Errorf("the declined switch was never reported, got %q", got)
	}
}

// Unlocked, the same request is accepted: the 403 is the file, not a route that stopped working.
func TestSendAcceptsAnyEndpointUnlocked(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	seedReviewTask(t, te, projectID, "task-1", "thread-1")

	rr := sendRaw(t, te, projectID, "task-1", `{"content":"hi","llama_server_url":"http://elsewhere/v1"}`)
	if rr.Code == http.StatusForbidden {
		t.Errorf("unlocked send was refused: %s", rr.Body.String())
	}
}
