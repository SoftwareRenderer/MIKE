package exec

import (
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"mike/backend/types"
)

func runProviderBoundaryTurn(t *testing.T, window, reported int, makeMessages func(string) []types.ChatMessage) ([]types.ChatMessage, *TaskExecutor, *taskExecSetup, *loopContext) {
	t.Helper()
	chdirRepoRoot(t)
	te, setup, lc := gateSetup(t, window)
	lc.messages = makeMessages(setup.task.ID)
	if reported > 0 {
		lc.usage = &types.ChatUsage{PromptTokens: reported}
	} else {
		lc.usage = nil
	}

	requestCh := make(chan []types.ChatMessage, 4)
	requestErrCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			requestErrCh <- err
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var payload struct {
			Messages []types.ChatMessage `json:"messages"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			requestErrCh <- err
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestCh <- payload.Messages
		sseText(w, "done")
	}))
	t.Cleanup(server.Close)

	lc.silence = te.newStreamSilenceWatcher(setup.projectID, setup.task.ID)
	lc.client = te.newLlamaClient(server.URL, "test-model", "off", "", lc.silence)
	lc.mc.set(server.URL, "test-model")
	lc.cost = &sessionCostLedger{}
	setup.serverURL = server.URL
	setup.modelName = "test-model"
	setup.task.LlamaServerURL = server.URL
	setup.task.ModelName = "test-model"

	if outcome := te.streamTurn(setup, lc, server.URL, "test-model"); outcome != streamSettled {
		rows, _ := te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
		t.Fatalf("streamTurn() outcome = %v, want streamSettled; stored rows = %+v", outcome, rows)
	}
	select {
	case sent := <-requestCh:
		return sent, te, setup, lc
	case err := <-requestErrCh:
		t.Fatalf("decode provider request: %v", err)
	default:
		t.Fatal("the provider was not called")
	}
	return nil, nil, nil, nil
}

func TestHintProviderBoundaryBoundsHistoricalToolResults(t *testing.T) {
	var estimatedBeforeAnswer int
	sent, te, setup, _ := runProviderBoundaryTurn(t, 1000, 900, func(taskID string) []types.ChatMessage {
		call := types.ToolCallMsg{ID: "old-call", Type: "function"}
		call.Function.Name = types.ToolReadFile
		call.Function.Arguments = `{"path":"old.go"}`
		messages := []types.ChatMessage{
			{Role: "system", Content: "system"},
			{Role: "user", Content: filler(100, "ou!")},
			{Role: "assistant", ToolCalls: []types.ToolCallMsg{call}},
			{Role: "tool", ToolCallID: "old-call", Content: filler(700, "or!")},
			{Role: "assistant", Content: filler(300, "tx!")},
			{Role: "user", Content: compactionHintText(taskID)},
		}
		estimatedBeforeAnswer = estimatePromptTokens(messages[:4])
		return messages
	})
	if estimatedBeforeAnswer >= 900 {
		t.Fatalf("fixture estimate before answer = %d, want below reported usage 900", estimatedBeforeAnswer)
	}

	if got, budget := estimatePromptTokens(sent), outboundPromptBudget(1000, defaultSummarizeThreshold); got > budget {
		t.Errorf("outbound hint request = %d tokens, want at most %d", got, budget)
	}
	want := []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "assistant", Content: filler(300, "tx!")},
		{Role: "user", Content: compactionHintText(setup.task.ID)},
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("outbound request = %+v, want exactly %+v", sent, want)
	}
	rows, err := te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		t.Fatalf("read stored rows: %v", err)
	}
	for _, row := range rows {
		if row.Role == "error" && strings.Contains(row.Content, "llm_request_rejected") {
			t.Errorf("provider refusal was recorded: %s", row.Content)
		}
	}
}

func TestHintProviderBoundaryBoundsNonToolOverflow(t *testing.T) {
	sent, _, setup, _ := runProviderBoundaryTurn(t, 900, 0, func(taskID string) []types.ChatMessage {
		return []types.ChatMessage{
			{Role: "system", Content: "system"},
			{Role: "user", Content: filler(500, "ou!")},
			{Role: "assistant", Content: filler(500, "oa!")},
			{Role: "user", Content: filler(300, "nu!")},
			{Role: "assistant", Content: filler(300, "na!")},
			{Role: "user", Content: compactionHintText(taskID)},
		}
	})

	if got, budget := estimatePromptTokens(sent), outboundPromptBudget(900, defaultSummarizeThreshold); got > budget {
		t.Errorf("outbound hint request = %d tokens, want at most %d", got, budget)
	}
	want := []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: filler(300, "nu!")},
		{Role: "assistant", Content: filler(300, "na!")},
		{Role: "user", Content: compactionHintText(setup.task.ID)},
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("outbound request = %+v, want exactly %+v", sent, want)
	}
}
