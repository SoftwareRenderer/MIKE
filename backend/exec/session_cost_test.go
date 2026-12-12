package exec

import (
	"context"
	"fmt"
	"math"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/types"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// newSessionCostTestExecutor builds a TaskExecutor ready for executeTask (LLM path)
// against a mock LLM server. It extends newTestExecutor with the concurrency gate
// that the executor loop requires.
func newSessionCostTestExecutor(t *testing.T) *TaskExecutor {
	t.Helper()
	te := newTestExecutor(t)
	te.gate = NewConcurrencyGate()
	return te
}

// mockSessionCostLLM returns an httptest server that answers /models discovery
// and streams a zero-usage chat completion. firstChat is signaled once when a
// chat request arrives (guaranteeing the executor has initialized its loop).
func mockSessionCostLLM(firstChat chan<- struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		// Signal once on the first chat request (channel is buffered).
		select {
		case firstChat <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		// Zero usage so the run itself adds no cost — the test isolates carry-over.
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
}

// TestExecuteTask_PreservesSessionCostAcrossRun: a restarted run accumulates on top of the stored
// SessionCost; it never resets it.
func TestExecuteTask_PreservesSessionCostAcrossRun(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store

	proj := createProject(t, s, "proj-session-cost", "Session Cost Proj")
	taskID := "session-cost-task-1"

	firstChat := make(chan struct{}, 1)
	server := mockSessionCostLLM(firstChat)
	defer server.Close()

	task := &types.Task{
		ID:             taskID,
		ProjectID:      proj.ID,
		Title:          "Session cost task",
		Prompt:         "Do something",
		Status:         types.StatusBacklog,
		ExecutionState: types.ExecStateIdle,
		LlamaServerURL: server.URL,
		ModelName:      "test-model",
		OperatingMode:  "act",
		SessionCost:    0.5, // pre-existing accumulated cost from a prior run/provider
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	// A user message so the executor issues an LLM call.
	if err := s.CreateTaskMessage(&types.TaskMessage{
		ID:        uuid.New().String(),
		TaskID:    taskID,
		ThreadID:  "",
		Role:      "user",
		Content:   "Please do the thing",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create message: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	setup := &taskExecSetup{
		task:           task,
		project:        proj,
		projectID:      proj.ID,
		worktreePath:   t.TempDir(),
		serverURL:      server.URL,
		modelName:      "test-model",
		ctx:            ctx,
		cancel:         cancel,
		userMsgChan:    make(chan stream.UserMessage, 16),
		summarizeCh:    make(chan *summarizeRequest, 16),
		sandboxEnabled: false,
		done:           done,
	}

	te.taskMu.Lock()
	te.tasks[taskID] = &executionState{
		ctx:          ctx,
		cancel:       cancel,
		userMsgChan:  setup.userMsgChan,
		summarizeCh:  setup.summarizeCh,
		executorType: "llm",
		done:         done,
	}
	te.taskMu.Unlock()

	go te.executeTask(setup)

	// The executor issues a chat request, which means the loop and its loopContext are
	// initialized; cancelling then ends the run, and the defer persists the cost.
	select {
	case <-firstChat:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for LLM request")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for executor to finish")
	}

	got, err := s.GetTaskByID(taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.SessionCost != 0.5 {
		t.Fatalf("expected session cost 0.5 to be carried over, got %f", got.SessionCost)
	}

	// The same task started again, after a provider or model change, accumulates on top of the preserved
	// cost.
	task2, _ := s.GetTaskByID(taskID)
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done2 := make(chan struct{})
	firstChat2 := make(chan struct{}, 1)
	server2 := mockSessionCostLLM(firstChat2)
	defer server2.Close()
	task2.LlamaServerURL = server2.URL
	if err := s.UpdateTask(task2); err != nil {
		t.Fatalf("update task2: %v", err)
	}
	setup2 := &taskExecSetup{
		task:           task2,
		project:        proj,
		projectID:      proj.ID,
		worktreePath:   t.TempDir(),
		serverURL:      server2.URL,
		modelName:      "test-model",
		ctx:            ctx2,
		cancel:         cancel2,
		userMsgChan:    make(chan stream.UserMessage, 16),
		summarizeCh:    make(chan *summarizeRequest, 16),
		sandboxEnabled: false,
		done:           done2,
	}
	te.taskMu.Lock()
	te.tasks[taskID] = &executionState{
		ctx:          ctx2,
		cancel:       cancel2,
		userMsgChan:  setup2.userMsgChan,
		summarizeCh:  setup2.summarizeCh,
		executorType: "llm",
		done:         done2,
	}
	te.taskMu.Unlock()

	go te.executeTask(setup2)

	select {
	case <-firstChat2:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for LLM request (second run)")
	}
	cancel2()

	select {
	case <-done2:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for executor to finish (second run)")
	}

	got2, err := s.GetTaskByID(taskID)
	if err != nil {
		t.Fatalf("get task after second run: %v", err)
	}
	if got2.SessionCost != 0.5 {
		t.Fatalf("expected session cost to remain 0.5 after second run, got %f", got2.SessionCost)
	}
}

// ssePricedToolCall is sseToolCall with a usage frame before [DONE], so the call is priced.
func ssePricedToolCall(w http.ResponseWriter, id, path string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"read_file","arguments":%q}}]},"finish_reason":"tool_calls"}]}`+"\n\n",
		id, fmt.Sprintf(`{"path":%q}`, path))
	fmt.Fprint(w, `data: {"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`+"\n\n")
	fmt.Fprint(w, sseDone)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// TestStreamTurn_WritesSessionCostToTheRowBeforeTheRunEnds pins the number a reopened chat reads back. A
// cost written only at loop exit shows a task that spent money as free to every window that opens it, and
// a loop that settled a turn does not exit: it waits in waitForIdleInput() for the next message.
//
// The first call is priced and ends in a tool call, so its result guarantees a second call. The handler of
// that call reads the row while the run is alive, so a row already holding the money was written mid-loop.
func TestStreamTurn_WritesSessionCostToTheRowBeforeTheRunEnds(t *testing.T) {
	t.Parallel()
	const taskID = "session-cost-mid-run"

	te, _, projectID, initialSHA := setupExecutorWithGit(t)
	te.gate = NewConcurrencyGate()
	s := te.store

	var chatCalls atomic.Int64
	costWhileAlive := make(chan float64, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		if chatCalls.Add(1) == 1 {
			ssePricedToolCall(w, "call_1", "notes.txt")
			return
		}
		if row, err := s.GetTaskByID(taskID); err == nil {
			select {
			case costWhileAlive <- row.SessionCost:
			default:
			}
		}
		sseText(w, "Done. Anything else?")
	}))
	defer srv.Close()

	seedCallPricing(t, s, srv.URL)

	worktreePath := crashTask(t, te, projectID, initialSHA, taskID, srv.URL)
	setup := startExecRun(t, te, projectID, taskID, srv.URL, worktreePath)

	var midRun float64
	select {
	case midRun = <-costWhileAlive:
	case <-time.After(30 * time.Second):
		t.Fatalf("the second LLM call never arrived, so the row was never read while the run was alive")
	}
	if math.Abs(midRun-wantCallPrice) > 1e-9 {
		t.Fatalf("stored session cost = %f while the run was still going, want exactly one call's price %f — a reopened chat reads either a task that spent money as free, or a call counted twice", midRun, wantCallPrice)
	}

	setup.cancel()
	select {
	case <-setup.done:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for executor to finish")
	}
	// The exit write may add what a later call priced, but never walk back what the row already held.
	final, err := s.GetTaskByID(taskID)
	if err != nil {
		t.Fatalf("get task after the run: %v", err)
	}
	if final.SessionCost < midRun {
		t.Fatalf("stored session cost after the run = %f, below the %f the row held mid-run", final.SessionCost, midRun)
	}
}

// TestAccumulateAgentSessionCost_InheritsCarriedOverCost is the agent path's half of the rule
// TestExecuteTask_PreservesSessionCostAcrossRun holds for the LLM path. The agent path reaches it
// through a different door: it re-reads the task from the store before adding, so the base it
// accumulates onto is the stored row, not the copy the executor started with.
func TestAccumulateAgentSessionCost_InheritsCarriedOverCost(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	proj := createProject(t, s, "proj-agent-cost", "Agent Cost Proj")

	task := &types.Task{
		ID:          "agent-cost-task",
		ProjectID:   proj.ID,
		Title:       "Agent cost task",
		Prompt:      "Do something",
		SessionCost: 1.25, // spent by an earlier run, on another provider
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	te.accumulateAgentSessionCost(proj.ID, task, 0.5, "model-x", "")

	if task.SessionCost != 1.75 {
		t.Fatalf("task session cost = %f, want 1.75 (carried 1.25 + run 0.5)", task.SessionCost)
	}
	stored, err := s.GetTaskByID(task.ID)
	if err != nil {
		t.Fatalf("read task back: %v", err)
	}
	if stored.SessionCost != 1.75 {
		t.Fatalf("stored session cost = %f, want 1.75 — the badge reads the row, not the caller's copy", stored.SessionCost)
	}

	stats, err := s.GetProjectStats(proj.ID)
	if err != nil {
		t.Fatalf("project stats: %v", err)
	}
	// The project sees this run's increment only; the carried cost was already counted there.
	if stats.TotalCost != 0.5 {
		t.Fatalf("project total cost = %f, want 0.5 — the increment, not the task total", stats.TotalCost)
	}
	// An empty provider name is answered by the default, not stored blank.
	if len(stats.ByModel) != 1 || stats.ByModel[0].ProviderName == "" {
		t.Fatalf("by-model stats = %+v, want one row with a provider name", stats.ByModel)
	}
}

// TestAccumulateAgentSessionCost_ZeroCostRunKeepsTheCarriedValue pins the other half: a run that
// spent nothing must neither touch the project stats nor drop the cost the task already carried.
func TestAccumulateAgentSessionCost_ZeroCostRunKeepsTheCarriedValue(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	proj := createProject(t, s, "proj-agent-cost-zero", "Agent Cost Zero Proj")

	task := &types.Task{
		ID:          "agent-cost-zero",
		ProjectID:   proj.ID,
		Title:       "Agent cost zero",
		Prompt:      "Do something",
		SessionCost: 0.75,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	te.accumulateAgentSessionCost(proj.ID, task, 0, "model-x", "provider-x")

	if task.SessionCost != 0.75 {
		t.Fatalf("task session cost = %f, want the carried 0.75 untouched", task.SessionCost)
	}
	stats, err := s.GetProjectStats(proj.ID)
	if err != nil {
		t.Fatalf("project stats: %v", err)
	}
	if stats.TotalCost != 0 {
		t.Fatalf("project total cost = %f, want 0 — a run that spent nothing reports nothing", stats.TotalCost)
	}
	// The guard is not about the number: a zero-cost call would still open a stats row for the
	// model, so a project would list a model it never spent anything on.
	if len(stats.ByModel) != 0 {
		t.Fatalf("by-model stats = %+v, want none — a run that spent nothing adds no model row", stats.ByModel)
	}
}

// ssePricedAnswer is sseText with a usage frame before [DONE], so the answer is priced.
func ssePricedAnswer(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, `data: {"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`+"\n\n", content)
	fmt.Fprint(w, `data: {"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`+"\n\n")
	fmt.Fprint(w, sseDone)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// ssePricedAnswerThenAbort reports usage and ends without [DONE]: the provider served the prompt and
// counted the tokens, then lost the answer, which the client reads as a stream a retry replaces.
func ssePricedAnswerThenAbort(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`+"\n\n")
	fmt.Fprint(w, `data: {"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`+"\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// seedCallPricing gives serverURL one LLM provider row quoting $1/M input and $2/M output, so one call
// reporting 1000 prompt and 500 completion tokens costs wantCallPrice. EstimateCallCost() prices by the URL
// the call was made against, so the row has to name the mock server.
func seedCallPricing(t *testing.T, s *store.Store, serverURL string) {
	t.Helper()
	providers := fmt.Sprintf(`[{"id":7,"kind":"llm","url":%q,"models":[{"name":"test-model"}],"concurrency":1,"input_price":1.0,"output_price":2.0}]`, serverURL)
	if err := s.SetConfigValue("providers", providers); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
}

// wantCallPrice is what one call reporting 1000 prompt and 500 completion tokens costs under
// seedCallPricing.
const wantCallPrice = (1000*1.0 + 500*2.0) / 1_000_000

// usageOfOneCall is the usage report wantCallPrice is the price of.
func usageOfOneCall() *types.ChatUsage {
	return &types.ChatUsage{PromptTokens: 1000, CompletionTokens: 500}
}

// TestPriceCall_ChargesTheLiveRunsLedgerAndTheRow: a call priced outside the loop has to reach the ledger
// the live run writes from, or that run's next whole-row write replaces the number with its own total.
func TestPriceCall_ChargesTheLiveRunsLedgerAndTheRow(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	proj := createProject(t, s, "proj-price-live", "Price Live")
	const carried = 0.5
	task := &types.Task{ID: "price-live", ProjectID: proj.ID, Title: "Price live", Prompt: "p",
		SessionCost: carried, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	seedCallPricing(t, s, "http://pricing.test/v1")

	// A run live for the task, publishing its ledger the way the loop does.
	ledger := &sessionCostLedger{total: carried}
	te.taskMu.Lock()
	te.tasks[task.ID] = &executionState{ctx: t.Context(), executorType: "llm", costLedger: ledger}
	te.taskMu.Unlock()

	te.PriceCall(task.ID, "http://pricing.test/v1", "test-model", usageOfOneCall())

	if got := ledger.totalCost(); math.Abs(got-(carried+wantCallPrice)) > 1e-9 {
		t.Fatalf("live ledger = %f, want %f — a call outside the loop must reach the number the loop writes", got, carried+wantCallPrice)
	}
	stored, err := s.GetTaskByID(task.ID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if math.Abs(stored.SessionCost-(carried+wantCallPrice)) > 1e-9 {
		t.Fatalf("stored session cost = %f, want %f", stored.SessionCost, carried+wantCallPrice)
	}
}

// TestPriceCall_ChargesTheRowWithNoRunLive is the other half: with no run holding the number, the row is
// where the price goes, added to what the task already carried rather than replacing it.
func TestPriceCall_ChargesTheRowWithNoRunLive(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	proj := createProject(t, s, "proj-price-idle", "Price Idle")
	const carried = 0.25
	task := &types.Task{ID: "price-idle", ProjectID: proj.ID, Title: "Price idle", Prompt: "p",
		SessionCost: carried, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	seedCallPricing(t, s, "http://pricing.test/v1")

	te.PriceCall(task.ID, "http://pricing.test/v1", "test-model", usageOfOneCall())

	stored, err := s.GetTaskByID(task.ID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if math.Abs(stored.SessionCost-(carried+wantCallPrice)) > 1e-9 {
		t.Fatalf("stored session cost = %f, want %f — the carried total plus this call", stored.SessionCost, carried+wantCallPrice)
	}
}

// TestPriceCall_ChargesNothingForAnUnpricedModel pins the reading of a missing price: no provider row for
// the URL, or none quoting a rate, is free, not an error and not a guess.
func TestPriceCall_ChargesNothingForAnUnpricedModel(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	proj := createProject(t, s, "proj-price-free", "Price Free")
	task := &types.Task{ID: "price-free", ProjectID: proj.ID, Title: "Price free", Prompt: "p",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	te.PriceCall(task.ID, "http://no-pricing.test/v1", "test-model", usageOfOneCall())

	stored, err := s.GetTaskByID(task.ID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if stored.SessionCost != 0 {
		t.Fatalf("stored session cost = %f, want 0 — an unpriced model is free", stored.SessionCost)
	}
}

// TestStreamTurn_PricesEveryAttempt: a retry re-sends the whole prompt and an aborted stream still served
// tokens, so every attempt is priced, while the conversation keeps the answer of the attempt that finished.
//
// The answer is a tool-less one, which the repeat detector follows up on, so the run keeps calling: the
// third request is the witness that the first call's two attempts were already priced.
func TestStreamTurn_PricesEveryAttempt(t *testing.T) {
	t.Parallel()
	const taskID = "session-cost-attempts"

	te, _, projectID, initialSHA := setupExecutorWithGit(t)
	te.gate = NewConcurrencyGate()
	fastRetryLadder(te)
	s := te.store

	var chatCalls atomic.Int64
	costAfterOneCall := make(chan float64, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		switch n := chatCalls.Add(1); {
		case n == 1:
			ssePricedAnswerThenAbort(w)
		case n == 2:
			ssePricedAnswer(w, "the thing is done")
		default:
			if row, err := s.GetTaskByID(taskID); err == nil {
				select {
				case costAfterOneCall <- row.SessionCost:
				default:
				}
			}
			ssePricedAnswer(w, fmt.Sprintf("and again (%d)", n))
		}
	}))
	defer srv.Close()

	seedCallPricing(t, s, srv.URL)
	worktreePath := crashTask(t, te, projectID, initialSHA, taskID, srv.URL)
	setup := startExecRun(t, te, projectID, taskID, srv.URL, worktreePath)

	// The one call, priced from both of its attempts: the aborted one and the retry that answered.
	bothAttempts := 2 * wantCallPrice
	var midRun float64
	select {
	case midRun = <-costAfterOneCall:
	case <-time.After(30 * time.Second):
		t.Fatalf("the third request never arrived, so the first call was never read while the run was alive")
	}
	if math.Abs(midRun-bothAttempts) > 1e-9 {
		t.Fatalf("stored session cost = %f after one call, want %f — the aborted attempt and the retry, not just the answer", midRun, bothAttempts)
	}

	setup.cancel()
	select {
	case <-setup.done:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for executor to finish")
	}
	final, err := s.GetTaskByID(taskID)
	if err != nil {
		t.Fatalf("get task after the run: %v", err)
	}
	// Later calls add their own price; the exit write never takes back what the row already held.
	if final.SessionCost < midRun {
		t.Fatalf("stored session cost after the run = %f, below the %f the row held mid-run", final.SessionCost, midRun)
	}
}
