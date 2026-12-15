# LSP Transport — Mechanism

Read this before modifying `backend/lsp/handler.go`, `backend/lsp/extension_manager.go`, `frontend/src/lib/utils/lsp-connection-manager.ts`, or the browser's wait logic in `frontend/src/lib/utils/lsp-hover-actions.ts`. Hard rules are in `AGENTS.md → Security` and `AGENTS.md → Frontend`.

## Overview

This module manages the communication path for editor messages: from the browser's `/api/lsp` JSON-RPC socket through ID remapping and workspace queues, to the language server and back. It also defines how long the browser waits for an answer.

It does **not** handle:
- Server discovery or installation (`docs/extension-lifecycle.md`).
- Language routing (`docs/languages.md`).
- The underlying bridge protocol (`docs/sandbox-bridge.md`).

## Core Invariants

1. **Non-blocking Reads**: The socket's read loop only enqueues messages; it never waits on a language server. Saturated queues answer requests immediately.
2. **Exactly-once Answers**: Every forwarded request must be answered exactly once. Failures use `answerError`, and successful answers are removed from the mapping.
3. **Notification Priority**: Notifications are written inline, while requests are handled in goroutines. This ensures `didChange` notifications are never overtaken by slower hover responses.
4. **No Message Loss**: No component between the language server and the router discards messages.
5. **Queued Writes**: Browser socket writes are always queued. If a queue is saturated, the socket is closed with `StatusTryAgainLater` rather than blocking.
6. **ID Isolation**: Browser request IDs are remapped before being sent to the server to prevent ID collisions.
7. **Channel Routing**: Every response must include a channel hint (`_ch`); `dispatchMessage` uses that
   hint to route the response to the correct listener. A notification names no channel, so it is scoped by
   workspace instead, and the scoping is the router's, not the browser's: `ExtensionLSPManager` stamps every
   frame with the `ProcessKey` of the connection that produced it (`ServerMessage`), and `routeNotification`
   delivers it only to the sessions holding that workspace. A `publishDiagnostics` body quotes the source text
   of one workspace, and one browser socket carries the channels of several. `go test ./backend/lsp/
   -run TestAServerNotification` is the claim.
8. **Count-based Bounds**: Bounds in `backend/lsp` are defined as counts, not durations. Contexts handle the
   timing. The two retirement holds are the exception by nature — a connection nobody holds (invariant 16) and
   an entry nobody opens again (invariant 17) have no request for a context to cancel.
9. **Hover Lifecycle**: The card's status line carries one sentence at a time: the plain wait, the
   server's own `$/progress` report while it works, or the refuser's own words when a request was refused.
   The browser invents no deadline — a wait ends when the request settles or when the client's request timer
   (`LSP_REQUEST_TIMEOUT_MS`) rejects it. Nothing warms a server, so the first hover of a workspace pays the
   container's boot as well as the server's load. That load alone costs gopls 4–5s: it begins at the first
   `didOpen` and finishes in about 4.5s, measured on a module of this size under gVisor. A card that
   pronounced "did not answer" at 8s therefore spoke while the server was still working. `remember` drops
   failed requests, so the next hover asks again.
10. **The Client Answers Its Obligations**: A language server that asks something of its client waits for
    the answer, so `window/workDoneProgress/create`, `client/registerCapability` and
    `client/unregisterCapability` are answered `result: null`. The client advertises `window.workDoneProgress`
    precisely so the server will report its slow work; a server left waiting reports nothing. Gopls
    blocks its whole workspace load on the answer to that create, so an unanswered one leaves every hover
    waiting on a server waiting on its client. Such a frame reaches the host three ways. `answerServerRequest`
    answers it at each: as a round-trip answer in `SendToServer` and in `LSPRequest`, and on the
    session's notification channel in `forwardServerMessages`. The bridge readLoop forwards a frame that
    carries an id and a method: only the client can answer a request. It keeps dropping an id with no
    method that matches no pending request; that one is a stale response.
11. **One Refusal for One Fault**: A channel with no language server behind it is refused
    `serverGoneMessage` under `serverGoneCode`, whether the write met a stale connection or the entry was
    already gone. The browser acts on the code. A workspace exists only where a `workspace/subscribe` or an
    `initialize` created one, so the browser asking again is the only way back, and no sentence it cannot
    act on may stand in for that code.
12. **An Initialization Always Ends**: The answer to a workspace's `initialize` settles it, whatever the
    answer is. A refusal clears the in-flight flag and fails whoever queued behind it, in the server's own
    words. A queue left waiting for a request nobody will answer strands every later editor of that
    workspace.
13. **A Removed Entry Hands Its Server Back**: `dropWorkspaceLocked` is where a registration ends and where
    its `EnsureProcess` reference goes back — unless the entry already detached, which returned it then. A
    count left behind is a language server, and the sandbox behind it, that nobody can retire.
14. **The Initialize Answer Belongs to the Connection**: A language server answers one `initialize` ever
    and refuses the next, so the answer lives on the connection (`ExtensionLSPManager.InitReply` and
    `RecordInitReply`), which outlives the handler's entry. An entry registering on an already-initialized
    connection replays that answer — a reopened file, or an editor meeting a server the agent's tools
    initialized. `go test ./backend/lsp/ -run 'TestReopeningAFileDoesNotInitializeTheServerAgain|TestTheConnectionAnswersInitializeOnceForEveryConsumer'` is the claim.
15. **An Entry Outlives Its Last Session**: The handler's entry carries the initialization state of its
    connection, so the last socket leaving detaches the entry — returning the registration's reference —
    rather than dropping it. A re-attach retakes the reference and reconciles the entry against the
    connection (`InitReply` is the truth). The forwarded `initialize` is written with the sending socket's
    cancellation stripped: closing that socket while the server loads must not open the gate for the next
    editor to re-initialize a loading server, and its answer settles whoever queued. `go test ./backend/lsp/ -run 'TestAnInitializeSurvivesItsEditorWhileTheServerLoads|TestRetriedInitializesQueueBehindTheLoad|TestAConnectionTheAgentInitializedAnswersAReattachedEditor'` is the claim.
16. **A Connection Nobody Ever Held Still Retires**: The agent's `lsp` tool attaches without a reference — it
    has no lifetime to release one at, and holding one would keep every workspace's server alive forever. No
    `Release` can arm such a connection's retirement, so its publication arms it, by its own emptiness
    (`installConnection` → `armIdleLocked`), and a holder arriving later cancels it (`liveClient`). A
    connection left behind is not idle: its extension container is charged to the memory budget at its cap, and
    the supervisor has no victim among extension containers — `docs/sandbox-runtime.md → The memory budget`.
    `go test ./backend/lsp/
    -run 'TestAConnectionNobodyEverHeldIsNeverRetired|TestAHolderArrivingAfterAConnectionWasPublishedUnheld'` is
    the claim.
17. **A Detached Entry Is Reaped**: An entry outlives its last session (invariant 15) only while the manager
    keeps its connection warm. Past that hold it is a writer goroutine, a queue and a cached answer nothing can
    reach again, and a task worktree is a fresh key per task, so nothing else bounds them. The reap goes through
    `dropWorkspaceLocked`, so a registration's reference is not handed back twice (invariant 13). It declines an
    entry with an initialization in flight or queued — that entry is the only place the request and its queue
    live — and asks again after another hold. A reaped entry is rebuilt by `lazyCreateWorkspace` and seeded from
    the connection's `InitReply` (invariant 14), so dropping one costs a registration, never an answer. `go test
    ./backend/lsp/
    -run 'TestAWorkspaceNobodyOpensAgainIsNotServedForever|TestReattachingInsideTheReapHoldKeepsTheEntryAndItsAnswer|TestAReapNeverDropsAnEntryWhoseInitializationIsStillBeingWorkedOn'`
    is the claim.

## Implementation

**Server-side**:
- **Goroutines**: One goroutine per browser (`ClientSession.serve`) and one ordered writer per workspace (`serveWorkspaceWrites`) meet in `writeJob`.
- **Request Tracking**: `nextBackendID` numbers requests; `track` records the return path. If `defaultMaxPendingRequests` is exceeded, the oldest request is evicted and an error is sent.
- **Initialization**: `workspaceState.decideInitialize` caches the `initialize` result for its entry and
  signals `$/lspReady` to the browser; a fresh entry on an already-initialized connection is seeded from
  the connection's answer (invariant 14) instead of forwarding a second `initialize`. `cacheInitResponse`
  is the only writer of that cache, and it answers
  for a refusal too: an error frame, or a result without `capabilities`, ends the wait as a refusal.
  `routeResponse` asks `ClientSession.methods` which request an answer belongs to, because a response names
  no method and only an initialize's answer decides what the workspace remembers.
- **A Server That Went Away**: `errStaleClient` from a send drops the entry and refuses the request;
  a request that arrives at an entry already gone is refused the same way. A turn that changed a declared
  `reload_files` file recycles the worktree's server through `FilesChanged`, which is how an editor open on
  that worktree comes to meet it. Both refusals carry `serverGoneCode`.
- **Document Sync**: `ensureDocSync` reads the file with the size `OpenChecked` answered, and `readCapped`
  refuses a body over the manager's per-document ceiling before reading it. That ceiling is the resolved file
  limit, handed to `NewExtensionLSPManager` at startup; a manager built without it gets the default, never an
  unlimited read. A refusal warns and the request goes unsynced, as a desynced document never refused a request.
  What was sent is remembered in `sandboxClient.docs`, bounded per document and per connection, because the
  connection outlives every document the workspace opened. An evicted document re-`didOpen`s: `decideDocSync`
  reads an unknown URI as "never opened", so the cache is an optimisation and never a premise. `go test
  ./backend/lsp/ -run Doc` is the claim.
- **Routing**: `routeServerMessage` distinguishes between answers (routed by ID to one session) and notifications (delivered by `routeNotification` to the sessions holding the workspace the frame was stamped with, invariant 7). A frame that is a request of the server's own is answered by `ExtensionLSPManager.answerServerRequest`, from `SendToServer`, `LSPRequest` and `forwardServerMessages` alike. It goes out over the bridge's `LSPWrite`, which waits for nothing: a reply carries an `id`, and the bridge's `send()` would otherwise wait for a response a reply never causes.

**Browser-side**:
- **Multiplexing**: `lsp-connection-manager.ts` multiplexes all editor tabs over a single socket and manages channel bookkeeping.
- **A Server Starts Where Something Consumes It**: the three asks are the editor's connect when a file is
  open, the agent's `lsp` tool, and the turn diagnostics pass. A screen mount asks for nothing: the explorer
  once opened one channel per language its top-level files used and `didOpen`ed a representative file, so a
  card click booted a container and indexed a worktree nobody was reading. A slower first hover is what that
  removal bought, and it is the accepted price.
- **Server Progress**: the same manager keeps each channel's last `$/progress` report (`serverBusy`, `onServerBusyChange`). A report names no document, so it reaches every channel of the socket that uses that workspace (invariant 7) — the rule the LSP message tooltip already follows — and a card reads only the one for the workspace owning its document.
- **Wait Logic**: `lsp-hover-actions.ts` decides what the status line says. `armWaitSentence` starts the clock after which a bare placeholder looks like a stall. `statusSentence` chooses refusal > server report > wait > placeholder, and `paintStatus` is the only writer of the line. `waits` remembers what to cancel when a card is abandoned. Caches are per-view and keyed by document offsets, meaning any edit clears the cache.
- **One Ask Per Buffer**: `FileEditor.svelte` keeps the `documentSymbol` answer it last got for a client,
  file and buffer, and re-extracts from that. A request that came back empty is asked again when the server
  reports it stopped working, and once after a wait. The browser keeps no retry timer of its own.
- **Recovery**: A channel refused under `LSP_SERVER_GONE_CODE` calls its editor's `onServerGone`, and the
  editor hands that transport back and asks the manager for another. The new subscribe and initialize start
  another server and the plugin's `didOpen` gives it the buffer, which is why the backend does not re-attach
  a workspace by itself: it cannot reproduce that buffer. `onDisconnected` is the same notice for the socket
  these channels share. A refusal under any other code asks for nothing: a server that refused its
  initialization would refuse it again. Recovery is counted, not timed. `lspReconnects` is reset only by a
  server that answered something, so a file whose server keeps dying is reported instead of chased into
  another container. The footer says it, and the console logs it under `[lsp]`. Reopening the file runs
  `loadFile`, which restarts the count.

## Verification

- `go test ./backend/lsp/`: Verifies ordering, exactly-once answering, cancel IDs, bounds, and which server frames are answered (`server_request_test.go`). `release_test.go` holds how long a connection an idle workspace may keep, and `handler_recovery_test.go` holds the reaping of an entry nobody opens again.
- `TestARequestOnADroppedWorkspaceIsRefusedAsAServerThatWentAway`,
  `TestARefusedInitializationAnswersEveryoneWaitingBehindIt`,
  `TestAnUnusableInitializationAnswerEndsTheWaitToo` and
  `TestADroppedWorkspaceHandsItsServerReferenceBack` (all in `handler_recovery_test.go`): invariants 11, 12
  and 13, each reproduced against the code that lacked them.
- `make test-e2e SPECS=editor-hover-definition`: the card's sentences on a real browser — a wait that
  outlasts a slow server, the server's own report, a refusal in the backend's words — and the outline drawn
  from the server's symbols, asked once per buffer.
- `go test ./pkg/bridge/...`: Verifies that a message the server only has to receive is not waited on (`TestLSPWrite_DeliversAReplyToAServerRequest`), and that a request of the server's own reaches the host while a stale response does not (`TestLSPRequestFromTheServerReachesTheHost`). A committed `sandbox-bridge` that dropped the create request is what left hover waiting on nothing: forwarded and answered, the first hover answers at ~5s; dropped, it answers never before the bridge's own ceiling.
- `go test ./backend/lsp/ -run TestForwardServerMessages`: the notification path answers the server's own request with `result: null` and never leaks that frame to the browser.
- `frontend/src/lib/utils/__tests__/lsp-hover-actions.unit.ts`: Verifies the wait sentence survives past any round trip a cold index needs, the refusal sentence, and memoization.
- `frontend/src/lib/utils/__tests__/lsp-connection-manager.unit.ts`: Verifies the `$/progress` record a waiting card reads, that the gone code reaches the editor and no other code does, that `$/lspReset` leaves a channel able to hear back, and that a socket's close reaches every editor sharing it.
- `frontend/src/lib/components/__tests__/editor-reopens-after-server-gone.unit.svelte.ts`: the refusal opens the file on another server, the count stops a chase, and a refusal that is not the gone one opens nothing.
- `make check-race`: Verifies writer goroutines.
- `make bridge-check`: Refuses a committed `sandbox-bridge` older than `pkg/bridge`.
