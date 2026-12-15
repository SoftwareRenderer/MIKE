package mcp

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mike/backend/types"
)

// The fake makes every claim in this package testable without a socket on the internet: it is the
// SDK's own server, pinned to the era MIKE speaks, answering over Streamable HTTP.

type fakeOptions struct {
	// JSON makes the server answer with application/json rather than with an event stream, which is
	// the other shape a conforming server may choose.
	JSON bool
	// Stateless runs the fake's handler without keeping session state.
	Stateless bool
	// Slow delays tools/list past the deadline the test sets.
	Slow time.Duration
	// BigText is the size of the answer the "big" tool returns.
	BigText int
	// EchoText makes the echo tool answer with its "text" argument.
	EchoText bool
	// RequireToken refuses every request that does not carry it as a bearer token, which is how the
	// Test action's stored-token path is reachable without a live server.
	RequireToken string
	// Elicit names a field the "elicit_me" tool asks the client for mid-call. The pinned era refuses
	// that, so the tool reports the refusal rather than waiting for a person.
	Elicit string
	// Input makes the "needs_input" tool answer its first call with input_required, asking for what
	// the shape says. Its retry answers with what it received, so a test can read the wire.
	Input *inputShape
}

// inputShape is what the fake's input_required asks for. Field names the form field it wants; an empty
// Field asks for nothing at all, which is the load-shedding shape. Mode "url" asks for an out-of-band
// interaction, and Roots asks the client for its roots instead of asking a person.
type inputShape struct {
	Field string
	Mode  string
	Roots bool
	// State is the opaque string the fake expects back unchanged.
	State string
}

// inputRetry is what the fake's retry received, so a test reads the request the server saw rather than
// MIKE's sentence about it.
type inputRetry struct {
	mu        sync.Mutex
	ran       int
	state     string
	responses map[string]any
	// args is what the retry carried as the tool's own arguments, so a test can see that MIKE's
	// answer argument never reached the server.
	args map[string]any
}

func (r *inputRetry) record(state string, responses mcp.InputResponseMap, args map[string]any) {
	decoded := map[string]any{}
	if raw, err := json.Marshal(responses); err == nil {
		_ = json.Unmarshal(raw, &decoded)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ran++
	r.state = state
	r.responses = decoded
	r.args = args
}

func (r *inputRetry) snapshot() inputRetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return inputRetry{ran: r.ran, state: r.state, responses: r.responses, args: r.args}
}

// fakeServer is a running MCP server plus the URL a registered server would hold.
type fakeServer struct {
	URL string
	// requests counts the POSTs that reached the handler, which is how a test knows MIKE's egress
	// client is the one dialling. It is atomic because the offer dials servers concurrently.
	requests atomic.Int32
	// runs counts the times a tool handler ran, which is what holds the one-attempt rule: a retried
	// tool is a tool run twice.
	runs atomic.Int32
	// retry is what the retry of an input_required call carried back.
	retry inputRetry
}

func (f *fakeServer) Requests() int { return int(f.requests.Load()) }

// Runs is how many times any tool of this fake ran.
func (f *fakeServer) Runs() int { return int(f.runs.Load()) }

// rootsAsk is the input request of a server that wants this client's file roots — a capability MIKE never
// declared and the pinned era deprecated. It is spelled as the wire spells it: the Go type carrying it is
// deprecated upstream, and what matters here is that a request arriving off the socket is refused.
func rootsAsk(t *testing.T) mcp.InputRequest {
	t.Helper()
	var requests mcp.InputRequestMap
	if err := json.Unmarshal([]byte(`{"roots":{"method":"roots/list","params":{}}}`), &requests); err != nil {
		t.Fatalf("roots request: %v", err)
	}
	return requests["roots"]
}

func fakeMCPServer(t *testing.T, opts fakeOptions) *fakeServer {
	t.Helper()
	fake := &fakeServer{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "echo",
		Description: "Echo the text back",
		Annotations: &mcp.ToolAnnotations{Title: "Echo tool"},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		Text string `json:"text" jsonschema:"the text to echo"`
	}) (*mcp.CallToolResult, any, error) {
		if !opts.EchoText {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo: " + in.Text}}}, nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Text}}}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{Name: "always_fails", Description: "Reports its own failure"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "upstream said no"}},
			}, nil, nil
		})

	if opts.BigText > 0 {
		size := opts.BigText
		mcp.AddTool(srv, &mcp.Tool{Name: "big"},
			func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("x", size)}},
				}, nil, nil
			})
	}

	if opts.Elicit != "" {
		field := opts.Elicit
		mcp.AddTool(srv, &mcp.Tool{Name: "elicit_me", Description: "Asks the client for a field mid-call"},
			func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
				_, err := req.Session.Elicit(ctx, &mcp.ElicitParams{
					Message:         "which target?",
					RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{field: map[string]any{"type": "string"}}},
				})
				text := fmt.Sprintf("elicitation answered: %v", err)
				return &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: text}},
				}, nil, nil
			})
	}

	if opts.Input != nil {
		shape := opts.Input
		// Built once, off the handler's goroutine, so a malformed fixture fails the test that owns it.
		var rootsRequest mcp.InputRequest
		if shape.Roots {
			rootsRequest = rootsAsk(t)
		}
		mcp.AddTool(srv, &mcp.Tool{Name: "needs_input", Description: "Asks for input before it answers"},
			func(ctx context.Context, req *mcp.CallToolRequest, in map[string]any) (*mcp.CallToolResult, any, error) {
				fake.runs.Add(1)
				// A retry is the only call that carries either half of the answer; the first call
				// carries neither and is the one that must not run twice.
				if req.Params != nil && (req.Params.RequestState != "" || req.Params.InputResponses != nil) {
					fake.retry.record(req.Params.RequestState, req.Params.InputResponses, in)
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "answered"}}}, nil, nil
				}
				requests := mcp.InputRequestMap{}
				if shape.Field != "" || shape.Mode == "url" {
					requests["target"] = &mcp.ElicitParams{
						Mode:    shape.Mode,
						Message: "which target?",
						RequestedSchema: map[string]any{
							"type":       "object",
							"properties": map[string]any{shape.Field: map[string]any{"type": "string"}},
						},
					}
				}
				if shape.Roots {
					requests["roots"] = rootsRequest
				}
				return &mcp.CallToolResult{InputRequests: requests, RequestState: shape.State}, nil, nil
			})
	}

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: opts.Stateless, JSONResponse: opts.JSON})
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.requests.Add(1)
		if opts.RequireToken != "" && r.Header.Get("Authorization") != "Bearer "+opts.RequireToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && opts.Slow > 0 {
			select {
			case <-time.After(opts.Slow):
			case <-r.Context().Done():
				return
			}
		}
		handler.ServeHTTP(w, r)
	})
	ts := httptest.NewServer(wrapped)
	t.Cleanup(ts.Close)
	fake.URL = ts.URL
	return fake
}

func registered(url string, timeoutSeconds int) types.MCPServer {
	return types.MCPServer{
		ID: "a1b2c3d4e5f60708", Name: "Fake", URL: url, Enabled: true,
		TimeoutSeconds: timeoutSeconds,
	}
}

var testID = Identity{Name: "mike-test", Version: "0"}

// dial opens a session and closes it when the test ends, so a failure reports the connect error.
func dial(t *testing.T, server types.MCPServer) *session {
	t.Helper()
	sess, err := connect(t.Context(), server, testID)
	if err != nil {
		t.Fatalf("connect to %s: %v", server.URL, err)
	}
	t.Cleanup(func() { _ = sess.close() })
	return sess
}

func findTool(tools []Tool, name string) *Tool {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i]
		}
	}
	return nil
}

// kindOf reads the Failure out of an error, and fails the test when the error is not an *Error.
func kindOf(t *testing.T, err error) Failure {
	t.Helper()
	var failure *Error
	if !asError(err, &failure) || failure == nil {
		t.Fatalf("error is not an *mcp.Error: %T %v", err, err)
	}
	return failure.Kind
}

func asError(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}

// TestSessionListsAndCallsOverEitherResponseShape covers both shapes a conforming Streamable-HTTP
// server may answer with: the listing arrives with the server's own label and schema (the schema is
// what the provider is handed), and a call comes back as text. The era pin itself is era_test.go's, and
// the offer's naming is registry_test.go's.
func TestSessionListsAndCallsOverEitherResponseShape(t *testing.T) {
	for _, name := range []string{"event-stream", "json"} {
		t.Run(name, func(t *testing.T) {
			fake := fakeMCPServer(t, fakeOptions{
				JSON:      name == "json",
				Stateless: true,
				EchoText:  false,
				BigText:   4096,
			})
			sess := dial(t, registered(fake.URL, 5))

			tools, dropped, err := sess.listTools(t.Context())
			if err != nil {
				t.Fatalf("list tools: %v", err)
			}
			if dropped != 0 {
				t.Errorf("dropped %d tools, want none", dropped)
			}
			if len(tools) != 3 {
				t.Fatalf("listed %d tools, want 3: %+v", len(tools), tools)
			}
			echo := findTool(tools, "echo")
			if echo == nil {
				t.Fatalf("no echo tool in %+v", tools)
			}
			if echo.DisplayName != "Echo tool" {
				t.Errorf("display name = %q, want the tool's own title", echo.DisplayName)
			}
			// The schema survives as a map, because that is what the provider is handed.
			if props, ok := echo.Parameters["properties"].(map[string]any); !ok {
				t.Errorf("input schema = %v, want an object with properties", echo.Parameters)
			} else if _, ok := props["text"]; !ok {
				t.Errorf("input schema lost its argument: %v", echo.Parameters)
			}

			result, err := sess.call(t.Context(), "echo", map[string]any{"text": "hello"}, nil, "")
			if err != nil {
				t.Fatalf("call echo: %v", err)
			}
			if result.Text != "echo: hello" {
				t.Errorf("answer = %q, want %q", result.Text, "echo: hello")
			}
			if fake.Requests() == 0 {
				t.Error("the fake saw no request, so MIKE did not dial it")
			}
		})
	}
}

// A tool that reports its own failure is an answer the model reads, not a transport fault: the kind is
// tool_error and the text carries what the server said.
func TestCallToolReportedFailure(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true})
	sess := dial(t, registered(fake.URL, 5))

	result, err := sess.call(t.Context(), "always_fails", nil, nil, "")
	if err == nil {
		t.Fatalf("a failing tool answered %q with no error", result.Text)
	}
	if kind := kindOf(t, err); kind != FailureToolError {
		t.Errorf("kind = %q, want %q", kind, FailureToolError)
	}
	if !strings.Contains(err.Error(), "upstream said no") {
		t.Errorf("the tool's own words are missing from %q", err)
	}
}

// registryAt is one registered server and one project that enabled it, for a test that built its own
// server rather than the fake.
func registryAt(url string) *Registry {
	server := registered(url, 5)
	return NewRegistry(fakeSource{servers: []types.MCPServer{server}},
		fakeProjects{byID: map[string][]string{"p-on": {server.ID}}}, testID)
}
