# HTTP and WebSocket contract

The general rules that reach this subsystem are in `AGENTS.md → Project Contracts`. This is who owns an endpoint, the shape of the frames, the route
table's exemptions, and the error vocabulary.

## Who may talk to whom

The frontend talks only to the Go server. No request from a browser reaches a model provider: every LLM
call is proxied by the server, and realtime is one WebSocket through Go. A screen that called a provider
directly would hand that host the conversation, the model's URL and any key beside it — a host the
operator never approved.


## Which package owns an endpoint

**Each domain package is responsible for serving its own endpoints.** `backend/api` holds the handlers for domain resources —
`TaskHandler`, `ProjectHandler`, `BoardHandler`, `GitHandler`. A new handler for a task, project, board
or git route goes there, constructed in `NewServer` and registered on the `*Server`'s mux. `backend/server`
holds the transport: the listener, TLS, session/CSRF middleware, the shutdown stage table, and the detached
base context. It therefore holds the endpoints that are *about the listener* — the `(*Server)` methods in
`handler_*.go` (`handleFS…`, `handleThread…`, `handleSessions…`), which are methods on `Server` because they
access `s.broadcastTaskDiff`, `s.lockWorktree`, `s.fsWriteTarget` and use the `s.gitProject` lock.
`handleTaskSend` is one of them for the same reason: the truncation it may perform releases the checkpoints
the discarded turns pinned and the forks keyed on their rows, which is `handler_message.go`'s responsibility.

Dependencies flow from `server → api` and never in reverse; `backend/api` imports no `backend/server`, which is why a
handler that needs the hub or a lock is *injected* with a function value instead. This one-way dependency is what
prevents certain refactors that would otherwise introduce import cycles. Folding every handler into one
package would require moving `Server` with them or creating a `server ↔ api` import cycle. Splitting
`backend/api` by domain would require a shared-helper package to solve a naming problem, because
`resolveTask`, `requireWorktreeMgr` and `resolveWorktree` (`http.go`) are shared between `task.go` and
`git.go`. The mixed `Handle*`/`handle*` naming inside `backend/api` is a reflection of this boundary: a handler is exported because `backend/server`'s route table names it; it is unexported because only
the package calls it.

## Who may call a route at all

Two credentials provide access to this server. A session cookie provides access to all endpoints protected by the authentication middleware. A bearer
token provides access to the patterns in `tokenScope` (`backend/server/token_auth.go`) and nothing else. The grant is
checked against the pattern the mux reports for the request, so a route renamed without editing that
map loses its access rather than keeping one under the old name. `docs/api.md` is the client-facing
version of that list and of what each route does; `TestTokenScopeIsTheApprovedSet` holds the code and
that list together. Nothing else in this file changes for a token caller except CSRF, which has no
cookie to protect.

The five `/api/updates/*` routes are excluded from `tokenScope` because bearer tokens are for headless clients, and no headless client should be replacing this server's binary. They are
session + CSRF routes, all five declare their verb, and `GET /api/updates/status` answers from what the last
check learned rather than making a request of its own — the row that route serves is docs/auto-update.md.
`POST /api/updates/prepare` and `POST /api/updates/apply` are the pair that changes anything, split so the
fetch can run on a detached context while the swap stays behind a click; the route that ends the process is
`POST /api/updates/restart`.

## The JSON era this server speaks

Every byte crossing this boundary — request body, response body, WebSocket frame, stored payload — is
`encoding/json/v2` with its own defaults. No call site passes an option that restores v1's shape. Those
defaults are the contract, and `backend/httputil/json_defaults_test.go` fails when one of them drifts.

Three of them are load-bearing for whoever reads a response:

- **An absent list or map is `[]` or `{}`.** A client counts what arrived instead of testing for `null`
  first. A field that truly means "absent" says so with `omitempty`, not with a nil it forgot to set.
- **A nil `[]byte` is the empty string.** Whether a payload exists is not readable off its bytes, so a
  route that must tell "no file" from an empty file carries a separate field for the difference.
- **A member matches a field on its exact name.** A payload whose casing differs is dropped in silence: no
  error, and the field keeps its zero value. Nothing relaxes this for a whole decode. Where a named
  upstream really does send another casing, that field carries `case:ignore` and a comment names it.

Key order in a marshaled map is unspecified, so nothing may compare two marshaled maps byte for byte. A
check that writes one to a golden file passes `json.Deterministic(true)` and says why.

A body another machine hashes is that rule with a cost attached. A provider matches the bytes of a
request against what it cached, to reuse the blocks it already computed. So the chat body is marshaled
`json.Deterministic(true)` at `llama.postChat`: any other key order misses that cache on every turn of
every run. It is the only outbound LLM body — streaming and non-streaming both post through that one
function. `go test ./backend/llama/ -run
TestChatStreamSendsIdenticalBytesForTheSameConversation` fails when the order varies again.

The grammar is enforced in both directions, and a foreign payload meets it first. A duplicate member name,
bytes after the value, and invalid UTF-8 inside a string are each an error — where v1 takes the last
duplicate and writes U+FFFD. Only v1's `Decoder` tolerates bytes after the value.

Foreign bytes are repaired where a tool's result is settled, at `exec.toolResultText`. Three consumers
marshal that string — the task frame, the stored tool_call row and the conversation — and the row's
marshal error is discarded, so foreign bytes would persist a half-written row. The per-result cap also
cuts on a byte index and can split a rune. `backend/exec/tool_result_utf8_test.go` fails when the repair
goes. Bytes from any other foreign source (a commit message, a provider's own response) still meet a hard
error, and a request body carrying one fails to build.

**An encoder refusal is a 500, never a success with a short body.** `JSONResponse` and `JSONError` marshal
into a buffer, and write status and headers only once the whole body exists. `Header().Set` and `WriteHeader`
reach the wire the moment they are called, so the old order set the status, found the value unencodable,
logged the failure and returned — a `200 OK` with nothing behind it, which the browser reads as JSON and
reports as `Unexpected end of JSON input`. A value the server cannot encode is the server's fault: the
answer is MIKE's sentence at 500 and the cause at `component=http`. A route that means to refuse should
refuse itself, and `fsutil.IsText` is what a file's bytes are asked before they become a string.
Tests: `backend/httputil/json_response_test.go`.

A payload forwarded without being understood is a `jsontext.Value` from `encoding/json/jsontext`. That is
exactly what `json.RawMessage` is: v1 defines it as an alias of that type.

Tests: `backend/httputil/json_defaults_test.go`, `backend/httputil/json_response_test.go`.

## Frames

- Inbound WebSocket frames use the `stream.AppStreamMessage` structure (`Data` is a `jsontext.Value`).
- **Outbound** frames are sent as flat maps built where they're broadcast, with no shared envelope struct in
  Go. A `task_event` carries `task_id`/`event` beside `data`, so the client reads `msg.task_id`, **not**
  `msg.data.task_id`. A `task_deleted` frame carries both `project_id` and `task_id` and is broadcast to
  every connected client, including clients viewing another project. The project scope lets each client
  clean storage without guessing when several project subscriptions overlap.
- `tool_result` carries `bytes_written` only after a successful `write_file`, using the count returned by
  the writer after the atomic write lands. The same field is persisted in the tool-call row's result JSON.
  `tool_progress` never carries a write count; failed and interrupted calls omit it, while a confirmed
  zero-byte write carries an explicit zero.
- `sandbox_network_stats` is one of those frames: `flows` and `closed` carry the task container's relay
  ledger (`proto`, `local`, `remote`, `state`, `rx_bytes`, `tx_bytes`). `proto` is the IP protocol number
  (1 ICMP, 6 TCP, 17 UDP); ICMP rows carry the bare host in `local` and `remote`, since ICMP has no ports.
  `dns_servers` carries the operator-configured upstream resolver IPs without ports; the relay's guest
  resolver (`169.254.1.1`), which the guest uses, is not in that list;
  `blocked` rows carry `proto` as well. The relay meters each frame at the instant it moves, and `rx_bytes`
  is what the guest received. `run_id` resets per container run. A `host` beside a flow or a refusal is the
  name the container's own resolver answered that address with — display text only, absent when no DNS
  exchange was seen; the client shows it beside the address, which stays the row's identity. The client
  folds rows by peer, protocol and `state`, summing their bytes. The relay's key includes the guest's socket
  too, so one peer reached from several sockets arrives as several rows. `local` is never displayed. The
  client keys a row by that peer-protocol-state pair, never by array index, and a container nobody measured
  emits no frame at all. `groupFlowsByPeer` folds it, and `frontend/src/lib/utils/__tests__/network-stats.unit.ts`
  holds the rule. `docs/sandbox-runtime.md → A container's network record` owns the measurement.
- `subscribe_task` carries `no_rows`: this connection holds no conversation rows of its own, so the task's
  replay buffer is kept whole for it. `docs/reconnection.md → The Replay Buffer` owns that
  rule and what clears the claim.
- A frame that is not a JSON object is dropped and reported once (`parseStreamFrame` in
  `api/helpers.ts`, the one reader of both sockets' `onmessage`). A `JSON.parse` throw inside `onmessage`
  is swallowed by the event loop: the frame is lost, the socket stays open, and the app believes it is
  current. Test: `api/__tests__/ws-frame.unit.ts`.
- A server **progress stream** has one client reader: `readEventStream` in `api/helpers.ts`. It splits the body
  on the blank line that terminates a frame and yields `{ event, data }`. The writers are `data: %s\n\n`
  (`backend/api/project.go`, `backend/extensions/handler.go`) and `event: %s\ndata: %s\n\n`
  (`backend/exec/merge.go`). A response with no body is the reader's error. A frame the stream stopped inside
  is dropped, because half a frame is not one. Whether an early end is a failure is the caller's decision,
  since only the caller knows which frame it needed: a `done` event, a build result, a cloned project. The
  reader applies no deadline — a stream ends when the caller's `AbortSignal` does, and that cancellation never
  reads as an outage. A component iterates typed frames from the API layer instead of reading bytes
  (`streamCommitPreview` in `api/tasks.ts`). Four streams read through it: clone progress, a sandbox image
  build, an extension install, a commit-message preview. `grep -rn getReader frontend/src` re-counts them.
  Test: `api/__tests__/event-stream.unit.ts`.
- The **clone stream** (`POST /api/projects/clone`) writes one JSON object per `data:` frame, typed by
  `type`: `progress` carries `percent` and, when Git prints them, `received_bytes` and `bytes_per_second`;
  `status` carries `message`, `done` carries `project`, and `error` carries `message` and a bounded `detail`.
  The first measurement is the current received byte count, not a percentage of the repository's total;
  the second is Git's current reported rate, not an average calculated by MIKE. The board prints them as
  text only: they do not make the object-percentage bar determinate, which stays indeterminate at 0% and
  100%. An absent measurement omits its text. A `status` message is the server's own sentence, the phase
  `git clone --progress` names, or one submodule outcome from `submoduleReporter`
  (`backend/git/submodules.go`). Only the phases in `clonePhases` (`backend/git/clone.go`) are forwarded,
  which is what keeps a repository's text out of a browser. The reporter redacts every line it emits, so an
  address git dialed with a credential in it never arrives whole. A frame whose payload is none of
  these is dropped by the reader, which is also what the reader does with a build log line. Tests:
  `backend/git/clone_test.go` for parsing, `backend/api/project_clone_stream_test.go` for the writer, and
  `api/__tests__/project-clone.unit.ts` for the reader.
- Use optimistic UI for user messages (add immediately, skip the echo).
- Model/provider changes ride a `user_message` with optional `model_name`/`llama_server_url`.
- **A frame that names a stored row carries that row's `created_at`.** The instant is the one the row was
  written with — `storedRow` and `frameInstant` (`backend/exec/loop.go`) hold it from the write to the
  frame — never a second `time.Now()` beside it. `user_message`, `error`, `complete` and the
  `reasoning_progress` closer all name a row, so all four carry it. A frame that names no row carries no
  instant: `frameInstant` answers `""` for the zero time rather than inventing one.
- **The instant a chat row prints is the server's, or there is none.** `ChatEntry.createdAt` is that
  instant and nothing else, so a row the server has not stored prints no timestamp. That covers the
  optimistic send, an entry still streaming, a queued or refused send, `starting_container` and the build
  box. A browser-only row that must sit among stored rows carries `openedAt`, which orders and is never
  printed — one field for each clock, so neither is read for the other's purpose. An answer printed a
  minute before the question that asked for it is this rule breaking.
  Tests: `backend/exec/turn_stats_test.go`, `backend/exec/system_note_test.go` and
  `frontend/src/lib/services/__tests__/stream-handler.unit.ts` hold the frames and the client.
  `make test-e2e SPECS=chat-messages` holds the labels a reader sees, with the two clocks made to disagree.

### The filesystem reading is pushed, never asked for

`storage_usage` is a flat frame with two shapes under one name. The first carries `total_bytes` and
`avail_bytes` — the server's own filesystem, measured with `statfs` on the worktrees root
(`cfgStore.WorkspaceDir()`, wired in `backend/server/server.go`) — and goes to every connection. The
second carries `project_id`, `tasks_bytes` and `tasks_count`, and goes only to the connections holding
that project. Neither is asked for: there is no route for them, and `apiroutes` would refuse one,
because a route nobody calls is the failure that rule exists for.

- `avail_bytes` is what an unprivileged process can still write, so a filesystem's root-reserved blocks
  count as *used*. That is the space this server can fill, and the Done count warns on it: past 80%
  used the count turns red behind a warning symbol (`isStoragePressured` in `utils/storage-usage.ts`).
- It is a **current-state value**, not a record of transitions: a client that misses one keeps the
  reading it holds. Three things push it. `BroadcastTaskUpdated` does it when the task it carries has
  landed in Done — that move is when the worktree the count represents grows. `Broadcast` does it after
  a structural change has settled — that is how clearing Done, or deleting a task or a project, stops
  the count from staying red over space just freed. That broadcast runs after the teardown steps, so the
  bytes are gone by then. `HandleStream` does it to a connection it has just accepted, so a board opened
  after the last task landed is not left showing nothing. The two pushes that name a project push that
  project's task figure with the filesystem reading, each to its own audience.
- The frame is `null`-suppressed: with no probe wired, or a probe that cannot read the root, no frame is
  sent at all. A frame of zeroes would be a divide-by-zero the client cannot tell from an empty disk.
- The task figure is the apparent bytes under `<worktrees root>/<projectID>/<taskID>` and how many such
  directories exist. A task's git objects are not in that figure — a worktree's `.git` is a pointer file,
  and the objects live in the project's `.git`.
- The figure belongs to the board that asked for it. A client reading one project is never sent what
  another holds, and a board with no figure of its own draws no line rather than "0 B in 0 worktrees"
  (`storageTasksSentence` in `utils/storage-usage.ts`).
- A checkout is not a `statfs`, so the walk never runs where a frame is built. `SetTaskSpaceProbe` hands
  the stream a measurement of **one project**, which the stream caches per project for
  `defaultTaskSpaceTTL` and refreshes on its own goroutine: the reading that started the refresh carries
  the older figure, and another reading follows with the new one.
- A walk starts only where a reading is owed — a project's first subscription, a task landing in Done, a
  settled teardown — and only while a connection holds that project, so a project no board has open is
  walked by nobody. Its cached figure goes with its last subscriber, which is what makes a reopened board
  measure afresh rather than trust a figure of unknown age.
- Part of a total is refused rather than shown. `backend/git`'s `MeasureProjectTaskSpace` prices each
  checkout under an entry cap inside one deadline, which one project spends alone. One checkout it cannot
  price is no figure for that project and leaves every other project's figure standing. With no figure
  ever taken neither key is sent; a figure once taken survives a later failure, because a figure that is
  out of date is not a figure that is wrong.
- Only a directory named after a project row that still exists is priced — the guard `GarbageCollect`
  sweeps by, and the reason MIKE's build scratch tree, which shares the root, is never counted as a task.
- Tests: `backend/stream/app_stream_storage_test.go` for who is told what, and
  `backend/git/taskspace_test.go` for what one project's walk prices.

Test: `backend/stream/app_stream_storage_test.go` drives all three over a real socket. The name is in
both vocabularies (`backend/types/ws.go`, `api/events.ts`) and `make archgate RULE=wsevents` fails if
one side drops it. The task figure is `-run Figure` in that file, and `go test ./backend/git/ -run
TaskWorktreeUsage` is the walk's own accounting. The client's half is
`frontend/src/lib/api/__tests__/stream-storage-figure.unit.ts`, which sends a real frame, because the
dispatcher in between decides whether the figure reaches the tooltip.

### The task row a browser holds has no result text

`output` is the text the agent reported when its turn ended. It is the largest field a row has, and nothing in
`frontend/src` reads it: the chat shows the thread's messages, and the `token` frames carried those words
already. So a whole task row reaches a browser only through `stream.TaskForBrowser`, which clears the field —
in the `task_updated` frame and on the board route. The key still arrives, empty, so a row always has the same
shape. `GET /api/projects/{projectID}/tasks[/{taskID}]` answers in full; it is token-scoped and its reader
asked for the result (`docs/api.md`). This holds because every client write names the fields it changed
(*Partial updates decode into pointer fields*). Measured with the byte counter in `backend/stream/traffic.go`:
a row is about 750 bytes of fixed shape, and one holding a 6.3 KB result cost 55 KB over 8 broadcasts to one
tab, against 6.4 KB with the field cleared. Tests: `backend/stream/browser_row_test.go`,
`backend/server/board_row_test.go`.

### A retried LLM call names itself in a field

When the first attempt of an LLM call fails, `sendRetryHint` (`backend/exec/loop.go`) broadcasts one
`hint` frame for the whole retry sequence — never one per attempt — carrying `role: "system"`,
`kind: "retry"` and `error: "<cause>"` beside the stored row's id and sentence. The client marks the
awaiting line from `kind` and takes the reason from `error`; it never reads `content` to work out what
the frame is, because the sentence is copy and the two fields are the contract. Tests: the abort cases
in `backend/exec/llm_crash_test.go` (one stored row for three attempts), `stream-handler.unit.ts`.

The stored row is the permanent record that the provider was interrupted; the awaiting line is live
state and clears when the retried call streams (`clearAwaiting`) or when the turn ends (`complete`,
`error`). A turn that ran tools and then lost the provider leaves no partial assistant row: the dead
call never reached `finalizeTurn`, which is what persists it. So the client drops the half-streamed
text with `dropAbandonedTurn()` and the retry streams the answer in its place.

### A collapsed turn's reasoning rides as a count, never as text

`collapse_reasoning` (Settings → Preferences, `docs/adding-a-preference.md`) keeps a call's reasoning text off
the wire while it is being written, on unless the stored row says `false`. What replaces every `reasoning`
frame of that call is `reasoning_progress`:
`{"chars": N}`, the characters this LLM call has reasoned. The client prices that count into the token rate it
shows, and never estimates one from a partial text, because no text arrives.

The figure beside that count is `formatReasoningRate`'s (`frontend/src/lib/utils/reasoning-rate.ts`) average
over the stretch `useOutputRate` (`frontend/src/lib/composables/use-output-rate.svelte.ts`) has been watching.
The corner re-reads its own clock while it is up, so a provider gone quiet reads as a slower average rather than
as the rate from before the pause. A stretch prices nothing until it is a second old, and nothing until
something arrived inside it; the corner then says `Processing` alone. The first count frame already carries what
the flusher buffered before it, and bytes the row never saw have no pace to report.

Its numerator is every token the stretch watched arrive. The measure behind it is `generatedChars`
(`frontend/src/lib/utils/reasoning-rate.ts`), which sums what one LLM call has generated from the entry's own
strings: the counted reasoning, the answer text and each tool call's argument text. The stretch takes that
reading when it opens and prices only what arrives afterwards, so the numerator is the stretch's, not the whole
call's. The count stops moving the moment the model leaves its thinking phase and the frame that closes it
waits for the row, so an `edit_file` call would otherwise stream its whole new file against a frozen numerator.
What the model did not write earns nothing: a tool's own output and the `[HIDDEN]` a redacted read leaves where
the reasoning was are not priced. Reading current strings rather than accumulating is what makes a replayed
`tool_call` frame unable to inflate the total.

The figure divides only what the row witnessed, so a backlog handed over in one beat — a reconnect's replay —
still reads fast for a few seconds, until its own average pulls it down. Nothing caps it: a ceiling would be a
guess about the provider, and the number is the reader's clue that the wire really sent that much at once.

`chars` is cumulative for one LLM call and resets with it — the boundary that resets `newStreamFlusher`
(`backend/exec/loop_stream.go`) — because the client accumulates per assistant entry and an entry is one call. It is
a **state** frame, not a content frame: `bufferContentFrames` (`backend/stream/app_stream_buffer.go`) leaves it out,
so a reconnect replays the newest count and rebuilds the rate from one frame rather than a transcript of them.

When the call ends the reader is shown what the rules say they must see. `types.ShouldHideReasoning`
(`backend/types/reasoning.go`) is that rule, the same predicate the message window's redaction pass applies, so
a row cannot be readable by one path and withheld by the other. Reasoning that is the call's whole answer
comes once, as one `reasoning` frame holding the complete text.

The same preference also decides what the screen opens by itself. `ReasoningBlock`'s auto-open heuristic — a
short reasoning, a row whose tool calls are its only other text, a call still streaming — reads the uncollapsed
wire, where the text arrived unasked. `collapse_reasoning`, handed down by `reasoningProps` in
`frontend/src/lib/components/Chat/ChatEntries.svelte`, keeps every row shut until the reader clicks the toggle.
A row whose text is already in hand opens from those bytes; the `?full=1` read stays the path for the text that
was withheld.

Every collapsed call that reasoned ends with one more count frame, whichever way that rule went. Its `chars` is
the call's full total, which the client counts into the context donut because stored reasoning costs the next
call's context. It carries `message_id` too, naming the row that stores the reasoning: what "Show reasoning"
reads through `?full=1`, and — since `complete` names only the run's last row — the only way an earlier call of
a multi-call turn stays openable. The count half is what that rule decides nothing about. The buffer holds the
newest count frame for whoever subscribes next, so a call that left no closer reads to a view arriving later as
reasoning still arriving. The client draws its thinking notice from any count never closed while the run is in
flight. A call that reasoned nothing sends no frame: nothing was announced to close, and a row named over an
empty reasoning is a toggle over nothing.

The count is never an address. `ReasoningBlock` (`frontend/src/lib/components/Chat/ReasoningBlock.svelte`)
offers its toggle over text the browser already holds, or over the row a closer named — kept as
`ChatEntry.reasoningRowId` (`frontend/src/lib/types/index.ts`), because the entry's own id is what `complete`
renames. A view that never saw the closer has a count and nothing to ask, so it draws no button. `readFrom` is
where the block decides both, and the read is made against that row alone. A `?full=1` answer carrying no
reasoning text ends the offer: no button stays open over a corner that shows nothing. The same rule keeps the
fold honest — with `focus_on_messages` hiding a row's cards and its text, an unopenable toggle is the only
thing left on the row.

The client also closes the counts the buffer never closed, once it is told the **run** is over. A `status` frame
naming one of the five `terminalTurnStates` (`backend/stream/app_stream.go`) is that instruction.
`StreamState.endOpenTurn()` (`frontend/src/lib/services/stream-state.svelte.ts`) is its one implementation: the
open `reasoningPending` counts go, the wait line and the retry notice go with them, and an entry left with
nothing to render goes too. That last rule is `withoutPendingCalls`'s (`rendersAnything`) in
`frontend/src/lib/utils/chat-entries.ts`. The client owns this cleanup rather than each button doing its own, so
a stopped task reads the same whoever asked for the stop.

A run can still be talking after that frame: a cancelled call flushes what it buffered. Until the next `running`
`status` frame, or the `hint` that announces a retry, `token`, `reasoning`, `reasoning_progress` and `tool_call`
are not drawn and cannot re-mark the task streaming. A count out of that flush would otherwise open a thinking
notice over a paused task, and re-marking the task puts the card's `Running` badge and the Stop button back.
Both rules are `StreamState`'s; the handler only asks it.
Tests: `backend/exec/loop_reasoning_test.go` for what the run sends, and `stream-handler.unit.ts` for each
terminal state closing the count, a late count after `paused` drawing nothing and marking nothing streaming,
and a resumed turn never being muted. That a count no closer answered offers no toggle, and the row the
closer named does, is the same pair of files. The notice's own drawing is
`chat-entries-collapsed-reasoning.unit.svelte.ts` (it survives whichever branch draws the entry, stays down
while the call's own tool runs, stays down over a stopped turn, and keeps a whole-answer reasoning shut until
the reader clicks), and its figure is `reasoning-rate.unit.ts`
and `reasoning-block.unit.svelte.ts`. Both lanes are clicked through in
`frontend/tests/e2e/collapsed-reasoning.spec.ts` and `frontend/tests/e2e/stop-thinking-notice.spec.ts`.
The measurement both rows share is `frontend/src/lib/composables/__tests__/output-rate.unit.svelte.ts`.
That the buffer's newest count is always a closed one is
`go test ./backend/exec -run 'TestAFreshSubscriberOverARunningToolCall'`.

### A lock wait says how it ended

`lock_wait` is a task event with one shape for every domain. `domain` names the wait: `worktree`, `stash`,
`model`, or `other` for a name this app does not know — an unknown one draws a wait rather than nothing.
`waited_seconds` is the elapsed wait as an integer. `phase` rides only where the caller has a finer answer (a
model wait says `first_token`). The frame repeats every `stream.LockWaitNoticeEvery`
(`backend/stream/app_stream.go`) while the wait lasts, and comes once more when it ends. That ending is named:
`acquired: true` when the lock was taken, `withdrawn: true` when the caller was called off before it held the
lock. The client clears the line on either ending and reads nothing else from them. Only the caller knows which
happened, and a spinner left over a wait nobody is making any more is what this frame exists to prevent. A free
lock sends nothing at all.

Which waits are abandonable is the server's decision, not the frame's: a request's context calls a person off,
and a path no request owns (the executor's own rewind) passes one no browser can cancel. `docs/locking.md → Watched Waits` owns that side.
Tests: `backend/stream/lock_wait_test.go` (both endings on the wire), `stream-handler.unit.ts` (either ending
clears the line; a lost ending costs a repeat, not a spinner).

### A broken failure loop adds no frame shape

The `loop_breaker` preference (Settings → Task defaults, `docs/adding-a-preference.md`) answers the run that
reached its consecutive-failed-turn limit instead of ending it. What it sends is three frames the client
already knows, in this order: a `hint` with `role: "system"` and `kind: "loop_breaker"`, the `user_message`
echo of the `Proceed` instruction it stored as a user row, and a `status` frame reading `running`. The rows
are the record — a `system` note (display-only) and a real user row — and the frames only show them landing,
so a client that reconnects mid-break reads the same conversation. `chat.system.loopBreaker` words the note
and `loopBreakerNoteText` (`backend/exec/loop_breaker.go`) stores that sentence on the row; the kind strings
and `chat-entries.ts` must agree case for case. Tests: `backend/exec/loop_breaker_test.go`,
`chat-entries.unit.ts`.

### A tool call the user stopped says so in a field

A user message does not queue behind the tool call that is running. `toolCallContext`
(`backend/exec/interrupt.go`) cancels the context one turn's tool calls run on: a command dies with its
process group, and the calls that have not started never start. Every call of that turn answers
`Interrupted` — the killed one and each one that never ran — because the assistant row already asked
for them, and the card and the provider are both waiting on a result.

`tool_result` carries `interrupted` beside `success` because `success: false` covers a crash and a stop
alike, and the card colours them differently (green, red, yellow). The same key rides the row's
`tool_result` JSON, so a reload keeps the colour. An interrupted turn settles nothing: no failure
counted, no question awaited, no commit, merge or Done (`docs/commit-and-done.md`). The message that
stopped it is the next call's input.

A task stop is not a message. It cancels the wider context, so the running call reports its command
failing and the run ends with no further provider call. The calls after the running one do not run: they
answer `Stopped` (`stoppedToolResult`). A stop removes the task's execution state, and a tool call reads
the container's read, write and edit functions from it. A turn reaches that state only through
`ownExecutionState` (`backend/exec/executor.go`), which returns it only while it is the state this run
created. A turn whose task was started again therefore stops, rather than working in the newer run's
container and worktree. Tests: `TestUserMessageInterruptsRunningToolCall` (`backend/exec/interrupt_tool_call_test.go`)
and `TestStoppedTurnDoesNotDispatchItsRemainingToolCalls` (`backend/exec/tool_call_ownership_test.go`),
`TestBuildToolResultEvent_Interrupted`, `stream-handler.unit.ts`, `chat-entries.unit.ts`.

### What an interrupting message may delete

The rows decide, and the screen is told which they are. `finalizeToolTurn` (`backend/exec/loop_turn.go`) persists
the assistant row, and `runTurnToolCalls` writes one `tool_call` row per call before running any of them.
As each row lands a `tool_progress` frame names it: `{"tool_id": …, "message_id": …}`. So a card carrying `messageId` is a
row while its command is still running — no answer need have arrived.

`StreamState.abandonInterruptedTurn` (`frontend/src/lib/services/stream-state.svelte.ts`) is the one place
that rule is applied, and both paths into it go through it: the chat's own send, and the
`status: cancelled` frame that tells every other screen. A streaming entry goes only when nothing in it
carries `messageId`. Drop a row's card and the `tool_result` frames that answer the stopped call resolve
nothing: the turn and its text vanish until the transcript is read from the database again.

Filter before closing the entry. Closing clears `isStreaming`, the flag that identifies the entry, so a
handler that closes first deletes neither the half-streamed text nor the card no row answers.

Tests: `stream-handler.unit.ts` (the kept card, the dropped one, the cancelled frame arriving alone) and
`TestRunningToolCallNamesItsRowWhileItRuns` (`backend/exec/interrupt_tool_call_test.go`), which reads the
wire while a command runs.

### The commit slot is released by the server, not by the click

`commit_status` is a flat frame — `task_id` and `status` beside `type` — that `BroadcastCommitStatus`
(`backend/stream/app_stream.go`) sends to every client of a project. `status` is one of `queued`,
`processing` and `released`. The first two fill the receiving browser's one slot per project
(`CommitQueueStore`, which is what the review bar's "Committing…" ring and its queue badge read); `released`
is the only thing that empties one. `App.svelte` applies a frame through `CommitQueueStore.report`, and a
release naming another task clears nothing — the badge belongs to whichever task holds the slot.

The release is written by a `defer` in `HandleCommitAndDone` (`backend/api/task.go`), not by the browser
that clicked. The click is not always the browser showing the badge: the board card's move control, a second
browser on the same project, and a write replayed from the offline queue each fill a slot no request of
theirs ever finishes. `TaskChat` still releases its own slot when its call returns, which covers a socket
that was down when the release went out.

Tests: `TestCommitAndDoneAnnouncesTheCommitSlotReleased` and
`TestCommitAndDoneReleasesTheSlotWhenGitRefusesTheCommit` (`backend/api/commit_status_test.go`) read the
wire across the whole click and across a refused commit. `per-task-records.unit.svelte.ts` holds the release
that empties a slot, and the one that spares another task's badge. `commit-status-released.spec.ts` commits
on the board and then reads the review bar.

## Provider routing

`PUT /api/config` is a partial update with two required pairs:

- `worker_provider`/`worker_model` — chat, and the model a task runs on when nobody chose one. The
  browser resolves it with `resolveWorker` in `$lib/utils/providers.ts`. The server resolves it with
  `WorkerTarget()` in `backend/config/llm.go`, which `applyTaskDefaults()`
  (`backend/api/task_defaults.go`) writes onto a created task that named neither half of the pair. A
  request naming one half is left as sent: the worker's model may belong to another provider. A task
  created with no provider at all is still created, pairless, and refuses to start until one exists.
  Tests: `backend/api/task_defaults_test.go`, `backend/config/worker_target_test.go`.
- `utility_provider`/`utility_model` — titles, summaries, commit messages, checkpoint labels;
  `utilityTarget()` in `backend/exec/model_slot.go`, falling back to the task's own URL/model.

**The two probes dial the wire the card names.** `POST /api/config/test-connection` and
`POST /api/config/fetch-models` each take `interface` beside `llama_server_url`. It is what the person is
testing, not what was stored — the card being tested is usually one that has not been saved. An empty value
falls back to the stored row through `ProbeInterface` (`backend/config/provider_interface.go`), the same way
a masked key falls back to the stored key. `probeChatEndpoint` and `probeModelsEndpoint` compose the URL and
the credential headers from the helpers the client itself uses, so a probe cannot drift from the requests that
run a turn. `docs/llm-streaming.md → Provider Interfaces` owns what each wire is. A failed test stays a 200
whose message carries the reason; only the provider-file lock answers 403. Tests:
`backend/config/probe_interface_test.go`.

## Partial updates decode into pointer fields

Never a `map[string]any` read behind type assertions. `PUT /api/projects/{projectID}/tasks/{taskID}` uses
`taskUpdateRequest` (`backend/api/task_update.go`) and `PUT /api/config` uses `configUpdates`
(`backend/config/updates.go`): absent key = leave alone, present key = write (including `""` and
`false`), JSON null = absent. A single-value assertion (`v.(string)`) panics and the recovered panic
reaches the browser as a 500; the `, ok` form silently drops the value and answers 200, so the UI believes
its own save. Wrong types are a 400 naming the field, and validation runs before anything is written.
Tests: `backend/api/task_update_test.go`, `backend/config/updates_test.go`.

An explicit `branch` key is an intentional choice, not a stale whole-row write. `UpdateTaskBranch` clears the
pending model name and moves Main/task-named threads that held the old name in the same transaction; fork branches
keep their own names. A PUT without `branch` preserves the current row's branch so an executor or board copy cannot
undo an automatic rename. Tests: `TestPUTTaskBranchClearsPendingModelName`, `TestUpdateTaskPreservingBranch`.

A `providers` payload is judged by value as well as by shape: a sampler override outside its range
(`validateModelSampling` in `backend/config/sampling.go`) is a 400 naming the provider, the model and
the field, and the stored configuration is untouched. Test: `backend/config/sampling_test.go`.
`docs/llm-streaming.md → Sampler overrides: a blank field sends nothing` owns what each field means
on the wire.

A row's `interface` is judged the same way. `validateProviderInterface`
(`backend/config/provider_interface.go`) refuses a value that names neither wire, naming the provider. Nothing
clamps a mistyped one into the default: a row read as `openai` would send Messages-shaped bytes at a
chat-completions endpoint, and the operator would read the provider's refusal as an outage. The same check
runs on the operator's provider file, where it is a boot refusal. An absent key is not a refusal — a row
built in Go carries no interface and speaks the OpenAI-compatible wire. Tests:
`backend/config/provider_interface_test.go`.

## The acknowledged memory alert

`tasks.memory_alert_ack` is on every task payload: `null` when nobody dismissed the alert, an object
`{peak_mb, oom_kills, limit_mb}` when someone did. The object is the numbers the alert showed at the
time, which is what
decides whether it comes back (`memoryAlertAckCovers` in `$lib/utils/memory-stats.ts`; the client owns
that rule and the server stores only what it is told). It is a column on the row, so one dismissal
serves every device, and the route that writes it broadcasts the task the way any other task change
does: `POST /api/projects/{projectID}/tasks/{taskID}/memory-alert-ack`. All three fields are required —
an ack covering less than the alert dismissed would leave it standing on the device that did not click —
and each is a 400 naming itself when absent, wrongly typed, or negative.

## Prioritizing a task that waits for a slot

`POST /api/projects/{projectID}/tasks/{taskID}/prioritize` moves that task to the front of the provider
queue it is waiting in for a running-task slot, and answers `{"promoted": true|false}`. The false is the
queue's answer, not a fault. The task may already hold its slot, or wait on the memory budget, which no
click reorders. With `unpin_llm_slots` on there is no such queue at all: the wait has moved to the
per-request gate, where a waiting run is `running`, so the client never offers the button. `backend/api/task.go:HandlePrioritize` reads the queue through
`exec.TaskExecutor.PrioritizeQueuedTask`, which knows a task's waiter only while that wait lasts — the
queue lives in memory, so a restart returns it to arrival order and no column records the request.
Nothing is broadcast: the queue position the task's own stream reports every second is what tells every
open tab what changed, which is also why the client offers the button only for the wait this route can
answer. Tests: `TestTaskGate_PrioritizeRunsTheQueuedTaskFirst`, `TestPromote_ServesThePromotedWaiterNext`,
`TestPrioritizeAnswersWhetherTheTaskIsQueued`, and the client's rule for which wait may ask in
`frontend/src/lib/utils/queue-priority.ts`.

## Route verbs

Every `/api` route declares its verb in the pattern (`s.mux.HandleFunc("POST /api/…")`), so the mux
answers 405 with an `Allow` header before any handler runs, and handlers do not check `r.Method` to
refuse. A new methodless `/api` route is an archgate `routes` violation, so it fails `make check` rather
than being noticed in review. A methodless route also escapes `CSRFMiddleware`, which guards non-GET only.

That skip is a client-side rule as well: `apiFetch` asks for the token only for a method the
middleware guards (`needsCsrf`), so a GET sends no `X-CSRF-Token` and issues no probe for one. It matters
because `/api/auth/session` is the request that *supplies* the token. A safe method that asked for one
would spend a round trip fetching a header the server ignores — the probe for the answer first fetching
the credential for the question. Tests: `frontend/src/lib/api/__tests__/auth.unit.ts`.

Exemptions, each with a reason: the extensions file-server subtree (`/extensions/`) and the two WebSocket
upgrades (`/api/stream`, `/api/lsp`), which upgrade on GET and never inspect the verb.
The four passkey ceremony routes are public for the reason the ceremony exists: no session exists when
they are called, so there is no cookie for CSRF to protect and nothing for a token to reach. They are the
only public `/api` paths besides `/api/health`, `GET /api/auth/session` and `GET /api/tls/ca` — the last
public for the reason `docs/tls.md → Certificates on disk` gives. Each ceremony route declares its verb and
runs behind the login rate limiter — `docs/passkeys.md` owns what the pairing code inside one of them
is and is not allowed to buy.

`POST /api/auth/passkey/register/finish` is the one route with two bodies, because one pairing code has two
things it can buy. `{ticket, name, response}` is a registration. `{ticket}` alone, with `response` absent or
`null`, is the sign-in a code opens when no passkey can be made, and `MIKE_ALLOW_PAIRING_LOGIN` decides
whether that body is answered or refused. Every other ceremony body keeps demanding its response: the two
`finish` routes share one decoder and it is told which of them is answering.
`handler_preview.go`'s two `r.Method != http.MethodHead` checks suppress a HEAD *body*, not a
request, and `handleTaskMessages` takes three verbs through one function.

The frontend is served **behind** the mux (`spaBehind`, `backend/server/routes.go`), never as a route in
it. That is a route-verb rule rather than a styling preference: a catch-all pattern inside a
`ServeMux` outranks that mux's own verb-mismatch answer. A `GET` on a POST-only `/api` route would
be served the application document — a 200 that reads to a caller as a route which accepted the request. Behind the
mux, an unmatched path outside `/api/` is the SPA's and everything under `/api/` keeps the mux's answer,
405 and `Allow` included. `TestTheSPANeverSwallowsTheMuxsVerbRefusal`
(`backend/server/handler_static_test.go`) pins both directions: a wrong verb under the frontend chain, and
a wrong verb through the chain the server actually runs.

A handler that switches on `r.Method` is not a methodless route and is not stale either. Nine branches
across six files (`api/task.go`, `api/project.go`, `config/config.go`, `extensions/handler.go`,
`server/handler_message.go`, `server/handler_thread.go`) end a verb switch in
`httputil.MethodNotAllowed`. Because a `GET` pattern also matches `HEAD`, it is that arm which answers
HEAD — deliberately, so `HEAD /api/config` refuses while `HEAD /api/health` answers.
`TestGETPatternAlsoAnswersHEAD` pins which side each route is on; deleting those arms would turn nine
deliberate 405s into bodiless 200s.

Two consequences: net/http matches the **most specific path first**, so `GET .../tasks/done` reaches the
`{taskID}` handler and answers 404, not 405; and a `GET` pattern also matches `HEAD`. Tests:
`backend/server/routes_method_test.go`; gate: `scripts/archgate` `routes` rule.

One action is one verb: `/api/extensions` answers `PUT {id}`, `PATCH {id}/enabled` and
`PUT {id}/dependency-cache` — the verb its caller sends, not that verb plus an alias — and
`POST .../tasks/{taskID}/resume` is registered on `executor.HandleRetry` directly, because the client's
Resume and a restart of a failed turn are the same operation.

`GET /api/preview-nav/{token}` answers the preview watchdog's question — which page the token last
served — and sits *beside* `/api/preview/` rather than inside it. Everything under that prefix is
public and answered by the token alone, so a session-authed control living there needs a carve-out in
the auth rule and reserves one name inside every previewed repository.

`apiroutes` asks the other half of the question: a registered `/api` pattern must match a path literal in
`frontend/src` or in `scripts/mike-healthcheck.sh`, so a route nobody calls fails `make check` as surely as
a route missing its verb. It is the same debt as an unheard stream event, and a route nobody reaches still
costs a verb, a CSRF arm and a lifecycle classification. A path counts as a caller through the idiom that
sends it — `` `${API_BASE}/x` ``, a bare `'/api/x'`, and the relative path handed to `streamOperation` in
`api/extensions.ts` — and test files are not callers. A route whose path no literal can spell (a
`{name...}` tail) is exempted by name, naming where the URL is written instead. Three exemptions: the two
WebSocket upgrades, whose URL is built from `window.location.origin`, and
`GET /api/preview/{token}/{path...}`, whose sub-resource URLs the server writes into the document it
serves (`rewriteRootRelative`). Gate: `scripts/archgate` `apiroutes`.

## A project deletion may take the folder

`DELETE /api/projects/{projectID}` asks for no body and answers 204. The Remove dialog's folder checkbox
adds `{"delete_data": true, "confirm_name": "<folder>"}`. Three refusals come back **before any teardown**,
so a request that is told "no" has stopped no container and deleted no row. They are 404 when no row names
that project, 400 when the row carries neither grant (`projects.cloned`,
`projects.initialized`), and 400 when `confirm_name` is not the basename of the row's own `path`.

- The browser disables the destructive button until the name matches; this route is where the name is
  checked. A client that skips the dialog gets the same refusal.
- The person's refusal answers MIKE's own sentence, and a failed removal answers `httputil.Fault` with its
  cause in the log — the two are never mixed (`→ Errors`).
- The folder is removed **before** the row, so a failure leaves the project on the board to retry rather
  than a checkout no row owns: `docs/storage.md → The one folder a deletion may also take`.
- A queued offline deletion carries both fields, because the replay must be the request that was made and
  not a lesser one that quietly keeps the folder (`docs/reconnection.md`).
- The image built from that project's Dockerfile retires with the folder — the mechanism and why an image
  the person chose are both `docs/sandbox-runtime.md → A project image builds inside a sandbox container`.

Tests: `backend/api/project_delete_data_test.go`, `backend/api/project_cloned_test.go`,
`backend/api/project_init_folder_test.go`,
`backend/sandbox/remove_project_image_test.go`,
`frontend/src/lib/api/__tests__/project-delete.unit.ts`.

## A send may take the thread back before it lands

`POST /api/projects/{projectID}/tasks/{taskID}/send` carries one field the executor never reads:
`replace_message_id`. Set, the thread is taken back to that row first and the message lands where the deleted
row stood, so an edited message and the turns that answered the old text are one request. Unset, the route is
the executor's own send unchanged.

The named row has to be the active thread's **last user row** at the moment of the request. A newer user row
means the conversation moved somewhere this click cannot speak for, and a send flushed from the offline queue
lands long after the click that wrote it: the route answers 409 and truncates nothing. `handleTaskSend`
(`backend/server/handler_send.go`) peeks that one field and hands the body on, so every other field stays the
executor's to parse and its duplicate-send guard sees a thread ending where the message belongs.

**Tests:** `backend/server/handler_send_replace_test.go` — an edit-and-send leaves one user row and moves the
task out of Review, with and without an attachment, and a replace naming a row that is not the thread's last
user row leaves
the thread whole.

## A replayed write carries the identity it sent first

Three bodies carry a `client_token` the server acts on — `POST …/tasks/{taskID}/send`,
`POST /api/projects/{projectID}/tasks` and `POST …/tasks/{taskID}/threads/fork`. The client mints one identity
per write and sends that same one with every replay of it, so a request whose answer was lost arrives as the
same write rather than as a second one: `docs/reconnection.md → The Offline Queue`.

A token already answered is answered with what it produced, and nothing runs again. All three answers carry
201 and the body the first arrival got: the send the message row (`id`, `role`, `content`, plus `thread_id`
when the row has one), the create the task, the fork the thread. Each route asks `ClaimedWrite` or
`ClaimedCreate` (`backend/store/claims.go`) **before** it changes anything, which is what keeps a replayed
edit-and-send from being refused by the truncation its own first arrival caused. The claim is recorded after
the write lands, by `ClaimWrite`, against the task or project the request named.

Four bounds on the answer. A token is text from the request, so it is answered only inside the scope the
request named. `client_claims` is looked up with `task_id`, or `project_id` for a create, which has no task
yet; a token presented under another task claims nothing. A claimed row that has since been deleted answers
404 for a create and a fork, never a fresh write: recreating the row would undo that deletion. A send whose row
is gone (a later edit truncated it) is written again as the new message it now is. And an empty token claims
nothing, so a body that sends none keeps the behaviour it had, the send route's own last-row dedupe among them.
And a claim row is dropped when its task is deleted or once it passes `claimRetention`, so an identity older than
that runs again rather than being answered.

Every other route ignores the field: a move, a rename, a status change and `PUT /api/config` are
last-writer-wins and answering the same value twice is the same result. The guard answers a replay, never a
race — two arrivals carrying one token that land together both find nothing claimed.

**Tests:** `backend/server/client_claim_test.go` — a replayed send, create and fork leave one row each, a fresh
identity for the same words still runs, one task's identity answers nothing for another, and an edit replayed
after its own first arrival still lands. `backend/store/claims_test.go` holds the claim itself.

## Child rows under a task path

A route under `/api/projects/{projectID}/tasks/{taskID}/` names a task, but threads, messages and the
diff cache are keyed by task or message id alone, so the lookup that fetches one never learns which task
asked. Each of these resolves the task in the path first (`store.Task(projectID, taskID)`). Where
the row carries a task of its own it compares its `TaskID` with the path before anything is read or
deleted; `server.messageInTask` is the helper for the message routes, and `HandleTaskDiffFile` settles
the pair before the cache. A handler that hands `{messageID}` straight to `TaskMessageByID` answers
for another project's row.

Tests: `backend/server/handler_message_ownership_test.go`, `backend/api/git_diff_file_ownership_test.go`.

## The conversation is a window, not the thread

`GET /api/projects/{projectID}/tasks/{taskID}/messages` answers the **newest window** of the task's active
thread: the body stays the flat array of rows (chronological, oldest first) and the window rides two
response headers — `X-Messages-More`, and `X-Messages-Before`, the opaque cursor that asks for the
next-older page. Nothing counts the conversation: a row total is a second walk of it, and no client asks
for one. `?limit=` sizes the window **in units of conversation, not rows**. An assistant row and the
`tool_call` rows whose `assistant_msg_id` names it are one answer; a user row is one on its own. Opening a
task wants the newest handful of answers, and the row count of five answers depends on how much tool work
each one did. Default 5, ceiling 25 — outside that a 400 naming the parameter — and `?before=<cursor>` walks
back. `?from=<cursor>` **floors** one page of that walk. The named row is the oldest the page may answer,
and the rows below it stay for the next page rather than being skipped. A floor travels with `before` — alone
it would name an older end for a read starting at the newest one — and is a 400 naming `from` if it is not a
cursor this route issued. A cursor the route never issued is a 400, not an empty page: a client
must not read its own bad token as "no history". `full=1` changes only the redaction, never the window,
and `GET …/messages/{messageID}` is unchanged.

Two invariants hold the transcript together under paging. **A page never opens on a row it cannot explain**.
The cut falls at a unit boundary, so a window never starts on a `tool_call` whose assistant row is missing:
a card is never drawn for a response the page never received. The one case that breaks it is an answer
holding more rows than the read's own row ceiling, which the read cannot see past; that page opens mid-answer and
the row that opened the answer arrives on the next page. One turn can hold more answers than a
window, so a page may open mid-turn. `X-Messages-More` is what says older content exists. **Every row is handed
over exactly once across the pages.** The cursor names the oldest row this page holds, so the next page
starts older. Nothing between two reads is skipped or repeated. **A floor does not break that rule.** It
bounds where one page stops. `X-Messages-Before` of a floored page names that page's oldest row like any
other, so the rows below it stay one read away — answered later, never jumped.

**The prompts are a read of their own.** `GET /api/projects/{projectID}/tasks/{taskID}/turns` answers where
the user rows are: the newest prompts of the task's active thread, oldest first, with `X-Turns-More` and
`X-Turns-Before` naming the older page. Each carries its row id, its instant, and `text` — the head of the
prompt up to `store.TurnLabelChars` characters, bounded in the read rather than in the response. Each also
carries `cursor`: that prompt's own position, in the encoding the window's `before` and `from` take. A client
that wants one prompt's rows asks for them by name instead of walking to them. The chat's sticky header
needs the prompt above the rows it holds, and the window counted in answers cannot name it. One turn is
routinely more answers than a window, so the prompt that opened that turn is older than every row the task
opens on. Default 10, ceiling 50 — outside that a 400 naming `limit` — and a `before` this
route never issued is a 400 naming `before`. Its cursor names a prompt and the window's names a row: the
two reads share the cursor's encoding, not its meaning. Tests: `backend/store/messages_turns_test.go`,
`backend/server/handler_turns_test.go`.

**The client owns the merge.** `TaskChat` keeps every row it has fetched and rebuilds the transcript from
all of them. `prependRows` in `$lib/utils/chat-window.ts` dedups by row id, so a turn longer than a page is
still one entry once both pages are held. **A newest-window read joins the rows held, it never replaces
them**. The window is the newest answers, so every row it does not name is older than every row it does.
`applyWindowRead` puts the window behind the older pages, and the cursor naming their oldest row keeps
answering "what is above the screen". The transcript draws a read ahead of the entries it does not name, so
a read that answers alone puts the newest answers above the older pages. The bottom of the list stops being
the newest content, and the jump-to-latest button lands on an old row. A window that opens nowhere inside the
rows held cannot be joined: another thread's read, or a truncation that cut the overlap away, answers alone.
A window **may open past the prompt that opened the turn**, because a page is cut at an answer boundary, not at
a turn's. A folded transcript is the one case the client goes and fetches that prompt itself: a screen of nothing
but counted lines reads as an empty one. See *A folded turn is one line → The line is never the whole
transcript*.
**Paging has two starters**, and each names what it wants. The list edge is the passive one: it fires a
request a viewport and a half before the reader gets there (`atTopOfList` and its `EARLIER_EDGE_VIEWPORTS`,
in `frontend/src/lib/utils/chat-window.ts`), so the page lands while they are still reading toward it. The
bubble floors one page at the prompt it names. The go-to-first control reads the conversation's opening page
(`?head=1`) and lands that, then fills the rows between it and the window with the ordinary `before` walk.

**The head read is the other direction, not a window with a floor.** `?head=1` answers the oldest `limit`
answers, oldest first, cut at an answer boundary like any page — `store.TaskMessageHeadPage` reads it and
`oldestUnits` cuts it. It refuses `before` and `from` with a 400 naming the parameter: the two directions cut
from opposite ends, and honouring both would return rows the reader holds while skipping the ones between.
It carries neither `X-Messages-Before` nor `X-Messages-More`, because it is not a step of a walk and a client
that read a cursor out of it would page the wrong way. A client asks it with `getTaskMessageHead`, which
sends no `If-None-Match`: the revision describes the newest window, which this response is not.

**The gap a head read leaves is the client's to name, never to fake.** It is never cached — a page fetched by
cursor or by head is not a window, and `widenCache` writes the newest window alone. It is never drawn as
though it were real: `TaskChat` keeps the head rows in their own list, and `ChatEntries` sets a notice
between the two halves while the fill runs, rather than a spacer guessing at the height of rows nobody has
read. The head rows join the transcript through `prependRows`, so the walk reaching the start drops them on
its own, and a newest-window read that cannot be joined clears them with the conversation it replaced.
Tests: `backend/store/messages_head_test.go`, `backend/server/handler_message_head_test.go`, and
`frontend/tests/e2e/chat-window-scroll.spec.ts` for the landing while the fill is still out.

The scroll
position is preserved by re-finding the entry under the top edge of the viewport (`data-entry-id`), never
by a pixel guess, and re-applied over the frames after the insert. Entries are `content-visibility: auto`,
so the rows above report placeholder heights when a page lands and grow after it. That placeholder is worth
measuring: a row is 98-239 px with the median at 220 px, which is what `contain-intrinsic-size` is set to.
An estimate far under that grows while the reader travels into it, and the anchoring chases each stage.
Measured, one landing slid the reader 156 px off their row before this settled. The reader's own scroll
**ends the settling**, read from two places. The follow tracker counts a wheel, a touch, a key or a drag as
intent, and the loop stops when that count moves; a wheel is the reader whichever way it went. The position
is the backstop for the gestures that send no event: a scrollbar thumb dragged, or a kinetic scroll coasting
after the finger left the screen. There `readerScrolledUp` is the rule — an upward move the loop did not
write is the reader's, and a move downward is not, because scroll anchoring writes that direction too. The
position alone says too little: rows landing above push `scrollTop` down while a fling pushes it up, and the
sum can read as nobody being there (measured: 11 app writes across one 26-notch fling). On touch the
listeners cannot see the coast at all, so the settle once wrote against the fling (measured on a phone
viewport: 28 writes in 91 frames).
The offline cache holds **the newest window plus the rows this browser already saw directly above it**,
bounded by `CACHED_ROWS_FLOOR`. A window of five answers is fewer rows than an earlier open may have read, and
an offline reload opens on the bigger of the two. Rows a window leapt past are dropped, not kept: a page is
only ever prepended, so a holed mirror either skips the hole or lands the fetched run above older rows. A page
fetched by cursor is still not cached on its own — that is what the merge is for, and the `mergeCachedRows`
cases in `chat-window.unit.ts` are what holds the bound.

**A delete takes its rows out of the mirror.** That merge only widens: every row the fresh window does not
name goes back above it. A deleted row left here is therefore written back by the next read and drawn by the
next open that has no read. So the delete prunes the mirror beside the call the server answered —
`dropCachedMessage` and `cutCachedMessagesFrom` (`frontend/src/lib/storage.ts`) take the rows and their
`message-full:` copies — and the queue's replay of a queued deletion prunes when it flushes. The screen's own
row list is pruned with them, because a rebuild of the transcript draws from it. `offline-cache.unit.ts` holds
the prune; `chat-dismissed-notice.spec.ts` holds what the reader sees.

The read walks the `(scope, created_at)` index for the window's positions, then fetches those rows by
`rowid`. Positions come first, so the cut and the sort run over index entries, and the answer to "is there
an older page" is one bounded `EXISTS` on the same index. The sort, the cut and the redaction pass are
therefore proportional to the window, not to the thread. The walk is not covering: `id` and `role` are not
index columns, so every position is looked up in the table — measured at 3x the cost of the same walk over
`created_at` and `rowid`. `role` is what the answer boundary is cut on; dropping `id` from the walk is the
lever if that number ever matters.

**The window bounds rows, not bytes.** The read takes at most `MessageRowCeiling` positions, which is the
response guard when the newest few answers are enormous; a conversation of a few rows holding tool output
costs what reading those rows costs. Keeping that case bounded by bytes is a budget over the window, which
this does not have.

Tests:
`backend/store/messages_window_test.go` (including the `EXPLAIN QUERY PLAN` claim),
`backend/server/handler_message_window_test.go`,
`frontend/src/lib/utils/__tests__/chat-window.unit.ts` (the page-up dedup and the join a newest-window read
makes). `frontend/tests/e2e/chat-window-scroll.spec.ts` answers what only a browser can: nothing is rendered asking
the reader to fetch a page, reaching the top edge fetches it unasked, and the page leaves the reader on the
row they were reading. A page landing mid-fling moves them nowhere: no app write, and no frame where the row
under the top edge shifts with no wheel behind it. `frontend/tests/e2e/chat-scroll-follow.spec.ts` holds the
same rule for a position change no gesture explains.
`frontend/tests/e2e/chat-scroll-jitter.spec.ts` answers the touch half, which the
wheel spec cannot: it tags every `scrollTop` write so an app write is distinguishable from the browser's
kinetic scroll and anchoring, and asserts the settle leaves a fling alone and a still reader on their row.

## A row names its model only when that is news

The line under an assistant row carries the model its turn ran on, and nothing else — no token count, no
seconds. It is printed only when it says more than the model selector says. `modelNamesToDraw`
(`frontend/src/lib/utils/chat-model-name.ts`) returns the names to print, and `ChatEntries.svelte` gives each
row its `modelName` from that set. An empty name mounts nothing. While every loaded row names the current
selection the set is empty. Once one row names something else, every row prints its own, so a model switched
mid-task is visible where it was switched.

Two decisions the code cannot state on its own:

- The selection is a pair: `selectedModel` and the selected provider's display name. An agent with no static
  model list is labelled by that display name, and an agent's compaction row names its provider, not a model.
  One name would label every row after a single compaction.
- The set is read from the rows the window holds (this file's *The conversation is a window, not the thread*).
  A model used outside the window joins it when that turn is scrolled in, and the rows on screen then agree
  with one another.

What the row lost, the donut and the export keep. The token counts ride the `complete`, `stats` and
`summarization` frames, because `lastPromptTokens`, `contextState.used` and `cost` are read off them
(`frontend/src/lib/services/stream-handler.ts`). `ChatEntry.stats` holds the two per-row counts for the same
reason: the donut is recounted from the last assistant row after a history read and after a model switch. No
timing figure crosses the WebSocket. `prompt_ms`, `predicted_ms` and `duration` live in `task_messages` and
`project_token_stats`, which a usage export reads.

Check: `frontend/src/lib/utils/__tests__/chat-model-name.unit.ts` for the rule, and
`backend/exec/turn_stats_test.go` for the `complete` frame's key list.

## A folded turn is one line

`focus_on_messages` (Settings → Preferences → Chat, `docs/adding-a-preference.md`) is a display decision the
server stores and never acts on: every byte a turn produced still reaches the browser, which is what separates
it from `collapse_reasoning`. It is on unless the stored row says `false` — `foldViewsFor`
(`Chat/ChatEntries.svelte`) reads the absent row as on, and so does the Settings toggle. The e2e lane stores it
off, because its specs read the cards the line hides (`docs/testing.md → E2E conventions`). `foldRows` (`frontend/src/lib/utils/chat-fold.ts`) holds the whole rule and
returns what each row shows. `Chat/TurnFold.svelte` is the only thing that draws a line.

The fold hides a call's reasoning and every tool card except the calls carrying what the person must answer —
`ask_question` and `request_review` are `TURN_ENDING_TOOLS` (`chat-layout.ts`), and folding one would put a
question behind a count. A turn holding only such a call gets no line at all.

Consecutive assistant rows carrying nothing but tool work are one wait, so they share one line. The first of
them draws it and carries the summed count, the calls and the reasoning characters. The rows behind it are
hidden, not unmounted, so expanding reads them back instead of rebuilding them. The hide belongs to the row's
entry, never to its message: an entry the browser skips reserves its last size, so a chain hidden from inside
leaves a column of blank space where the pinned reader sits. A row with a message of its own, or a question
card, is not part of a run and draws its own line. The open state is keyed by the row that draws the line, and
`ChatEntries.svelte` holds it, so a scroll-driven remount does not shut the run.

The line is a control, never a label: it is the only way back to the cards and reasoning behind it. Shut, it
names what it hides (`5 tools used`); open, it names the click that shuts it (`Hide 5 tool results`) — and
counts only the calls a card was folded away for, never the reasoning. The chip both it and the reasoning
toggle wear is `.chip-btn` (`styles/shared.css`), where a control's colour lives and a component adds only
where the chip sits. While the turn produces what the line hides — no plain text of its own on screen yet —
the spinner and the averaged rate say so, so a reader who cannot see the text is not left with silence.

That row is `Chat/TurnWorking.svelte`, and one shut run at a time shows it. `busyRunForFooter`
(`frontend/src/lib/utils/chat-fold.ts`) names which, and `ChatEntries.svelte` hands it to
`Chat/QueueIndicator.svelte`, the line under the conversation. It shows there rather than in the line because the
two states alternate: the wait is raised the moment the last tool call is answered, and dropped by the frame that
follows it. One place for the indicator keeps the conversation still. Two runs keep the row inside the line. The
run the reader opened shows the cards it hides, so its wait belongs beside them. A run whose line carries no count
has nothing else in that line: the row is its only way back. The rate averages the stretch of producing the
reader has been shown. `useOutputRate` (`frontend/src/lib/composables/use-output-rate.svelte.ts`) samples the
run's generated text when a stretch opens and prices only what arrives after that, so the figure restarts when
the stretch ends. A run that reasoned for a minute before it asked for its first call is not read as one second of
that minute.

The row reports one of two states, never both, and the number that ticks beside either is `aria-hidden` as the
rate is. `chat.fold.processing` with the averaged rate reports the run generating what the line hides.
`chat.fold.waitingForTools` with the time the oldest open call has been open reports the run waiting on a tool of
its own: the generating stopped and the answer has not arrived. Without that second state a folded call leaves no
sign the turn runs: the bubble above it blinks when it has one, and a row read back mid-turn shows no cursor. The
caller reports producing over the wait, because the fold keeps `working` and `waiting` as separate facts.

Only a call behind the line is waited on. A turn-ending call keeps a card, and that card carries its own spinner
and elapsed time, so a run waiting on `ask_question` reports nothing here, and an opened run reports nothing for
any call it uncovers.

The open call is the only gate, so the row never asks the task whether it runs: `mergeLoadedHistory()` drops a call
no run will answer (`everyPendingCallId()`), so one that reaches these entries belongs to a turn still running.
The wait is timed from that call's own `startedAt`, or from the moment the row was shown when the call reports
none.

The count and the wait are two rows, each its own button, stacked because the count is what the reader watches:
one row with both would slide the count sideways twice per turn. Both answer the one click, `handleFocusToggle` on
the row that draws the line, so the wait is never a chip that does nothing: pressing it puts every card and the
reasoning the line hides on screen. The row under the conversation offers the same press for the run it reports —
`busyRunForFooter` names only a shut run with a count, so that run always has something behind its line. The
opening belongs to the screen: `ChatEntries.svelte` keeps it in its own state, which the task view destroys, so
leaving the task and coming back folds the run again. A lock wait and the busy row answer different
questions — one names why the turn is held, the other that it is still working — so the band under the
conversation says both, never one in place of the other. A row whose every byte sits behind a line shows no
model stats, no timestamp, no delete and no regenerate, and mounts no actions strip: the screen offers no click
over what the reader cannot see. Opening the line restores the normal layout, interleaved reasoning
included.

The band under the conversation belongs to the turn, not to the task. It is mounted while the task has work to
report (`bandInPlay` in `ChatEntries.svelte`) and takes no room at rest. Its one line is `--chat-status-row-h`
(`frontend/src/app.css`), an overlay rather than a row of the layout. Below that line the band's box carries
`--chat-float-inset`, so the band reaches the transcript's bottom edge while its controls keep the inset they are
born with. The transcript keeps a pad at that edge (`--chat-status-band-h` on `.chat-content`) exactly as tall as
the band's box, so nothing the turn does changes the scroller's box. A pad that came and went per tool cycle would
move the rows under a reader the follow tracker is pinning
(`frontend/src/lib/composables/use-chat-follow.svelte.ts`); a task at rest has no followed reader, so it keeps no
pad.

The row holds both answers. The wait for the model and the run's own work are never up in the same frame, and the
pair that is — a lock wait beside the run's chip — fits beside it. What is not said is simply not rendered, so a
row with nothing to report holds no button and says nothing to a reader of the a11y tree. The sentence clips to an
ellipsis and keeps its whole text in `title` (`.wait-label`); the spinner and the controls never yield to it, and
the chip yields its own words rather than pushing the row wider.

The two floats over the transcript's bottom edge — Jump to latest, and the wait for a window read — live in that
pad as well. With the band down they float at the corners as they always did; with it up they are content at the
end of the row, so the words yield to them and a float never lies over a control the band mounts. Only their
position is the row's: the box, the shadow, the entry animation and the `--chat-float-inset` off the edge below
them are the corner's, so one control never reads as two. The row's own box is what holds that inset, which is why
it clips nothing of a float and still holds one height.

`frontend/tests/e2e/focus-messages-scroll.spec.ts` measures the scroller's height across a folded turn, and that
the band stays one line of the token's height above the floats' inset. It also measures that the band paints
nothing but its chip, and that a float never covers a control of the band. The same float is then measured in both
of its places — the box, the shadow, the entry animation and the inset from the edge below and beside it must be
one control's. And the band is gone once the turn ends.
`provider-task-concurrency.spec.ts` measures that the longest sentence stays on its row.
`make test-e2e SPECS=focus-messages-scroll` runs the first two.

### The line is never the whole transcript

A counted line is what a turn's tool work reads as **under a message**. With nothing above it, the fold leaves a
panel with a chip in it and nothing to read — what a task opened mid-run looks like. The window answers the newest
five answers, and one turn is routinely more answers than that. The prompt that opened the turn is then older than
every row held, and a reader who never navigated away has it already, so the two screens must be made of the same
rows. `nothingButLines` (`chat-fold.ts`) says when every row is the line or behind one. An open run answers false:
what the reader opened is not something they cannot see. `ChatEntries.svelte` then asks for the rows the read left
behind, through `onFetchTurnRows`.

The prompt to walk to comes from `promptAboveRows` (`chat-window.ts`), and it must be older than every row held. A
prompt newer than the rows is a send no read has answered, not context, and flooring a walk at it asks a page for
rows it cannot both keep and reach. The walk is the one the sticky bubble performs, at the widest page the messages
route answers (`MESSAGE_JUMP_LIMIT`): a page at the route's 5-answer default spends the whole bound 25 answers in,
and a turn of any length never reaches its message. It is bounded at `CONTEXT_PAGES_FOR_LINE` pages, because it
starts itself and a thread that never wrote a message would otherwise pull all of it down. One prompt is asked for
once.

Past that bound, or when no prompt read names one at all, the line comes off. The bound assumes the reader's own
scroll takes over, and a fold over every row leaves a transcript shorter than its own scroller: no top edge to ask
from, and a chip over nothing to read. So when the walk ends without landing its prompt, `ChatEntries.svelte` draws
the rows unfolded. That is the state `focus_on_messages` off draws: each open call's card carries its own spinner
and elapsed time, and the band's row for the run is gone with the line. A message reaching the screen brings the
fold back, whether the reader scrolled it into place or a later walk for another prompt fetched it.
`bringMessageUnderTheLine()` reads the fold as it *would* draw (`foldedRows`), never as the screen may draw it:
hiding the line may not cancel the read that removes the hiding.

Tests: `frontend/src/lib/components/__tests__/chat-focus-messages.unit.svelte.ts`, which is the one command
that fails when this stops being true — `cd frontend && bun test ./src/lib/components/__tests__/chat-focus-messages.unit.svelte.ts`.
The prompt the walk names and the bound it walks to are `frontend/src/lib/utils/__tests__/chat-window.unit.ts`.
`make test-e2e SPECS=focus-messages-scroll` walks the real executor's long turn, because only the executor writes a
turn longer than the bound: that spec is what fails when the walk asks for a narrower page, or keeps the line over
a transcript with no message in it.
The rate `TurnWorking.svelte` reports — in the line and in the band — is measured by
`frontend/src/lib/composables/__tests__/output-rate.unit.svelte.ts`.

### A fold may not take the older pages away with the rows it hides

The older pages are reached by travelling to the top edge — `atTopOfList` (`chat-window.ts`), fed by the scroller's
own scroll event. Hidden rows take no room, so the fold can leave the transcript no taller than its own scroller:
`scrollTop` sits at 0, the wheel moves nothing, and the scroll event that asks never arrives. `tallEnoughToScroll`
(`chat-window.ts`) is that question. `ChatEntries.svelte` asks it of the layout — when the rows change, and on the
frame the sticky header recomputes on — and answers a fold that is hiding something (`foldViews` holds a non-null
row) with a page of `onLoadEarlier`. It is bounded at `FOLD_FILL_PAGES`, reset once there is something to scroll,
because a thread of nothing but tool rows never grows tall enough to end the asking by itself. The reader's own
scroll stays the ordinary way to a page; this is only the case where scrolling is impossible.

**What one streamed token costs the fold is the rows' tool calls, not their text.** `ChatEntries.svelte` derives
`foldViews` over the whole conversation, so every row's fields are read through the reactive store on every token.
Measured over the real `foldRows` with 220 rows on screen, one token costs 1.6 ms. Keeping the row's text out of
the read path leaves that unchanged, and reading the same fields untracked barely moves it; keeping the rows'
*tool calls* out of it brings it to 0.4 ms. The cost is materialising `entry.toolCalls` and each call's fields,
not scanning messages, and `untrack` cannot buy it back because the read itself is the price. A task opened
normally sits far inside the figure — a window is 25 answers (`MESSAGE_JUMP_LIMIT`) — and the reader reaches it by
paging back through roughly nine windows. Taking the 4× means keeping each call's count, its card-carrying calls
and its open wait where the calls are written, beside `activeToolCalls` in
`frontend/src/lib/services/stream-state.svelte.ts`, instead of deriving them from the rows each time.

Tests: `frontend/src/lib/components/__tests__/chat-entries-folded-fill.unit.svelte.ts` for when the layout asks, and
`make test-e2e SPECS=focus-messages-scroll` for the fold, the scroller's height and the wheel together — the spec
opens a real task mid-tool-call, which is the condition no fixture stages.

## The image a provider is shown

An attached image is decided once, in the browser, before a byte of it is stored. The tray's thumbnail, the
IndexedDB draft, the POST body, the `attachments` column and the `image_url` part are one picture. Nothing
downstream resamples, and no Go code decodes an image.

**Two caps decide it.** The byte cap is the server's file limit — `MIKE_FILE_SIZE_LIMIT_MB`,
**`docs/configuration.md`** — served on `/api/config` as `file_size_limit_mb` and read as
`appStore.fileSizeLimitBytes`, so the size the browser turns away is the size a route refuses. It is the size
an uploaded file may be, so an image may be as large as any file the same gesture drops. A config that names
none — the offline mirror's copy, or a server that never resolved one — means the built-in default
(`DEFAULT_FILE_SIZE_LIMIT_BYTES`, `frontend/src/lib/utils/file-drop.ts`), never zero, which would refuse every
file. The pixel cap is `MAX_IMAGE_PIXELS`, and `scaledImageDimensions` answers the largest integer pair
on the source's ratio that fits it, or nothing when the source already fits. `MAX_IMAGES` bounds how many a
message carries.

**An image inside both caps keeps the bytes it arrived as**, unread and unencoded, because resampling a
picture that already fits costs quality for nothing. A bigger one is drawn down by `decodeImage`:
`createImageBitmap`, a canvas, and a re-encode under the mime type it arrived as. `NewImagePart` hands that
mime to the provider, so the format the person attached is the format the provider is shown — a canvas that
would write a PNG where a GIF was asked for reports nothing.

**What cannot be an image becomes a file.** Over the byte cap, undecodable, or a format no canvas writes:
`readImageAttachments` returns it under `asFiles` with its reason, and the composer's file path writes it into
the task's `.mike-uploads/` and inserts the path, exactly as a dropped archive does. A toast names the reason.
The Create Task modal has no worktree yet, so it defers those bytes instead of claiming an upload; see
`docs/reconnection.md → The Offline Queue`.

**The bound that follows is the message bound.** `httputil.MessageBodyBytes` is *derived* from the file
limit — four attachments, plus the third base64 adds — never written beside it. A raised limit that left a
hand-written body cap behind refuses the attachment in `MaxBodyMiddleware` before any handler sees it, with no
route naming the cause. Every route
that carries a user message therefore reads at `httputil.MessageBodyBytes(fileLimit)`. There are four: creating a task
with a first prompt, `POST …/tasks/{taskID}/send`, `PATCH …/messages/{messageID}`, and
`POST …/tasks/{taskID}/threads/fork`. The last two are what an edit writes, the fork being where an edited
question lands when it opens a new thread. `MaxBodyMiddleware` carries the same number, so the largest
legitimate message arrives. Every other JSON route decodes at `MaxRequestBodyBytes`. Widening the message
route must not widen the rest.

**An edit writes the tray with the text.** Both edit routes take `attachments` as the JSON-encoded array, the
shape the send body carries, so tray, body, row and the provider's part stay one picture. `readTray`
(`backend/server/handler_message.go`) holds the one grammar: a value that is not a string, or not an array, is
a 400 naming itself. An empty array stores no tray, and an absent field alone leaves the row's pictures where
they are. That distinction is the whole of "take the picture off", so an emptied tray arrives as `"[]"` rather
than being left out. The fork writes both columns of the question it rewrites. The regenerate-send after a fork
matches the row it stands for by comparing text *and* pictures, so a row holding the old tray matches neither
half, and the send appends a second copy of the question.

Tests: `backend/server/handler_message_attachments_test.go`,
`backend/server/handler_thread_attachments_test.go`, and
`frontend/tests/e2e/chat-message-edit-image.spec.ts` for the save a browser makes.

Tests: `frontend/src/lib/utils/__tests__/attachments.unit.ts` (the geometry table, and which bucket each pick
lands in), `frontend/tests/e2e/chat-image-downscale.spec.ts` (a real pick resampled to the ceiling, and a pick
that is no picture landing in the task's uploads), and `go test ./backend/httputil/` for the two bounds.

### Deferred uploads name their retry

`POST /api/projects/{projectID}/tasks/{taskID}/uploads` accepts an optional multipart `upload_id` beside the
`file` part. It is non-empty and at most 256 bytes. The Create Task finalizer reuses the same file name and ID
on every attempt: the server answers the existing path only when it holds the same bytes, and refuses a
different payload for that ID with a conflict. Without the field, uploads keep the existing first-free-name
behavior. The browser-side recovery record and queue ordering are in
`docs/reconnection.md → The Offline Queue`. `backend/exec/task_files_test.go` and
`backend/server/handler_task_upload_test.go` hold the write identity.

## The branch listing names its holder

`GET /api/projects/{id}/git/branches` answers one row per ref: `name`, `worktree` — the path of a worktree
holding that branch checked out, or empty — and `task_id` for the task a held ref belongs to. The project's
own checkout is not a holder, so the branch it is on answers empty: that row is the screen's own state, not a
reason to refuse it.

- **git is the source.** One `git branch -a --format=%(refname:short)%09%(worktreepath)`, and nothing is
  guessed from a name. `gitBranchRefs` (`backend/api/git.go`) splits the pair; `sameCheckout` folds the
  project's own path back to empty, because git prints a resolved path and the row holds what was typed.
- **A remote-tracking ref is already shortened by the time it arrives.** `refs/remotes/origin/x` comes as
  `origin/x`, which is the shape of a local `feature/x`. The client cannot tell those apart, so it applies
  the one filter it always applied (`getLocalBranches`) and learns holders from the field.
- **The switcher leaves a held row out and counts it.** `getSwitchableBranches` drops rows with a holder:
  `git checkout` answers `already used by worktree at …`, so the row is a refusal dressed as a choice. The
  withheld count comes back with the list and `ExplorerHeader` prints it as a note. A task history is one
  held branch per task, so a silent 173-to-5 list would read as work that went missing.
- **A held ref with a task behind it is a link, and a query is the only way to it.** `attachTaskIDs`
  (`backend/api/git.go`) reads `task_id` from the project's task rows and task-named thread rows, never from the ref's name. The row is
  `taskExplorerHref`: it opens that task's file explorer, which is the screen listing the worktree the branch
  stands in, because this checkout cannot take the branch at all. It stays out of the default list because it
  is not a choice the screen can make, and the note says *type to find one* only when such a row exists — a
  count with nothing reachable must not promise one.
  `docs/link-rows.md → The explorer's held-branch row` owns the click.

Tests: `TestHandleBranchesNamesTheWorktreeHoldingEachRef` (`backend/api/git_test.go`),
`git-local-branches.unit.ts`, `explorer-header-branch-list.unit.svelte.ts`, e2e
`explorer-branch-switcher.spec.ts`.

## Diffs

`?parsed=1` is a contract every path on `/tasks/{id}/diff` must honour, including the fast ones. The panel
renders `parsed_files` and never re-parses patch text, so `git.ParseUnifiedDiff`
(`backend/git/diff.go`, served through `git.SortedParsedFiles`) is the only diff grammar in the
product. `GET /api/projects/{id}/git/diff` answers that grammar unconditionally — it has no raw mode and
reads no `parsed` flag — while `/tasks/{id}/diff` still branches on `?parsed=1`, because its manifest and
`TaskDiff` answers carry per-file data rather than patch text. The immutable done-task snapshot stores its
body *as the parsed body* (`doneDiffResponse.ParsedFiles`) and stays a byte-for-byte write: a response
missing that key renders "No changes since last commit" over a diff it still carries. A task whose worktree
is gone is diffed from the project repo, and that fallback calls `git.WorktreeManager.TaskDiffFromRepo`
as well, so no path can answer with patch text alone. Tests:
`backend/stream/done_snapshot_test.go`, `backend/api/git_diff_parsed_test.go`.

**A manifest lists every changed path; rows come for the files on screen.** The working-tree `/diff`
answer is a manifest: counts, badges, size and binary flags for every path git calls changed. Rows are
the expensive half, and `DiffCache` holds them only for the sections the reader has reached.

`DiffViewer`'s reveal action (`$lib/composables/use-reveal-on-view.ts`) reports each file section
crossing into view. One effect asks for the open ones holding no rows. `DiffCache.ensureRows` is the only
reader of `/diff/file` for a path nobody has scrolled to, so a task with thousands of changes costs one
request per visible file. Its in-flight reads are bounded by one number, in `DiffCache`.

**The manifest is read whether or not the panel is drawn.** A phone shows one column at a time, so
`CardDetail` imports the viewer's chunk when the column that draws it is on screen. The `/diff` read itself
still goes out at open. It fills the server's per-task diff cache that `/diff/file` reads, and
`HandleTaskDiffFile` answers 404 "open the Changes panel first" without it. Gating the fetch on the panel
being visible is the mistake this rule forbids.

**…and it is read once per change, not once per settle.** The read that follows the open is keyed on what
the last one answered — status, branch, whether the worktree exists. The viewer chunk is not part of that
key. On a phone the chunk waits for the column that draws it, so a gate on it never closes. A manifest
with a read in flight holds nothing, and the Review bar chooses "Commit and move to Done" or "Move to
Done" from that cache. Tests:
`frontend/tests/e2e/mobile-review-commit-button.spec.ts`.

**A frame naming a path the list does not hold re-reads the list.** Rows come on demand, so nothing else
notices a file the manifest never carried. A staged file the list omits is a commit button the bar never
offers. A vim swap file is the one path a frame may name that no manifest will ever list, so it is not
counted as missing. Test: `processStats re-reads the manifest when the frame names a path the list does not
hold` in `frontend/src/lib/services/__tests__/diff-cache.unit.ts`.

**No rows is not an empty file.** A reader would call that a bug, and `DiffFile.rowsState` is what
separates the two. `pending` and `loading` draw a spinner. A read that failed draws the control that
asks again, which is what keeps a refusing route from being driven by a file the reader never left. An
absent state means the rows arrived with the entry, which is how a done task's snapshot and a ref
comparison arrive — both untouched.

A stats frame naming a file whose rows are on screen re-reads it now. Naming a file nobody reached marks
it pending and asks for nothing: re-reading a file nobody is looking at answers no question. The counts a
file wears stay the manifest's — git's numbers for the whole file, taken before truncation — so its
`+a -d` does not move when its rows arrive under them. Tests:
`frontend/src/lib/services/__tests__/diff-cache.unit.ts`,
`frontend/src/lib/components/__tests__/diff-viewer-lazy-rows.unit.svelte.ts`.

**A move is a changed file, and its two names are all of it.** git pairs a file moved without a content
change at 100% similarity and prints no hunk for it. So `parseUnifiedDiffToFiles`
(`backend/git/diff.go`) keeps a rowless entry that names an `OrigPath`, the way it keeps a binary file
on its size. Both names then have to travel. `buildDiffManifest` puts `origPath` in the manifest entry,
`trackedFileResponse` puts it in the per-file answer, and `hasAnythingToShow`
(`$lib/utils/diff-base.ts`) never asks a move for rows. `git.ComputeFileHash` folds the old name in: a
move owns no rows, and a stats frame would else call the tree unchanged. The badge and the `old → new`
label are `getStatusBadge`'s answer to that name, and the notice a rowless move draws is not the one an
empty file draws. Tests: `backend/git/diff_rename_test.go`, `backend/api/git_diff_rename_test.go`,
`frontend/src/lib/components/__tests__/diff-viewer-renamed-file.unit.svelte.ts`,
`frontend/src/lib/utils/__tests__/diff-base.unit.ts`.

**Un-truncating one path re-reads one path.** `?full=1` on `/diff/file` asks for a file's rows past the
change-line budget. `git.WorktreeManager.TaskDiffFile` answers it with a pathspec instead of recomputing
the task, because the whole-tree walk charges every file the reader is not looking at.
`defaultMaxChangeLines` is low enough that an expand click is an ordinary thing to do.

The path is a key of the cached comparison rather than free text, and both names of a rename go into the
spec. A spec naming only the new side pairs no rename: the file arrives as an addition over a deletion.
The answer must equal what the whole-task diff says of that path. Tests:
`backend/api/git_diff_file_per_path_test.go`, `backend/api/git_diff_identity_test.go`.

**The badge a diff row wears comes from the parsed file.** `getStatusBadge` (`$lib/utils/diff-parser.ts`) is
the only source: it reads the parsed status. `GitStatusPanel.svelte` keeps its own badge for a git status
entry, which is a different grammar with different inputs. Tests:
`frontend/src/lib/utils/__tests__/diff-parser.unit.ts`.

**A diff row's number is what its gutter shows, not a line of one file.** A unified diff carries one gutter:
`git.ParseUnifiedDiff` numbers a removed row from the old file and every other row from the new one, so one
number names two lines and nothing but the row's own text identifies it. `DiffViewer.svelte` looks the
highlighted HTML up by that text for the same reason. A click resolves through `jumpTargets`
(`$lib/utils/diff-parser.ts`): the editor opens the new file, so a removed row opens the new-side line its
deletion left behind, and a row of a file with no new side is no control at all. The highlight pass runs for
every file the panel draws — tracked, committed and untracked — rather than for the ones the reader has
collapsed and reopened. Tests:
`frontend/src/lib/components/__tests__/diff-row-text.unit.svelte.ts` (a row paints its own text),
`frontend/src/lib/components/__tests__/diff-row-keyboard.unit.svelte.ts` (where a click lands).

**A change block is a pair of spans, never a string.** `git.ParseUnifiedDiff` puts a `Block` on the row that
starts a contiguous run of changed rows, and every path that answers rows answers spans, because they come
from the same parse. `toDiffFiles` (`$lib/api/git.ts`) carries the field through unmapped. It is the only way
a browser can point at one change: `POST …/git/revert-blocks` takes those four numbers and no content, and
refuses when the patch it re-reads does not hold them
(`docs/git-operations.md → Revert one change block`). A row's text identifies a row to the reader — highlight,
click-to-open — and is never a write's argument, because `fsutil.ToText` had already been to those bytes.
A truncated file answers no rows, so it answers no block either.
Tests: `backend/git/diff_blocks_test.go`, `frontend/src/lib/api/__tests__/to-diff-files.unit.ts`.

**A ref comparison is not reconciled by working-tree stats.** The panel shows one comparison and the board
stream keeps pushing the task's working-tree stats, so the view that came from `?head=` or `?base=` has to
say so. `DiffCache.loadDiff` and `refreshManifest` record whether the view on screen compares refs
(`DiffCache.refDiff`), and `processStats` returns while that holds. Without it a stats frame refetches every
path from the other comparison — `/diff/file` answers the worktree against the baseline — and overwrites the
immutable done-task diff the reader asked for. Tests:
`frontend/src/lib/services/__tests__/diff-cache.unit.ts`.

**A ref comparison carries no committed half.** `git.WorktreeManager.Diff` (`backend/git/diff.go`) attaches the
`baseRef..HEAD` patch as each file's committed rows to the working-tree comparison only, where HEAD is one
of the two trees being compared. A request that names a head ref already names both trees, and HEAD is a
third thing: attaching it lists files the head ref never saw. `git.WorktreeManager.TaskDiffFromRepo`, the
worktree-gone path, has the same rule, so a task with no worktree answers the same question. Tests:
`backend/git/diff_committed_half_test.go`, `backend/api/checkpoint_diff_test.go`.

**One diff answers one hash.** `stream.DiffHash` takes the whole `git.TaskDiff` rather than four strings, so
no producer picks its own answer to "what counts as committed work": `git.TaskDiff.CommittedHalf` is the
overlay for a working-tree comparison and the comparison itself for a ref comparison, and
`has_committed_changes` comes from the same method (`HasCommittedWork`). Every producer assembles the frame
through one function, `stream.BuildDiffStatsEvent`. The stored done-task snapshot
(`backend/stream/done_snapshot.go`), the worktree watcher and the executor (both of its paths) call it, then
add what only they hold: a watcher's removed-files delta, and `already_merged`, which needs the target branch.
Two producers describing one diff with two hashes is what makes every client refetch a diff that never
changed; a false `has_committed_changes` drops a card's mark for work that is committed but unmerged.
Tests: `backend/stream/diff_stats_producers_test.go`.

**An absent committed half stays absent.** `DiffCache.committedHalf` leaves `committedRows` out when the
response carries none, and the committed section of `DiffViewer.svelte` tests `committedRows?.length` rather
than truthiness. An empty array is a truthy "there is a committed half", which is what makes that section
paint "Empty file" over the rows the file holds — and every absent slice arrives as one, because
`encoding/json/v2` answers `nil` as `[]`. So every reader of these arrays asks for length, never for
truthiness. Tests:
`frontend/src/lib/components/__tests__/diff-merged-committed-half.unit.svelte.ts`,
`frontend/src/lib/services/__tests__/diff-cache.unit.ts`.

**The half a section draws is the half it counts.** A file carries two comparisons at once — `Rows` against
HEAD and `CommittedRows` against the baseline. `Added`/`Removed` come from the patch that produced the entry:
the worktree comparison, or the committed patch when the worktree left the file alone.
`CommittedAdded`/`CommittedRemoved` are the committed patch's own counts, filled by `adoptCommittedHalf`
wherever `CommittedRows` is filled. `DiffViewer.mergedHalf` prices the "Merged from Subtasks" section by
counting the rows it draws there, so work merged in from a subtask says how many lines it changed even though
it took no part in the worktree comparison. Where a file has no committed rows to recount, that section prices
it by the counts its own badge wears. The committed patch is never truncated, so counting it is git's own
count. The card's `+a -d` is the sum of the three section headers: `git.TrackedDiffFile.ChangedLines` adds the
two halves, and each half is git's count of the whole file — the row budget cuts rows, never a number a reader
is told. `/diff/file` answers a file with no worktree half with `rows: []`, so an empty array there is the
absence of that half, not a half of its own. The panel picks which half a file's answer is by length, not
truthiness, for the same reason; that is how a binary file keeps its size and `isBinary`. Tests:
`frontend/src/lib/components/__tests__/diff-merged-committed-half.unit.svelte.ts`,
`frontend/src/lib/services/__tests__/diff-cache.unit.ts`,
`backend/stream/diff_stats_test.go`.

**A commit panel wears the same counts.** `CommitDiffOverlay.svelte` prices its summary row and each file row
from the same whole-file counts the task panel wears, so one commit says the same numbers in both places. The
collapse decision is priced differently, by the rows the panel draws — `$lib/utils/diff-fit.ts`. Tests:
`frontend/src/lib/components/__tests__/commit-diff-counters.unit.svelte.ts`.

**Text a person only reads is repaired, not refused.** `fsutil.ToText` turns every run of bytes that was
not decodable into one `U+FFFD`. It is applied where file or patch bytes become a JSON string — an
untracked file's lines, one file's patch text, a status entry's body — because refusing the whole answer
would hide work that is plainly visible in it. A string that may be written back is the opposite case and
takes `fsutil.IsText`'s refusal instead, so the two rules are chosen by what happens to the value later.
A file no browser can read as text still answers `isBinary` and `file_size` with no rows. Tests:
`backend/api/git_diff_file_text_test.go`, `backend/git/diff_text_test.go`,
`backend/fsutil/text_test.go`.

**A file says which half it changed in.** A text file's rows say that; a binary or oversized file has none,
so `git.TrackedDiffFile.HasWorking` and `HasCommitted` say it, and the manifest and `/diff/file` carry both
names. `git.WorktreeManager.Diff` sets the working half for every entry the working-tree comparison produced, and the
committed half when `baseRef..HEAD` named the path. The merge copies `IsNew`, `IsDeleted` and `OrigPath` too:
a file with no rows has nothing else to say what happened to it. A file annotation records the `a/` path for
every file it annotates, moved or not, so `renamedFrom` decides whether the file actually moved. A file's
hash folds the blob git named in the patch's `index` line, so replacing a picture with one of the same size
is a change someone is told about. `$lib/utils/diff-base.ts` owns the two questions on this side
(`hasWorkingChanges`, `hasCommittedChanges`), and `toDiffFiles` shares its display filter. Tests:
`backend/git/diff_committed_half_test.go`,
`backend/api/git_diff_committed_image_test.go`, `backend/server/handler_fs_image_test.go`,
`frontend/src/lib/utils/__tests__/diff-base.unit.ts`.

**A binary row's notice does not wait for a size.** A file git called binary in a comparison with no
annotations arrives as one marker row and no `file_size`. `DiffViewer.svelte` renders the notice from
`isBinary` alone and drops git's line: the row would print the notice as prose under a size the server
never priced. Without a size the row says "Binary file", not "Binary file — 0 B". A row whose suffix an
enabled extension declared gains the Preview control the editor's binary state has, so the size and the
preview are drawn by the same decision; see *The bytes an extension previews*. Tests:
`frontend/src/lib/components/__tests__/binary-file-affordances.unit.svelte.ts` and
`frontend/src/lib/components/__tests__/binary-preview-diff.unit.svelte.ts`.

**A ref comparison never reads the file cache.** `GET /api/projects/{id}/tasks/{taskID}/diff/file` answers one
of two questions, and which one the request says. Without refs it answers the task's worktree against HEAD at
the baseline `git.WorktreeManager.TaskDiffBaseline` names for that task, which is all `api.taskDiffCache`
(`backend/api/git.go`) may hold — one entry per task, that comparison only. With `?head=` (and optionally
`?base=`, defaulting to that same baseline) it recomputes that path between the two named trees and never
consults the cache. A checkpoint panel whose "show full diff" fetched the worktree would print later work
under the checkpoint's heading, and write those rows into the panel behind it. A ref comparison names the base
it measured from in `base_ref`, the key the manifest already uses, so the panel prints both sides of what it
shows. The worktree watcher's
cache update skips a done task, because for a done task it computes `BaseCommit..BranchTip`. The
panel lists files from one diff and then fetches their rows by path, so a second comparison stored under the
same task id arrives labelled with the stats above it: the reader sees lines the task never touched, and no
request failed. Tests:
`backend/api/git_diff_identity_test.go`, `backend/stream/worktree_watcher_baseline_test.go`,
`backend/api/checkpoint_diff_test.go`.

**The commit panel collapses what will not fit.** `CommitDiffOverlay.svelte` — the panel the File
Explorer's history list opens — starts with every file collapsed when the whole commit is taller than two
screens of its reading area, and opens everything when it fits. `diffOpensExpanded`
(`$lib/utils/diff-fit.ts`) prices a commit from its row counts, so the verdict lands before a row is built.
`fileRows` and the highlight pass read the set the headers read, so a collapsed commit parses nothing it
hides. The reader's own collapse is recorded against a commit hash, so the next commit is measured again
rather than inheriting the last verdict. The header's `+a -d N files` row is the control that collapses or
opens everything at once, the shape `DiffViewer`'s section headers already wear. `truncatedRows` and
`truncateIndex` live beside the model: the price has to be the rows the panel actually draws, or a commit
that would have fit is collapsed. Tests:
`frontend/src/lib/utils/__tests__/diff-fit.unit.ts`,
`frontend/src/lib/components/__tests__/commit-diff-collapse-all.unit.svelte.ts`.

## The Explorer's file routes act on the host bytes

Every route under `/api/fs` reads and writes the host directory. For a sandboxed project that is not a
fallback: the container's tree is a bind mount of that directory, so the guest and this server hold one
copy of every byte. A file route never runs a command inside a container.

- **The container spelling is a name, not a venue.** A sandboxed project's browser navigates by the path
  its own environment opens (`sandbox.MountPath`), so `GET /api/fs` answers that spelling in `path`, in
  every row, and in the `..` row. A path that names no file inside that container — the checkout of a
  request that also named a task, whose container mounts only the worktree — is refused before anything
  is read (`fsContainerScope`, the one place a file route asks that question).
- **A paste may read from one tree and write into another.** `POST /api/fs/copy` and `/move` take
  `fromProject`/`fromTask` in the body for the tree the `paths` came from. The query's `project`/`task`
  stays the tree being written into; absent `from*` fields mean one tree. Each side is contained,
  sandbox-gated and container-spelling translated by its own project, and its `roots` come from its own
  scope alone. The answer keeps the caller's own spelling in `from` and `to`, and never resolves either
  into a host path. The batch refuses as a whole when either side names a path outside its own jail.
  `POST /api/fs/delete` and `/rename` reject the `from*` fields outright: a delete that read its paths from
  elsewhere would empty the wrong tree. `fromTask` without `fromProject` is a 400 — a scope with no
  project has no jail. Both halves: `docs/confinement.md → File endpoints`.
- **A browse starts nothing.** No file route creates or recreates a container, so a paused task stays
  paused while someone reads its files, and listing cannot block on a project image build. The image is
  made by the three things that need a running container: a task run, a terminal, and
  `POST /api/projects/{projectID}/sandbox/build`.
- **Image-build progress belongs to whoever triggered the build** — the task card, the terminal's own
  text, and that route's SSE stream. No frame carries it on the project channel. The terminal's share is text
  on a channel that is not a PTY, so `termStatusMessage` writes every line break as CR-LF: a lone LF moves the
  reader down one row without returning to column 0, and the block stair-steps off the right edge.
  `go test ./backend/term/ -run TestTerminalStatusLinesStartAtColumnZero`.
- **`requireSandboxAvailable` is an availability gate, not the jail.** It refuses a sandboxed project
  whose runtime is down rather than answering a degraded read. `fsutil.Contained` is the boundary
  (`docs/confinement.md → File endpoints: the project plus the task the request names`).
- **A symlinked directory is a row only while the jail resolves it inside the tree** (`listingIsDir`).
  One that leaves the tree is listed as a file, because the row would promise a browse the next request
  refuses.
- **Bytes that are not text are refused, not encoded.** `GET /api/fs/read` answers 415 (`fsutil.ErrNotText`)
  when what it read holds a NUL or is not valid UTF-8, on the working tree and the `?ref=` branch alike. The
  size caps run first, so an oversized file still costs one stat. `GET /api/fs/archive/entry` asks the same
  predicate — `archive.ErrBinaryEntry` *is* `fsutil.ErrNotText` — so a member and a file cannot drift apart.
  Refusing is what protects the file as much as the response. This route feeds the editor's buffer, and
  bytes repaired on the way in are bytes a save would write back repaired.
- **The editor turns that refusal into a state rather than a fault.** A displayable image is painted from
  `GET /api/fs/read?kind=image`, its `path` made repository-relative by `toProjectRelative`; anything else
  says it is binary. Neither has a buffer, a dirty flag or a save. Tests:
  `backend/server/handler_fs_read_text_test.go`,
  `frontend/src/lib/components/__tests__/file-editor-binary.unit.svelte.ts`, and
  `frontend/tests/e2e/explorer-binary-read.spec.ts` for the bytes crossing the wire.

Tests: `go test ./backend/server/ -run TestFSListingOfASandboxedProject` — a sandboxed listing that
started a container, answered a host path, or offered an escaping link as a folder fails there — and
`TestFSRoutesOfASandboxedProjectActOnTheHostBytes` for the paste and download halves, with
`TestFSCrossProjectPasteUsesEachSidesOwnMount` for the paste that reads from a second project.

## Creating a file is not saving one

`POST /api/fs/write` serves both clicks, and which one it is decides whether bytes survive.

- **A save overwrites; that is the route's purpose.** The editor's save is that caller, and it sends no
  flag at all.
- **A create asks for a free name.** The listing's New file row sends `exclusive: true`, and nothing else
  does. A target that already holds something answers `400 path already exists` — the words
  `POST /api/fs/mkdir` uses — and writes nothing, because a create carries empty content and would
  otherwise empty the file the person meant to add. `refuseExistingTarget` is the one place that answer
  is given.
- **The name is judged by the jail, not by the listing.** A listing is a cache a watcher keeps fresh, and
  its rows can be older than the click, so the check walks
  `fsutil.NewContainedRoots(target.roots...)` — the containment the write itself takes.
- **The new file then opens, pinned, and the caret follows it.** `FileBrowserView` hands the written path
  to `onFileCreated`, and `ExplorerCore.handleFileCreated` makes it a pinned tab, so it never spends the
  preview slot a browse-through takes. `docs/navigation.md → File List` holds the caret rule and why the
  listing keeps its hands off the keyboard for that one click.

Tests: `go test ./backend/server/ -run TestFSWriteExclusive` for the refusal and the save that must keep
overwriting, and `frontend/src/lib/api/__tests__/fs.unit.ts` for the flag on the request.

## The directory listing's ignored rows

`GET /api/fs?project=&task=&path=&files=1` answers one directory. Every `entry` carries `name`,
`isDir`, `path`, `isGitRepo` and `ignored`. The answer also carries `isEmpty`: whether the directory
holds any entry before filtering. A directories-only `entries` list cannot say whether a folder holds
files. The add-project picker must not offer its Create button where `POST /api/projects` with
`init_repo` will refuse it. `go test ./backend/server/ -run
TestFSListIsEmptyMatchesTheInitRepoCreateCheck` keeps the two answers agreeing.

- **`ignored` is git's answer, never this server's guess at a name.** One
  `git check-ignore --stdin -z` process judges the whole directory (`git.IgnoredPaths`), run in the
  listed directory so a nested `.gitignore` speaks for the directory that holds it. A tracked path is
  never `ignored`, so a rule written after a commit does not dim committed work. Any git failure
  answers `false` for every row.
- **The explorer draws every row the server answers, and dims the ignored ones.**
  `FileBrowserView.svelte` filters nothing; the one name kept out of a listing is `.git`, and it is kept
  out at the source. `file-browser.css` gives an `ignored` row the muted text colour, and a selection
  still reads as one.
- **No listing offers a row for `.git`.** `listingSkipsName` (`backend/server/handler_fs.go`)
  drops the name from the one `os.ReadDir` walk every project is listed by, so a sandboxed project cannot
  show what a host one hides. Both shapes of it go: the
  directory of a full checkout, and the one-line gitfile of a linked worktree. The reason is that a row
  is a click target. The add-project picker's Select answers with the directory it has loaded, so a
  `.git` row could become a project's path, and Settings → Sandbox offers every row as a mount source.
- **Unlisted is not forbidden to a read.** A path box in either picker, an Explorer deep link and every read
  route still resolve `.git`, so a deep link can open it and archiving a parent still carries it. Nothing that
  changes a file does: the batch routes refuse a `.git` row, and `requireNoGitSegment` refuses it for a write
  and an upload — `docs/confinement.md → File endpoints: the project plus the task the request names`. The task
  explorer browses by breadcrumb with no path box, so within that panel the name is reachable only by a deep
  link.
- **Nothing about `.git` is git's verdict.** The row is dropped before `markIgnored` runs, and
  `check-ignore` answers `false` for `.git` anyway — `..` is the only name there that fails the batch.
  A listing keeps `.github` and `.gitignore`, because those are the person's own files.
- **A listing of no repository marks nothing.** The directory picker — the request with no `project`
  — asks no question about git at all, so every `ignored` it receives is false.
- **`ignored` decides nothing else.** `fs_event` still drops an ignored path (`shouldSkipFsEvent`), so
  a regenerated `dist/` reaches a listing on the next request rather than by itself.
  `/api/fs/search` narrows further: it skips a dot-prefixed name (`searchSkipsName`) and the
  well-known build directories (`git.ShouldIgnorePath`), whether or not a rule mentions them.

Tests: `go test ./backend/server/ -run TestFSListing` — which covers the dimming, the listing with no
repository, and the absent `.git` row — and
`frontend/src/lib/components/__tests__/file-browser-lists-everything.unit.svelte.ts` for the rows that
vanish or stop being dimmed.

## Reading one file: text, a picture, or bytes

`GET /api/fs/read?project=&task=&path=&ref=&kind=` (`backend/server/handler_fs_read.go`) answers one
project file in whichever of three shapes the caller needed. `kind` is `text` — the default, so the call
the editor made before the parameter existed still means what it meant — `image`, or `bytes`. It picks a
policy and widens none: each kind carries its own permission and its own ceiling, and the half below them
holds no permission of its own to be widened. One handler answers all three because every kind asks the
same questions in the same order: the path shape, who may ask for this name at all, which tree, the jail,
the size, then the bytes.

- **`path` is relative to the repository root for every kind** — the shape every diff surface already
  holds. An absolute path is refused rather than translated, so the route never guesses whether it was sent
  a host path or a container path, and one containment rule answers for all three. Which tree the name
  means comes from `?task=`, never from the path. What the browser keys its own records by — an editor's
  buffer, say — stays in the browser.
- **No kind reads a repository's own directory.** `requireNoGitRel` refuses the relative name and
  `requireNoGitSegment` the resolved target. The committed half touches no filesystem, so the relative name
  is the only place a `.git` row can be seen at all.
- **`kind=text` answers JSON** and refuses a non-text file outright (above). It holds the whole file before
  it chooses a status, because two of its refusals are decided by the bytes: 413 when the read ran past the
  cap the stat promised, 415 when the bytes say they are not text. A status already sent cannot be
  retracted.
- **`kind=image` is the `<img>` URL**, so the browser loads it itself and "Open image in new tab" comes with
  it. Because the response is a subresource, what it can carry is the whole permission. One map
  (`imageTypes`) is both the allowlist and the `Content-Type`. A name off it is a 415, which is what keeps
  SVG out: SVG is markup, served inline from this origin it would run, and no CSP header on an image
  response stops that. `frontend/src/lib/utils/diff-image.ts` holds the same set, and a name the browser
  offers to ask for and this map refuses is a button that can only ever fail.
- **`kind=bytes` is fetched by this server's own JS** for an extension frame to parse. Its grant is the
  suffix list on an enabled row — see *The bytes an extension previews*.
- **Neither byte answer waits on the bytes for its status.** The type came from the name, the length from
  the stat or the object probe, and the refusal for an oversized file from the same probe. So the working
  tree streams from the opened file and a committed object streams out of git. A read streams only where the
  probe named a length, because streaming needs a number to promise and a ceiling to stop at. A name no tree
  resolved has neither, so that one answer is buffered: there the hold is what makes the ceiling a bound.
  `handler_fs_alloc_baseline_test.go` measures the streamed answer against the held one, and
  `TestFSBytesAnswersARefThatNamedNoObject` that both answer the same bytes.
- **A working-tree answer is `Cache-Control: no-store`**, because the same URL answers differently after the
  next edit. A `?ref=` answer carries `ETag: <object id>` with `private, max-age=31536000, immutable`, since
  an object id never names different bytes, and a matching `If-None-Match` answers 304 before the object is
  read. Only an object id earns either: a ref no tree names is kept as written and answers with no
  validator. `nosniff` and the
  `img-src 'self'` CSP come from `CORSMiddleware` like everywhere else.
- **No `Content-Disposition` on a byte answer.** The name comes from the repository, and putting it in a
  header makes a crafted filename a header writer; `inline` is the default the route wants anyway. A
  response that *saves* a file instead of showing one is `GET /api/fs/download`, below, which carries the
  name through an encoder rather than echoing it.
- **`CompressMiddleware` passes a byte answer through without buffering it.** The middleware keeps a whole
  GET body to hash an ETag and then compresses it. For a picture that costs several times the file in
  memory plus a brotli pass over bytes a codec already finished with, and the buffer sits outside the
  route's cap so the cap stops being the bound. The escape is by `image/` content type and bare
  `application/octet-stream`, beside the SSE one, and it keeps the handler's `Content-Length`.
  `TestGetImageResponseIsPassedThrough`, `TestFSImageImageIsNotBufferedOrRecompressed` and
  `TestFSBytesIsNotBufferedOrRecompressed` hold the halves.
- `ref` reads the committed object instead of the file on disk, for every kind, with `types.ValidateGitRef`
  and `--end-of-options` like every other client-supplied ref. The **read** runs in **`project.Path`**, not
  the task's worktree: worktrees of a project share its object database, so a done task whose worktree
  commit-and-done deleted still answers — which is when the merged diff panel asks. The **resolution** runs
  in the worktree `?task=` names, because `HEAD` belongs to a worktree and the checkout's `HEAD` is a
  different commit. `refWhere` (`backend/server/handler_fs_blob.go`) pins the ref to an object id there
  first, and keeps the ref as written when no tree will name it, so a branch or a bare object id still gets
  the checkout's answer. A ref is any rev that database resolves — a branch, a commit, a bare object id —
  so this half is jailed to the **project**, and is not limited to commits reachable from whatever `?task=`
  says. `?task=` is still bound to `?project=` before the read, so another project's task gets nothing.
- **Every kind prices its ceiling before any byte is read**: `maxEditorBufferBytes` for the editor's text,
  this server's one file limit for a picture and for an extension's bytes. The stat prices a working tree and
  `git cat-file -s` a `ref`, and the read that follows is bounded too — `io.CopyN` on the file,
  `io.LimitReader` plus a process kill on the object.

Tests: `backend/server/handler_fs_read_text_test.go` (the kind vocabulary and the text half),
`backend/server/handler_fs_image_test.go`, `backend/server/handler_fs_bytes_test.go`,
`backend/server/handler_fs_size_test.go`, and `backend/server/server_test.go` for the refusal an absolute or
escaping `path` earns.

## The bytes an extension previews

`GET /api/fs/read?…&kind=bytes` is the answer one project file's bytes get to **this server's own JS**, not
to a browser subresource. The picture kind is an `<img>` URL, so its type allowlist is its whole permission.
These bytes are fetched by the host page and handed to an extension frame that parses them itself. The core
therefore decides nothing about what they hold and holds no table of formats to keep current. The shared shape
of the request — path spelling, the tree, the jail, the ref and its validator — is *Reading one file: text, a
picture, or bytes* above. This section holds only what the byte kind adds.

- **The suffix list on an enabled extension row is the whole authority.** `requireExtensionReadSuffix`
  refuses a path whose suffix no enabled UI row declared in `ui.file_suffixes`: 403, naming the suffix.
  "The file endpoints can read it" and "an extension renders it" are different claims. The list is read back
  from the stored row, so a suffix in a query, a body or a frame message grants nothing.
- **`application/octet-stream`, whatever the file is named.** Nothing sniffs the response (`nosniff` is
  global) and no subresource loads it, so a per-file type buys nothing. A map here would be a second list to
  keep beside `imageTypes`, and every entry in it a claim about a format the core must not know.
- **The handler owns its validators**, because the middleware's digest of the body is the wrong answer for
  both halves. Hashing a file's worth of bytes to answer a GET costs memory the route's own cap stops bounding, and brotli over
  bytes a parser will decode again is a pass nobody asked for.
- **One ceiling, this server's file limit** (`MIKE_FILE_SIZE_LIMIT_MB`), applied before any byte is read: the
  same number a picture read and an upload answer to, because what a person may commit is what this route may
  hand back. The refusal quotes the megabytes it enforced, so a raised limit never refuses a file for a size
  nobody chose.
- **The frame chooses only `side`** — `working` or `base` — between two versions of the one file its mount
  names. Nothing on the host caches a response, so the only cache in the system is the one the response
  earns from its own validator.

Tests: `backend/server/handler_fs_bytes_test.go` (the served pair, the 403 for an undeclared suffix, the 413
before the read, the 304, the cache header a moving ref must not earn, `.git`, the jail, another project's
task, a disabled row) and `frontend/src/lib/extensions/__tests__/fs-bytes.unit.ts` for the host side.

## Archive listing

`GET /api/fs/archive?project=&task=&path=&ref=` answers what one archive holds. `GET /api/fs/archive/entry`
adds `&entry=` and answers the text of one member (`backend/server/handler_fs_archive.go` and
`backend/archive`). Both are read-only: the server walks the container, and no member is ever written to a
disk.

- **The format comes from the bytes, never the name.** `archive.Open` sniffs gzip, bzip2, zip and tar
  magic. A file whose suffix claims an archive and whose bytes say otherwise is a 415, so the pane shows
  the server's sentence instead of drawing bytes as text. The suffix decides only which pane opens
  (`frontend/src/lib/utils/archive-file.ts`), so the names there and the formats the server reads must stay
  in step.
- **The listing is the archive's own order.** `Reader.List` walks members as the container holds them and
  never sorts, so the answer is a property of the file and no locale touches it. A row is
  `{name, size, mtime, isDir}`. `mtime` is fixed-width UTC and empty when the container recorded none.
  The column says "Modified": tar and zip store no creation time, and a heading that promises one lies.
- **A member is matched by exactly the name its row shows.** `requestName` strips a leading `./` or `/`,
  and one normalisation names both the row and the lookup, so no prefix or separator trick reaches a
  different member. One name twice is legal in both containers, so the listing repeats it and the read
  answers the first — which is why the pane keys its rows by position and not by name.
- **The member answer is the `/api/fs/read` answer** (`fsReadResponse`), so a member and a file are shown
  in the same words by the same editor.
- `ref` reads the committed object the way *Reading one file: text, a picture, or bytes* does: same
  validation, same `project.Path` object database, same `refWhere` resolution in the worktree `?task=`
  names. The panel that offers the button shows a side that may not be in the worktree at all.
- **The refusals are the whole vocabulary.** 415 is `not a readable archive` or `not a text file`, 404 is
  `no such file in the archive`, and 413 is a member over `archiveMemberBytes`. A committed archive is refused
  over this server's file limit, which its sentence quotes. 504 means the walk ran out of `archiveWalkBudget`
  before it could say
  anything. A walk cut short after it had read rows is not a fault: it answers those rows with
  `truncated: true`, because they are true.

Tests: `backend/archive/archive_test.go`, `backend/server/handler_fs_archive_test.go`,
`frontend/src/lib/components/__tests__/archive-listing.unit.svelte.ts`, and
`frontend/tests/e2e/explorer-archive-listing.spec.ts`.

## Downloading a file or a folder

`GET /api/fs/download?project=&task=&path=&path=…` (`backend/server/handler_fs_download.go`) is the route
the Explorer's "Download" asks for. One URL answers two questions, and the response says which one it
answered:

- **One path naming a regular file** is that file's own bytes. `application/octet-stream`, the handler's
  `Content-Length`, and the name it has on disk in `Content-Disposition`. Wrapping a single file in an
  archive hides its name and its type under a layer the person then has to undo.
- **A folder, or several paths,** is one gzip'd tar (`application/gzip`). No `Content-Length`, because
  gzip's size is not known before the walk. `fsutil.WriteTarGz` names every entry relative to the first
  path's folder, so one folder unpacks to that folder and a selection unpacks to exactly the rows it held.

What holds it up:

- **`path` is repeatable** and each one is the host or container path the listing handed the browser — the
  spelling this route keeps, where `GET /api/fs/read` takes only the repository-relative name. A selection is
  a list of rows, not one path.
- **Every path of the request is jailed before anything opens** — `fsRequestScope` then `fsScopeTarget`,
  the batch routes' two halves — so a selection whose last row leaves the project sends no bytes. A
  `.git` row refuses the whole request, as it does on the batch routes.
- **A path above the first path's folder is a 400.** Its archive name would walk out of the folder that
  was clicked. `fsutil.WriteTarGz` refuses that shape too; the route answers it as a request refusal
  rather than as a failure halfway down a stream.
- **Nothing is capped, because nothing is held.** One 32 KiB buffer per download, the archive written
  straight to the response, and no `WriteTimeout` on the server. A large folder costs time and no
  memory. What the request keeps is `maxFSOpsBatch` (100 paths), which bounds its shape rather than its
  content.
- **The tree rules live in `fsutil.walkTree`, the walk a copy takes**, so the two cannot drift apart.
  Symlinks are archived as links and never read through, so no bytes from outside the jailed tree
  arrive. Irregular files are skipped. `.git` stays out: the listing never shows one, and a `.git`
  config can hold a remote URL with a token in it.
- **The name in the header is encoded, never echoed.** `attachmentDisposition` builds it through
  `mime.FormatMediaType`, which percent-encodes what RFC 2231 keeps out of a header value, and adds an
  ASCII-folded `filename=` twin for a recipient that reads neither. `sanitizeDownloadName` folds
  separators, control characters, a trailing dot, and a name longer than a file name.
- **A byte answer from `GET /api/fs/read` refuses a name in a header and this route cannot.** That response
  renders on this origin; this one is saved. The encoder is what makes the difference safe.
- **`CompressMiddleware` passes an `attachment` response through**, beside the SSE and `image/` escapes.
  The middleware keeps a whole GET body to hash an ETag and then brotli-compresses it. For a download
  that is the entire archive in memory, gzipped twice, with the single file's `Content-Length` deleted.
  The disposition is the trigger because it is what the handler sets when the response is a file rather
  than a document.
- **A failure after the first byte cannot be a status.** `fsutil.WriteTarGz` reports a tree that changed
  mid-stream; the route logs it and the download ends short. A truncated file the person asks for again
  beats an archive whose framing is broken.

The client hands the URL to the browser instead of fetching it: `downloadURL` in
`frontend/src/lib/api/fs.ts`, clicked from an anchor with `target="_blank"`. The browser's own download
UI is what streams and reports bytes this app never holds. A refusal then arrives as a page in a tab of
its own, not in place of the explorer.

Tests: `backend/server/handler_fs_download_test.go`, `backend/fsutil/tar_test.go`,
`frontend/src/lib/components/__tests__/file-browser-download.unit.svelte.ts`.

## The file info row

`GET /api/fs/stat?project=&task=&path=&path=…` (`backend/server/handler_fs_stat.go`) answers the Explorer's
"Info" menu item: what a row *is*, rather than what a row is called. A listing answers
`{name, isDir, path, isGitRepo, ignored}` and nothing about size or time, so this route is where a row's
byte count, permissions, modified instant and MIME type come from.

- **The row is a stat and nothing more.** `os.Lstat` on the jailed host path; no file is opened, so
  the editor's buffer and the read routes' caps have no part here. The folder walk below is the only bound.
- **One row per asked path, in the request's own order,** and `path` repeats the spelling the caller sent
  rather than the host path it resolved to. A sandboxed project's rows are container paths, and
  `docs/confinement.md → File endpoints: the project plus the task the request names` is why.
- **A gone path is a row, not a refusal:** `kind: "missing"`, with no bytes, mode or time claimed. The menu
  opens on a listing and a task can empty it before the request lands, so one vanished row must not hide the
  others. A name the kernel will not describe answers `kind: "unknown"`, and the cause goes to the log.
- **The kinds are tokens** — `file`, `dir`, `link`, `other`, `missing`, `unknown` — and the client is what
  puts a word on one.
- **A link answers nothing about its destination.** The jail resolves a name before handing it over, so a
  name the stat finds to be a link is the swap that check exists for. A task can aim a link at anywhere on
  the host. Neither the destination nor its size is answered, and `listingIsDir` keeps the same fact out of
  the listing.
- **A folder's figure is walked under a budget** — `fsStatWalkEntries` and `fsStatWalkTimeout` into
  `fsutil.WalkBudget`. `bytes` sums the regular files below it and `items` counts its entries; the folder
  itself and any `.git` are counted by neither. `partial: true` says the walk stopped early, which makes the
  two a floor rather than a total. A tree that cannot be read answers neither field: an unmeasured folder is
  not an empty one, and its own stat still stands.
- **`mime` is `mime.TypeByExtension` on the name** — a suffix's reputation, not a reading of the bytes,
  which is the opposite of how the archive listing decides its format.
- **git answers nothing here.** The Explorer holds `ignored` from its listing, which runs one
  `check-ignore` per directory, and hands it to the dialog beside the rows.
- **Both of the Explorer's controls offer it.** The row menu answers a right button. The selection bar is
  that menu for a finger, because `handleContextmenu` refuses a touch `contextmenu`: an action the bar lacks
  is one no phone can reach. Open, open in a new window and paste stay in the menu only, because a tap on a
  row and the empty space below the rows already give them. The held-row cases of
  `file-browser-multi-select.unit.svelte.ts` fail when the two disagree about one selection.
- **The bar folds rather than squeezes.** These actions are too many buttons for one phone-width line, so the
  row wraps and each button keeps its square, with the count line still readable.
- **The batch cap and the jail are the download route's:** `maxFSOpsBatch` paths, each through
  `fsRequestScope`, `fsScopeTarget` and `requireNoGitSegment`, all of them refused before any row is taken.
  A missing `path`, a missing `project` or an over-long batch is a 400.

Tests: `go test ./backend/server/ -run TestFSStat`, `backend/fsutil/treesize_test.go`,
`frontend/src/lib/components/__tests__/file-info-modal.unit.svelte.ts`, the held-row cases of
`frontend/src/lib/components/__tests__/file-browser-multi-select.unit.svelte.ts`,
`frontend/tests/e2e/explorer-file-info.spec.ts`, and the phone-width bar case of
`frontend/tests/e2e/explorer-header-overflow.spec.ts`.

## The Explorer's file batch

`POST /api/fs/delete`, `/copy`, `/move` and `/rename` (`backend/server/handler_fs_ops.go`) are the four writes
`handler_fs.go` does not already have, and they share one answer: `{ done: [...], failed: [...] }`, each entry
`{ from, to?, renamed?, reason? }`.

- **Both lists are always present.** An empty `failed` is the answer the caller reads, not a missing key.
  `from` is the path *as the caller named it*, so a browser browsing a sandboxed project never has a host path
  handed back to it. `to` is absent when the item went nowhere.
- **`renamed` is the server admitting it chose a different name.** A destination folder that already holds the
  name takes `name copy`, `name copy2`, … rather than overwriting or failing. Only the server knows which
  items needed one, so the listing lists them in a dialog (`pasteRenamedEntry`) instead of leaving a paste that
  renamed files to be discovered later.
- **A refusal has two altitudes**: the jail's and the request's. An uncorrelated `?task=`/`?project=`, a path
  outside the project, a destination that is not a folder, a destination folder that no longer exists, an empty
  batch or one over `maxFSOpsBatch` (100 paths): all of them fail the **request** before a path is touched.
  That is what makes a paste atomic. Anything learned while running (a source that vanished, a
  `.git` row, a tree over its copy bound) is one entry in `failed` and the rest of the selection still lands,
  because a batch is a person's selection. The vocabulary is `fsOpsReason`. Fsutil's own refusals and
  `os.ErrNotExist` are sentences the requester can act on, so they pass through. Anything else is
  this server's problem: its cause goes to the log and the caller gets MIKE's sentence, like
  everywhere else (`Errors` below).
- A move into the folder the path already sits in answers `done` with no `to` — the no-op the click asked for —
  while the same request as a copy is a duplicate, which is why only the move short-circuits. `/rename` is the
  one single-path route, and a name the folder already holds there is a **409** rather than an auto-rename:
  the person typing the name chose it, and a third name nobody asked for would be the worse answer.
- Like `write` and `mkdir`, these routes carry `?project=` (plus `?task=` for a task's listing), declare their
  verb in the pattern, and take the CSRF header.

Tests: `backend/server/handler_fs_ops_test.go`; client side `frontend/src/lib/api/fs-ops.ts` and
`frontend/src/lib/components/__tests__/file-browser-context-menu.unit.svelte.ts`.

## A project image build is a stream with one query check

- `POST /api/projects/{projectID}/sandbox/build` answers as an SSE stream whose frames are **raw progress
  lines**, not JSON objects — the reader prints them. A failure arrives as a final `error: …` line, because
  the stream has already answered 200 by then. That line carries the cause rather than an exit status, because
  the reader reports it as the failure; the same cause is logged at `ERROR` with `project_id` and `build_id`,
  since the panel keeps only the line. Its one check is a query parameter, read before the first
  frame.
- **`no_cache` is refused by name.** There is no build cache to skip, and a request that sent the key asked
  for something, so it answers 400 rather than building anyway.
- **Nothing else is asked for.** The route takes no confirmation of what the Dockerfile contains;
  `confirm_run_set` and the project's stored hash are gone.
- **`sandbox_build_context` is a repository path, on create and on update.** It names the committed subtree
  the build may `COPY` from; empty means the directory holding the Dockerfile. A value is stored in one
  cleaned spelling (`NormalizeBuildContextValue`), because the build's cache key is derived from it. An
  absolute path, a home or variable reference, a drive letter, a `.git` segment or any `..` is a 400 naming
  the field, before anything is written — the field is never a host path picker.
- **The last frame of a successful build is `buildResultFrame`, flattened beside a `status` string.** The
  reader picks the result out by that key. A result it cannot tell from a progress line is a build that finished
  and reads as one that never answered. Test: `TestSandboxBuildStreamEndsEitherWithAFrameOrWithAnErrorLine`.
- **A build asked for while one runs streams the build that is running.** The request waits for the build in
  flight for that image and prints its lines behind a first line saying it is waiting. It ends with that
  build's result frame, and it never starts a second build of one image
  (`docs/sandbox-runtime.md → A project image builds inside a sandbox container`). Its own context is not the
  running build's: closing this tab does not stop a build this request did not start.
- **`GET /api/projects/{projectID}/sandbox/build` is that build read by someone who did not start it** — the
  sandbox configuration opened while a task turn waits for its image. Its frames are
  `types.SandboxImageStatus` JSON (phase, image, line), not the raw lines above, because its reader shows a
  state as well as a log; the last frame is how the preparation ended, `cancelled` among the phases. It starts
  nothing and replays nothing: what the build printed before the request arrived is kept nowhere. A project
  with no build running answers 404 with its own message, which answers "is it building?" and is not a fault. Test:
  `TestHandleSandboxBuildWatchAnswersThePreparationTheProjectHolds`.
- **`POST /api/projects/{projectID}/sandbox/build/cancel` stops the preparation** and answers
  `{"cancelled":bool}`; `false` beside a 200 means nothing was running, since a click a moment after the build
  ended asked for something that was already true. The client never queues it: a cancel replayed when the
  connection returns would stop whatever build was running by then
  (`frontend/src/lib/api/raw/projects.ts`).
  Test: `TestHandleSandboxBuildCancelAnswersWhetherItStoppedSomething`.
- A build refusal keeps its own sentence on the way out, for the reason the Errors section gives: the
  Dockerfile being built is the caller's own file.

Tests: `backend/api/project_build_context_test.go`, `TestRejectBuildQuery`,
`backend/sandbox/build_e2e_test.go`.

## Submodules are read from the task and fetched by a click

- **`GET /api/projects/{projectID}/tasks/{taskID}/submodules`** answers the gitlinks that task's own commit
  names, as `git.SubmoduleState` rows: `path`, `url`, `populated`, `note`. It reads and fetches nothing. The
  card's notice is built from these rows, so what the person is told is missing is what the next start will
  re-read. A task with no worktree is listed from the checkout its worktree would be built from, which is the
  reading a start would have made.
- **`POST /api/projects/{projectID}/submodules/init`** is one click asking for the project's own checkout to
  hold what its commit records. It answers `populated`, `reported` and `missing` — what came down, what git
  said, and what is still out. A submodule that stayed out is a result and not a fault: the answer is 200 so
  the person can read which one and act on it.
- **The URL is redacted on the way out** and shown as text, never as a link. It is a repository-chosen
  address (`docs/git-operations.md → Submodules`).
- **`submodules_uninitialized` is the code that turns an error row into that notice** rather than a retry
  (`backend/exec/submodules.go`, `frontend/src/lib/components/Chat/SubmoduleNotice.svelte`).

Tests: `backend/api/project_submodules_test.go`,
`frontend/src/lib/components/Chat/__tests__/submodule-notice.unit.svelte.ts`.

## Errors

A server fault answers MIKE's own sentence; the cause goes to the log. `errs.Operation(operation, cause)`
+ `httputil.Fault(w, operation, err)` is that classification, and `httputil.Fail` is the only place a
status code is chosen *from an error*. Echoing `err.Error()` hands the browser git's stderr, a driver message or an
absolute worktree path, and logs nothing.

- An `Operation` does **not** unwrap its cause: `IsNotFound` must not inherit from a failed lookup, or a
  broken repository answers 404 "task not found" about a task that exists.
- **A cause is wrapped only where a caller reads it back.** `errors.Is`, `errors.As` or an `errs` classifier
  is what earns a `%w`. A refusal, a tool's report to the model and a build's log line are their own answer,
  so `%v` is the honest verb. `%w` never changes what `Error()` prints: the question is who reads the cause,
  never what the cause leaks. `go vet`'s printf check catches the mistake the other way — it refuses `%w` on
  a non-error, which is what `gitMessage(out, err)` returns.
- A handler whose callee can refuse with an `errs.Conflict`/`ErrNotFound` sentinel uses `Fail`, not
  `Fault` — `RetryTask` propagates `ErrTaskAlreadyRunning`, so retrying a running task answers 409.
- **A start whose worktree git refused answers with git's reason, and 409 when a checkout holds the
  branch.** The person can act only if they read what git said, so `WorktreeCreateError` carries it.
  MIKE's own arm for that is `errs.OperationNaming`, which lets a server fault name its cause. The click's
  answer is not the whole surface: `noteWorktreeRefusal` keeps a system row on the task's history, which a
  reload, a board drag or a queued replay reads. See
  `docs/git-operations.md → A start whose worktree git refused`.
- A **merge the person's own working copy blocks answers 409, not 500.** The bracket that parks the
  checkout can be refused by a directory already holding conflict markers. The parked work can also come
  back refused rather than conflicted. Either sentence names the files, or the stash entry that still holds
  their work. A merge failure nobody caused is an `Operation` naming the merge. See
  `docs/commit-and-done.md → Commit and Move to Done`.
- `httputil.Fail` maps `context.Canceled` to 499 at debug — no fault to report, and an operator's log is
  not a transcript of every closed tab — and everything else to 500 at error.
- An **admission refusal** is not a server fault, and it reaches neither `Fail` nor `Fault`.
  A socket over its connection cap is answered where the count is read — `http.Error` 503, naming what is
  refused and never a cause — while the live count and the limit go to the log at `Warn`.
  Same for a subscription a single
  connection asks for past its own cap: the refusal is logged, the connection keeps running and keeps
  every key it already held. See *Every upgrade is admitted by a count, never a deadline*.
- Every answer of 400 or above is logged once, by `StatusLogMiddleware`, at the level its status class
  deserves: `Error` for a 5xx, `Warn` for the four statuses that mean someone was kept out (401, 403,
  421, 429), and `Debug` for every other 4xx. It sits just inside `PanicRecoveryMiddleware` and outside
  the bearer-token, CSRF and session middlewares, so a recovered panic and a refusal at the gate are
  reported by one rule.
- That record names the **route**, never the request. `routeFor` asks the mux which route a request would
  reach, because a middleware that calls `r.WithContext` copies the Request and the mux records the
  pattern on that copy. The path and query stay out: a preview path segment is a live bearer token, and a
  pairing URL query carries a code. `addr` is `clientIP`, the address the login limiter budgets under. The
  cause of a 500 is a second record — `Fail` writes it, and this one cannot know it.
- The ratchet is the `status500` archgate rule (0 violations across 289 examined).
- One seam decides whether upstream text reaches the browser. Words from a remote **stay** for clone,
  checkout, pull and push: they are the diagnosis of a repository the person owns. Nothing else tells
  them the branch does not exist, or that the remote rejected a non-fast-forward. They are bounded by
  `subproc.Summarize` at `subproc.AnswerMax`, and the full run is mirrored to the log at `Warn`. A failed clone carries `subproc.Tail` of that output as its error frame's `detail` besides the message, every line read by `types.RedactLine` first, because git quotes back the address the person typed. A
  sandbox `exec` failure and a database fault **do not stay**: each answers MIKE's own sentence and puts
  its cause in the log, since both describe this server and the caller can act on neither. A sandbox
  image build refusal is neither case, because its Dockerfile is the caller's own file, so its text
  stays with the 502. A refusal written for the caller (a path outside the jail, a label too long) keeps
  its sentence too.

Tests: `backend/errs/errs_test.go`, `backend/httputil/httputil_test.go`, and
`backend/server/status_log_test.go` (which level each refusal reaches, and that the route is named while
the path and the query are not).

- `httputil.JSONError` carries a status its caller already chose. That is the shape of a validation
  refusal: the handler knew the answer was a 400 before it looked at any error.


## Response headers

Every response carries `Permissions-Policy` (camera/microphone/geolocation/usb/serial/hid/bluetooth/
payment/display-capture/wake-lock/idle-detection/keyboard-map/window-management denied — everything with
no caller in `src/`; the clipboard stays, the terminal pastes with it) **and**
`Cross-Origin-Resource-Policy: same-origin`, except the two trees an opaque-origin frame loads as
subresources: `/extensions/` and `/api/preview/{token}/{path...}` (`isOpaqueOriginAsset`). Marking those
breaks the extension iframe and the preview's own assets.

Nothing here answers with `Access-Control-Allow-Origin`, in any value. With the preview frame's opaque
origin, that absence is what makes a previewed file loadable and unreadable at the same time. The one
value that would lift it is `null` — what an opaque origin calls itself — and it admits every sandboxed
iframe on the internet. Gate: `TestPreviewResponsesNeverGrantACrossOriginRead`.

`Accept-Encoding` is answered with `br` or `gzip` and nothing else, and `Content-Encoding` is set
only where a writer for that encoding was built. A client offering only `deflate`, `*`, `zstd`, or a
token it refused with `q=0` is answered with identity bytes — a header naming an encoding nobody wrote
is a body the client cannot read. Above a `q` of zero the ranking is the server's: `br` is answered in
preference to `gzip` however the client weights the two.
Tests: `backend/server/compress_test.go` (`TestSelectEncoding`, `TestEverySelectableEncodingHasAWriter`,
and the negotiation matrix).

`CompressMiddleware` puts a strong ETag — a digest of the body — on every GET it buffers, and answers
`If-None-Match` with a 304 that repeats the `ETag` and whatever `Cache-Control` the handler set. A
handler that sets its **own** `ETag` therefore loses the 304: the middleware skips the `If-None-Match`
check when a tag is already there. What a handler decides is the lifetime. The
extension lists decide `Cache-Control: no-cache` — "keep a copy, ask before showing it" — so Settings → Extensions →
Browse can paint from a stored index only after this server agreed it has not moved
(`HandleList`, `HandleRegistryIndex`, `HandleLocalExtensions`). `handleTaskMessages` decides the same
lifetime: reopening a task asks the same question, and a thread that has not moved answers `304` with no
body. `BoardHandler.HandleBoard` (`GET …/board`) decides it the same way: its body is every task row the
project holds, so a project reopened onto an unchanged board answers `304` instead of resending them.
`TaskHandler.HandleSync` (`GET …/tasks/{taskID}/sync`) decides it for the same reason in the other
direction: a returning window asks whether anything moved, and a kept digest *is* the stale answer it called
to replace. The route is therefore `no-cache`, and its 304 carries the header back. It is a task route, so it lives
in `backend/api`. The handler sits in `task.go`: the `http` archgate rule counts a domain package's files that
import `net/http` and refuses a new one. `syncDigest` (`task_sync.go`) builds the answer and imports nothing of
the transport. It reads the hub for the conversation revision, which the one-way
`server → api` edge permits because `api` already holds the manager. The digest carries `branch` and `branch_tip`;
the browser's row reconciliation uses both to invalidate a view after a rename or commit-and-done while it was
away. Tests:
`backend/server/handler_message_window_test.go` (the 304 round trip and the `no-cache` on both answers, for
the message window, the sync digest and the board),
`backend/api/task_sync_test.go` (the body). An answer holding arbitrary extension data is not worth storing
anywhere, so `GET /api/extensions/{id}/storage` declares no lifetime at all.
SSE and `GET /api/fs/read`'s two byte answers are passed through unbuffered. The byte answers are
the one GET that sets its **own** `ETag` — the object id of a committed read — which is exactly the case the
middleware's digest would have stolen the 304 from.

**What compressing a response costs the server, and what it is allowed to cost.** brotli's memory is its
window, not the body. Past roughly 16 KiB of input the writer asks for megabytes, and at the library's
default 4 MiB window a 40 KB response costs what a 400 KB one costs. So the window comes from the body
(`brotliWindowBits`): floored where brotli stops beating gzip on text, and left at the library's default
once the body can use it. A window longer than the input buys nothing; a shorter one costs bytes. Both
halves were measured, not assumed. `json.MarshalWrite` encodes into a `sync.Pool` buffer
(`httputil.jsonBuffers`) for the same reason — v2 keeps an encode buffer of its own beside the caller's, so
a fresh `bytes.Buffer` costs several times the response. Neither is a standing reservation: a garbage
collection clears the pools.
Tests: `backend/server/compress_test.go` (`TestBrotliWindowCoversTheBodyAndNoMore` pins the window to the
body and its ratio to a wider window's) and the printed figures of
`backend/server/handler_fs_alloc_baseline_test.go`, warm and cold. A change to any of this is compared
against those printed figures.

## WebSocket upgrades

The terminal WebSocket verifies `Origin` in `httputil.AcceptWS` (`backend/httputil/ws.go`), which every
WebSocket route in this server upgrades through, so the rule is stated once. It is not inherited from
`coder/websocket`'s `authenticateOrigin`, which answers "allowed" the moment the header is empty — so
"the library checks Origin" is really "a browser always sends one".
`SameSite=Lax` blocks the cross-site
request first; this is the second lock on an endpoint that hands out a shell. A request with **no** Origin
is still accepted: only a non-browser client omits it, and that client can set the session cookie by hand
anyway. Test: `backend/httputil/ws_origin_test.go`.

### Every upgrade is admitted by a count, never a deadline

`/api/stream`, `/api/lsp` and the two terminal routes refuse a socket **before** `httputil.AcceptWS` —
`http.Error` 503 plus a `Warn` naming the live count and the limit — so the browser sees a refusal rather
than an upgrade it has to work out is dead. Each bound is a package constant mirrored by a field on the
manager (`maxConns` on `AppStreamManager` and `TerminalManager`, `maxSessions` on `LSPHandler`) so a test
shrinks the number instead of opening hundreds of sockets. Nothing here reads an environment variable, and
nothing here is a deadline: the counts decide, and the one wait a request suffers is its own, off any
other request's path (`docs/lsp-transport.md`).
The same rule holds the bookkeeping *behind* the upgrade — a bound that is reached answers what it
overturns, it never drops it silently.

| Bound | Default | Counts | When it is reached |
|---|---|---|---|
| `stream.DefaultMaxConnections` | 256 | live `/api/stream` sockets | 503 before the upgrade, and a `StatusTryAgainLater` close for the handshakes that arrive during the gap (see below) |
| `lsp.defaultMaxSessions` | 64 | live `/api/lsp` sessions | 503 before the upgrade |
| `term.DefaultMaxConnections` | 64 | live terminal sockets, across every session | 503 before the upgrade |
| `lsp.defaultMaxPendingRequests` | 256 | requests one session has waiting for an answer | the oldest is answered with a JSON-RPC error and loses its slot; an answer that does arrive frees its slot first |
| `lsp.defaultMaxQueuedInitializes` | 64 | `initialize` requests waiting behind the one in flight | the whole queue is failed as a failed send fails it, the overflowing request in the same sentence, so a later `initialize` is forwarded |
| `lsp.defaultMaxQueuedMessages` | 128 | messages waiting for one workspace's language server | a request is answered with a JSON-RPC error; a notification is logged, because the server's copy of that document is then unknown |
| `lsp.DefaultMaxQueuedFrames` | 128 | frames one browser has not read off its `/api/lsp` socket | that socket is ended with `StatusTryAgainLater`, so the browser reconnects and resyncs |

Terminal counts connections rather than PTYs because a session is per task or project and every client of
it shares one shell, so connections are what a client can multiply.

A pre-upgrade count is an offer, not a decision: handshakes arrive during the gap between reading it and
registering the socket. `/api/stream` is the one endpoint that closes the gap: counting and joining
`clients` are one decision under `asm.mu`. A connection that turned out to be over the bound is closed
after its upgrade with `StatusTryAgainLater`, which the client already reads as "reconnect and try again"
(`docs/reconnection.md`). The other three read the count before the upgrade and register
after it, so a burst can land a few sockets past the bound: a bound that stops one browser from making
the server hold thousands, not an exact admission control. Tests: `backend/stream/app_stream_bounds_test.go`,
`backend/lsp/handler_bounds_test.go`, `backend/term/terminal_bounds_test.go`.

### Which socket carries the app-level ping

Every upgraded connection is kept alive by `httputil.Keepalive` (`backend/httputil/ws.go`), whose control
ping runs every 27 s (`keepaliveInterval`) — under the 30–60 s idle timeout a proxy or VPN enforces.
Control frames are invisible to JavaScript, so they never fire `onmessage` and never reset a browser's
own silence timer. The app-level frame `{"type":"ping"}` (`KeepaliveFrame`) rides beside the control ping
on **`/api/stream` only**, because that client stamps `lastActivityAt` from `onmessage` and retires a
silent socket at `STALE_THRESHOLD_MS` (60 s, calibrated against the 27 s tick).
`/api/lsp` speaks JSON-RPC
and the terminal speaks `types.TerminalMessage`, so both get the control ping alone: the frame is opt-in
(`httputil.WithAppFrame()`) rather than something the shared helper always sends. Nothing has to ignore
a frame it never receives.

Two rules keep a **busy** connection from being read as a dead one, and both are about `writeMu`, which the
pinger holds so a ping cannot interleave with the frames of the one endpoint that passes it — `/api/stream`.
`/api/lsp` and the terminals pass nil: there a frame is written by whichever goroutine produced it, the
session's own writer for `/api/lsp` and the connection's read loop for a terminal, each under its own
`WriteTimeout`. The pinger therefore has no lock of ours to refuse to wait behind.
The ping's deadline is built *after* the lock is taken, so `keepaliveTimeout` bounds the ping and never the
queue in front of it. The lock is taken with `TryLock`, because a lock another writer holds is a frame on
its way out — liveness evidence — so that tick is skipped. Queuing
instead was measurable: holding `writeMu` longer than the ping timeout lets a queued tick's deadline expire
in the queue, and `coder/websocket` closes the socket for an expired write context even when it wrote
nothing. The shape that made it measurable was a reconnecting client holding the lock across a whole replay
backlog (the per-task buffer); that backlog is a queue now, and what still holds the lock is one
frame's write, up to `WriteTimeout` of it. The peer is healthy, dies mid-replay, reconnects and replays
again. A pinger blocked on the lock also sends nothing, which retires the same socket from the client side
at 60 s. Tests: `backend/httputil/ws_test.go`.

### Who writes an app-stream connection

One goroutine per connection (`runSender`) is the only writer to its socket besides that connection's
pinger. Everything else hands its frame to that connection's bounded queue (`sendQueue`) and returns, so
the goroutine producing a frame never waits on a browser. That covers a turn's `SendTaskEvent`, the board
broadcasts, a task's replay and the sandbox-stats frame that extends it, and a project's initial diff data.
The queue is bounded by frame count and bytes (`defaultBufferSize`, `defaultBufferBytes`)
and overflows by dropping **the oldest** frames, never the newest: a client that stopped reading is
caught up on the tail.

A connection that missed frames is ended once its queue has drained. See *What a reconnect brings back* in
`docs/reconnection.md` for why the close is the resync and not a new frame type, and
`backend/stream/app_stream_sender_test.go` with it.
A replay goes in behind any replay already queued and ahead of every live frame, which is the ordering the
client can see: `subscribe_task` for two tasks in a row replays one and then the other, the `sandbox_stats`
frame lands at the end of the replay it extends, and a live frame never lands inside either. Beyond that one
rule the queue makes no ordering promise between two producers.
