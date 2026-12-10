package exec

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"mike/backend/stream"
	"mike/backend/types"
	"mike/pkg/logging"

	"github.com/google/uuid"
)

// mockSummarizeFlagLLM serves /models discovery, a non-streaming summarization call held open until
// released, and streaming chat completions with a text-only answer.
// summarizeStarted signals that the summarization call arrived, which proves the handler
// has already snapshotted the messages.
func mockSummarizeFlagLLM(release chan struct{}, summarizeStarted chan struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		var body struct {
			Stream bool `json:"stream"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		if !body.Stream {
			// The non-streaming context summarization stays open until released.
			select {
			case summarizeStarted <- struct{}{}:
			default:
			}
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"summary text"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
			return
		}
		// Streaming chat (the lazy-started executor) gets a text-only answer ending in a question, so the
		// loop detector accepts the turn.
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Does this look good?\"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
}

// TestHandleSummarize_DBPath_ClearsFlagBeforeLazyStart: a user message sent while a DB-based
// summarization is in flight is blocked and the task is lazy-started afterwards. The flag is cleared
// before that lazy start: the fresh executor loads the task from the DB and would re-assert a stale
// summarizing=true on its first persist, which leaves the UI spinner turning forever.
func TestHandleSummarize_DBPath_ClearsFlagBeforeLazyStart(t *testing.T) {
	// Summarization renders prompts/summarize.tmpl from the working directory, so the test runs from the
	// repo root (the same setup summarize_idle_test.go uses).
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	oldwd, _ := os.Getwd()
	if err := os.Chdir(repoRoot); err != nil {
		t.Fatalf("chdir to repo root: %v", err)
	}
	defer func() { _ = os.Chdir(oldwd) }()

	te, _, projectID, _ := setupExecutorWithGit(t)
	te.gate = NewConcurrencyGate()
	te.summarize.blockedMessages.tasks = make(map[string]struct{})
	te.summarize.dbSummarizeCancel.tasks = make(map[string]context.CancelFunc)
	taskID := "test-sum-db-flag-task"

	release := make(chan struct{})
	summarizeStarted := make(chan struct{})
	server := mockSummarizeFlagLLM(release, summarizeStarted)
	defer server.Close()

	task := &types.Task{
		ID:              taskID,
		ProjectID:       projectID,
		Title:           "Sum db flag",
		Prompt:          "Do something",
		Status:          types.StatusBacklog,
		ExecutionState:  types.ExecStateIdle,
		LlamaServerURL:  server.URL,
		ModelName:       "test-model",
		OperatingMode:   "act",
		CurrentThreadID: "thread-1",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if err := te.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, ThreadID: "thread-1",
		Role: "user", Content: "Please do the thing", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create message: %v", err)
	}

	// The DB path runs when no executor is active for this task.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/projects/{projectID}/tasks/{taskID}/summarize", te.HandleSummarize)
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks/"+taskID+"/summarize", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("summarize endpoint returned %d: %s", rec.Code, rec.Body.String())
	}

	// The flag is set while the summarization call is in flight.
	waitFor(t, 10*time.Second, "flag to be set while summarization is in flight", func() bool {
		got, err := te.store.GetTaskByID(taskID)
		return err == nil && got != nil && got.Summarizing
	})
	// The mock holds the summarization call open until release closes, so it is still in
	// flight here and the handler has already read its message snapshot.
	//
	// The message below lands after that snapshot: the timestamp fix-up moves only rows
	// newer than the snapshot's newest message, so a row already in the snapshot can never be
	// re-sorted and buildLLMContext compresses it away. Waiting on the request rather than
	// on the flag, which is set before the read, keeps that ordering deterministic.
	select {
	case <-summarizeStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("summarization request never reached the LLM")
	}

	// A user message sent while the flag is set: HandleSend persists the row
	// first, then ForwardUserMessage blocks the lazy start.
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, ThreadID: "thread-1",
		Role: "user", Content: "Message sent during summarization", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create blocked message: %v", err)
	}
	te.ForwardUserMessage(projectID, taskID, stream.UserMessage{
		Content:   "Message sent during summarization",
		ModelName: "test-model",
		ServerURL: server.URL,
	})
	te.summarize.blockedMessages.mu.Lock()
	_, hasBlocked := te.summarize.blockedMessages.tasks[taskID]
	te.summarize.blockedMessages.mu.Unlock()
	if !hasBlocked {
		t.Fatal("message sent during summarization should be blocked")
	}

	// The summarization completes, and the blocked message lazy-starts the task.
	close(release)
	// Wait on what the turn leaves behind, not on ExecutionState: "running" is
	// overwritten as soon as the turn ends, and this mock answers fast enough that a
	// whole turn can fit between two polls. A persisted assistant message is monotone.
	waitFor(t, 30*time.Second, "the blocked message to lazy-start a turn (assistant reply persisted)", func() bool {
		msgs, err := te.store.GetTaskMessages(taskID, "thread-1")
		if err != nil {
			return false
		}
		for _, m := range msgs {
			if m.Role == "assistant" {
				return true
			}
		}
		return false
	})

	// The running executor persisted its task copy at slot acquisition, so the DB flag is false here and
	// does not flip back from a stale in-memory copy.
	waitFor(t, 5*time.Second, "flag to be cleared after summarization completes", func() bool {
		got, err := te.store.GetTaskByID(taskID)
		return err == nil && got != nil && !got.Summarizing
	})
	for range 60 {
		got, err := te.store.GetTaskByID(taskID)
		if err == nil && got != nil && got.Summarizing {
			t.Fatalf("summarizing flag was resurrected after summarization completed (stale executor write)")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The summary is stored.
	msgs, err := te.store.GetTaskMessages(taskID, "thread-1")
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	hasSummary := false
	for _, m := range msgs {
		if m.Role == "summarization" {
			hasSummary = true
		}
	}
	if !hasSummary {
		t.Fatal("expected a persisted summarization message")
	}
}

// TestHandleSummarize_AStuckSummarizingCardNamesItsCauseInTheLog: the persisted flag is what the board
// redraws after a reload and what the turn gates consult before starting work, so a flag write the row
// refuses leaves that card reading "summarizing" for good. The request still answers that the run
// continued, which leaves the log as the only place the cause can be found.
//
// Not t.Parallel — TestSink redirects the process's log for its duration.
func TestHandleSummarize_AStuckSummarizingCardNamesItsCauseInTheLog(t *testing.T) {
	logged, restore := logging.TestSink()
	defer restore()

	te, _, projectID, _ := setupExecutorWithGit(t)

	// The cancel path is the route's synchronous half: the row says summarizing and no executor holds
	// the task, so the answer comes back with no LLM call and no goroutine to wait on.
	postSummarize := func(taskID string) (int, string) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/projects/{projectID}/tasks/{taskID}/summarize", te.HandleSummarize)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost,
			"/api/projects/"+projectID+"/tasks/"+taskID+"/summarize", nil))
		return rec.Code, rec.Body.String()
	}

	summarizingTask := func(taskID string) {
		if err := te.store.CreateTask(&types.Task{
			ID:              taskID,
			ProjectID:       projectID,
			Title:           "Summarize me",
			Prompt:          "Do something",
			Status:          types.StatusBacklog,
			ExecutionState:  types.ExecStateIdle,
			LlamaServerURL:  "http://127.0.0.1:9",
			ModelName:       "test-model",
			OperatingMode:   "act",
			CurrentThreadID: "thread-1",
			Summarizing:     true,
			CreatedAt:       time.Now().UTC(),
			UpdatedAt:       time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create task %s: %v", taskID, err)
		}
	}

	warnLines := func(taskID string) []string {
		var got []string
		for _, line := range logged.Lines() {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, "component=summarize") &&
				strings.Contains(line, "task_id="+taskID) {
				got = append(got, line)
			}
		}
		return got
	}

	// The control, so the report below is known to be the refused write's own: when the write lands,
	// the card stops reading summarizing and nothing is reported about it.
	allowed := "sumflag-write-allowed"
	summarizingTask(allowed)
	if code, body := postSummarize(allowed); code != http.StatusOK || !strings.Contains(body, "cancelled") {
		t.Fatalf("summarize cancel answered %d %s, want 200 cancelled", code, body)
	}
	if got, err := te.store.GetTask(projectID, allowed); err != nil || got == nil || got.Summarizing {
		t.Fatalf("task %s after a flag write the row accepted: %+v err=%v", allowed, got, err)
	}
	if lines := warnLines(allowed); len(lines) != 0 {
		t.Fatalf("a flag write that landed must not be reported, got %q", lines)
	}

	// The refused write: an UPDATE trigger aborting exactly the summarizing 1→0 transition, so every
	// other task write — and the read-back below — is untouched.
	refused := "sumflag-write-refused"
	summarizingTask(refused)
	if _, err := te.store.RawSQL().Exec(`CREATE TRIGGER refuse_summarizing_clear BEFORE UPDATE ON tasks
		WHEN OLD.summarizing = 1 AND NEW.summarizing = 0
		BEGIN SELECT RAISE(ABORT, 'injected: the summarizing flag cannot be cleared'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer func() {
		if _, err := te.store.RawSQL().Exec(`DROP TRIGGER refuse_summarizing_clear`); err != nil {
			t.Errorf("drop trigger: %v", err)
		}
	}()

	if code, body := postSummarize(refused); code != http.StatusOK || !strings.Contains(body, "cancelled") {
		t.Fatalf("a refused flag write must not fail a request whose run keeps going: got %d %s", code, body)
	}
	got, err := te.store.GetTask(projectID, refused)
	if err != nil || got == nil {
		t.Fatalf("read task %s: %v", refused, err)
	}
	if !got.Summarizing {
		t.Fatal("the row stopped reading summarizing although the injected trigger aborted the write")
	}

	lines := warnLines(refused)
	if len(lines) != 1 {
		t.Fatalf("a card left reading summarizing needs one report naming its cause, got %q", lines)
	}
	if !strings.Contains(lines[0], "injected: the summarizing flag cannot be cleared") {
		t.Errorf("the report must carry the database's reason, got %q", lines[0])
	}
}
