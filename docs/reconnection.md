# Reconnection & Offline Mechanism

This document describes how the application recovers from WebSocket disconnects and handles offline state. Invariants are in `AGENTS.md → Project Contracts`.

## Reconnection Refresh

When the WebSocket reconnects, the application automatically refreshes the current view:
- **Board**: Runs `silentRefresh()` to update the project list, the board on screen and the config.
- **Task View**: Reloads chat history from the database and refreshes the diff panel.
- **Terminal**: Opens a new connection if the previous one stopped answering.

A read inside that refresh may still fall back to the mirror, and one such read is enough to keep the
"Viewing cached data" banner and the age line where they were: the socket coming back is not an answer about
the data. `isFromCache` is what says which kind of answer landed.

### The Replay Buffer
Since a reconnection is a new connection, the server doesn't know what the client missed. To avoid full reloads, the server maintains a **per-task replay buffer** (`taskBufferFrames`).
- **Purpose**: Replays the most recent frames of a task's turn to the client upon subscription.
- **Limit**: Replays are capped at half the connection queue's budget to avoid blocking live frames.
- **Consistency**: A task's frames are delivered exactly once through a locking mechanism (`asm.mu` and `taskBufMu`).
- **Content vs state**: `bufferContentFrames` names the frames that always form a conversation row — the token
  and tool frames, `user_message`, `summarization`, `advisory` and `error`. A `hint` is content only when its
  payload carries both its row `id` and `created_at`; a live-only hint has neither and remains a state value.
  `DurableThrough` drops content frames, because the client reads them back from the store. What no row answers
  stays: a tool call still running, and the newest frame of each state bucket.
- **A frame that writes a row belongs in the content classification**, not in the state buckets: a state frame
  replays to every subscriber, so a note held that way surfaces below the newest row the client's own read proved
  exists. A client that declared it holds no rows (`NoRows`) is owed the buffer whole, trim and all.
  `go test ./backend/stream/ -run TestDurabilityTrim` fails when a row-writing frame is classified as state.

## The Reconnecting Banner Waits a Grace Period

A dropped app stream gets `RECONNECT_BANNER_DELAY_MS` before anyone is told about it. The tab that comes back
closes its socket and opens another, and that round trip often answers from inside the wait.

- **What waits**: `reconnectBanner.visible` is what the shell paints — the bar in
  `frontend/src/lib/components/App.svelte`, the content offset that holds the board below it, and the
  sentence in the live region. Each outage arms the wait again; a reconnect cancels it.
- **What does not wait**: `connectionStore.connected` rises and falls with the socket itself. The offline
  queue, the file-save retry and the screen that refetches on the way back read that flag, so a write the
  socket cannot carry is held whether or not a bar was ever drawn.
- **Ready when it appears**: the countdown and the "Data from {age}" line start at the drop, so the bar
  opens holding numbers that already moved.
- **The sentence follows the bar**: the live region says "Connected again" for a wait the reader saw begin.
  An outage the wait swallowed leaves it empty in both directions.

`make test-frontend` runs `reconnect-banner.unit.svelte.ts`, which is red when the bar rises on the drop
itself, or when the flag rather than the wait drives the paint.

## View Reconciliation (The Tab that Comes Back)

The app reconciles state when a tab regains focus, wakes from sleep, or is restored from cache.

### Reconciliation Triggers
- `visibilitychange` $\to$ visible.
- Window `focus`.
- `pageshow` (bfcache).
- Clock jump (detects page suspension/sleep).
- A task row reading the board's copy cannot be ordered against — see **A row reading the board's copy cannot be ordered against**.

### Reconciliation Logic
Each view determines if it is "behind" by asking the server for a sync digest (`GET /api/.../sync`):
- **Board**: Always refreshes.
- **Chat**: Compares the current `revision` with the server. If the server has moved, it refetches the newest message window.
- **Row**: A view that reads the task row writes the answer back with `updateTaskAndSelection`, not
  `updateTaskInBoard`. The open detail reads its props from `selectedTask`, which only the former updates.
  The digest carries `branch` beside `branch_tip`; a branch change invalidates the held row even when a rename
  happened while the socket was away. Test: `frontend/src/lib/utils/__tests__/task-sync.unit.ts`.
- **Thread**: When the digest names a thread the switcher is not showing, re-read the thread list before the
  rows: the window route answers for whichever thread is current.
- **Diff**: Refreshes the manifest and re-evaluates if the base commit has moved.

### Where a merged transcript puts what no row holds

`mergeLoadedHistory` (`frontend/src/lib/utils/chat-entries.ts`) rebuilds the transcript from the rows, then puts
back what the browser holds that no row describes. Entries with no stored row are newer than every row the read
proved to exist, so they go at the bottom.

A replayed or live row-backed `compaction_hint` is the first exception: when the bounded read did not include its
row, the hint still returns to its server `created_at` position between the older and newer rows, before an
unaccepted send. `chat-history-merge.unit.ts` holds that case.

The sandbox **build/pull box** is the other exception: it ran *ahead* of the turn whose rows the same read brought
back. A finished box therefore returns to the instant the browser opened it, which lands it among the rows rather
than after them. Compare those instants as times, never as strings. A row is second-precision and the box is the
browser's millisecond clock, and a build usually opens in the same second as the send that started the run.

The box stays browser-only either way: no row is written for it. A page refresh loses it, and so does a read
that replaces the conversation instead of extending it (`entriesWithoutRows`). `chat-history-merge.unit.ts` is
what fails when a finished box moves.

### The row that lags the answer the socket gave

The `tool_result` frame is sent before its row is written, so a read taken across that gap answers with the call
still open. The merge then draws that row's card from the answer the browser already holds, and keeps the row's id,
which the checkpoint divider and its "view changes" link are keyed on.

The answers come from the whole screen, not from the tail `entriesWithoutRows` keeps. The entry carrying an answer
sits above the last row-backed one, and losing it is what leaves a card counting "Running for…" over a tool that
returned.

Whether an unanswered call is work or a leftover is judged per call, never per task. A call with any row
written below it was left behind: nothing is written below a call while it runs. For a task no run is in flight,
every open call is such a leftover.

`chat-history-merge.unit.ts` is red when either judgment is read from the tail or handed back to the task's
status. `return-lagging-window-read.spec.ts` holds a window read across the gap, and is red when the lagging bytes
reopen a card the socket had answered.

## The Editor Buffer Across a Browser Being Away

An unsaved buffer belongs to the browser, not the server: the editor writes it to the `editor-drafts`
store as the reader types (throttled, and flushed on `beforeunload`, because a reload never destroys the
component), and reopens a file from it. Two rules keep that buffer honest about the file.

### A draft carries the bytes it diverged from

An `editor-drafts` record is `{ text, base, ts }`, and
`base` is what the file held when `text` was written — the draft's merge partner, kept because a merge
with no base can only pick a side. Reopening a file whose bytes moved is then a three-way merge
(`adoptDraft` → `reconcileExternalChange`, `$lib/utils/editor-merge`). It is the same question an
`fs_event` answers while the buffer is open, so a change is not merged one way while reading and another
way while returning. What each answer does:

- File unchanged since the draft: paint the draft.
- Unsaved edits and a change elsewhere: merge, **silently** — a reader who was asked nothing has nothing to read.
- Both sides changed one region: paint both, between `<<<<<<<unsaved`, `=======` and `>>>>>>>on-disk`.
  That marker text is a token rather than a catalog key because it lands inside the person's file, where
  the browser's language has no business. `editor-conflict.ts` tints the lines and the banner counts the
  blocks; resolving means deleting lines, so the buffer's text is the only record and both read it fresh.
- A draft older than the base (the bare string an older build wrote): the buffer stands alone.

Saving a buffer that still holds markers is allowed and never assumed: `handleSave` asks first, because
writing them is a thing a person can want — the file may hold the version they would rather not lose —
and never what "Save" means by default.

### Closing an editor is not discarding it

Closing a file's tab keeps its buffer: the draft is what the next open reads, so closing asks nothing and
loses nothing. Reopening brings the text back still marked unsaved. Deleting the text is how a person throws
an edit away — a buffer equal to its file leaves no record behind.

### The sweep has to know every spelling a buffer is keyed by

A record's key is the path the editor used: the checkout on the host, the container's mount
(`/home/sandbox/<name>`) for a sandboxed project, or a task worktree under the workspace. The board prunes
the records whose project is gone, and it appears the moment an explorer closes. So it judges every key
against every spelling `editorRecordRoots` derives from the projects the browser holds. A root missing there
deletes what the reader just typed. An empty project list prunes nothing at all.
`frontend/tests/e2e/editor-draft-board-sweep.spec.ts` and `storage-editor-sweep.unit.ts` are what fail when
that stops holding.

### A save the connection lost waits with the editor, not in the queue

A body replayed from IndexedDB
would overwrite whatever the file got since, so `offline-queue` never carries file content. The editor
holding the buffer holds the wait (`saveRetryDelayMs`) until the write lands.

## What an Explorer Remembers, and When It Forgets

An explorer screen — the project's own, or one task's — holds its own record in `editor-tabs`, keyed by
`explorerRecordKey`. It says which files were open, which was active and which pinned, how far each editor
pane was scrolled (`scrollTops`), and how far the file listing was (`fileListScroll`). The `unsaved-files`
marker is written under the same key. A task's key hangs off its project's — `<projectId>:task:<taskId>` — because a
task id and a project id come from one alphabet, and the project half is what lets a sweep judge a task's
record by its project. A project's explorer keeps the bare project id.

**Two screens never share one record.** Keyed alike they answer with each other's files — the task view with
the project's, and each task with another's — and an offset saved under one subject comes back under another.
`ExplorerCore` owns both scrolls, which is why a fix to either lands on both screens. The core captures its
record key when it adopts its subject (`resetTabs`), because the address bar moves before the screen's effect
does; a write that read the key as it fired would put one screen's tabs in the record of whoever arrived next.
A screen writes nothing before it has read its record: the empty list a fresh screen holds would otherwise be
saved over the one it is about to restore. The listing's offset goes back to the first listing that can scroll,
and to no later one.

**A file's offset goes back on its pane's first showing.** The record holds an offset for every open file, not
only the active one. The inactive tab is `display: none`, so its pane holds no offset: `restoresSavedOffset`
waits for the click that shows the pane, and `restoreScrollTop` counts the frames before that click as the pane
still arriving. The offset is applied once per reopen. A later showing never moves a pane the reader moved.

### The wipe takes the task's files with its record

What a task's explorer holds is temporary: its worktree is not read again until the person goes looking for
that task, and by then the answer they want is what the branch holds. `explorer-records.observeBoard` is fed
from the App shell's board effect and decides from the board. The move into Done is made by a card's button,
by the commit dialog, by another browser and by the executor, and a rule hung on one of those misses the
others. Two readings that say the same tasks and statuses are judged once.

- **A move into Done** forgets that task once. A record written afterwards — the files someone opens while
  reading a finished task — survives later board readings, so the drop is the move and not the state.
- **A row missing from a board subset is not deletion evidence.** Its explorer record is removed by the
  confirmed task-deletion path, not by pruning against the visible board. Queued actions and their pending
  files stay active until the server confirms deletion.

`forgetTaskExplorer` takes the record, its unsaved marker, and the buffer and undo chain of the files that
screen was holding. Those last two are keyed by file path, so which paths were the task's comes from two
places: everything under its worktree root (`taskWorktreeRoot` — the same helper that names the directory the
task explorer lists) and every path its own record names. The second is no redundancy: a sandboxed task's
files are keyed by the container's mount, one spelling every task of that project shares, and only the record
says which of them this task opened.

Two rules keep the wipe off what is live. A path a mounted explorer holds open (`openExplorerPaths`) is under
someone typing in it. A path another live record of the project names belongs to whoever else named it.

### Deletion cleanup does not infer work from a board

`task_deleted` is the only frontend task-deletion cleanup path for an individual delete, Clear Done,
and project deletion: the backend broadcasts it to every connected client for every task and descendant,
with the task's own project scope. The frontend routes each frame through the same `forgetDeletedTask`
operation. An HTTP delete or
queued-delete replay does not clean storage itself; a cached board, project switch, or board refresh
does not do it either.

A cached board, a project switch, or a task absent from the displayed board never authorizes cleanup.
Queued actions are active work until server confirmation; in particular, queued creates, their dependent
writes, and `pending-create-files` survive board absence and a refused finalization. `gc()` does not use a
board's task IDs to prune global drafts, attachments, collapsed state, pending files, or queue entries.
The deletion cleanup removes task-keyed records only after that confirmation. Project-owned caches and
explorer records are swept separately against an authoritative project list, scoped by their project key.

### The gone-project sweep reads a task key back to its project

`gc` takes live editor roots and project IDs. It drops both explorer stores' records whose owner project is
gone; `cleanExplorerRecordsByProject` splits a task key at its separator to find that owner. It also removes
project-owned board/content caches. The App supplies no sweep for an empty project list, because a stale list
is not evidence. The offline queue is not swept by `gc`; it is changed only by confirmed task-deletion cleanup.

## The Chat Draft Across a Browser Being Away

The composer's text and its image tray belong to the browser: the `drafts` and `attachments` stores hold what
the person left there, and the next open of the task reads them back. What reaches the tray was decided before
it got there: `docs/api-contract.md → The image a provider is shown` owns the caps. One rule covers both
halves and `frontend/src/lib/utils/chat-draft.ts` is its only home: **the store holds exactly what the surface
holds, empty included.**

Two shortcuts break it, one per half. A save that skips an emptied tray leaves an image nobody kept, and the
next read paints the thumbnail back. A save that runs before the opening read answers deletes the draft that
read is carrying. So each surface keeps what it believes the store holds — `null` until the opening read
answers — and:

- writes whenever the surface and that belief disagree, an emptied surface being a deletion;
- adopts a read's answer only while the surface still says what the belief said when that read began, and
  never after this tab wrote the store itself, which is the newer word about what it holds;
- forgets the belief only when the screen opens another task, never when a read merely re-runs: an empty
  surface facing an unknown store is not a deletion.

A task view re-reads both drafts whenever a board frame moves under it, and a streaming turn delivers those
frames, so a deletion often races a read. The tray answers that by writing where the change was made —
`writeAttachments` (`frontend/src/lib/composables/use-chat-drafts.svelte.ts`) is its only writer, reached
through the tray's binding rather than an effect — which leaves an untouched tray as the one thing a read may
fill. The box cannot, because its write is debounced and during the wait only the box records the change, so
the box is judged against the belief instead.

On a send, or when a task read answers 404, the tray and its record both go (`clearDraftAttachments`) — the
images went with the message, or the task went. `chat-draft-persistence.spec.ts` and
`chat-draft-attachments-stay-deleted.spec.ts` hold each half, the text one also with a case that deletes
while a re-read is provably in flight.

### The box the draft comes back into is sized by CSS

The composer's height is the stylesheet's: `field-sizing: content` on the textarea of
`frontend/src/lib/components/Chat/ChatForm.svelte`. The component measures nothing. The text reaches the box
after it mounted, so a height taken at mount is the height of an empty box, and the person comes back to one
line they must scroll inside. Where `field-sizing` is unknown, the box's `rows="1"` sizes it: one line, which
no operator has reported. `chat-form-sizing.unit.svelte.ts` fails if the component writes a height again, and
`chat-draft-persistence.spec.ts` fails if the draft that came back leaves scrollback in its own box.

## An Unsaved Message Edit Is Not Left Silently

Editing a message writes nothing until the person saves it. The new text lives only in
`frontend/src/lib/components/Chat/EditForm.svelte`, so a navigation that removes the chat removes that text
with it. Every such navigation asks one question first, in one dialog: discard the edit, or keep it.

- **Asks:** closing the task view (its close button, Escape, browser Back), opening another task, opening
  that task's explorer, switching thread, and a reload or a closed tab.
- **Does not ask:** a control that already says discard — the form's Cancel button, and Escape with the caret
  in the field. A close that follows a finished action (deleted, moved to Done) does not ask either: the
  screen the click wanted has already moved.

`frontend/src/lib/services/unsaved-edits.ts` holds the question. The editor registers a predicate while its
text or its tray differs from the stored row's, and `messageEditIsDirty`
(`frontend/src/lib/utils/chat-entries.ts`) is the only home of that reading. A navigation that finds no
editor registered proceeds without asking. A discarded edit is not kept: the warning is the whole service,
and no draft store holds the text.

A reload or a closed tab is the one navigation the app does not run. It answers with the browser's own
prompt, so the catalog holds no copy for it. A Back has already happened before the app sees it, so the app
answers it instead of blocking it: a refusal writes the previous address back and keeps the chat, and an
acceptance applies the new address like any other navigation. `handleThreadSwitch`
(`frontend/src/lib/components/Chat/TaskChat.svelte`) asks about a thread switch instead, so a Back that moves
only the `thread` param is asked about once.

Tests: `frontend/src/lib/services/__tests__/unsaved-edits.unit.ts`,
`frontend/src/lib/components/__tests__/chat-message-edit-guard.unit.svelte.ts` and the `messageEditIsDirty`
cases of `frontend/src/lib/utils/__tests__/chat-entries.unit.ts`; `make test-frontend` runs all three. The
navigations themselves — the close button, the Escape that closes the view, a refused Back — are browser
behaviour: `frontend/tests/e2e/chat-edit-unsaved-guard.spec.ts` holds them, and
`make test-e2e SPECS=chat-edit-unsaved-guard` runs them.

## Execution State Sync

To ensure the UI correctly reflects whether a task is running, paused, or stopped, the app uses a hierarchy of truth:
1. **The Task Row**: The most trusted source of `execution_state`.
2. **The Board's Copy**: Used as a fallback.

`TaskChat` reads the task row at mount to decide if it should show a "running" indicator or a "paused" bar, regardless of what the board thinks.

- **A status is never the answer to "is it still running".** `taskIsInFlight`
  (`$lib/utils/task-utils.ts`) is, from the execution state and the turn's own markers. Its server-side
  mirror, `terminalTurnStates`, must keep agreeing with it: the two decide the same question from two
  stores, and a screen and a supervisor that disagree leave a card waiting on a turn nobody is running.

### A row reading the board's copy cannot be ordered against

`trustedExecutionState` decides from three values: the row as last read, the board's copy at that read, and the board's copy now. When the copy's value is what it was at the read, the reading wins. That is right for a board that never heard the task start, and wrong as a verdict: a turn that starts *and ends* between the read and the frame leaves the copy exactly where it was. A screen whose row read was slow then holds `running` over a finished task — "Agent is responding…" and a Stop button beside a header that says Idle, with nothing left to tell it, since the copy has stopped moving.

So the disagreement is what asks the server. `TaskChat` runs the reconciliation a returning tab runs whenever it holds the task in flight while the board's copy denies it. The answer either changes what the screen holds or changes nothing; a task genuinely running is asked once, not polled, because confirming it moves no dependency. That read also brings back a transcript whose rows went out before the screen subscribed.

`frontend/tests/e2e/missed-turn-end.spec.ts` holds a task row read's bytes until that turn has ended, then expects the Stop button to go. It is red when the hierarchy above is left to decide alone.

## Which reads are bounded, and which are not

`apiFetch` bounds nothing: a server that accepts a request and never answers leaves it waiting, and a write
must not be cut off — a clone, a merge on commit-and-done and a big diff outlast any client guess.
`fetch-failure.unit.ts → does not abort a request on its own clock` is what keeps that true.

The reads a screen *reconciles with* are the exception, and `apiFetchWithin` is the only place a client-side
deadline exists. `getBoard`, `getTask`, `getTaskSync` and `getTaskMessages` end at
`RECOVERY_READ_TIMEOUT_MS`, and a timeout is reported as no answer rather than as a cancellation, so the
caller takes the same path a `TypeError` takes — for these reads, the mirror, or "nothing moved".

The bound is not about slow servers. It is about what a pending promise cannot do. A refresh guard, a digest
cache and a reconciliation are each cleared *after* the `await`, so a read that neither answers nor fails
leaves them set. What follows is then short-circuited by the state that hung read left behind:
`boardRefreshPending` (`App.svelte`), `reconcileRun` (`TaskChat.svelte`), and the shared `inFlight` entry in
`services/task-sync.ts`. That entry outlives the view which hung, and answers for every screen that
reconciles the task. `bounded-read.unit.ts` and `task-sync.unit.ts` are what fail when a recovery read grows
a deadline-free path again.

Writes, projects, config and the progress streams stay open-ended: nothing hangs a flag behind them, and a
boot that cannot read is a loading screen on screen rather than a silent freeze.

## Offline Mode & Mirroring

### The Offline Mirror
The app maintains a local mirror of the board (`board:<projectId>`) in browser storage.
- **Usage**: When the socket is down, the app displays the mirrored board.
- **Freshness**: The "Data from {age}" banner indicates the age of the mirrored data. The mirror is written from frames as well as from fetches, so a card a frame moved is in its new column on a mirror reload.
- **Recovery**: Clicking "Connect" in the cache banner skips the WebSocket backoff and forces a `silentRefresh()`.
- **The offline screen answers from the mirror, under the loading screen.** Booting past the offer
  ("Offline Mode") reads projects, the board and the config out of IndexedDB, with **no request in front of
  them**. A request that neither answers nor fails would otherwise sit between the click and the board.
  `getCachedProjects()` and `getCachedConfig()` are those reads, and `loadAppData('mirror')` is the path that
  uses them. The mirror stream's own reconnect is what brings live data back. `sessionBoot.isLoadingAuth`
  goes back up for the read: the offline screen is on screen only while that flag is down, and the app shell
  under it holds neither project nor config.

### The Offline Queue
Writes performed while offline are stored in the `offline-queue`.
- **Projection**: Pending messages are derived from the queue and rendered as "pending" rows in the chat.
- **Lifecycle projection**: queued stop/resume/send/move actions carry `affectedTaskIds` and
  `ancestorTaskIds` when written. `applyQueuedActionsToBoard` projects those IDs in order; older entries walk
  the cached tree. Resume and send settle rows to idle/pending without selecting a child. A send to a live
  executor is forwarded, not projected as a resume. `pause-resume.unit.ts` and
  `queue-board-replay.unit.ts` cover nested branches, child resume, send and replay order.
- **Flushing**: The queue is flushed immediately upon reconnection.
- **A read the queue is about to change waits for it.** `waitForFlush()` guards `refreshBoard()`, `silentRefresh()` and the board read in `selectProject()`, which is how boot lands on a project. The replay's answer is the newer row, so a board fetched before that answer paints a value the server has already replaced. Nothing repairs the paint: the action has left the queue, so `applyQueuedActionsToBoard` does not re-derive it. `offline-send-queue.spec.ts` holds both halves of that ordering open to pin it.
- **Persistence**: Queue entries are stored locally; those containing secrets (e.g., API keys) are refused and never persisted.
- **Create-task files have a second store.** Binary files selected in the Create Task modal live as `File`
  values in IndexedDB `pending-create-files`, keyed by the optimistic task ID. The JSON offline queue carries
  only the create/finalization metadata, never those bytes. After creation, `finalizeCreateTask` initializes
  the worktree, uploads each file with a stable `upload_id`, appends the returned paths to the task prompt and
  opening user message, and starts only after that succeeds. The real task ID is written into both the pending
  record and the queued finalization when create succeeds, so a transient finalization failure can be replayed
  after a reload without addressing the optimistic ID. A refused finalization leaves the files for retry and
  does not start the turn. Board absence never removes this active work; only confirmed deletion cleanup
  does.
- **The pace after a failed send is a wait with an alarm.** `stopAtFirstTransientError` doubles
  `replayRetryDelayMs` and arms `replayWake` at `replayHeldUntil`. The attempt that alarm makes is made
  *by the queue itself*: the reason it would otherwise obey, `httpUnreachable`, is the one that failed send
  raised, and only an answered request clears it — and an idle tab answers nothing. The socket's own reason
  still holds, because that one is released by the socket reconnecting. `queue-replay-alarm.unit.ts` is red
  when the retry goes back to waiting for some other request.

### One window replays the queue, and one record holds it

`utils/queue-ownership.ts` decides which window sends and which only reads, because two senders send every
write twice. The newest window takes the replay; a closing owner hands it back.

- **The claim ends with the page, a freeze included.** `pagehide` hands the record back even when
  `event.persisted` says the page is only frozen: a frozen page sends nothing, may never be restored, and
  nothing times a claim out. Coming out of the cache is the newest-window move again — `pageshow` with
  `persisted` re-reads the record, takes the replay and attempts. A renderer that dies without firing
  `pagehide` still leaves its name on the record. No liveness probe closes that: answering one is a thing a
  busy main thread can fail to do, and stealing the claim from a live sender would send a delete twice. The
  surviving window recovers when it next loads. `queue-two-windows.unit.ts` holds both halves
  of the freeze.

### Signing out empties both halves
Signing out leaves this browser holding nothing, because the stores hold this user's messages, diffs, drafts and queued writes. `signOut()` (`frontend/src/lib/services/session-boot.svelte.ts`) runs `clearQueue()` **then** `clearAll()`, in that order: a queue left in memory is written back into the emptied database by the next enqueue.

## Slow Clients

The server does not time out slow clients. Instead:
- **Bounded Queues**: Each connection has a bounded `sendQueue`. If the client stops reading, the oldest frames are dropped.
- **Release**: Once the queue is full, the server closes the connection with `StatusTryAgainLater`.
- **Recovery**: The client detects the close and initiates the standard reconnection flow, which triggers a resync.

## Verification

`make test-frontend` runs the unit files below; `make test-e2e SPECS=ws-stale-reconnect` runs the specs.

- **E2E Tests**: `ws-stale-reconnect.spec.ts` (the banner, the wake-up refresh, and the board and chat holding what the server wrote while the window was away), `away-and-back.spec.ts`, `away-window-chat.spec.ts`, `return-transcript-order.spec.ts`, `sync-return-freshness.spec.ts`, `focus-return-review.spec.ts`, `offline-mode-cached-board.spec.ts`, `offline-send-queue.spec.ts`, `editor-external-change.spec.ts`, `chat-draft-persistence.spec.ts`, `chat-draft-attachments-stay-deleted.spec.ts` and
  `chat-edit-unsaved-guard.spec.ts`.
- **Unit Tests**: `connection-restored.unit.svelte.ts`, `reconnect-banner.unit.svelte.ts`,
  `task-events-delivery.unit.svelte.ts`, `stream-subscription.unit.ts`, `chat-history-merge.unit.ts`, `session-boot.unit.svelte.ts`, and for the editor buffer `editor-merge.unit.ts`, `editor-conflict.unit.ts`, `editor-draft-merge-on-open.unit.svelte.ts`, `editor-buffer-persistence.unit.svelte.ts`, `storage-editor-draft.unit.ts`, and for the chat draft `chat-draft.unit.ts`, and for an unsaved message edit
  `unsaved-edits.unit.ts` and `chat-message-edit-guard.unit.svelte.ts`.
- **Unit Tests for the recovery reads and the queue's own retry**: `bounded-read.unit.ts`,
  `task-sync.unit.ts` and `queue-replay-alarm.unit.ts`. The first two hold the deadline on the reads a screen
  reconciles with; the third sends a failed write again with nothing else happening in the tab.
- **Unit Tests for create-task files**: `storage-pending-create-files.unit.ts` holds blob-safe storage and ID
  aliases, `queue-finalize-create.unit.ts` holds create/finalize replay and transient retry, and
  `create-task-files.unit.ts` holds upload identity, prompt finalization and auto-start. The modal's online and
  offline action ordering is in `create-task-modal-files.unit.svelte.ts`.
- **Unit Tests for what an explorer remembers**: `storage-explorer-records.unit.ts`,
  `explorer-records.unit.ts` and `explorer-core.unit.svelte.ts`.
  `editor-pane-scroll-restore.unit.svelte.ts` and `editor-scroll-restore.unit.ts` hand a pane its saved offset
  after it was built, and are red when an open file comes back at the top because its tab was not the shown
  one. `make test-e2e SPECS=editor-tabs` runs
  `editor-tabs.spec.ts`, whose last two specs keep two task records and the project's apart across a switch,
  and take a finished task's files away on the move into Done — red when either half stops holding.
- **Backend Tests**: `app_stream_test.go`, `app_stream_subscribe_race_test.go`,
  `handler_message_window_test.go` (whose revalidation table covers the sync digest too).
