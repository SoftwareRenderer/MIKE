// Package mcp is MIKE's client side of the Model Context Protocol: it dials a registered server, reads
// the tools it lists, and runs one of them on a task's behalf.
//
// The package speaks one protocol era (Era) over Streamable HTTP, keeps nothing between calls, and
// declares no capability beyond tools. docs/mcp.md.
package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mike/backend/httputil"
	"mike/backend/toolresult"
	"mike/backend/types"
	"mike/pkg/logging"
)

// Era is the only protocol version this package speaks. A server answering another version is refused by
// name, never negotiated down to. The handshake-era shape assumes a session that outlives a request.
const Era = "2026-07-28"

// maxEventBytes bounds one server-sent event. It is set beside httputil.MaxUpstreamBodyBytes so the two
// bounds on another program's bytes agree. Past it an answer is refused, not buffered.
const maxEventBytes = 8 << 20

// A listed tool is sent to the provider on every request of every project that enabled its server, and
// tool definitions are in no token estimate — only the provider's own count covers them. So the bytes
// one server may put there are bounded here, before the offer, instead of being found in a rejected
// request. A tool over a bound is dropped the way a colliding name is.
const (
	// maxDescriptionBytes is one tool's description.
	maxDescriptionBytes = 4 << 10
	// maxSchemaBytes is one tool's input schema, serialized.
	maxSchemaBytes = 8 << 10
	// maxListingBytes is what one server's whole listing may cost, so a server at the tool count cannot
	// spend the window on a project that enabled it.
	maxListingBytes = 64 << 10
)

// Identity is what MIKE reports about itself to a server. The caller passes it in, so the version a
// server sees is the one this binary was built with.
type Identity struct {
	Name    string
	Version string
}

// Failure is the kind of a failed MCP interaction. Each kind has a different fix in a different program;
// the sentence a person reads comes from the kind, and the cause stays in the log.
type Failure string

const (
	// FailureUnreachable: nothing answered at the address a person typed.
	FailureUnreachable Failure = "unreachable"
	// FailureNotMCP: something answered, and it is not an MCP server.
	FailureNotMCP Failure = "not_mcp"
	// FailureWrongEra: an MCP server that speaks a protocol MIKE does not.
	FailureWrongEra Failure = "wrong_era"
	// FailureRefused: the server reached the client and declined. An unset or wrong token is here.
	FailureRefused Failure = "refused"
	// FailureTimeout: the server did not answer inside its own deadline.
	FailureTimeout Failure = "timeout"
	// FailureTooBig: the server answered with more bytes than this process will hold.
	FailureTooBig Failure = "too_big"
	// FailureToolError: the tool ran and reported its own failure.
	FailureToolError Failure = "tool_error"
	// FailureProtocol: an MCP server that refused this request in words MIKE has no more specific word
	// for. It is reachable and it speaks the protocol, which is what separates it from FailureNotMCP.
	FailureProtocol Failure = "protocol"
	// FailureUnsupportedAsk: the server reached the client and asked for input MIKE will not collect or
	// answer — a URL-mode form, a sample of the model, or a root this client never had.
	FailureUnsupportedAsk Failure = "unsupported_ask"
)

// Error is one failed interaction. Error() holds MIKE's own sentence, which a person or the model
// reads; the text of a transport fault stays in Cause.
type Error struct {
	Server string
	Kind   Failure
	Cause  error
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Server, e.detail()) }

// Unwrap keeps the cause reachable for errors.Is and for the log, never for a message.
func (e *Error) Unwrap() error { return e.Cause }

func (e *Error) detail() string {
	switch e.Kind {
	case FailureUnreachable:
		return "is not answering at its URL — check the address and that the server is running"
	case FailureNotMCP:
		return "did not answer as a Streamable-HTTP MCP server — the URL must be the MCP endpoint, not the site it serves"
	case FailureWrongEra:
		return fmt.Sprintf("does not speak protocol %s, which is the only version supported; it is not negotiated down", Era)
	case FailureRefused:
		return "refused the request — its headers or token are set under Settings → MCP"
	case FailureTimeout:
		return "did not answer in time; its timeout is set under Settings → MCP"
	case FailureTooBig:
		return fmt.Sprintf("sent more than %d bytes in one answer", maxEventBytes)
	case FailureToolError:
		// The tool's own sentence is the answer the model can act on.
		if e.Cause != nil && e.Cause.Error() != "" {
			return "the tool reported a failure: " + e.Cause.Error()
		}
		return "the tool reported a failure"
	case FailureProtocol:
		// The server's own words are the diagnosis, and they are another program's text about itself:
		// they go to the log, not to the reader.
		return "answered as an MCP server and refused this request — its own words are in the log under component=mcp"
	case FailureUnsupportedAsk:
		// The cause is MIKE's own wording naming what the server asked for, never the server's text.
		if e.Cause != nil && e.Cause.Error() != "" {
			return "asked for input MIKE does not answer: " + e.Cause.Error()
		}
		return "asked for input MIKE does not answer"
	default:
		return "failed"
	}
}

// Tool is one tool as its server listed it, before any name MIKE gives it. The offer names the server
// that listed it; the registry row is what a call dials.
type Tool struct {
	// Name is the server's own tool name, which is what a call must carry.
	Name        string
	DisplayName string
	Description string
	// Parameters is the server's own input schema, handed to the provider verbatim.
	Parameters map[string]any
}

// session is one connection to one server, alive for one listing or one call. The server's own deadline
// is on it when the server set one; with no deadline, the caller's context is the only bound. The SDK's
// wait ends when that context ends; an http.Client timeout does not bound it.
type session struct {
	server types.MCPServer
	sess   *mcp.ClientSession
	// ctx and cancel are the deadline connect() opened, not a caller's: they outlive the call that
	// built the session, and close() is the only thing that ends them.
	ctx    context.Context
	cancel context.CancelFunc
}

// connect reaches a server and confirms it speaks Era. The caller closes what it returns, and every
// failure path here releases the deadline it opened.
func connect(ctx context.Context, server types.MCPServer, id Identity) (*session, error) {
	u, err := url.Parse(server.URL)
	if err != nil || u.Host == "" {
		return nil, &Error{Server: server.Name, Kind: FailureNotMCP, Cause: err}
	}
	timeout := server.Timeout()
	// The deadline covers the whole session, which is the wait the person agreed to. With no deadline, the
	// caller's context (a stopped task, a shutting-down server) is the only bound on the wait.
	callCtx, cancel := context.WithCancel(ctx)
	if timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, timeout)
	}

	// The address a person typed is the only host granted at loopback, and the grant is per server. The
	// server's own headers ride the same client, because the SDK's transport has no per-request hook.
	egress := httputil.WithHeaders(
		httputil.NewExtensionEgressClientGranting(timeout, []string{u.Hostname()}),
		requestHeaders(server))

	client := mcp.NewClient(&mcp.Implementation{Name: id.Name, Version: id.Version}, &mcp.ClientOptions{
		// Form elicitation is the only capability MIKE declares, and it is what makes an input_required
		// answerable: a server MUST NOT send an input request for a capability the client did not declare,
		// so an undeclared one is never asked (docs/mcp.md). URL mode stays undeclared on purpose — the
		// same rule keeps a third-party address out of the board. Sampling and roots stay undeclared too;
		// SEP-2577 deprecated both.
		Capabilities: &mcp.ClientCapabilities{
			Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}},
		},
		// The middleware would answer an input_required from registered handlers and re-issue the call.
		// MIKE answers it by asking a person, which takes a turn, and a tool is not idempotent: the result
		// must arrive here unfulfilled.
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})

	sess, err := client.Connect(callCtx, &mcp.StreamableClientTransport{
		Endpoint:   server.URL,
		HTTPClient: egress,
		// One attempt. A retry would run the tool twice, and a tool is not idempotent.
		MaxRetries: -1,
		// The long-lived GET stream is how the older era pushed to a client, and a session that lives
		// for one call cannot answer a push.
		DisableStandaloneSSE: true,
		MaxEventSize:         maxEventBytes,
	}, &mcp.ClientSessionOptions{ProtocolVersion: Era})
	if err != nil {
		cancel()
		return nil, classify(server.Name, err)
	}

	// The SDK falls back to the initialize handshake whenever server/discover fails, so pinning the
	// version does not enforce the era; this check does.
	got := ""
	if res := sess.InitializeResult(); res != nil {
		got = res.ProtocolVersion
	}
	if got != Era {
		// cancel() below ends the context the transport runs on, so a close that fails leaves nothing
		// running.
		_ = sess.Close()
		cancel()
		return nil, &Error{Server: server.Name, Kind: FailureWrongEra, Cause: fmt.Errorf("negotiated %q", got)}
	}
	return &session{server: server, sess: sess, ctx: callCtx, cancel: cancel}, nil
}

// close ends the session and its deadline. It is safe on a session whose connection already went away.
func (s *session) close() error {
	if s == nil {
		return nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.sess == nil {
		return nil
	}
	return s.sess.Close()
}

// listTools reads the server's own tool list. It keeps at most types.MaxToolsPerServer tools and
// returns the rest as a dropped count for the caller to report. The context carries the caller's
// cancellation; the server's own deadline is already on the session.
func (s *session) listTools(ctx context.Context) (tools []Tool, dropped int, err error) {
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	used := 0
	for tool, lerr := range s.sess.Tools(s.ctx, nil) {
		if lerr != nil {
			return nil, 0, classify(s.server.Name, lerr)
		}
		if len(tools) >= types.MaxToolsPerServer {
			dropped++
			continue
		}
		// The schema is the server's own, $ref and every other keyword included: it reaches the provider
		// as written, so only its size is judged here.
		schema := schemaMap(tool.InputSchema)
		schemaBytes, merr := json.Marshal(schema)
		if merr != nil {
			schemaBytes = nil
		}
		switch {
		case len(tool.Description) > maxDescriptionBytes:
			report(s.server, tool.Name, fmt.Sprintf("its description is %d bytes, past the %d one tool may put in every prompt",
				len(tool.Description), maxDescriptionBytes))
			dropped++
			continue
		case len(schemaBytes) > maxSchemaBytes:
			report(s.server, tool.Name, fmt.Sprintf("its input schema is %d bytes, past the %d one tool may put in every prompt",
				len(schemaBytes), maxSchemaBytes))
			dropped++
			continue
		}
		used += len(tool.Description) + len(schemaBytes)
		if used > maxListingBytes {
			report(s.server, tool.Name, fmt.Sprintf("the listing passed the %d bytes one server may put in every prompt", maxListingBytes))
			dropped++
			continue
		}
		tools = append(tools, Tool{
			Name:        tool.Name,
			DisplayName: toolDisplayName(tool),
			Description: tool.Description,
			Parameters:  schema,
		})
	}
	return tools, dropped, nil
}

// requestHeaders are one server's stored headers, in the shape the egress client takes. A header with
// no value behind it sends nothing.
func requestHeaders(server types.MCPServer) []httputil.Header {
	var out []httputil.Header
	for _, h := range server.Headers {
		if h.Value == nil || strings.TrimSpace(h.Name) == "" {
			continue
		}
		out = append(out, httputil.Header{Name: h.Name, Value: *h.Value})
	}
	return out
}

// toolDisplayName follows the spec's precedence: the tool's own title, then its annotation's title,
// then its name.
func toolDisplayName(tool *mcp.Tool) string {
	if strings.TrimSpace(tool.Title) != "" {
		return tool.Title
	}
	if tool.Annotations != nil && strings.TrimSpace(tool.Annotations.Title) != "" {
		return tool.Annotations.Title
	}
	return tool.Name
}

// schemaMap is the server's schema as a plain map, the shape the provider is given. A schema that is
// not a JSON object comes back empty, and llama.ContributedToolDefinitions() turns an empty map into
// the object schema a model is offered.
func schemaMap(schema any) map[string]any {
	if schema == nil {
		return map[string]any{}
	}
	if m, ok := schema.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

// InputRequest is one thing the server needs from a person before it will run the tool. Key is the
// server's own map key, which the answer has to travel back under.
type InputRequest struct {
	Key     string
	Message string
	// Schema is the server's requestedSchema, verbatim: it is what the question offers and what the
	// answer is checked against.
	Schema map[string]any
}

// PendingInput is an unanswered input_required. State is the server's opaque token: MIKE hands back the
// bytes it received and never shows them to a model, a log line or the transcript, because a client must
// not inspect, parse or modify them.
type PendingInput struct {
	Requests []InputRequest
	State    string
}

// Accepts reports whether an answer covers what was asked: one reply per request, each holding the
// fields that request declared required. A gap is reported here rather than sent to a server that would
// only ask for the same field again.
func (p *PendingInput) Accepts(content map[string]map[string]any) bool {
	if len(p.Requests) == 0 {
		return false
	}
	for _, request := range p.Requests {
		reply, ok := content[request.Key]
		if !ok || reply == nil {
			return false
		}
		required, _ := request.Schema["required"].([]any)
		for _, name := range required {
			field, _ := name.(string)
			if _, filled := reply[field]; !filled {
				return false
			}
		}
	}
	return true
}

// CallResult is one tools/call answer: the tool's text, or what the server still needs before it will
// produce one. Pending with no requests is the load-shedding shape — the server asked to be retried
// without saying what it wanted — and MIKE reports it rather than running the tool twice.
type CallResult struct {
	Text    string
	Pending *PendingInput
}

// call runs one tool. responses and state are empty on the first attempt; a retry carries the answers
// to the server's own request keys and the state exactly as it arrived. A tool that reports its own
// failure becomes a FailureToolError carrying that text: it is the answer, not a fault of MIKE.
func (s *session) call(ctx context.Context, name string, args map[string]any, responses InputResponses, state string) (*CallResult, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	res, err := s.sess.CallTool(s.ctx, &mcp.CallToolParams{
		Name:           name,
		Arguments:      args,
		InputResponses: responses,
		RequestState:   state,
	})
	if err != nil {
		return nil, classify(s.server.Name, err)
	}
	if res != nil && res.NeedsInput() {
		pending, perr := pendingInput(s.server.Name, res)
		if perr != nil {
			return nil, perr
		}
		return &CallResult{Pending: pending}, nil
	}
	text := renderContent(res)
	if res != nil && res.IsError {
		return nil, &Error{Server: s.server.Name, Kind: FailureToolError, Cause: errors.New(types.FirstLine(text))}
	}
	return &CallResult{Text: toolresult.CapText(text)}, nil
}

// The three actions elicitation offers as an answer. MIKE sends all three: accept with what the person
// supplied, decline for a refusal, cancel for a request they dismissed. A question nobody answers is
// none of these — nothing goes back, and the server's own timeout ends the call.
const (
	actionAccept  = "accept"
	actionDecline = "decline"
	actionCancel  = "cancel"
)

// InputResponses is what MIKE hands back for the input a server asked for, keyed by the server's own
// request keys. It is the SDK's map, named here so the offer and the dispatch never import the wire.
type InputResponses = mcp.InputResponseMap

// acceptedAnswers pairs each request the server made with the person's answer to it. A request the
// caller gave nothing for is answered with an empty object: the server asked for that field, and
// validating it is the server's job.
func acceptedAnswers(pending *PendingInput, content map[string]map[string]any) InputResponses {
	responses := make(InputResponses, len(pending.Requests))
	for _, request := range pending.Requests {
		responses[request.Key] = &mcp.ElicitResult{Action: actionAccept, Content: content[request.Key]}
	}
	return responses
}

// refusedAnswers refuses every request the server made. The action is the one the person chose: a
// refusal and a dismissal are different answers to a server deciding what to do next.
func refusedAnswers(pending *PendingInput, action string) InputResponses {
	responses := make(InputResponses, len(pending.Requests))
	for _, request := range pending.Requests {
		responses[request.Key] = &mcp.ElicitResult{Action: action}
	}
	return responses
}

// pendingInput reads what the server asked for. MIKE declares form elicitation and registers no handler
// for a server-initiated request, so an input request is the only way a server reaches a person here, and
// anything in it MIKE cannot answer is refused by name. A request map is read in key order, so one
// server's question is the same question every time it is asked.
func pendingInput(server string, res *mcp.CallToolResult) (*PendingInput, error) {
	keys := make([]string, 0, len(res.InputRequests))
	for key := range res.InputRequests {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	pending := &PendingInput{State: res.RequestState}
	for _, key := range keys {
		request := res.InputRequests[key]
		elicit, ok := request.(*mcp.ElicitParams)
		if !ok {
			return nil, &Error{Server: server, Kind: FailureUnsupportedAsk,
				Cause: fmt.Errorf("it asked the client for a %s, which MIKE does not answer", askName(askMethod(key, request)))}
		}
		if elicit.Mode == "url" || elicit.URL != "" {
			return nil, &Error{Server: server, Kind: FailureUnsupportedAsk,
				Cause: errors.New("it asked for an out-of-band URL interaction, which MIKE does not present")}
		}
		pending.Requests = append(pending.Requests, InputRequest{
			Key: key, Message: elicit.Message, Schema: schemaMap(elicit.RequestedSchema),
		})
	}
	return pending, nil
}

// The methods a server may name inside an inputRequests map. MIKE answers the elicitation form alone;
// the pinned era deprecated the other two, so a server reaching for them gets a fault that names them.
const (
	methodElicit        = "elicitation/create"
	methodCreateMessage = "sampling/createMessage"
	methodListRoots     = "roots/list"
)

// askMethod is the protocol method behind one input request, read from the wire shape the SDK gives the
// same map on its way out. The method is what the server wrote; the Go types the other two methods carry
// are deprecated upstream.
func askMethod(key string, request mcp.InputRequest) string {
	raw, err := json.Marshal(mcp.InputRequestMap{key: request})
	if err != nil {
		return ""
	}
	var entries map[string]struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(raw, &entries) != nil {
		return ""
	}
	return entries[key].Method
}

// askName is what an operator reads for a method MIKE will not answer. A form request never reaches
// here — pendingInput answers those — so the default is a request no server should have sent.
func askName(method string) string {
	switch method {
	case methodCreateMessage:
		return "sampling request"
	case methodListRoots:
		return "roots request"
	case methodElicit:
		return "elicitation form MIKE cannot read"
	default:
		return "input request"
	}
}

// renderContent flattens the answer's content blocks to text. A non-text block is named and skipped
// rather than dropped without a name.
func renderContent(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, c := range res.Content {
		switch block := c.(type) {
		case *mcp.TextContent:
			b.WriteString(block.Text)
			b.WriteString("\n")
		case *mcp.ImageContent:
			fmt.Fprintf(&b, "[image content (%s) omitted]\n", block.MIMEType)
		case *mcp.AudioContent:
			fmt.Fprintf(&b, "[audio content (%s) omitted]\n", block.MIMEType)
		default:
			fmt.Fprintf(&b, "[content of type %T omitted]\n", c)
		}
	}
	if res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			b.WriteString("\n" + string(raw))
		} else {
			b.WriteString("\n[structured content could not be read]")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// The JSON-RPC codes the specification reserves for itself (-32020 through -32029). A server answering
// one of these is speaking this protocol, so the answer is never "wrong URL".
const (
	codeHeaderMismatch          = -32020
	codeMissingClientCapability = -32021
	codeUnsupportedVersion      = -32022
)

// classify turns a transport or protocol error into the kind a person can act on. The upstream text
// never reaches the message; it is kept as Cause for the log. A JSON-RPC error object is read from the
// chain rather than guessed at from its wording, because the code is what says whether the server is
// reachable-and-MCP or simply not MCP.
func classify(server string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		// A cancelled caller is not a server fault, so the error goes to the turn's cancellation path.
		return err
	}
	var rpcErr *jsonrpc.Error
	hasRPC := errors.As(err, &rpcErr)

	kind := FailureProtocol
	switch {
	case errors.Is(err, context.DeadlineExceeded), isTimeout(err):
		kind = FailureTimeout
	case errors.Is(err, httputil.ErrUpstreamTooLarge), isTooBig(err):
		kind = FailureTooBig
	case hasRPC && rpcErr.Code == codeUnsupportedVersion:
		kind = FailureWrongEra
	case hasRPC && rpcErr.Code == codeMissingClientCapability:
		kind = FailureUnsupportedAsk
	case isRefusedByServer(err):
		kind = FailureRefused
	case hasRPC && rpcErr.Code == jsonrpc.CodeMethodNotFound:
		// An endpoint that has never heard of these methods is not an MCP endpoint, whatever else it
		// speaks — which is the one answer that tells a person to look at the URL.
		kind = FailureNotMCP
	case !hasRPC && isNotMCP(err):
		// A body that was never JSON-RPC carries no code to read, so its wording decides. Once a
		// server answered with a JSON-RPC error object it was understood as this protocol, whatever
		// the object says.
		kind = FailureNotMCP
	case isUnreachable(err):
		kind = FailureUnreachable
	}
	failure := &Error{Server: server, Kind: kind, Cause: err}
	logging.For(logging.MCP).Warnf("mcp server %s %s: %v", server, kind, err)
	return failure
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isTooBig reports an answer bigger than this process will hold, which is a fix on the server side.
// The two sources are MIKE's own body cap and the SDK's event cap, whose wording is "SSE event
// exceeded %d bytes without terminating"; a context deadline stays a timeout.
func isTooBig(err error) bool {
	return containsAny(err, "sse event exceeded")
}

// isRefusedByServer recognises the answer that means "identify yourself first": the SDK puts an
// upstream HTTP status in its error text and exports no type carrying it, so these are the status
// wordings it produces — "status 401", "status 403", "Unauthorized", "Forbidden".
func isRefusedByServer(err error) bool {
	return containsAny(err, "status 401", "status 403", "unauthorized", "forbidden")
}

// isUnreachable reports the dial failing: no route, no DNS answer, nothing listening.
func isUnreachable(err error) bool {
	var (
		urlErr *url.Error
		opErr  *net.OpError
	)
	if errors.As(err, &urlErr) || errors.As(err, &opErr) {
		return true
	}
	return containsAny(err, "connection refused", "no such host", "network is unreachable", "connection reset", "eof")
}

// isNotMCP reports the other end answering in a shape that is not this protocol. Each wording is one
// the SDK or net/http produces: "unsupported content type" and "failed to decode response" for an
// endpoint that answers HTML or junk, "status 404"/"status 405"/"status 5" for a page rather than a
// method, and the JSON-decoding wordings for a body that was never JSON-RPC. A server that answers
// with a JSON-RPC "method not found" is judged by its code in classify, not here.
func isNotMCP(err error) bool {
	return containsAny(err,
		"status 404", "status 405", "status 5", "content-type", "content type", "html",
		"method not found", "not found", "unsupported protocol version", "invalid json",
		"invalid character", "unexpected", "failed to decode", "cannot unmarshal")
}

func containsAny(err error, wants ...string) bool {
	text := strings.ToLower(err.Error())
	for _, want := range wants {
		if strings.Contains(text, want) {
			return true
		}
	}
	return false
}
