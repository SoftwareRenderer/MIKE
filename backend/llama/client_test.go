package llama

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"mike/backend/httputil"
	"mike/backend/types"
)

// silenceServer is the streaming provider fake for a synctest bubble: `httptest.NewTestServer` speaks on
// the in-memory network, so the handler's quiet stretch is a duration the test sets and the client's
// silence policy measures it exactly. The client keeps the production stream transport; only its dialer
// is the fake network's.
func silenceServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *LlamaClient) {
	t.Helper()
	server := httptest.NewTestServer(t, handler)
	stream := httputil.NewStreamClient().Transport.(*http.Transport)
	fake := server.Client().Transport.(*http.Transport)
	dial := stream.Clone()
	dial.DialContext = fake.DialContext
	c := NewLlamaClient(server.URL, "test-model", "off", "")
	c.httpClient = &http.Client{Transport: dial}
	return server, c
}

// TestChatStream_SilenceCeilingEndsStream: a stream that goes quiet past the ceiling the caller set ends
// with ErrStreamSilent naming the silence. It must not read as "deadline exceeded", which names a
// timeout this product does not have.
func TestChatStream_SilenceCeilingEndsStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("no flusher")
			return // unreachable, satisfies compiler
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\n"))
		flusher.Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	c := NewLlamaClient(server.URL, "test-model", "off", "")
	c.waitTick = 10 * time.Millisecond
	c.SetSilencePolicy(100*time.Millisecond, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_, err := c.ChatStream(ctx, testMessages(), nil, func(choice types.ChatChoice) {}, nil, nil)
	var silent *ErrStreamSilent
	if !errors.As(err, &silent) {
		t.Fatalf("expected ErrStreamSilent, got: %v", err)
	}
	if silent.Phase != StreamPhaseMidResponse {
		t.Errorf("phase = %q, want %q: a token had arrived", silent.Phase, StreamPhaseMidResponse)
	}
	if silent.Silent < 100*time.Millisecond {
		t.Errorf("silent = %v, want at least the 100ms ceiling", silent.Silent)
	}
	if strings.Contains(err.Error(), "deadline") {
		t.Errorf("the sentence still blames a deadline: %v", err)
	}
}

// TestChatStream_SilenceBeforeFirstTokenIsWaitedOut is the case a 74k prompt produces: the provider
// accepts the request and says nothing while it works. Silence is announced and the call is ended
// by the caller's context, never by the silence itself.
func TestChatStream_SilenceBeforeFirstTokenIsWaitedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, c := silenceServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		})
		defer server.Close()
		c.noticeFirstTok = 30 * time.Millisecond
		c.waitTick = 10 * time.Millisecond
		var phases atomic.Value
		c.SetSilencePolicy(0, func(silent time.Duration, phase string) {
			phases.Store(phase)
		})

		ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
		defer cancel()

		_, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil, nil)
		if got, _ := phases.Load().(string); got != StreamPhaseFirstToken {
			t.Errorf("announced phase = %q, want %q", got, StreamPhaseFirstToken)
		}
		if _, ok := errors.AsType[*ErrStreamSilent](err); ok {
			t.Errorf("a caller-less ceiling ended the call: %v", err)
		}
	})

}

// TestChatStream_SilenceThatResumesCompletes: a provider that goes quiet and then finishes is a
// successful response, and the notice sent while it was quiet is not an error.
func TestChatStream_SilenceThatResumesCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, c := silenceServer(t, func(w http.ResponseWriter, r *http.Request) {
			f, ok := w.(http.Flusher)
			if !ok {
				t.Fatal("no flusher")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
			f.Flush()
			synctest.Sleep(90 * time.Millisecond) // longer than the notice floor, shorter than any ceiling
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\ndata: [DONE]\n\n")
			f.Flush()
		})
		defer server.Close()
		c.noticeMidResp = 30 * time.Millisecond
		c.waitTick = 10 * time.Millisecond
		var notices atomic.Int32 // the notice hears on the watcher goroutine, not on this one
		c.SetSilencePolicy(0, func(time.Duration, string) { notices.Add(1) })

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		if _, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil, nil); err != nil {
			t.Fatalf("a resumed stream must complete, got: %v", err)
		}
		if notices.Load() == 0 {
			t.Error("the silent stretch was never announced")
		}
	})

}

// TestChatStream_TimedOutRace closes the connection as the idle timer expires. This is the whole
// concurrency surface of `backend/llama` that the gate sees: the repetition here is not what proves the
// race, the detector is, so the package belongs in RACE_PKGS and a small count is enough here.
func TestChatStream_TimedOutRace(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go handleRaceConn(t, conn)
		}
	})

	c := NewLlamaClient("http://"+listener.Addr().String(), "test-model", "off", "")
	c.SetSilencePolicy(50*time.Millisecond, nil)

	for range 20 {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		_, _ = c.ChatStream(ctx, testMessages(), nil, func(choice types.ChatChoice) {}, nil, nil)
		cancel()
	}

	listener.Close()
	wg.Wait()
}

func handleRaceConn(t *testing.T, conn net.Conn) {
	defer conn.Close()
	buf := make([]byte, 4096)
	_, _ = conn.Read(buf)
	conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\n\r\n"))
	conn.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n"))
	time.Sleep(55 * time.Millisecond)
}

// testMessages returns the shortest message list that passes the user-role guard.
func testMessages() []types.ChatMessage {
	return []types.ChatMessage{{Role: "user", Content: "hi"}}
}

// A stream that ends without its terminal frame came from a provider that died, not one that
// finished. Reported as a successful empty completion, it is retried by nobody.
func TestChatStream_AbortVsCompletion(t *testing.T) {
	tests := []struct {
		name    string
		frames  []string // SSE payload of each frame, without the "data: " prefix
		wantErr bool
	}{
		{
			name:    "headers then nothing",
			frames:  nil,
			wantErr: true,
		},
		{
			name: "tokens then a quiet death",
			frames: []string{
				`{"choices":[{"delta":{"content":"half a sent"},"finish_reason":null}]}`,
				`{"choices":[{"delta":{"content":"ence"}}]}`,
			},
			wantErr: true,
		},
		{
			name: "DONE with no finish_reason",
			frames: []string{
				`{"choices":[{"delta":{"content":"done"},"finish_reason":null}]}`,
				`[DONE]`,
			},
			wantErr: false,
		},
		{
			name: "finish_reason with no DONE",
			frames: []string{
				`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`,
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, frame := range tt.frames {
					fmt.Fprintf(w, "data: %s\n\n", frame)
				}
			}))
			defer server.Close()

			c := NewLlamaClient(server.URL, "test-model", "off", "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			_, err := c.ChatStream(ctx, testMessages(), nil, func(types.ChatChoice) {}, nil, nil)
			if tt.wantErr && !errors.Is(err, ErrStreamAborted) {
				t.Errorf("ChatStream error = %v, want ErrStreamAborted", err)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("ChatStream error = %v, want a completed stream", err)
			}
		})
	}
}
