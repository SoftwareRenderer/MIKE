package llama

// The usage the provider reports mid-stream: the counters a running turn shows before it ends,
// and what a stream that never reports any leaves behind.
import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"mike/backend/types"
)

// TestChatStream_OnUsageCallback: in-flight usage snapshots reach the callback
// for both providers' frame shapes — the returned *ChatUsage only exists after
// the stream ends, too late to drive a live counter.
func TestChatStream_OnUsageCallback(t *testing.T) {
	t.Run("llama.cpp per-frame timings produce monotonic snapshots", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// Three frames, each with a larger cumulative predicted_n, as
			// llama.cpp sends per-frame timings.
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"a"}}],"timings":{"cache_n":0,"prompt_n":10,"prompt_ms":5,"predicted_n":1,"predicted_ms":1}}` + "\n\n"))
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"b"}}],"timings":{"cache_n":0,"prompt_n":10,"prompt_ms":5,"predicted_n":2,"predicted_ms":2}}` + "\n\n"))
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"c"}}],"timings":{"cache_n":0,"prompt_n":10,"prompt_ms":5,"predicted_n":3,"predicted_ms":3}}` + "\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
		}))
		defer server.Close()

		c := NewLlamaClient(server.URL, "test-model", "off", "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var snaps []int
		_, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil,
			func(u *types.ChatUsage) { snaps = append(snaps, u.CompletionTokens) })
		if err != nil {
			t.Fatalf("ChatStream error: %v", err)
		}
		if len(snaps) < 3 {
			t.Fatalf("onUsage fired %d times, want >=3 (one per timings frame)", len(snaps))
		}
		for i := 1; i < len(snaps); i++ {
			if snaps[i] < snaps[i-1] {
				t.Fatalf("completion tokens went backwards: %v", snaps)
			}
		}
		if snaps[len(snaps)-1] != 3 {
			t.Errorf("final snapshot = %d, want 3", snaps[len(snaps)-1])
		}
	})

	t.Run("the empty-choices usage frame is usage, not a token", func(t *testing.T) {
		// include_usage makes vLLM send its usage on a frame with "choices":[], which
		// StreamCallback can never deliver (cb fires per choice): onUsage must still see
		// the counts, and the token callback must not fire for a frame that carries no token.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n"))
			w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":54,"completion_tokens":6,"total_tokens":60,"prompt_tokens_details":{"cached_tokens":40}}}` + "\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
		}))
		defer server.Close()

		c := NewLlamaClient(server.URL, "test-model", "off", "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var got *types.ChatUsage
		var tokens int
		usage, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) { tokens++ }, nil,
			func(u *types.ChatUsage) { got = u })
		if err != nil {
			t.Fatalf("ChatStream error: %v", err)
		}
		if got == nil {
			t.Fatal("onUsage never fired for the empty-choices usage frame")
		}
		if got.PromptTokens != 54 || got.CompletionTokens != 6 {
			t.Errorf("onUsage usage = %+v, want prompt=54 completion=6", got)
		}
		if usage == nil {
			t.Fatal("expected usage, got nil")
		}
		if usage.PromptTokens != 54 || usage.CompletionTokens != 6 {
			t.Errorf("returned usage = %+v, want prompt=54 completion=6", usage)
		}
		if usage.PromptTokensDetails.CachedTokens != 40 {
			t.Errorf("cached_tokens = %d, want 40", usage.PromptTokensDetails.CachedTokens)
		}
		if tokens != 1 {
			t.Errorf("token callback calls = %d, want 1 (the empty-choices usage frame must not invoke it)", tokens)
		}
	})

	t.Run("snapshots are independent copies", func(t *testing.T) {
		// The timings path mutates one usage struct in place across frames, so a retained early pointer
		// would see the final frame's values. onUsage hands out copies.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"a"}}],"timings":{"cache_n":0,"prompt_n":1,"prompt_ms":1,"predicted_n":1,"predicted_ms":1}}` + "\n\n"))
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"b"}}],"timings":{"cache_n":0,"prompt_n":1,"prompt_ms":1,"predicted_n":99,"predicted_ms":2}}` + "\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
		}))
		defer server.Close()

		c := NewLlamaClient(server.URL, "test-model", "off", "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var first *types.ChatUsage
		_, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil,
			func(u *types.ChatUsage) {
				if first == nil {
					first = u // retain the FIRST snapshot only
				}
			})
		if err != nil {
			t.Fatalf("ChatStream error: %v", err)
		}
		if first == nil {
			t.Fatal("onUsage never fired")
		}
		if first.CompletionTokens != 1 {
			t.Errorf("retained first snapshot reads %d, want 1 — onUsage handed out the live (in-place-mutated) pointer instead of a copy", first.CompletionTokens)
		}
	})

	t.Run("nil onUsage is accepted", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte(`data: {"choices":[{"delta":{"content":"hi"}}],"timings":{"prompt_n":1,"prompt_ms":1,"predicted_n":1,"predicted_ms":1}}` + "\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
		}))
		defer server.Close()

		c := NewLlamaClient(server.URL, "test-model", "off", "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil, nil); err != nil {
			t.Fatalf("ChatStream with nil onUsage error: %v", err)
		}
	})
}
