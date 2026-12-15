package llama

// The request this client builds and the answer it reads back: what the provider is asked for,
// what is refused before a socket is opened, and what counts as content.
import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mike/backend/types"
)

// TestHasContent covers the deltas hasContent counts as output.
func TestHasContent(t *testing.T) {
	tests := []struct {
		name   string
		choice types.ChatChoice
		want   bool
	}{
		{
			name: "reasoning content",
			choice: types.ChatChoice{
				Delta: types.ChatChoiceDelta{
					ReasoningContent: new("thinking..."),
				},
			},
			want: true,
		},
		{
			name: "text content",
			choice: types.ChatChoice{
				Delta: types.ChatChoiceDelta{
					Content: new("hello"),
				},
			},
			want: true,
		},
		{
			name: "tool call with id and name",
			choice: types.ChatChoice{
				Delta: types.ChatChoiceDelta{
					ToolCalls: []types.ChatToolCall{
						{Index: 0, ID: "call_abc", Function: struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						}{Name: "read_file"}, Type: "function"},
					},
				},
			},
			want: true,
		},
		{
			name: "finish reason only",
			choice: types.ChatChoice{
				Delta:        types.ChatChoiceDelta{},
				FinishReason: "stop",
			},
			want: false,
		},
		{
			name: "empty choice",
			choice: types.ChatChoice{
				Delta: types.ChatChoiceDelta{},
			},
			want: false,
		},
		{
			name: "empty reasoning content",
			choice: types.ChatChoice{
				Delta: types.ChatChoiceDelta{
					ReasoningContent: new(""),
				},
			},
			want: false,
		},
		{
			name: "tool call with only id",
			choice: types.ChatChoice{
				Delta: types.ChatChoiceDelta{
					ToolCalls: []types.ChatToolCall{
						{Index: 0, ID: "call_abc", Function: struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						}{}, Type: "function"},
					},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasContent(tt.choice)
			if got != tt.want {
				t.Errorf("hasContent() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestNormalizeReasoning covers the two reasoning field names. Precedence,
// never concatenation: when both fields are set, reasoning_content wins
// (concatenating would duplicate the text).
func TestNormalizeReasoning(t *testing.T) {
	tests := []struct {
		name        string
		choice      types.ChatChoice
		wantDelta   string // expected *Delta.ReasoningContent ("" = nil)
		wantMessage string // expected *Message.ReasoningContent ("" = nil)
	}{
		{
			name:      "vLLM delta reasoning folds into reasoning_content",
			choice:    types.ChatChoice{Delta: types.ChatChoiceDelta{Reasoning: new("thinking")}},
			wantDelta: "thinking",
		},
		{
			name:      "llama.cpp reasoning_content untouched",
			choice:    types.ChatChoice{Delta: types.ChatChoiceDelta{ReasoningContent: new("thinking")}},
			wantDelta: "thinking",
		},
		{
			name: "both fields: reasoning_content wins, no concatenation",
			choice: types.ChatChoice{Delta: types.ChatChoiceDelta{
				ReasoningContent: new("canonical"),
				Reasoning:        new("duplicate"),
			}},
			wantDelta: "canonical",
		},
		{
			name:      "empty reasoning_content is replaced",
			choice:    types.ChatChoice{Delta: types.ChatChoiceDelta{ReasoningContent: new(""), Reasoning: new("thinking")}},
			wantDelta: "thinking",
		},
		{
			name:      "empty reasoning is not folded",
			choice:    types.ChatChoice{Delta: types.ChatChoiceDelta{Reasoning: new("")}},
			wantDelta: "",
		},
		{
			name:   "neither field set stays nil",
			choice: types.ChatChoice{Delta: types.ChatChoiceDelta{Content: new("hi")}},
		},
		{
			name:        "non-streaming message reasoning folds (vLLM)",
			choice:      types.ChatChoice{Message: types.ChatChoiceMessage{Reasoning: new("thought")}},
			wantMessage: "thought",
		},
		{
			name:        "non-streaming message reasoning_content folds (llama.cpp)",
			choice:      types.ChatChoice{Message: types.ChatChoiceMessage{ReasoningContent: new("thought")}},
			wantMessage: "thought",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			choice := tt.choice
			normalizeReasoning(&choice)

			got := ""
			if choice.Delta.ReasoningContent != nil {
				got = *choice.Delta.ReasoningContent
			} else if tt.wantDelta != "" {
				t.Fatalf("Delta.ReasoningContent = nil, want %q", tt.wantDelta)
			}
			if got != tt.wantDelta {
				t.Errorf("Delta.ReasoningContent = %q, want %q", got, tt.wantDelta)
			}

			gotMsg := ""
			if choice.Message.ReasoningContent != nil {
				gotMsg = *choice.Message.ReasoningContent
			} else if tt.wantMessage != "" {
				t.Fatalf("Message.ReasoningContent = nil, want %q", tt.wantMessage)
			}
			if gotMsg != tt.wantMessage {
				t.Errorf("Message.ReasoningContent = %q, want %q", gotMsg, tt.wantMessage)
			}
		})
	}

	t.Run("nil choice is a no-op", func(t *testing.T) {
		normalizeReasoning(nil)
	})
}

// TestChatCompletion_EmptyContentIsNotAnError: a completion whose budget all went to reasoning
// returns empty text plus usage, not an error. vLLM sends content:null here.
func TestChatCompletion_EmptyContentIsNotAnError(t *testing.T) {
	tests := []struct {
		name    string
		content string // raw JSON value for message.content
	}{
		{"vLLM null content", "null"},
		{"llama.cpp empty string", `""`},
		{"whitespace only", `"   "`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` + tt.content +
					`,"reasoning":"User request: write a commit message"},"finish_reason":"length"}],` +
					"\"usage\":{\"prompt_tokens\":54,\"completion_tokens\":6,\"total_tokens\":60}}"))
			}))
			defer server.Close()

			c := NewLlamaClient(server.URL, "test-model", "off", "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			usage, content, err := c.ChatCompletion(ctx, testMessages(), nil)
			if err != nil {
				t.Fatalf("ChatCompletion returned error %v, want empty content with no error", err)
			}
			if content != "" {
				t.Errorf("content = %q, want empty", content)
			}
			// The usage must still be accounted even though there is no text.
			if usage == nil {
				t.Fatal("usage = nil, want the reported token counts")
			}
			if usage.PromptTokens != 54 || usage.CompletionTokens != 6 {
				t.Errorf("usage = %+v, want prompt=54 completion=6", usage)
			}
		})
	}
}

// reasoningParamsCase: expected reasoning request fields for one effort level.
type reasoningParamsCase struct {
	effort       string
	budgetTokens float64
	budgetSent   bool
	controlSent  bool
	effortSent   string // "" = key absent
	enableThink  bool
}

var reasoningParamCases = []reasoningParamsCase{
	{effort: "default", budgetSent: false, controlSent: false, effortSent: "", enableThink: false},
	{effort: "none", budgetSent: true, budgetTokens: 0, controlSent: false, effortSent: "", enableThink: true},
	// "off" is the legacy name for "none".
	{effort: "off", budgetSent: true, budgetTokens: 0, controlSent: false, effortSent: "", enableThink: true},
	{effort: "low", budgetSent: true, budgetTokens: 512, controlSent: true, effortSent: "low"},
	{effort: "medium", budgetSent: true, budgetTokens: 2048, controlSent: true, effortSent: "medium"},
	{effort: "high", budgetSent: true, budgetTokens: 8192, controlSent: true, effortSent: "high"},
	// "max" is no longer a known level — it passes through verbatim like any custom value.
	{effort: "max", budgetSent: false, controlSent: true, effortSent: "max"},
	// Custom values pass through verbatim (no thinking budget).
	{effort: "xhigh", budgetSent: false, controlSent: true, effortSent: "xhigh"},
	{effort: "4096", budgetSent: false, controlSent: true, effortSent: "4096"},
	{effort: "  xhigh  ", budgetSent: false, controlSent: true, effortSent: "xhigh"},
}

func assertReasoningParams(t *testing.T, captured map[string]any, tc reasoningParamsCase) {
	t.Helper()

	if budget, ok := captured["thinking_budget_tokens"]; !ok {
		if tc.budgetSent {
			t.Errorf("effort=%s: thinking_budget_tokens missing, want %v", tc.effort, tc.budgetTokens)
		}
	} else {
		if !tc.budgetSent {
			t.Errorf("effort=%s: thinking_budget_tokens = %v, want absent", tc.effort, budget)
		} else if got, isNum := budget.(float64); !isNum || got != tc.budgetTokens {
			t.Errorf("effort=%s: thinking_budget_tokens = %v, want %v", tc.effort, budget, tc.budgetTokens)
		}
	}

	if control, ok := captured["reasoning_control"]; !ok {
		if tc.controlSent {
			t.Errorf("effort=%s: reasoning_control missing, want true", tc.effort)
		}
	} else if !tc.controlSent || control != true {
		t.Errorf("effort=%s: reasoning_control = %v, want %v", tc.effort, control, tc.controlSent)
	}

	if effort, ok := captured["reasoning_effort"]; !ok {
		if tc.effortSent != "" {
			t.Errorf("effort=%s: reasoning_effort missing, want %q", tc.effort, tc.effortSent)
		}
	} else if tc.effortSent == "" || effort != tc.effortSent {
		t.Errorf("effort=%s: reasoning_effort = %v, want %q", tc.effort, effort, tc.effortSent)
	}

	if tc.enableThink {
		kwargs, ok := captured["chat_template_kwargs"].(map[string]any)
		if !ok {
			t.Errorf("effort=%s: chat_template_kwargs missing", tc.effort)
		} else if kwargs["enable_thinking"] != false {
			t.Errorf("effort=%s: enable_thinking = %v, want false", tc.effort, kwargs["enable_thinking"])
		}
	} else if _, ok := captured["chat_template_kwargs"]; ok {
		t.Errorf("effort=%s: chat_template_kwargs present, want absent", tc.effort)
	}
}

// TestChatStream_ReasoningParams: reasoning request fields per effort level (streaming).
func TestChatStream_ReasoningParams(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]\n\n"))
		flusher.Flush()
		w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	for _, tc := range reasoningParamCases {
		t.Run(tc.effort, func(t *testing.T) {
			captured = nil
			c := NewLlamaClient(server.URL, "test-model", tc.effort, "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, err := c.ChatStream(ctx, testMessages(), nil, func(choice types.ChatChoice) {}, nil, nil); err != nil {
				t.Fatalf("ChatStream error: %v", err)
			}
			if captured == nil {
				t.Fatal("no request captured")
			}
			assertReasoningParams(t, captured, tc)
		})
	}
}

// TestChatStream_StreamOptionsRequestsUsage covers the streaming request asking for the usage block: vLLM
// omits usage from a streamed response unless stream_options.include_usage is set, so a request that
// forgets it reports no tokens, no cost and no timings for the turn.
func TestChatStream_StreamOptionsRequestsUsage(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	c := NewLlamaClient(server.URL, "test-model", "off", "")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil, nil); err != nil {
		t.Fatalf("ChatStream error: %v", err)
	}

	opts, ok := captured["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("stream_options = %#v, want an object", captured["stream_options"])
	}
	if opts["include_usage"] != true {
		t.Errorf("stream_options.include_usage = %#v, want true", opts["include_usage"])
	}
}

// TestChatCompletion_ReasoningParams: same, on the non-streaming path.
func TestChatCompletion_ReasoningParams(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	for _, tc := range reasoningParamCases {
		t.Run(tc.effort, func(t *testing.T) {
			captured = nil
			c := NewLlamaClient(server.URL, "test-model", tc.effort, "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, _, err := c.ChatCompletion(ctx, testMessages(), nil); err != nil {
				t.Fatalf("ChatCompletion error: %v", err)
			}
			if captured == nil {
				t.Fatal("no request captured")
			}
			assertReasoningParams(t, captured, tc)
		})
	}
}

// hitCountingServer counts requests so guard tests can assert the server is never hit.
func hitCountingServer(hits *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
}

// TestNoUserMessageIsRefusedBeforeTheSocket: a chat template errors on a request with no user
// message, so each path refuses it itself — and a request that reaches the provider is a turn somebody
// pays for.
func TestNoUserMessageIsRefusedBeforeTheSocket(t *testing.T) {
	for _, path := range []string{"completion", "stream"} {
		t.Run(path, func(t *testing.T) {
			var hits atomic.Int32
			server := hitCountingServer(&hits)
			defer server.Close()

			c := NewLlamaClient(server.URL, "test-model", "off", "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			send := func(messages []types.ChatMessage) error {
				if path == "stream" {
					_, err := c.ChatStream(ctx, messages, nil, func(types.ChatChoice) {}, nil, nil)
					return err
				}
				_, _, err := c.ChatCompletion(ctx, messages, nil)
				return err
			}

			// System-only messages must be rejected before any request is sent.
			err := send([]types.ChatMessage{{Role: "system", Content: "hi"}})
			if err == nil {
				t.Fatal("expected error for system-only messages, got nil")
			}
			if !strings.Contains(err.Error(), "no user message") {
				t.Fatalf("unexpected error: %v", err)
			}

			// Empty/nil messages must also be rejected.
			if err := send(nil); err == nil {
				t.Fatal("expected error for empty messages, got nil")
			}

			if got := hits.Load(); got != 0 {
				t.Errorf("server hit %d times, want 0", got)
			}
		})
	}
}
