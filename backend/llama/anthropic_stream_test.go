package llama

// What the Messages event stream is read into: the frames the loop draws its rows from, the counts it
// prices the turn with, and the endings that decide what happens next.
import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

// streamOf is the whole answer of a Messages call: a thought, a sentence, one tool call streamed a piece at
// a time, and the closing pair that carries the stop reason and the output count.
func streamOf(stopReason string, args ...string) string {
	events := []string{
		`{"type":"ping"}`,
		`{"type":"message_start","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":20,"cache_creation_input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","id":"th_1"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me look"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","id":"txt_1"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello "}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"world"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_9","name":"read_file"}}`,
	}
	for _, piece := range args {
		events = append(events, fmt.Sprintf(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":%q}}`, piece))
	}
	events = append(events,
		`{"type":"content_block_stop","index":2}`,
		fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":42}}`, stopReason),
		`{"type":"message_stop"}`,
	)
	var b strings.Builder
	for _, e := range events {
		b.WriteString(sseEvent(e))
	}
	return b.String()
}

// collected is everything one streaming call handed back.
type collected struct {
	text      strings.Builder
	reasoning strings.Builder
	calls     ToolCallAccumulator
	finishes  []string
	usageSeen []*types.ChatUsage
}

func (c *collected) callback(choice types.ChatChoice) {
	if choice.FinishReason != "" {
		c.finishes = append(c.finishes, choice.FinishReason)
	}
	if choice.Delta.Content != nil {
		c.text.WriteString(*choice.Delta.Content)
	}
	if choice.Delta.ReasoningContent != nil {
		c.reasoning.WriteString(*choice.Delta.ReasoningContent)
	}
	if len(choice.Delta.ToolCalls) > 0 {
		c.calls.Add(choice.Delta.ToolCalls)
	}
}

// TestAnthropicStreamReadsTheAnswerIntoChatFrames: a provider that streams typed blocks leaves the loop the
// same thing a provider that streams choices leaves it — text, reasoning, one tool call merged from its
// pieces under the block index it opened on, a finish reason, and usage from the two frames that each carry
// half of it.
func TestAnthropicStreamReadsTheAnswerIntoChatFrames(t *testing.T) {
	c, _ := messagesServer(t, streamOf("tool_use", `{"pa`, `th":"a.txt"}`))
	var got collected
	usage, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("read it")}, nil,
		got.callback, nil, func(u *types.ChatUsage) { got.usageSeen = append(got.usageSeen, u) })
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}

	if got.text.String() != "hello world" {
		t.Errorf("text = %q, want the two deltas joined", got.text.String())
	}
	if got.reasoning.String() != "let me look" {
		t.Errorf("reasoning = %q, want the thinking delta", got.reasoning.String())
	}
	calls := got.calls.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d tool calls, want one merged from three frames: %+v", len(calls), calls)
	}
	if calls[0].ID != "toolu_9" || calls[0].Function.Name != "read_file" || calls[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Errorf("tool call = %+v, want the id and name from the opening block and the arguments joined", calls[0])
	}
	if len(got.finishes) != 1 || got.finishes[0] != "tool_calls" {
		t.Errorf("finish reasons = %v, want the one tool_use stop mapped to tool_calls", got.finishes)
	}
	if usage == nil {
		t.Fatal("no usage came back")
	}
	if usage.PromptTokens != 125 || usage.PromptTokensDetails.CachedTokens != 20 {
		t.Errorf("prompt tokens = %d (cached %d), want the three input fields summed and the cache read kept",
			usage.PromptTokens, usage.PromptTokensDetails.CachedTokens)
	}
	if usage.CompletionTokens != 42 {
		t.Errorf("completion tokens = %d, want the closing frame's output count", usage.CompletionTokens)
	}
	if len(got.usageSeen) == 0 {
		t.Error("no in-flight usage snapshot reached the caller, so the stats row would stay empty until the call ended")
	}
}

// TestAnthropicUsageTimingsComeFromTheClock: this API reports no processing times, so the two phases of a
// call are measured — the prompt up to the first token, the answer from there to the end.
func TestAnthropicUsageTimingsComeFromTheClock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flush := func(text string) {
			fmt.Fprint(w, sseEvent(text))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		time.Sleep(80 * time.Millisecond)
		flush(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"one"}}`)
		time.Sleep(30 * time.Millisecond)
		flush(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`)
		flush(`{"type":"message_stop"}`)
	}))
	defer server.Close()

	c := NewLlamaClient(server.URL, "claude-test", "off", "")
	c.SetInterface(types.ProviderInterfaceAnthropic)
	usage, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, func(types.ChatChoice) {}, nil, nil)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if usage == nil || usage.PromptMs < 50 {
		t.Errorf("prompt_ms = %v, want the 80ms the provider held before the first token", usage)
	}
	if usage.PredictedMs < 10 {
		t.Errorf("predicted_ms = %d, want the 30ms the answer took", usage.PredictedMs)
	}
}

// TestAnthropicStreamEndings: message_stop is this wire's terminal event, a closing stop_reason stands in
// for it, and an answer that simply stops is ErrStreamAborted — never an empty success.
func TestAnthropicStreamEndings(t *testing.T) {
	cases := []struct {
		name    string
		sse     string
		wantErr error
	}{
		{
			name: "terminal event",
			sse:  sseEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`) + sseEvent(`{"type":"message_stop"}`),
		},
		{
			name: "stop reason without its closing event",
			sse:  sseEvent(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`),
		},
		{
			name:    "no ending at all",
			sse:     sseEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`),
			wantErr: ErrStreamAborted,
		},
		{
			name: "a frame the provider mangled is skipped, not fatal",
			sse:  "data: {not json\n\n" + sseEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`) + sseEvent(`{"type":"message_stop"}`),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := messagesServer(t, tc.sse)
			var got collected
			_, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, got.callback, nil, nil)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("ChatStream: %v", err)
				}
				if strings.Contains(tc.sse, `"text":"hi"`) && got.text.String() != "hi" {
					t.Errorf("text = %q, want the one frame that did decode", got.text.String())
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ChatStream = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestAnthropicStreamStopReasons: the reasons this API ends a turn on arrive under its own names and leave
// under the ones the loop detector reads.
func TestAnthropicStreamStopReasons(t *testing.T) {
	cases := []struct{ provider, want string }{
		{"end_turn", "stop"},
		{"stop_sequence", "stop"},
		{"pause_turn", "stop"},
		{"tool_use", "tool_calls"},
		{"max_tokens", "length"},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			c, _ := messagesServer(t, streamOf(tc.provider, `{}`))
			var got collected
			if _, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, got.callback, nil, nil); err != nil {
				t.Fatalf("ChatStream: %v", err)
			}
			if len(got.finishes) != 1 || got.finishes[0] != tc.want {
				t.Errorf("stop_reason %q reached the loop as %v, want %q", tc.provider, got.finishes, tc.want)
			}
		})
	}
}

// TestAnthropicStreamErrorEvent: a provider that fails after the headers were sent says so in an event, and
// a provider fault is one the retry loop retries.
func TestAnthropicStreamErrorEvent(t *testing.T) {
	c, _ := messagesServer(t, sseEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"par"}}`)+
		sseEvent(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	var got collected
	_, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, got.callback, nil, nil)
	if err == nil {
		t.Fatal("an error event ended the call with no error")
	}
	if !strings.Contains(err.Error(), "overloaded_error") || !strings.Contains(err.Error(), "Overloaded") {
		t.Errorf("error = %q, want the provider's kind and message", err)
	}
	if llmErr := new(LlamaError); errors.As(err, &llmErr) {
		t.Errorf("an in-stream fault read as a status error (%v), which would decide whether it is retried", llmErr)
	}
}

// TestAnthropicRefusalKeepsTheProvidersReason: a non-200 carries the provider's own sentence, and a 4xx
// that blames the request is the one thing the retry loop must not repeat.
func TestAnthropicRefusalKeepsTheProvidersReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: 999999 > 8192"}}`))
	}))
	defer server.Close()

	c := NewLlamaClient(server.URL, "claude-test", "off", "key")
	c.SetInterface(types.ProviderInterfaceAnthropic)
	_, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, func(types.ChatChoice) {}, nil, nil)
	var llmErr *LlamaError
	if !errors.As(err, &llmErr) {
		t.Fatalf("ChatStream = %v, want a LlamaError", err)
	}
	if llmErr.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want the provider's", llmErr.StatusCode)
	}
	if !llmErr.IsRequestRejected() {
		t.Error("a 400 that blames the body reads as retryable, so the same refusal would be asked four times")
	}
	if !strings.Contains(llmErr.Body, "max_tokens: 999999 > 8192") {
		t.Errorf("body = %q, want the provider's own reason", llmErr.Body)
	}
}

// TestAnthropicStreamSilenceCeiling: a Messages stream that stops mid-answer is waited out or ended by the
// provider's ceiling, as a chat-completions stream is.
func TestAnthropicStreamSilenceCeiling(t *testing.T) {
	server, c := silenceServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"one"}}`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	})
	defer server.Close()
	c.SetInterface(types.ProviderInterfaceAnthropic)
	c.waitTick = 10 * time.Millisecond
	c.SetSilencePolicy(100*time.Millisecond, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := c.ChatStream(ctx, []types.ChatMessage{userTurn("hi")}, nil, func(types.ChatChoice) {}, nil, nil)
	var silent *ErrStreamSilent
	if !errors.As(err, &silent) {
		t.Fatalf("ChatStream = %v, want ErrStreamSilent", err)
	}
	if silent.Phase != StreamPhaseMidResponse {
		t.Errorf("phase = %q, want the wait after a token was already streamed", silent.Phase)
	}
}
