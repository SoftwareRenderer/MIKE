package exec

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"mike/backend/stream"
	"mike/backend/types"
)

// mockSummarizeIdleLLM serves /models discovery, streaming chat completions
// (text-only responses), and non-streaming summarization completions. It counts
// streaming (agent) chat calls and non-streaming summarization calls so tests
// can assert whether the executor issues an LLM call after summarization.
func mockSummarizeIdleLLM(streamCalls, summarizeCalls *atomic.Int32, firstChat chan<- struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		var body struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.UnmarshalRead(r.Body, &body)
		if body.Stream {
			streamCalls.Add(1)
			select {
			case firstChat <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			// Text-only response — no tool calls — so the loop ends the turn and
			// blocks for a user message with the task in review/idle.
			// The text is a question so the loop detector treats it as a valid
			// response (plain statements with finish_reason=stop count as loops).
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Does this look good?\"},\"finish_reason\":null}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		// Non-streaming: context summarization (summarizeContext).
		// Strict chat templates (e.g. Qwen3.8 on llama.cpp) reject system-only
		// requests, so mirror that: the call must carry a user message.
		hasUser := false
		for _, m := range body.Messages {
			if m.Role == "user" {
				hasUser = true
				break
			}
		}
		if !hasUser {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"No user query found in messages."}}`))
			return
		}
		summarizeCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"summary text"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
}

// waitFor polls cond until it returns true or the timeout elapses, failing the test.
func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// waitForCondition polls cond until it returns true or the timeout elapses.
// Returns true when cond became true within the window.
func waitForCondition(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// summarizeIdleSetup builds the common executor + task + setup for the manual
// summarize tests: a task with one user message, run via executeTask against the
// mock LLM. Returns the executor, the setup, and the task ID.
func summarizeIdleSetup(t *testing.T, projID, projName, taskID string, serverURL string) (*TaskExecutor, *taskExecSetup) {
	t.Helper()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, projID, projName)

	task := &types.Task{
		ID:              taskID,
		ProjectID:       proj.ID,
		Title:           "Sum task",
		Prompt:          "Do something",
		Status:          types.StatusBacklog,
		ExecutionState:  types.ExecStateIdle,
		LlamaServerURL:  serverURL,
		ModelName:       "test-model",
		OperatingMode:   "act",
		CurrentThreadID: "thread-1",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := s.CreateTaskMessage(&types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, ThreadID: "thread-1",
		Role: "user", Content: "Please do the thing", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create message: %v", err)
	}

	setup := newExecRun(t, te, task, proj, serverURL, "test-model", t.TempDir(), nil)
	t.Cleanup(setup.cancel)

	go te.executeTask(setup)
	t.Cleanup(func() {
		setup.cancel()
		select {
		case <-setup.done:
		case <-time.After(10 * time.Second):
			t.Log("executor did not stop after cancel")
		}
	})
	return te, setup
}

// TestExecuteTask_ManualSummarize_StaysIdleWithoutQueuedMessage: a task in review that is manually
// summarized with no queued user message must not start a fresh LLM call; it stays review/idle.
func TestExecuteTask_ManualSummarize_StaysIdleWithoutQueuedMessage(t *testing.T) {
	chdirRepoRoot(t)

	var streamCalls atomic.Int32
	var summarizeCalls atomic.Int32
	firstChat := make(chan struct{}, 1)
	server := mockSummarizeIdleLLM(&streamCalls, &summarizeCalls, firstChat)
	defer server.Close()

	te, setup := summarizeIdleSetup(t, "proj-sum-idle", "Sum Idle", "sum-idle-task", server.URL)
	taskID := setup.task.ID

	// The first (streaming) LLM call arrives, then the task reaches review/idle.
	select {
	case <-firstChat:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for first LLM request")
	}
	waitFor(t, 10*time.Second, "task to reach review/idle after first response", func() bool {
		got, err := te.store.TaskByID(taskID)
		return err == nil && got != nil && got.Status == types.StatusReview && got.ExecutionState == types.ExecStateIdle
	})

	// Manual summarize request with NO queued user message.
	reqCtx, reqCancel := context.WithCancel(t.Context())
	defer reqCancel()
	resultCh := make(chan error, 1)
	setup.summarizeCh <- &summarizeRequest{ctx: reqCtx, resultCh: resultCh, cancel: reqCancel}

	// The hint gets one streaming turn, then the deferred summary completes.
	waitFor(t, 10*time.Second, "the compaction hint turn", func() bool { return streamCalls.Load() >= 2 })
	select {
	case err := <-resultCh:
		if err != nil {
			t.Fatalf("summarization failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for summarization to complete")
	}

	// No fresh LLM call follows the summary when there is no queued message.
	if waitForCondition(700*time.Millisecond, func() bool { return streamCalls.Load() > 2 }) {
		t.Fatalf("task started a new LLM call after summarization with no queued message (streamCalls=%d)", streamCalls.Load())
	}
	if got := streamCalls.Load(); got != 2 {
		t.Fatalf("stream calls = %d, want the initial turn and one hint turn", got)
	}

	// The task stays review/idle.
	got, err := te.store.TaskByID(taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Status != types.StatusReview || got.ExecutionState != types.ExecStateIdle {
		t.Fatalf("task should remain review/idle after summarization, got status=%q state=%q", got.Status, got.ExecutionState)
	}

	// The summary must be persisted, and the summarization endpoint must have been hit.
	msgs, _ := te.store.TaskMessages(taskID, "thread-1")
	hasSummary := false
	for _, m := range msgs {
		if m.Role == "summarization" {
			hasSummary = true
		}
	}
	if !hasSummary {
		t.Fatal("expected a summarization message to be persisted")
	}
	hasHint := false
	for _, m := range msgs {
		if m.Role == "user" && m.Kind == compactionHintKind && m.Content == compactionHintText(taskID) {
			hasHint = true
		}
	}
	if !hasHint {
		t.Fatal("expected the persisted compaction hint")
	}
	if summarizeCalls.Load() == 0 {
		t.Fatal("expected the summarization endpoint to be called")
	}
	// Manual summarization injects no "Proceed" user message.
	for _, m := range msgs {
		if m.Role == "user" && m.Content == "Proceed" {
			t.Fatal("manual summarization must not inject a 'Proceed' user message")
		}
	}
}

// TestExecuteTask_ManualSummarize_StartsWithQueuedMessage starts the task when a user message is queued
// while the task sits in review: summarizing must still make a new LLM call.
func TestExecuteTask_ManualSummarize_StartsWithQueuedMessage(t *testing.T) {
	chdirRepoRoot(t)

	var streamCalls atomic.Int32
	var summarizeCalls atomic.Int32
	firstChat := make(chan struct{}, 16)
	server := mockSummarizeIdleLLM(&streamCalls, &summarizeCalls, firstChat)
	defer server.Close()

	te, setup := summarizeIdleSetup(t, "proj-sum-queued", "Sum Queued", "sum-queued-task", server.URL)
	taskID := setup.task.ID

	select {
	case <-firstChat:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for first LLM request")
	}
	waitFor(t, 10*time.Second, "task to reach review/idle after first response", func() bool {
		got, err := te.store.TaskByID(taskID)
		return err == nil && got != nil && got.Status == types.StatusReview && got.ExecutionState == types.ExecStateIdle
	})

	// Queue a new user message (persisted in the DB exactly as HandleSend does,
	// before the executor is notified) and request summarization.
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, ThreadID: "thread-1",
		Role: "user", Content: "Second message", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create second message: %v", err)
	}
	setup.userMsgChan <- stream.UserMessage{Content: "Second message", ServerURL: server.URL, ModelName: "test-model"}
	reqCtx, reqCancel := context.WithCancel(t.Context())
	defer reqCancel()
	resultCh := make(chan error, 1)
	setup.summarizeCh <- &summarizeRequest{ctx: reqCtx, resultCh: resultCh, cancel: reqCancel}

	// With a queued message, the task must start: a second streaming LLM call happens.
	waitFor(t, 10*time.Second, "second LLM call after queued message + summarization", func() bool {
		return streamCalls.Load() >= 2
	})

	// Drain the result (summarization completes either before or after the call).
	select {
	case <-resultCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for summarization to complete")
	}
}

func TestExecuteTask_ManualSummarize_ReadThenWrite(t *testing.T) {
	chdirRepoRoot(t)

	const taskID = "interrupt-task"
	notesPath := compactionNotesPath(taskID)
	t.Cleanup(func() { _ = os.Remove(notesPath) })
	writeArgs, err := json.Marshal(map[string]any{"path": notesPath, "content": "notes"})
	if err != nil {
		t.Fatalf("encode write args: %v", err)
	}
	run := newInterruptRun(t, &types.Task{Title: "Read Write", Prompt: "Work"},
		textScript("Does this look good?"),
		toolCallsScript(scriptToolCall{id: "read", name: types.ToolReadFile, args: `{"path":"README.md"}`}),
		toolCallsScript(scriptToolCall{id: "write", name: types.ToolWriteFile, args: string(writeArgs)}),
		textScript("unexpected extra turn"),
	)
	waitFor(t, 10*time.Second, "initial response to finish", func() bool {
		got, err := run.te.store.TaskByID(run.taskID)
		return err == nil && got != nil && got.Status == types.StatusReview && got.ExecutionState == types.ExecStateIdle
	})

	reqCtx, reqCancel := context.WithCancel(t.Context())
	defer reqCancel()
	resultCh := make(chan error, 1)
	run.setup.summarizeCh <- &summarizeRequest{ctx: reqCtx, resultCh: resultCh, cancel: reqCancel}
	select {
	case err := <-resultCh:
		if err != nil {
			t.Fatalf("summarization failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for read then write summarization")
	}

	if got := run.llm.streamCalls(); got != 3 {
		t.Fatalf("stream calls = %d, want initial response plus two notes cycles", got)
	}
	if waitForCondition(700*time.Millisecond, func() bool { return run.llm.streamCalls() > 3 }) {
		t.Fatal("manual compaction started an extra streaming turn")
	}
	if got := summarizationRows(t, run.te, run.taskID, run.setup.task.CurrentThreadID); got != 1 {
		t.Fatalf("summarization rows = %d, want 1", got)
	}
	content, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatalf("read notes file: %v", err)
	}
	if string(content) != "notes" {
		t.Fatalf("notes content = %q, want notes", content)
	}
}

func TestExecuteTask_ManualSummarize_WriteOnFirstHintCycle(t *testing.T) {
	chdirRepoRoot(t)

	const taskID = "interrupt-task"
	notesPath := compactionNotesPath(taskID)
	t.Cleanup(func() { _ = os.Remove(notesPath) })
	writeArgs, err := json.Marshal(map[string]any{"path": notesPath, "content": "notes"})
	if err != nil {
		t.Fatalf("encode write args: %v", err)
	}
	run := newInterruptRun(t, &types.Task{Title: "Write First", Prompt: "Work"},
		textScript("Does this look good?"),
		toolCallsScript(scriptToolCall{id: "write", name: types.ToolWriteFile, args: string(writeArgs)}),
		textScript("unexpected extra turn"),
	)
	waitFor(t, 10*time.Second, "initial response to finish", func() bool {
		got, err := run.te.store.TaskByID(run.taskID)
		return err == nil && got != nil && got.Status == types.StatusReview && got.ExecutionState == types.ExecStateIdle
	})

	reqCtx, reqCancel := context.WithCancel(t.Context())
	defer reqCancel()
	resultCh := make(chan error, 1)
	run.setup.summarizeCh <- &summarizeRequest{ctx: reqCtx, resultCh: resultCh, cancel: reqCancel}
	select {
	case err := <-resultCh:
		if err != nil {
			t.Fatalf("summarization failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for first-cycle write summarization")
	}

	if got := run.llm.streamCalls(); got != 2 {
		t.Fatalf("stream calls = %d, want initial response plus one notes cycle", got)
	}
	if waitForCondition(700*time.Millisecond, func() bool { return run.llm.streamCalls() > 2 }) {
		t.Fatal("manual compaction started an extra notes cycle after a first-cycle write")
	}
	if got := summarizationRows(t, run.te, run.taskID, run.setup.task.CurrentThreadID); got != 1 {
		t.Fatalf("summarization rows = %d, want 1", got)
	}
}
