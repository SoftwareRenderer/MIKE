# MCP: Model Context Protocol

This module implements the client side of the Model Context Protocol (MCP). It handles dialing registered servers, listing tools, executing them, and reporting errors.

The address rules and sandbox warnings for MCP servers are detailed in `docs/confinement.md`.

## Protocol and Network Rules

- **Era Pinning**: MIKE supports only one protocol era. Servers using different versions are refused by name rather than negotiated down. The era is one constant: `Era = "2026-07-28"` in `backend/mcp/client.go`.
- **Transport**: Uses Streamable-HTTP only. Stdio is not supported to avoid subprocess management and environment leakage. Standalone SSE is disabled.
- **Capabilities**: `tools`, plus `elicitation` in form mode only. That declaration is what permits a server to ask a person anything at all — see *Asking for Input*. Resources, prompts, sampling and roots are declined; SEP-2577 deprecated the last two.
- **Security**:
  - **Egress**: Requests use an egress client that only allows loopback for the specific host.
  - **No Redirects**: Redirects are not followed to prevent proxying into the local network.
  - **Headers**: A stored token is attached to a request only for the host the row was registered
    with, and it is never echoed in a response body. The Test action resolves a masked header from the
    registry rather than the browser, so the row's id and the address are two separate pieces of request
    text: `probeTarget` sends the saved value only when the typed address names the same host
    (`types.SameHost`) as the saved one, and says in its answer when it withheld one.
- **Resource Bounds**: All incoming data is capped (e.g., `httputil.MaxUpstreamBodyBytes` for SSE and `toolresult.MaxCaptureBytes` for tool results).
- **What one listed tool may cost every prompt**: a listed tool is sent to the provider on every request
  of every project that enabled its server, and tool definitions are in no token estimate. So
  `maxDescriptionBytes` (4 KiB) caps one description, `maxSchemaBytes` (8 KiB) one serialized
  `inputSchema`, and `maxListingBytes` (64 KiB) one server's whole listing — all four of those sit in
  `client.go` beside `types.MaxToolsPerServer` (32) tools. A tool past a bound is dropped and reported
  through `report()` the way a colliding name is: the model is never offered what MIKE will not
  dispatch. A `$ref` is neither resolved nor rewritten; an accepted schema reaches the provider verbatim.
- **Wait Times**: Only a context deadline bounds a wait. A timeout of `0` means a call runs until it answers or the task is stopped.
- **One attempt per tool call.** A tool is not idempotent, so nothing retries it — not the transport
  (`MaxRetries: -1`), not the SDK's own multi-round-trip middleware (disabled), and not a call the
  server sent back for information. Only the session's context bounds the wait.


## Routing and Registry

- **Project Opt-in**: Projects opt into specific MCP servers. The offer (to the model) and the lookup (at dispatch) share a single path (`toolsForProject`) to ensure consistency.
- **Naming**: MCP tools are prefixed as `mcp_<server_slug>_<tool_slug>`. This prefix is reserved to prevent shadowing contributed tools. Colliding names are reported and dropped.
- **Caching**: Tool listings are cached per server and refreshed based on `refreshInterval`. Failed listings are not cached, meaning a dead server is dialed once per interval.
- **Registry Freeze**: If `MIKE_RESTRICT_MCP=1`, changes to the server registry (URLs, tokens) are refused. However, project-level enablement and disablement still work.

## Asking for Input (Multi-Round-Trip Requests)

A server may answer `tools/call` with `resultType: "input_required"`: the tool did not run, and
`inputRequests` says what the server needs before it will run it. This is how the pinned era asks a
person anything — the older server-initiated requests are deprecated, and a server "MUST NOT send an
`inputRequests` that the client has not declared support for". MIKE declares `elicitation: {form: {}}`
and answers it.

**The bridge is a turn, not a socket.** Nothing is held open and no GET stream is kept. `session.call`
returns the pending requests instead of fulfilling them: `MultiRoundTrip: {Disabled: true}` keeps the
SDK's middleware from answering them from handlers MIKE never registered. One attempt stays the rule,
which is what the spec assumes — a server "MUST NOT assume that clients will fulfill the `inputRequests`
or retry the original request".

- **The ask is not a failed call.** `runMCPTool` (`backend/exec/tool_mcp.go`) holds it and answers the
  turn with the server's own question, naming which server is asking. The turn settles it exactly as an
  `ask_question`: an auto-started task is answered from the root ancestor's context and the call completes
  inside the turn; any other task lands in Review and waits for the operator. `askQuestionResults` is
  what makes the two shapes one path.
- **The answer channel is MIKE's own argument.** Every offered MCP tool carries an optional
  `_mcp_input` object (`mcp.InputArg`) holding one reply per request, keyed by the server's own request
  names. `Registry.run` strips it before dialling, so a server is dialled with exactly the arguments it
  listed a schema for. A server tool that declares `_mcp_input` itself is never offered: its meaning and
  MIKE's would be indistinguishable on the wire.
- **`requestState` never leaves MIKE's memory.** It is the server's opaque token. MIKE echoes the bytes
  it received on the retry and puts none of them in a tool result, a transcript row or a log line; a
  model that re-typed an AEAD blob would corrupt the retry. It is held in `serverInputCache`, which is
  memory only: a run that ends before the answer arrives loses the entry, the model calls again, and the
  server asks again. `inputEntriesPerTask` and `inputEntryAge` bound what one task may leave held.
- **An answer is checked before the wire.** It must cover every request and each field that request
  declared required (`PendingInput.Accepts`). A gap is reported to the model with what is missing, rather
  than sent for the server to refuse.
- **Decline and cancel are answers.** Elicitation answers `accept | decline | cancel`, and clients "MUST
  … provide clear decline and cancel options", so the question says how to carry a refusal and
  `Registry.Decline`/`Cancel` send the action the operator chose. A refused call resolves: the tool did
  not run, the model is told the operator declined, and the run continues. A question nobody answers is
  the one case nothing is sent for, and the server's own timeout ends it.
- **Rounds are bounded.** A server asking again for what the reply missed is the guidance, so the second
  and third ask are put to the person like the first. Past `maxInputRounds` the call is refused and its
  held entry dropped, so the same call cannot be asked again.
- **A load-shedding ask is reported, not retried.** `input_required` with no `inputRequests` says "call
  again" without saying what it needs. A client MAY retry immediately; MIKE does not run a tool twice.
- **URL-mode elicitation is refused**, naming the server. It carries client duties MIKE has no UI for:
  pre-fetch, explicit consent, full-URL display, domain highlighting, punycode warnings. Declaring only
  `form` is the spec's own way of keeping a third-party address out of a self-hosted board, since a
  server "MUST NOT send elicitation requests with modes that are not supported by the client". A
  sampling or roots request arriving anyway is the same kind of fault.

## What a Fault Says

`classify()` chooses the kind and the kind chooses the sentence the operator reads; the transport's own
text stays in `Cause` for the log. "Check the URL" is the answer for `not_mcp` alone — a server that
answered JSON-RPC at all is reachable and speaks this protocol, and telling a person to look at their
address is a dead end.

- `not_mcp`: no JSON-RPC came back, or `MethodNotFound` did.
- `protocol`: a JSON-RPC error object MIKE has no more specific word for. `-32020` HeaderMismatch is
  here: the server is speaking MCP and rejected what MIKE sent it.
- `wrong_era`: the reserved code `-32022`.
- `unsupported_ask`: `-32021` MissingRequiredClientCapability, and an input request MIKE will not answer
  (a URL-mode form, a sample of the model, a root this client never had).
- `refused` / `unreachable` / `timeout` / `too_big`: an HTTP 401 or 403, a dial that failed, a deadline,
  an answer past the byte cap.
- `tool_error`: the tool ran and reported its own failure. Its sentence is the answer the model can act
  on, not a fault of the connection.

## What MIKE Does Not Honour

- **`ttlMs` and `cacheScope`** (SEP-2549) are read and ignored. A listing is reused for
  `refreshInterval` (5 minutes) however the server signals, so a server that says its list changed is
  not believed until the next refresh. Caching is a "MAY", and the interval is the bound.
- **The `io.modelcontextprotocol/tasks` extension.** A server returning a task handle hands the model an
  opaque handle it cannot poll; SDK v1.8.0 speaks none of it.
- **OAuth.** Static headers are the only auth, so a hosted server behind an authorization server reads as
  `refused` and the advice that goes with it cannot work.
- **Tool annotations beyond `title`.** `readOnlyHint`, `destructiveHint`, `idempotentHint` and
  `openWorldHint` are dropped on the way to the offer: published guidance is that clients "MUST consider
  tool annotations to be untrusted unless they come from trusted servers".

## Implementation Details

- **`backend/mcp/client.go`**: Manages connection, era assertion, and tool execution.
- **`backend/mcp/registry.go`**: Handles tool listing, caching, and naming.
- **`backend/mcp/probe.go`**: Implements the "Test" action for registered servers.
- **`backend/server/handler_mcp.go`**: Provides the `/api/mcp/test` endpoint.
- **`backend/config/mcp.go`**: Manages stored registry data and the freeze logic.
- **`backend/exec`**: Integrates MCP tools into the general tool runner and handles prefix routing.

## Verification

- `go test ./backend/mcp/`: Verifies era refusal, the declared and declined capabilities, listing bounds, the input request shapes and the fault kinds.
- `go test ./backend/exec/ -run MCP`: the offer, the dispatch, and every shape of an ask — asked, answered, asked again, declined, refused past the bound, and the state token kept out of the answer, the log and the transcript.
- `go test ./backend/config/ -run Restricted`: Verifies the registry freeze and configuration round-trips.
- `go test ./backend/server/ -run Restricted`: Verifies the Test probe behavior under a freeze.
