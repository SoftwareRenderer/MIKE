package llama

// What a turn reports about its own duration: the provider's numbers when it sends them,
// this process's clock when it does not.
import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"mike/backend/types"
)

// TestChatStream_WallClockTimingFallback splits prompt_ms and predicted_ms from the wall clock when the
// provider sends no Timings, and counts a delta carrying only reasoning as a token: either field name must
// reach the callback in Delta.ReasoningContent and start the clock, or a thinking model reads as a turn
// that never began.
func TestChatStream_WallClockTimingFallback(t *testing.T) {
	tests := []struct {
		name  string
		delta string // raw delta JSON, as the server would send it
		want  string // what one delta must deliver to the callback
	}{
		{"content delta", `{"content":"x"}`, "x"},
		{"vLLM reasoning", `{"reasoning":"thinking hard"}`, "thinking hard"},
		{"llama.cpp reasoning_content", `{"reasoning_content":"thinking hard"}`, "thinking hard"},
		{"both sends canonical only", `{"reasoning_content":"canonical","reasoning":"duplicate"}`, "canonical"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, c := silenceServer(t, func(w http.ResponseWriter, r *http.Request) {
					flusher, ok := w.(http.Flusher)
					if !ok {
						t.Fatal("no flusher")
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")

					// Prompt processing, with no Timings block: the wall-clock split is the only source.
					synctest.Sleep(100 * time.Millisecond)
					for range 3 {
						fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s,\"finish_reason\":null}]}\n\n", tt.delta)
						flusher.Flush()
						synctest.Sleep(20 * time.Millisecond)
					}
					w.Write([]byte(`data: {"usage":{"prompt_tokens":100,"completion_tokens":3,"total_tokens":103}}` + "\n\n"))
					flusher.Flush()
					w.Write([]byte("data: [DONE]\n\n"))
					flusher.Flush()
					<-r.Context().Done()
				})
				defer server.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()

				var delivered strings.Builder
				usage, err := c.ChatStream(ctx, testMessages(), nil, func(choice types.ChatChoice) {
					if choice.Delta.Content != nil {
						delivered.WriteString(*choice.Delta.Content)
					}
					if choice.Delta.ReasoningContent != nil {
						delivered.WriteString(*choice.Delta.ReasoningContent)
					}
				}, nil, nil)
				if err != nil {
					t.Fatalf("ChatStream error: %v", err)
				}
				if got := delivered.String(); got != strings.Repeat(tt.want, 3) {
					t.Errorf("callback received %q, want %q three times", got, tt.want)
				}
				if usage == nil {
					t.Fatal("expected usage, got nil")
				}
				if usage.PromptTokens != 100 || usage.CompletionTokens != 3 {
					t.Errorf("usage = %d prompt / %d completion, want 100/3 from the usage frame",
						usage.PromptTokens, usage.CompletionTokens)
				}

				// Prompt time is firstTokenTime-callStart, so ~0 means a frame looked empty to the
				// client; the bubble moved exactly 100ms before the first token.
				if usage.PromptMs != 100 {
					t.Errorf("prompt_ms = %d, want the 100ms the bubble held before the first token", usage.PromptMs)
				}
				// Gen time is streamEnd-firstTokenTime: three tokens paced at 20ms each.
				if usage.PredictedMs != 60 {
					t.Errorf("predicted_ms = %d, want 60ms for three tokens paced at 20ms", usage.PredictedMs)
				}
			})
		})
	}

}

// TestChatStream_TimingsComeFromWhatTheProviderSends pins the precedence between the sources of a
// turn's timings: a provider's own Timings block is used verbatim, vLLM's metrics block fills what no
// Timings sent, and a server that sends both is read by its Timings. Read the wrong one and every card
// prices the turn with somebody else's clock.
func TestChatStream_TimingsComeFromWhatTheProviderSends(t *testing.T) {
	for _, tc := range []struct {
		name          string
		frames        []string // SSE payloads, each without its "data: " prefix
		wantPromptMs  int64
		wantPredicted int64
	}{
		{
			name: "the provider's Timings block is used verbatim",
			frames: []string{
				`{"timings":{"prompt_n":100,"prompt_ms":50.0,"predicted_n":1,"predicted_ms":30.0,"cache_n":0},"choices":[{"delta":{"content":"hello"},"finish_reason":null}]}`,
				`{"usage":{"prompt_tokens":100,"completion_tokens":1,"total_tokens":101},"timings":{"prompt_n":100,"prompt_ms":50.0,"predicted_n":1,"predicted_ms":30.0,"cache_n":0}}`,
			},
			wantPromptMs: 50, wantPredicted: 30,
		},
		{
			name: "vLLM's metrics block supplies what no Timings sent",
			frames: []string{
				`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}]}`,
				`{"choices":[],"usage":{"prompt_tokens":54,"completion_tokens":6,"total_tokens":60},"metrics":{"time_to_first_token_ms":132.7,"generation_time_ms":44.3,"tokens_per_second":43.4}}`,
			},
			wantPromptMs: 132, wantPredicted: 44,
		},
		{
			name: "Timings win when a server sends both",
			frames: []string{
				`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}],"usage":{"prompt_tokens":100,"completion_tokens":3,"total_tokens":103},"timings":{"cache_n":0,"prompt_n":100,"prompt_ms":50.0,"predicted_n":3,"predicted_ms":30.0},"metrics":{"time_to_first_token_ms":999.0,"generation_time_ms":999.0}}`,
			},
			wantPromptMs: 50, wantPredicted: 30,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, frame := range tc.frames {
					w.Write([]byte("data: " + frame + "\n\n"))
					w.(http.Flusher).Flush()
				}
				w.Write([]byte("data: [DONE]\n\n"))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()

			c := NewLlamaClient(server.URL, "test-model", "off", "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			usage, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil, nil)
			if err != nil {
				t.Fatalf("ChatStream error: %v", err)
			}
			if usage == nil {
				t.Fatal("expected usage, got nil")
			}
			if usage.PromptMs != tc.wantPromptMs {
				t.Errorf("prompt_ms = %d, want %d", usage.PromptMs, tc.wantPromptMs)
			}
			if usage.PredictedMs != tc.wantPredicted {
				t.Errorf("predicted_ms = %d, want %d", usage.PredictedMs, tc.wantPredicted)
			}
		})
	}
}

// TestChatCompletion_TimingsComeFromWhatTheProviderSends is the same precedence on the non-streaming
// path every utility call takes: vLLM's metrics block fills an empty Timings, and with neither source
// the wall clock is split by the token weights — a generated token costs about five times a prompted
// one, and a card that reads 0 ms for both claims the model answered instantly.
func TestChatCompletion_TimingsComeFromWhatTheProviderSends(t *testing.T) {
	for _, tc := range []struct {
		name            string
		payload         string
		delay           time.Duration
		content         string
		wantPromptTok   int
		wantCompletion  int
		wantPromptMs    int64 // 0 = no provider timing: the wall-clock split is the source
		wantPredictedMs int64
	}{
		{
			name: "vLLM's metrics block supplies what no Timings sent",
			payload: `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":54,"completion_tokens":6,"total_tokens":60,"prompt_tokens_details":null},` +
				`"metrics":{"time_to_first_token_ms":93.9,"generation_time_ms":43.9,"tokens_per_second":43.4}}`,
			content: "hi", wantPromptTok: 54, wantCompletion: 6, wantPromptMs: 93, wantPredictedMs: 43,
		},
		{
			name: "the wall clock is split by the token weights",
			payload: `{"choices":[{"message":{"content":"hello world"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`,
			delay: 100 * time.Millisecond, content: "hello world", wantPromptTok: 50, wantCompletion: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, c := silenceServer(t, func(w http.ResponseWriter, r *http.Request) {
					if tc.delay > 0 {
						synctest.Sleep(tc.delay)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.payload))
				})
				defer server.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()

				usage, content, err := c.ChatCompletion(ctx, testMessages(), nil)
				if err != nil {
					t.Fatalf("ChatCompletion error: %v", err)
				}
				if content != tc.content {
					t.Errorf("content = %q, want %q", content, tc.content)
				}
				if usage == nil {
					t.Fatal("expected usage, got nil")
				}
				if usage.PromptTokens != tc.wantPromptTok || usage.CompletionTokens != tc.wantCompletion {
					t.Errorf("usage = %d prompt / %d completion, want %d/%d from the usage block",
						usage.PromptTokens, usage.CompletionTokens, tc.wantPromptTok, tc.wantCompletion)
				}
				if tc.wantPromptMs == 0 {
					// The bubble held 100ms, split 50:(2*5) between prompt and generation.
					if usage.PromptMs < 50 {
						t.Errorf("prompt_ms = %d, expected ~80ms (got too low)", usage.PromptMs)
					}
					if usage.PredictedMs < 5 {
						t.Errorf("predicted_ms = %d, expected ~15ms (got too low)", usage.PredictedMs)
					}
					if total := usage.PromptMs + usage.PredictedMs; total != 100 {
						t.Errorf("total_ms = %d, want the 100ms the bubble held", total)
					}
					return
				}
				if usage.PromptMs != tc.wantPromptMs || usage.PredictedMs != tc.wantPredictedMs {
					t.Errorf("prompt_ms=%d predicted_ms=%d, want %d/%d from metrics",
						usage.PromptMs, usage.PredictedMs, tc.wantPromptMs, tc.wantPredictedMs)
				}
			})
		})
	}

}
