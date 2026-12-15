package mcp

// A peer that is not an MCP server, is slow, is unreachable, or answers a request nobody sent —
// and the failure class each one is reported as.
import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"mike/pkg/logging"
)

// A server that speaks this protocol and then refuses is not an endpoint with the wrong URL. Each code
// the specification reserves gets the kind whose sentence names the fix, and the server's own words go
// to the log rather than into what the model reads.
func TestServerRefusalIsNotMistakenForAWrongURL(t *testing.T) {
	logged, restore := logging.TestSink()
	defer restore()

	for _, test := range []struct {
		name string
		code int64
		want Failure
	}{
		{"asked for a capability MIKE declined", codeMissingClientCapability, FailureUnsupportedAsk},
		{"speaks another version", codeUnsupportedVersion, FailureWrongEra},
		{"header mismatch", codeHeaderMismatch, FailureProtocol},
		{"internal error", jsonrpc.CodeInternalError, FailureProtocol},
		{"never heard of the method", jsonrpc.CodeMethodNotFound, FailureNotMCP},
	} {
		t.Run(test.name, func(t *testing.T) {
			ts, _ := probeServer(t, refusingAnswers(test.code))
			sess := dial(t, registered(ts.URL, 3))

			_, err := sess.call(t.Context(), "x", nil, nil, "")
			if err == nil {
				t.Fatal("a server that refused answered with no error")
			}
			if kind := kindOf(t, err); kind != test.want {
				t.Errorf("kind = %q, want %q (%v)", kind, test.want, err)
			}
			if test.want != FailureNotMCP && strings.Contains(err.Error(), "the URL must be the MCP endpoint") {
				t.Errorf("a server that answered as MCP was blamed on its URL: %q", err)
			}
			if !hasLine(logged.Lines(), "component=mcp", "the server's own words") {
				t.Errorf("the cause is missing from the log: %q", logged.Lines())
			}
		})
	}
}

// refusingAnswers answers the pinned era and refuses every tools/call with one JSON-RPC code.
func refusingAnswers(code int64) func(string) (map[string]any, map[string]any) {
	return func(method string) (map[string]any, map[string]any) {
		if method == "tools/call" {
			return nil, map[string]any{"code": code, "message": "the server's own words"}
		}
		return statelessEra(method)
	}
}

// A server that never answers is bounded by the deadline it was given, and by nothing longer.
func TestSlowServerHitsItsOwnDeadline(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Slow: 3 * time.Second})
	start := time.Now()

	_, err := connect(t.Context(), registered(fake.URL, 1), testID)
	if err == nil {
		t.Fatal("a server that never answered connected")
	}
	if kind := kindOf(t, err); kind != FailureTimeout {
		t.Errorf("kind = %q, want %q (%v)", kind, FailureTimeout, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("waited %v for a 1s deadline", took)
	}
}

// Something on the address that is not an MCP server is reported as that, and not as unreachable: the
// two have different fixes, and a person cannot tell them apart from the outside.
func TestNotAnMCPServer(t *testing.T) {
	pages := map[string]http.Handler{
		"404 page":       http.NotFoundHandler(),
		"html landing":   http.HandlerFunc(pageHandler("<html><body>docs</body></html>")),
		"empty 200 page": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }),
		// A body that is not JSON-RPC at all fails immediately, which is why it sits here rather than
		// with the handler that answers correctly to no request MIKE sent.
		"body that is not json-rpc": http.HandlerFunc(jsonHandler(`{"error":"nope"}`)),
	}
	for name, h := range pages {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(h)
			t.Cleanup(ts.Close)
			_, err := connect(t.Context(), registered(ts.URL, 3), testID)
			if err == nil {
				t.Fatal("a non-MCP endpoint connected")
			}
			kind := kindOf(t, err)
			if kind != FailureNotMCP && kind != FailureUnreachable {
				t.Errorf("kind = %q, want not_mcp or unreachable (%v)", kind, err)
			}
			if strings.Contains(err.Error(), "<html>") {
				t.Errorf("the upstream body leaked into the message: %q", err)
			}
		})
	}
}

// TestTheWaitIsBoundedOnlyByAContext covers a server answering with some other request's id, which
// leaves the client waiting for a response that will never arrive. Only a context ends that wait; an
// http.Client timeout stops a request, not a wait. The row's own timeout is one such context. With
// none, the caller is the only bound, which is what a long-running remote tool needs.
func TestTheWaitIsBoundedOnlyByAContext(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(wrongIDHandler))
	defer ts.Close()

	t.Run("the row's timeout ends it", func(t *testing.T) {
		start := time.Now()
		_, err := connect(t.Context(), registered(ts.URL, 1), testID)
		took := time.Since(start)
		if err == nil {
			t.Fatal("a server that answers nothing we asked connected")
		}
		if kind := kindOf(t, err); kind != FailureTimeout {
			t.Errorf("kind = %q, want %q (%v)", kind, FailureTimeout, err)
		}
		if took > 4*time.Second {
			t.Errorf("waited %v past a 1s deadline — the deadline is the only bound on this wait", took)
		}
	})

	t.Run("with no timeout the caller ends it", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			time.Sleep(300 * time.Millisecond)
			cancel()
		}()
		_, err := connect(ctx, registered(ts.URL, 0), testID)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want the caller's cancellation", err)
		}
	})
}

// wrongIDHandler answers every request with a response to no request MIKE sent, which leaves the client
// waiting for an answer that is never coming.
func wrongIDHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}`)
}

func pageHandler(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, body)
	}
}

func jsonHandler(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

// A server that answers 401 means the token is wrong or absent, which is the one refusal a person can
// fix in Settings.
func TestUnauthorizedIsRefused(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)

	_, err := connect(t.Context(), registered(ts.URL, 3), testID)
	if err == nil {
		t.Fatal("a 401 endpoint connected")
	}
	if kind := kindOf(t, err); kind != FailureRefused {
		t.Errorf("kind = %q, want %q (%v)", kind, FailureRefused, err)
	}
}

// Nothing listening on the port is the unreachable case, and it is reached before the generic one:
// "check the address" and "this is not an MCP endpoint" are different sentences.
func TestNothingListeningIsUnreachable(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()

	_, err := connect(t.Context(), registered(url, 2), testID)
	if err == nil {
		t.Fatal("an address with nothing on it connected")
	}
	if kind := kindOf(t, err); kind != FailureUnreachable {
		t.Errorf("kind = %q, want %q (%v)", kind, FailureUnreachable, err)
	}
}

// A registered server whose address is not a URL at all is a configuration fault, reported without a
// dial.
func TestUnparseableAddressNeverDials(t *testing.T) {
	for _, url := range []string{"mcp.example.com", "not a url", "https://"} {
		_, err := connect(t.Context(), registered(url, 1), testID)
		if err == nil {
			t.Errorf("%q connected", url)
			continue
		}
		if kind := kindOf(t, err); kind != FailureNotMCP {
			t.Errorf("%q: kind = %q, want %q", url, kind, FailureNotMCP)
		}
	}
}
