package llama

// The non-streaming Messages call: the shape the utility turns — titles, labels, summaries, subtask
// scheduling — take, and what comes back when the model answers with thinking alone.
import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestAnthropicCompletionReturnsTheAnswerText(t *testing.T) {
	c, rec := messagesServerAnswering(t, messageFakes{completion: `{
		"content":[
			{"type":"thinking","thinking":"let me phrase it","signature":"sig"},
			{"type":"text","text":"Short Title"},
			{"type":"text","text":"second block"}
		],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":80,"cache_read_input_tokens":20,"output_tokens":5}
	}`})

	usage, text, err := c.ChatCompletion(t.Context(), []types.ChatMessage{{Role: "system", Content: "summarize"}, userTurn("do it")}, nil)
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if text != "Short Title\nsecond block" {
		t.Errorf("text = %q, want the text blocks only, in order", text)
	}
	if usage == nil || usage.PromptTokens != 100 || usage.PromptTokensDetails.CachedTokens != 20 || usage.CompletionTokens != 5 {
		t.Errorf("usage = %+v, want the input fields summed and the output count kept", usage)
	}

	var sent sentRequest
	if err := json.Unmarshal([]byte(rec.raw), &sent); err != nil {
		t.Fatalf("decode the posted body: %v", err)
	}
	if sent.Stream == nil || *sent.Stream {
		t.Errorf("stream = %v, want false: a utility call waits for one answer", sent.Stream)
	}
	if sent.System != "summarize" {
		t.Errorf("system = %q, want the prompt hoisted out of the turns", sent.System)
	}
}

// A model that spends its whole budget thinking returns no text. That is a completion with real usage, not
// a fault: callers already answer an empty text with their own fallback.
func TestAnthropicCompletionOfATurnThatOnlyThought(t *testing.T) {
	c, _ := messagesServerAnswering(t, messageFakes{completion: `{
		"content":[{"type":"thinking","thinking":"hmm","signature":"s"}],
		"stop_reason":"max_tokens",
		"usage":{"input_tokens":10,"output_tokens":512}
	}`})

	usage, text, err := c.ChatCompletion(t.Context(), []types.ChatMessage{userTurn("hi")}, nil)
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if text != "" {
		t.Errorf("text = %q, want empty", text)
	}
	if usage == nil || usage.CompletionTokens != 512 {
		t.Errorf("usage = %+v, want the tokens the thinking cost", usage)
	}
}

func TestAnthropicCompletionRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	}))
	defer server.Close()

	c := NewLlamaClient(server.URL, "claude-test", "off", "")
	c.SetInterface(types.ProviderInterfaceAnthropic)
	_, _, err := c.ChatCompletion(t.Context(), []types.ChatMessage{userTurn("hi")}, nil)
	var llmErr *LlamaError
	if !errors.As(err, &llmErr) {
		t.Fatalf("ChatCompletion = %v, want a LlamaError", err)
	}
	if !llmErr.IsRateLimit() {
		t.Error("a 429 must still read as a rate limit: the backoff waits for the provider's own Retry-After")
	}
	if !strings.Contains(llmErr.Body, "slow down") {
		t.Errorf("body = %q, want the provider's reason", llmErr.Body)
	}
}
