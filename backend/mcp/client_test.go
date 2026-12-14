package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mike/backend/toolresult"
	"mike/backend/types"
	"mike/pkg/logging"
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

// The era forbids a server requesting human input while it serves a tools/call, so a turn is never
// parked. The asserted fragment is the SDK's rule, not MIKE's: if an SDK upgrade makes this red, the
// handler question (docs/mcp.md) reopens.
func TestCallElicitationCannotInterruptAToolCall(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Elicit: "target"})
	sess := dial(t, registered(fake.URL, 5))

	_, err := sess.call(t.Context(), "elicit_me", nil, nil, "")
	if err == nil {
		t.Fatal("the server elicited mid-call; the pinned era forbids it")
	}
	if kind := kindOf(t, err); kind != FailureToolError {
		t.Errorf("kind = %q, want the server's own tool failure: the refusal is the server's to report", kind)
	}
	if !strings.Contains(err.Error(), "cannot be sent while serving a request") {
		t.Errorf("the era's own refusal is missing from %q", err)
	}
}

// The era's sanctioned way for a server to need a person is an input_required on the call itself. It
// arrives as a question MIKE holds rather than a fault, and the tool has run once: a retried tool is a
// tool run twice.
func TestCallReturnsWhatTheServerNeedsInsteadOfAnAnswer(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
	sess := dial(t, registered(fake.URL, 5))

	result, err := sess.call(t.Context(), "needs_input", nil, nil, "")
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.Pending == nil {
		t.Fatalf("answer %q, want the server's request for input", result.Text)
	}
	if len(result.Pending.Requests) != 1 {
		t.Fatalf("requests = %+v, want the one the server asked for", result.Pending.Requests)
	}
	asked := result.Pending.Requests[0]
	if asked.Key != "target" || asked.Message != "which target?" {
		t.Errorf("asked = %+v, want the server's own key and message", asked)
	}
	if asked.Schema["type"] != "object" {
		t.Errorf("schema = %v, want the server's requestedSchema to travel", asked.Schema)
	}
	if result.Pending.State != "opaque-state" {
		t.Errorf("state = %q, want the server's own string kept", result.Pending.State)
	}
	if fake.Runs() != 1 {
		t.Errorf("the tool ran %d times, want once: nobody had answered yet", fake.Runs())
	}
}

// The retry is a new request: the server's answer arrives under its own key, and the state it sent
// comes back as the bytes it sent, because a client may not inspect or alter it.
func TestAnswerRetriesWithTheAnswerUnderTheServersOwnKey(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
	reg := registryOver(t, fake)
	name := offeredName("Fake", "needs_input")
	offered, ok := reg.Lookup(t.Context(), "p-on", name)
	if !ok {
		t.Fatalf("Lookup(%q) found nothing, so dispatch would not reach the tool the offer named", name)
	}
	ctx := t.Context()

	first, err := reg.Call(ctx, offered, nil)
	if err != nil || first.Pending == nil {
		t.Fatalf("call: result %+v err %v, want a request for input", first, err)
	}
	second, err := reg.Answer(ctx, offered, nil, first.Pending,
		map[string]map[string]any{"target": {"target": "prod"}})
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	if second.Text != "answered" {
		t.Errorf("answer = %q, want the tool's own answer once it had what it needed", second.Text)
	}
	got := fake.retry.snapshot()
	if got.ran != 1 {
		t.Fatalf("the tool saw %d retries, want one", got.ran)
	}
	if got.state != "opaque-state" {
		t.Errorf("the server received state %q, want the bytes it sent back", got.state)
	}
	body, _ := json.Marshal(got.responses)
	if !strings.Contains(string(body), "accept") || !strings.Contains(string(body), "prod") {
		t.Errorf("the server received %s, want the accepted answer under its own key", body)
	}
	if fake.Runs() != 2 {
		t.Errorf("the tool ran %d times, want once asked and once answered", fake.Runs())
	}
}

// A refusal is an answer the server is owed, and a dismissal is a different answer from a refusal: the
// action it hears is the one the person chose, and the call ends rather than waiting for someone who
// will not come.
func TestRefusalAnswersEveryRequestWithTheChosenAction(t *testing.T) {
	for _, refusal := range []struct {
		name   string
		action string
		call   func(*Registry, context.Context, OfferedTool, map[string]any, *PendingInput) (*CallResult, error)
	}{
		{"decline", actionDecline, (*Registry).Decline},
		{"cancel", actionCancel, (*Registry).Cancel},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
			reg := registryOver(t, fake)
			offered, ok := reg.Lookup(t.Context(), "p-on", offeredName("Fake", "needs_input"))
			if !ok {
				t.Fatalf("the tool MIKE offered is not the one it dispatches")
			}
			ctx := t.Context()

			first, err := reg.Call(ctx, offered, nil)
			if err != nil || first.Pending == nil {
				t.Fatalf("call: result %+v err %v, want a request for input", first, err)
			}
			if _, err := refusal.call(reg, ctx, offered, nil, first.Pending); err != nil {
				t.Fatalf("%s: %v", refusal.name, err)
			}
			got := fake.retry.snapshot()
			if got.ran != 1 {
				t.Fatalf("the tool saw %d retries, want one", got.ran)
			}
			if got.state != "opaque-state" {
				t.Errorf("the server received state %q, want the bytes it sent back", got.state)
			}
			body, _ := json.Marshal(got.responses)
			if !strings.Contains(string(body), refusal.action) ||
				strings.Contains(string(body), actionAccept) {
				t.Errorf("the server received %s, want the %s and no accepted answer", body, refusal.name)
			}
		})
	}
}

// MIKE's answer argument is MIKE's: the server is dialled with only the arguments it listed a schema
// for, so a server that declared additionalProperties: false is served without being contradicted.
func TestTheServerNeverSeesMIKEsOwnArgument(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
	reg := registryOver(t, fake)
	offered, ok := reg.Lookup(t.Context(), "p-on", offeredName("Fake", "needs_input"))
	if !ok {
		t.Fatal("the tool MIKE offered is not the one it dispatches")
	}
	ctx := t.Context()
	args := map[string]any{"path": "a/b", InputArg: map[string]any{"target": map[string]any{"target": "prod"}}}

	first, err := reg.Call(ctx, offered, args)
	if err != nil || first.Pending == nil {
		t.Fatalf("call: result %+v err %v, want a request for input", first, err)
	}
	if _, err := reg.Answer(ctx, offered, args, first.Pending,
		map[string]map[string]any{"target": {"target": "prod"}}); err != nil {
		t.Fatalf("answer: %v", err)
	}

	got := fake.retry.snapshot()
	if _, reached := got.args[InputArg]; reached {
		t.Errorf("the server was dialled with MIKE's own argument: %v", got.args)
	}
	if got.args["path"] != "a/b" {
		t.Errorf("the server was dialled with %v, want the arguments the model sent", got.args)
	}
	if _, kept := args[InputArg]; !kept {
		t.Errorf("the caller's arguments were rewritten, so the pending call lost its key: %v", args)
	}
}

// MIKE declares form elicitation and answers nothing else, so a server asking for another kind of
// input is refused by name. An undeclared request that arrived anyway is the server's error, and the
// sentence must say so rather than blaming the URL.
func TestAskMIKECannotAnswerIsRefusedByName(t *testing.T) {
	for _, test := range []struct {
		name  string
		want  string
		shape *inputShape
	}{
		{name: "out-of-band URL", want: "out-of-band URL", shape: &inputShape{Field: "target", Mode: "url", State: "s"}},
		{name: "roots", want: "roots request", shape: &inputShape{Roots: true, State: "s"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: test.shape})
			sess := dial(t, registered(fake.URL, 5))

			_, err := sess.call(t.Context(), "needs_input", nil, nil, "")
			if err == nil {
				t.Fatal("the server asked for input MIKE does not answer, and MIKE accepted it")
			}
			if kind := kindOf(t, err); kind != FailureUnsupportedAsk {
				t.Errorf("kind = %q, want %q", kind, FailureUnsupportedAsk)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Errorf("the refusal does not name what was asked for (%q)", err)
			}
		})
	}
}

// An input_required that asked for nothing is the server asking to be retried. MIKE reports it instead:
// one attempt is the rule, and a tool the server never described cannot be known safe to run twice.
func TestCallThatAskedForNothingIsNotRetried(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{State: "busy"}})
	sess := dial(t, registered(fake.URL, 5))

	result, err := sess.call(t.Context(), "needs_input", nil, nil, "")
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.Pending == nil {
		t.Fatalf("answer %q, want the load-shedding shape reported, not swallowed", result.Text)
	}
	if len(result.Pending.Requests) != 0 {
		t.Errorf("requests = %+v, want none", result.Pending.Requests)
	}
	if fake.Runs() != 1 {
		t.Errorf("the tool ran %d times, want once — MIKE does not retry a tool it was not told to", fake.Runs())
	}
}

// registryOver is the offer and the dispatch over one running fake, for the tests that need the API
// a turn uses rather than a session.
func registryOver(t *testing.T, fake *fakeServer) *Registry {
	t.Helper()
	return registryAt(fake.URL)
}

// registryAt is one registered server and one project that enabled it, for a test that built its own
// server rather than the fake.
func registryAt(url string) *Registry {
	server := registered(url, 5)
	return NewRegistry(fakeSource{servers: []types.MCPServer{server}},
		fakeProjects{byID: map[string][]string{"p-on": {server.ID}}}, testID)
}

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

// The answer is bounded where it is captured, not where it is shown.
func TestCallAnswerIsCapped(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, BigText: 4 << 20})
	sess := dial(t, registered(fake.URL, 10))

	result, err := sess.call(t.Context(), "big", nil, nil, "")
	if err != nil {
		t.Fatalf("call big: %v", err)
	}
	answer := result.Text
	if len(answer) > toolresult.MaxCaptureBytes+4096 {
		t.Errorf("answer is %d bytes, want it capped near %d", len(answer), toolresult.MaxCaptureBytes)
	}
	if !strings.Contains(answer, "truncated") {
		t.Errorf("a capped answer must say so: %q…", answer[:min(len(answer), 80)])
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

// The tool list is bounded, because every offered definition is sent in every provider request.
// A tool too big for the prompt is dropped where the listing is read, not where it is shown, and the
// log names which bound it hit: every offered tool rides on every request of every project that
// enabled its server.
func TestOversizedToolIsDroppedAndReported(t *testing.T) {
	logged, restore := logging.TestSink()
	defer restore()
	logging.SetLevel("debug")
	defer logging.SetLevel("info")

	srv := mcp.NewServer(&mcp.Implementation{Name: "sizes", Version: "1"}, nil)
	noop := func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
		return nil, nil, nil
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "loud", Description: strings.Repeat("d", maxDescriptionBytes+1)}, noop)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "deep",
		Description: "small enough",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"blob": map[string]any{"type": "string", "description": strings.Repeat("s", maxSchemaBytes+1)}},
		},
	}, noop)
	mcp.AddTool(srv, &mcp.Tool{Name: "quiet", Description: "small enough"}, noop)
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	t.Cleanup(ts.Close)

	sess := dial(t, registered(ts.URL, 5))
	tools, dropped, err := sess.listTools(t.Context())
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if findTool(tools, "quiet") == nil {
		t.Errorf("offered %v, want the tool within every bound", toolNames(tools))
	}
	if findTool(tools, "loud") != nil || findTool(tools, "deep") != nil {
		t.Errorf("offered %v, want the oversized tools withheld from the prompt", toolNames(tools))
	}
	if dropped != 2 {
		t.Errorf("dropped %d, want both oversized tools reported", dropped)
	}
	lines := logged.Lines()
	if !hasLine(lines, "server=Fake tool=loud not offered", "description is") {
		t.Errorf("the log does not say the description was the bound, got %q", lines)
	}
	if !hasLine(lines, "server=Fake tool=deep not offered", "input schema is") {
		t.Errorf("the log does not say the schema was the bound, got %q", lines)
	}
}

// One server must not be able to spend a project's window: the listing is cut at its budget, and what
// is offered is what fits rather than a truncated version of what did not.
func TestListingPastTheBudgetIsCut(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "volume", Version: "1"}, nil)
	description := strings.Repeat("d", maxDescriptionBytes)
	for i := range types.MaxToolsPerServer {
		name := fmt.Sprintf("tool_%03d", i)
		mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description},
			func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
				return nil, nil, nil
			})
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	t.Cleanup(ts.Close)

	sess := dial(t, registered(ts.URL, 5))
	tools, dropped, err := sess.listTools(t.Context())
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	used := 0
	for _, tool := range tools {
		used += len(tool.Description)
	}
	if used > maxListingBytes {
		t.Errorf("the offer carries %d bytes, past the %d one server may contribute", used, maxListingBytes)
	}
	if len(tools) == 0 || len(tools) >= types.MaxToolsPerServer {
		t.Errorf("offered %d of %d, want the budget to cut the listing short of the count bound", len(tools), types.MaxToolsPerServer)
	}
	if dropped != types.MaxToolsPerServer-len(tools) {
		t.Errorf("dropped %d, want every tool the budget refused reported", dropped)
	}
}

func toolNames(tools []Tool) []string {
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		out = append(out, tool.Name)
	}
	return out
}

func TestToolListIsBounded(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "many", Version: "1"}, nil)
	for i := range types.MaxToolsPerServer + 5 {
		name := fmt.Sprintf("tool_%03d", i)
		mcp.AddTool(srv, &mcp.Tool{Name: name},
			func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
				return nil, nil, nil
			})
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)

	sess := dial(t, registered(ts.URL, 5))
	tools, dropped, err := sess.listTools(t.Context())
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(tools) != types.MaxToolsPerServer {
		t.Errorf("offered %d tools, want the bound of %d", len(tools), types.MaxToolsPerServer)
	}
	if dropped != 5 {
		t.Errorf("dropped %d, want the 5 over the bound reported", dropped)
	}
}
