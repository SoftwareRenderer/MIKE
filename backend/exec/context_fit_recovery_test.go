package exec

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"mike/backend/types"
)

func contextRefusedByProvider(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprint(w, `{"error":{"message":"This model's maximum context length is 262144 tokens. However, your prompt contains 262246 input tokens, which exceeds this limit even without any output tokens. Please reduce the length of the input prompt. (parameter=input_tokens, value=262246)","type":"BadRequestError","param":"input_tokens","code":400}}`)
}

func runContextRecoveryTurn(t *testing.T, window int, messages []types.ChatMessage, answers ...func(http.ResponseWriter)) (streamOutcome, [][]types.ChatMessage, *TaskExecutor, *taskExecSetup, *loopContext) {
	t.Helper()
	if len(answers) == 0 {
		t.Fatal("a provider answer is required")
	}
	chdirRepoRoot(t)
	te, setup, lc := gateSetup(t, window)
	lc.messages = messages
	lc.usage = nil
	lc.reportedPrompt = 0

	requestCh := make(chan []types.ChatMessage, 64)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []types.ChatMessage `json:"messages"`
		}
		if err := json.UnmarshalRead(r.Body, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestCh <- payload.Messages
		n := int(calls.Add(1)) - 1
		if n >= len(answers) {
			n = len(answers) - 1
		}
		answers[n](w)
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

	outcome := te.streamTurn(setup, lc, server.URL, "test-model")
	var requests [][]types.ChatMessage
	for {
		select {
		case request := <-requestCh:
			requests = append(requests, request)
		default:
			return outcome, requests, te, setup, lc
		}
	}
}

func contextRecoveryMessages() []types.ChatMessage {
	return []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: filler(120, "old-user")},
		{Role: "assistant", Content: filler(120, "old-assistant")},
		{Role: "user", Content: filler(120, "new-user")},
		{Role: "assistant", Content: filler(120, "new-assistant")},
		{Role: "user", Content: "latest request"},
	}
}

func TestContextRefusalRetriesOnceWithSmallerRequest(t *testing.T) {
	messages := contextRecoveryMessages()
	outcome, requests, _, _, lc := runContextRecoveryTurn(t, 1000, messages,
		contextRefusedByProvider,
		func(w http.ResponseWriter) { sseText(w, "recovered") },
	)

	if outcome != streamSettled {
		t.Fatalf("streamTurn() outcome = %v, want streamSettled", outcome)
	}
	if len(requests) != 2 {
		t.Fatalf("provider calls = %d, want one refused call and one recovery call", len(requests))
	}
	if got, before := estimatePromptTokens(requests[1]), estimatePromptTokens(requests[0]); got >= before {
		t.Errorf("recovery request = %d tokens, first request = %d; want a smaller request", got, before)
	}
	if !requestHasUser(requests[1]) {
		t.Error("recovery request has no user message")
	}
	for _, message := range requests[1] {
		if strings.Contains(message.Content, "old-user") {
			t.Error("recovery request kept the oldest removable user turn")
		}
	}
	if !reflect.DeepEqual(lc.messages, messages) {
		t.Error("recovery changed the preserved conversation instead of only its outbound copy")
	}
}

func TestSmallerRequestAfterRefusalKeepsLatestUser(t *testing.T) {
	te, setup, lc := gateSetup(t, 300)
	lc.usage = nil
	lc.reportedPrompt = 0
	lc.messages = []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: filler(30, "old-user")},
		{Role: "assistant", Content: filler(500, "old-assistant")},
		{Role: "user", Content: "latest user"},
	}
	current := buildLLMContext(lc.messages)

	smaller, err := te.smallerRequestAfterRefusal(setup, lc, current)
	if err != nil {
		t.Fatalf("smallerRequestAfterRefusal() error = %v", err)
	}
	if !requestHasUser(smaller) || smaller[len(smaller)-1].Content != "latest user" {
		t.Errorf("recovery request lost the latest user turn: %+v", smaller)
	}
	if estimatePromptTokens(smaller) >= estimatePromptTokens(current) {
		t.Error("recovery request was not smaller")
	}
}

func TestContextRefusalDoesNotRetryAfterSecondRefusal(t *testing.T) {
	outcome, requests, te, setup, _ := runContextRecoveryTurn(t, 1000, contextRecoveryMessages(),
		contextRefusedByProvider,
		contextRefusedByProvider,
		func(w http.ResponseWriter) { sseText(w, "must not be requested") },
	)

	if outcome != streamStopped {
		t.Errorf("streamTurn() outcome = %v, want streamStopped", outcome)
	}
	if len(requests) != 2 {
		t.Errorf("provider calls = %d, want exactly two after the second context refusal", len(requests))
	}
	row := mustGetTask(t, te, setup.task.ID)
	if row.ExecutionState != types.ExecStateFailed || row.Status != types.StatusReview {
		t.Errorf("after repeated context refusal: execution=%q status=%q, want failed/review", row.ExecutionState, row.Status)
	}
	msgs := mustMessages(t, te, setup.task.ID, setup.task.CurrentThreadID)
	if !strings.Contains(lastErrorRow(msgs), "llm_request_rejected") {
		t.Errorf("error row = %q, want the provider refusal to remain visible", lastErrorRow(msgs))
	}
}

func TestContextRefusalWithoutSmallerTurnStaysOneCall(t *testing.T) {
	outcome, requests, _, _, _ := runContextRecoveryTurn(t, 1000, []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: "latest request"},
	}, contextRefusedByProvider,
		func(w http.ResponseWriter) { sseText(w, "must not be requested") },
	)

	if outcome != streamStopped {
		t.Errorf("streamTurn() outcome = %v, want streamStopped", outcome)
	}
	if len(requests) != 1 {
		t.Errorf("provider calls = %d, want one when no smaller request exists", len(requests))
	}
}

func TestOrdinaryRefusalDoesNotUseContextRecovery(t *testing.T) {
	outcome, requests, _, _, _ := runContextRecoveryTurn(t, 1000, contextRecoveryMessages(),
		refusedByProvider(http.StatusBadRequest, "malformed request"),
		func(w http.ResponseWriter) { sseText(w, "must not be requested") },
	)

	if outcome != streamStopped {
		t.Errorf("streamTurn() outcome = %v, want streamStopped", outcome)
	}
	if len(requests) != 1 {
		t.Errorf("provider calls = %d, want one ordinary refusal and no recovery", len(requests))
	}
}
