package exec

import (
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestReportedConversationDoesNotSubtractHistoricalToolBatch(t *testing.T) {
	t.Parallel()
	lc := &loopContext{
		messages: []types.ChatMessage{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "hello"},
			{Role: "assistant", ToolCalls: []types.ToolCallMsg{{ID: "old"}}},
			{Role: "tool", Content: filler(1000, "aa"), ToolCallID: "old"},
			{Role: "assistant", Content: "final answer"},
			{Role: "user", Content: "next input"},
		},
		usage: &types.ChatUsage{PromptTokens: 5000},
	}
	want := 5000 + estimatePromptTokens(lc.messages[4:])
	if got := reportedConversation(lc); got != want {
		t.Fatalf("reportedConversation() = %d, want %d; the historical tool batch was subtracted again", got, want)
	}
}

func TestRequestSplitKeepsHistoricalToolBatchInConversation(t *testing.T) {
	t.Parallel()
	messages := []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: "hello"},
		{Role: "assistant", ToolCalls: []types.ToolCallMsg{{ID: "old"}}},
		{Role: "tool", Content: filler(1000, "aa"), ToolCallID: "old"},
		{Role: "assistant", Content: "final answer"},
		{Role: "user", Content: "next input"},
	}
	total, history := requestSplit(messages)
	if history != total {
		t.Fatalf("requestSplit() history = %d, want %d; a historical tool batch was excluded", history, total)
	}
}

func TestFitRequestDropsOldestTurnWhenHintWouldOverflow(t *testing.T) {
	te, setup, lc := gateSetup(t, 1600)
	oldUser := filler(600, "old")
	oldAssistant := filler(600, "older")
	newUser := filler(600, "new")
	newAssistant := filler(600, "newer")
	lc.messages = []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: oldUser},
		{Role: "assistant", Content: oldAssistant},
		{Role: "user", Content: newUser},
		{Role: "assistant", Content: newAssistant},
		{Role: "user", Content: compactionHintText(setup.task.ID)},
	}

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if got, budget := estimatePromptTokens(sent), outboundPromptBudget(1600, defaultSummarizeThreshold); got > budget {
		t.Fatalf("hint request = %d tokens, want at most the %d-token outbound ceiling", got, budget)
	}
	joined := ""
	for _, message := range sent {
		joined += message.Content + "\n"
	}
	if strings.Contains(joined, oldUser) || strings.Contains(joined, oldAssistant) {
		t.Error("the oldest turn was not dropped first")
	}
	if !strings.Contains(joined, newUser) || !strings.Contains(joined, newAssistant) {
		t.Error("a newer turn was dropped before the oldest turn")
	}
	if !strings.Contains(joined, compactionHintText(setup.task.ID)) {
		t.Error("the compaction hint was dropped")
	}
}

func TestSummarizeContextBoundsOversizedRequest(t *testing.T) {
	chdirRepoRoot(t)
	te := newTestExecutor(t)
	requestCh := make(chan []types.ChatMessage, 1)
	requestErrCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			requestErrCh <- err
			return
		}
		var payload struct {
			Messages []types.ChatMessage `json:"messages"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			requestErrCh <- err
			return
		}
		requestCh <- payload.Messages
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"summary"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer server.Close()

	providers := fmt.Sprintf(`[{"id":1,"kind":"llm","url":%q,"models":[{"name":"test-model","context_window":1000}]}]`, server.URL)
	if err := te.store.SetConfigValue("providers", providers); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	messages := []types.ChatMessage{
		{Role: "system", Content: "system prompt"},
		{Role: "user", Content: filler(300, "ou!")},
		{Role: "assistant", Content: filler(300, "oa!")},
		{Role: "user", Content: filler(300, "mu!")},
		{Role: "assistant", Content: filler(300, "ma!")},
		{Role: "user", Content: filler(300, "nu!")},
		{Role: "assistant", Content: filler(300, "na!")},
	}
	if _, err := te.summarize.summarizeContext(t.Context(), "task", messages, server.URL, "test-model", "", conversationIntact); err != nil {
		t.Fatalf("summarizeContext() error = %v", err)
	}

	var sent []types.ChatMessage
	select {
	case sent = <-requestCh:
	case err := <-requestErrCh:
		t.Fatalf("decode provider request: %v", err)
	default:
		t.Fatal("the summarization provider was not called")
	}
	if got := estimatePromptTokens(sent); got > 1000 {
		t.Errorf("summarization request = %d tokens, want at most the 1000-token window", got)
	}
	if len(sent) != 2 {
		t.Fatalf("summarization request has %d messages, want system and user", len(sent))
	}
	for _, marker := range []string{"ou!", "oa!", "mu!", "ma!"} {
		if strings.Contains(sent[1].Content, marker) {
			t.Errorf("summarization retained an older turn marker %q", marker)
		}
	}
	for _, marker := range []string{"nu!", "na!"} {
		if !strings.Contains(sent[1].Content, marker) {
			t.Errorf("summarization dropped the newest turn marker %q", marker)
		}
	}
}
