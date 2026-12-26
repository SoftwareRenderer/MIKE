package llama

// A provider's refusal: the status class it lands in, the Retry-After it may carry, and what the
// caller is told to do about it.
import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"mike/backend/types"
)

// TestLlamaError_StatusCodeClasses pins which refusals end the run at once and which pay a rate-limit
// backoff. A 4xx a later call could get an answer from must stay retryable, or a rate-limited provider
// kills the task; a malformed request retried is the same refusal paid again.
func TestLlamaError_StatusCodeClasses(t *testing.T) {
	for _, tc := range []struct {
		code        int
		rejected    bool
		rateLimited bool
	}{
		{code: 200},
		{code: 400, rejected: true},
		{code: 401, rejected: true},
		{code: 403, rejected: true},
		{code: 404, rejected: true},
		{code: 408}, // a timeout a later call can answer
		{code: 413, rejected: true},
		{code: 422, rejected: true},
		{code: 429, rateLimited: true}, // retry, with the server's own wait
		{code: 500},
		{code: 502},
		{code: 503},
	} {
		e := &LlamaError{StatusCode: tc.code}
		if got := e.IsRequestRejected(); got != tc.rejected {
			t.Errorf("IsRequestRejected(%d) = %v, want %v", tc.code, got, tc.rejected)
		}
		if got := e.IsRateLimit(); got != tc.rateLimited {
			t.Errorf("IsRateLimit(%d) = %v, want %v", tc.code, got, tc.rateLimited)
		}
	}
}

func TestLlamaError_ContextWindowExceeded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  *LlamaError
		want bool
	}{
		{
			name: "input token parameter",
			err:  &LlamaError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"maximum context length exceeded","type":"BadRequestError","param":"input_tokens","code":400}}`},
			want: true,
		},
		{
			name: "message alone is not a classification",
			err:  &LlamaError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"maximum context length exceeded","param":null}}`},
		},
		{
			name: "another request parameter",
			err:  &LlamaError{StatusCode: http.StatusBadRequest, Body: `{"error":{"param":"messages"}}`},
		},
		{
			name: "rate limit remains a rate limit",
			err:  &LlamaError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"param":"input_tokens"}}`},
		},
		{
			name: "malformed body",
			err:  &LlamaError{StatusCode: http.StatusBadRequest, Body: `not JSON`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.IsContextWindowExceeded(); got != tc.want {
				t.Errorf("IsContextWindowExceeded() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  time.Duration
	}{
		{"empty", "", 0},
		{"seconds", "120", 120 * time.Second},
		{"seconds with spaces", "  30  ", 30 * time.Second},
		{"zero", "0", 0},
		{"http date", time.Now().Add(5 * time.Minute).UTC().Format(http.TimeFormat), 5 * time.Minute},
		{"garbage", "not-a-duration", 0},
		{"negative", "-10", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseRetryAfter(tc.input)
			// Allow small tolerance for the HTTP-date case (time.Until).
			if diff := got - tc.want; diff < -2*time.Second || diff > 2*time.Second {
				t.Errorf("parseRetryAfter(%q) = %v, want ~%v", tc.input, got, tc.want)
			}
		})
	}
}

// TestRefusedResponsesComeBackAsLlamaErrors: the retry loop decides by the status code and the
// Retry-After header, so a refusal has to survive the client as those two plus MIKE's own sentence —
// both on the path a task runs and on the one every utility call takes.
func TestRefusedResponsesComeBackAsLlamaErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "15")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":"Rate limit exceeded"}`))
	}))
	defer server.Close()

	const wantText = `llama error 429: {"error":"Rate limit exceeded"}`

	t.Run("stream", func(t *testing.T) {
		c := NewLlamaClient(server.URL, "test-model", "off", "")
		_, err := c.ChatStream(t.Context(), testMessages(), nil, func(types.ChatChoice) {}, nil, nil)
		assertRateLimited(t, err, wantText)
	})

	t.Run("completion", func(t *testing.T) {
		c := NewLlamaClient(server.URL, "test-model", "off", "")
		_, _, err := c.ChatCompletion(t.Context(), testMessages(), nil)
		assertRateLimited(t, err, wantText)
	})
}

func assertRateLimited(t *testing.T, err error, wantText string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var le *LlamaError
	if !errors.As(err, &le) {
		t.Fatalf("expected *LlamaError, got %T: %v", err, err)
	}
	if le.StatusCode != http.StatusTooManyRequests {
		t.Errorf("StatusCode = %d, want 429", le.StatusCode)
	}
	if !le.IsRateLimit() {
		t.Error("expected IsRateLimit() = true for 429")
	}
	if le.RetryAfter != 15*time.Second {
		t.Errorf("RetryAfter = %v, want 15s from the header", le.RetryAfter)
	}
	if le.Error() != wantText {
		t.Errorf("Error() = %q, want %q", le.Error(), wantText)
	}
}
