package exec

// Rolling-summarization tests.
//
// A summary folds the previous summary together with the messages that came after it, never the whole
// conversation. lc.messages only grows and compression happens per call in buildLLMContext, so
// summarizeContext compresses before rendering: a pass that reads the raw list re-reads every message the
// previous summary folded away, which a utility model with a smaller window cannot price.

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/types"
)

// summaryLLM records every request body it serves and answers each call with the next
// summary in a numbered sequence, so consecutive passes are distinguishable.
type summaryLLM struct {
	mu     sync.Mutex
	bodies []string
	server *httptest.Server
}

func newSummaryLLM() *summaryLLM {
	c := &summaryLLM{}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &request)
		if request.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Does this look good?\"},\"finish_reason\":null}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		c.mu.Lock()
		n := len(c.bodies)
		c.bodies = append(c.bodies, string(body))
		c.mu.Unlock()

		encoded, _ := json.Marshal(fmt.Sprintf("GENERATED-SUMMARY-%d", n+1))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, encoded)
	}))
	return c
}

func (c *summaryLLM) requests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.bodies...)
}

func (c *summaryLLM) last(t *testing.T) string {
	t.Helper()
	reqs := c.requests()
	if len(reqs) == 0 {
		t.Fatal("summarization LLM was never called")
	}
	return reqs[len(reqs)-1]
}

func (c *summaryLLM) close() { c.server.Close() }

// rollingSetup builds the wiring maybeAutoSummarize needs, with the summarization
// threshold already crossed (9200 of a 10000-token window against the 90% default).
func rollingSetup(t *testing.T, llm *summaryLLM) (*TaskExecutor, *taskExecSetup, *loopContext) {
	t.Helper()
	te := newTestExecutor(t)
	te.gate = NewConcurrencyGate()
	s := te.store
	proj := createProject(t, s, "proj-rolling-"+t.Name(), "Rolling Sum")

	now := time.Now().UTC()
	task := &types.Task{
		ID: "roll-" + t.Name(), ProjectID: proj.ID, Title: "Rolling summary",
		Status: types.StatusReview, ExecutionState: types.ExecStateIdle, OperatingMode: "act",
		LlamaServerURL: llm.server.URL, ModelName: "test-model",
		CurrentThreadID: "thread-1", CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	cw := 10000
	lc := &loopContext{
		messages: []types.ChatMessage{
			{Role: "system", Content: "SYSTEM PROMPT"},
		},
		contextWindow: &cw,
		usage:         &types.ChatUsage{PromptTokens: 9200},
		detector:      newLoopDetector(),
		mc:            &modelConfig{serverURL: llm.server.URL, modelName: "test-model"},
	}
	setup := &taskExecSetup{
		task: task, project: proj, projectID: proj.ID, ctx: t.Context(),
		serverURL: llm.server.URL, modelName: "test-model", worktreePath: t.TempDir(),
	}
	return te, setup, lc
}

func mustNotContain(t *testing.T, body, label string, probes ...string) {
	t.Helper()
	for _, p := range probes {
		if strings.Contains(body, p) {
			t.Errorf("%s must not contain %q — it is already represented by the previous summary\n--- request ---\n%s", label, p, body)
		}
	}
}

func mustContain(t *testing.T, body, label string, probes ...string) {
	t.Helper()
	for _, p := range probes {
		if !strings.Contains(body, p) {
			t.Errorf("%s must contain %q\n--- request ---\n%s", label, p, body)
		}
	}
}

// TestSummarizeContext_UsesCompressedHistoryOnly: with a summarization marker in the middle of the
// list, the input is the previous summary plus the messages after the marker — nothing older.
func TestSummarizeContext_UsesCompressedHistoryOnly(t *testing.T) {
	chdirRepoRoot(t)
	llm := newSummaryLLM()
	defer llm.close()
	te, _, _ := rollingSetup(t, llm)

	messages := []types.ChatMessage{
		{Role: "system", Content: "SYSTEM PROMPT TEXT"},
		{Role: "user", Content: "FIRST-REQUEST-UNIQUETOKEN"},
		{Role: "assistant", Content: "FIRST-WORK-UNIQUETOKEN"},
		{Role: "summarization", Content: "PREVIOUS-SUMMARY-UNIQUETOKEN"},
		{Role: "user", Content: "SECOND-REQUEST-UNIQUETOKEN"},
		{Role: "assistant", Content: "SECOND-WORK-UNIQUETOKEN"},
	}

	if _, err := te.summarize.summarizeContext(t.Context(), "", messages, llm.server.URL, "test-model", extractPrevSummary(messages), conversationIntact); err != nil {
		t.Fatalf("summarize: %v", err)
	}

	body := llm.last(t)
	mustContain(t, body, "summarization input", "SECOND-REQUEST-UNIQUETOKEN", "SECOND-WORK-UNIQUETOKEN", "PREVIOUS-SUMMARY-UNIQUETOKEN")
	mustNotContain(t, body, "summarization input", "FIRST-REQUEST-UNIQUETOKEN", "FIRST-WORK-UNIQUETOKEN", "SYSTEM PROMPT TEXT")

	// The previous summary arrives in its own section and buildLLMContext drops the marker row, so it
	// appears exactly once.
	if n := strings.Count(body, "PREVIOUS-SUMMARY-UNIQUETOKEN"); n != 1 {
		t.Errorf("previous summary sent %d times, want exactly 1", n)
	}
}

// TestMaybeAutoSummarize_SecondPassFoldsSummaryPlusTail runs two auto-summarizations in one run. The
// second folds the previous summary plus the messages after it, never the whole conversation, and the
// summary it installs is the only one either read carries.
func TestMaybeAutoSummarize_SecondPassFoldsSummaryPlusTail(t *testing.T) {
	chdirRepoRoot(t)
	llm := newSummaryLLM()
	defer llm.close()
	te, setup, lc := rollingSetup(t, llm)

	lc.messages = append(lc.messages,
		types.ChatMessage{Role: "user", Content: "ROUND-ONE-REQUEST-UNIQUETOKEN"},
		types.ChatMessage{Role: "assistant", Content: "ROUND-ONE-WORK-UNIQUETOKEN"},
	)

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	answerCompactionHint(t, te, setup, lc, "ROUND-ONE-NOTES")
	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)

	first := llm.last(t)
	mustContain(t, first, "first pass", "ROUND-ONE-REQUEST-UNIQUETOKEN")
	if len(llm.requests()) != 1 {
		t.Fatalf("expected one summarization call, got %d", len(llm.requests()))
	}

	if !strings.Contains(lc.messages[0].Content, "GENERATED-SUMMARY-1") {
		t.Fatalf("system prompt does not carry the first summary:\n%.300s", lc.messages[0].Content)
	}
	lc.messages = append(lc.messages,
		types.ChatMessage{Role: "user", Content: "ROUND-TWO-REQUEST-UNIQUETOKEN"},
		types.ChatMessage{Role: "assistant", Content: "ROUND-TWO-WORK-UNIQUETOKEN"},
	)

	// Before the second pass the model gets the summary plus every message after it, nothing older and
	// no marker row.
	between := buildLLMContext(lc.messages)
	if !strings.Contains(between[0].Content, "GENERATED-SUMMARY-1") {
		t.Fatalf("system message must carry the newest summary: %.200s", between[0].Content)
	}
	for _, m := range between {
		if m.Role == "summarization" {
			t.Error("summarization marker leaked into the LLM context")
		}
		if strings.Contains(m.Content, "ROUND-ONE-") && m.Role != "advisory" {
			t.Errorf("pre-summary message survived into the LLM context: %.80s", m.Content)
		}
	}
	// The reproduction of the cut point is the one place the dropped turns are still read.
	if !slices.ContainsFunc(between, func(m types.ChatMessage) bool {
		return m.Role == "advisory" && strings.Contains(m.Content, "ROUND-ONE-WORK-UNIQUETOKEN")
	}) {
		t.Error("the turns the summary dropped were not reproduced for the model")
	}
	for _, want := range []string{"Proceed", "ROUND-TWO-REQUEST-UNIQUETOKEN", "ROUND-TWO-WORK-UNIQUETOKEN"} {
		if !slices.ContainsFunc(between, func(m types.ChatMessage) bool {
			return strings.Contains(m.Content, want)
		}) {
			t.Errorf("messages since the summary must be kept, missing %q", want)
		}
	}

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	answerCompactionHint(t, te, setup, lc, "ROUND-TWO-NOTES")
	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)

	if len(llm.requests()) != 2 {
		t.Fatalf("expected two summarization calls, got %d", len(llm.requests()))
	}
	second := llm.last(t)
	mustContain(t, second, "second pass",
		"GENERATED-SUMMARY-1",           // folded forward as the previous summary
		"ROUND-TWO-REQUEST-UNIQUETOKEN", // and the messages since that summary
		"ROUND-TWO-WORK-UNIQUETOKEN",
		"User: Proceed", // the injected continuation from the first pass
	)
	mustNotContain(t, second, "second pass", "ROUND-ONE-REQUEST-UNIQUETOKEN", "ROUND-ONE-WORK-UNIQUETOKEN")

	// The newest summary replaces what it folded away and the tail restarts: the continuation from the
	// first pass, and the reproduction of the turns this pass dropped. A read that holds two summaries
	// cannot tell which one its conversation is.
	if got := extractPrevSummary(lc.messages); got != "GENERATED-SUMMARY-2" {
		t.Fatalf("the summary in effect = %q, want the one this pass installed", got)
	}
	if strings.Contains(lc.messages[0].Content, "GENERATED-SUMMARY-1") {
		t.Errorf("the live system prompt still carries the superseded summary:\n%.300s", lc.messages[0].Content)
	}
	after := buildLLMContext(lc.messages)
	if !strings.Contains(after[0].Content, "GENERATED-SUMMARY-2") {
		t.Fatalf("system message must carry the newest summary: %.200s", after[0].Content)
	}
	for _, m := range after {
		if m.Role == "summarization" {
			t.Error("summarization marker leaked into the LLM context")
		}
		if strings.Contains(m.Content, "GENERATED-SUMMARY-1") {
			t.Errorf("the superseded summary leaked into the LLM context: %.80s", m.Content)
		}
		if strings.Contains(m.Content, "ROUND-") && m.Role != "advisory" {
			t.Errorf("folded-away message survived into the LLM context: %.80s", m.Content)
		}
	}
}

// TestFormatChatHistory_AdvisoryIsNotSummarized: an advisory, the turn-boundary LSP note, stays out of the
// summarization input. The model saw it in the turn it belonged to, a diagnostics advisory is temporary by
// design, and a rolling pass re-tells whatever it folds once. Exclusion from the summary is not deletion:
// the row keeps its own role and rebuilds into the live context after a restart (see toAPIMessage), which
// the merge-conflict instructions depend on.
func TestFormatChatHistory_AdvisoryIsNotSummarized(t *testing.T) {
	t.Parallel()
	note := "LSP diagnostics for this turn's changes (1 file with findings):\n\n" +
		"Fix issues in a.go:\n1. line 12, col 5 [compiler]: undefined: widget (error)"

	hist := formatChatHistory([]types.ChatMessage{
		{Role: "system", Content: "SYSTEM"},
		{Role: "user", Content: "wire it up"},
		{Role: "advisory", Content: note},
		{Role: "assistant", Content: "fixed it"},
	}, false)

	if strings.Contains(hist, "widget") {
		t.Errorf("the advisory reached the summarization input:\n%s", hist)
	}
	if strings.Contains(hist, "Environment note") {
		t.Errorf("advisory rendered under any label:\n%s", hist)
	}
	// Excluding one role leaves the rest of the conversation intact.
	mustContain(t, hist, "conversation around the advisory", "wire it up", "fixed it")
}
