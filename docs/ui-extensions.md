# UI Extensions — Serving, CSP and the Channel Handshake

Read this before touching `backend/server/routes.go` (the `/extensions` tree),
`frontend/public/host-client.js`, `frontend/src/lib/services/extension-manager.svelte.ts`,
`ui-injector.svelte.ts` or `frontend/src/lib/extensions/modal.ts`. The general rules live in `AGENTS.md → Security`.

## Module Shape

UI extensions are **plain JavaScript modules, not Svelte components**. They must not import Svelte
from the host workspace to avoid runtime mismatches (`effect_orphan`). A module must default-export
`init({ component, config, ...scopeContext })` and return a cleanup `() => void`. Use standard
DOM APIs and `createElement('style')` for UI.

## Serving and Listing

An extension's own `index.html` is served by the Go static handler under `/extensions/...`. This tree uses
`noListingFS` (`backend/server/routes.go`), so `/extensions/` and `/extensions/<author>/` always 404
to prevent unauthenticated directory listing. Only directories containing an `index.html` are opened.
`manifest.json` defines metadata, `ui.injection_points`, optional `config_schema`, and `priority`
(lower numbers load first).

The embedded SPA uses the same wrapper, so `GET /assets/` 404s to prevent listing all build chunks.
Individual chunks are still fetchable without a session if their name is known (`isPublicPath`).

**CSP:** `/extensions/...` uses `CORSMiddleware`, so `script-src 'self' 'nonce-…'` applies.
**Inline `<script>` in an extension's HTML is blocked**; load code via external files
(`<script src="app.js">`). Inline `<style>` is allowed (`style-src 'unsafe-inline'`).

**Isolation:** Extensions are sandboxed both by the iframe and by their own response headers.
Because the `/extensions/` tree is public and on the same origin, an extension could be reached
outside a host-mounted frame (e.g., via a direct link). To prevent this, `CORSMiddleware` appends
`sandbox allow-scripts` to the CSP of every `/extensions/` response. This gives the document an
opaque origin: it cannot access `localStorage` or `GET /api/auth/session`. `/api/preview/...` carries
the same directive under its two scripts postures; under the default no-script posture it carries a
tokenless `sandbox` instead, which refuses scripts even in a frame whose own attribute asked for
`allow-scripts` (`docs/preview.md → Postures`). The two trees state the rule twice because two
handlers serve them. Verified by `TestIsolationHeaders` (the header is sent) and
`extension-frame-channel.spec.ts` (what the browser does with it).

**The entry point is the extension's directory URL.** The host requests the directory rather than
`index.html` to avoid 301 redirects that would bypass the per-mount `?extch=` cache-busting token.
Match mounted frames by **directory** path, never by `index.html`.

**The frame mounts when there is something to render, not before.** A `fileEditor` frame is armed only
after `GET /api/fs/read` succeeds. A file that does not exist, is too large or is not text has nothing
for `editor.getContent` to return, and booting a frame for it would arm capabilities against a file that
has no content. A `binaryPreview` frame is built when that preview opens, so a byte-capable channel
exists only while someone is looking at the file. Both mountings honour `ui.file_suffixes`: an extension
that declared suffixes is mounted only for a file whose suffix it declared, so an install with no viewer
for a format builds no frame, grants no capability and reaches no byte route for it. A mount naming no
file (a card, a sidebar) is not a file mount and is never refused that way.

**Cross-Origin-Resource-Policy:** The mounted frame is `sandbox="allow-scripts"` without
`allow-same-origin`, so it has an opaque origin. CORP `same-origin` would block it from fetching
the bridge (`/host-client.js`). Therefore, `isOpaqueOriginAsset` (`backend/server/middleware.go`)
exempts `/extensions/`, `/api/preview/`, and `/host-client.js`. This is safe because these assets
are public and contain no user data. The host only answers requests that echo the per-mount
`?extch=` token.

## Channel Handshake

The host mints a per-mount token, passes it as `?extch=` in the iframe URL, and arms the channel only
when the document echoes it back via `exthello`. This is necessary because `ev.origin === 'null'`
only identifies the frame, not the specific document the host intended to mount.

- Nothing is posted to the frame before arming (except `exthello-request`). `call` requests from
  un-armed frames are ignored silently.
- On subsequent `load` events, the channel is **disarmed** and a new hello is requested. This allows
  legitimate reloads to re-handshake without tearing down the iframe.
- **Nested** iframe loads (e.g., in a preview) do not count toward this limit, as they belong to
  a different browsing context.
- `frontend/public/host-client.js` handles the `extch` token and answers `exthello` on every load.

Regression-tested by `frontend/tests/e2e/extension-frame-channel.spec.ts`.

## Grants, Calls and Pushed Events

`computeGrants` (`$lib/extensions/capabilities.ts`) allows a permission only if it is in the catalog,
and the channel dispatches a `call` only for a granted one. Pushed events are filtered by the same
list: `forward` drops an event whose capability is not granted, warning once per capability per mount.
This matters for the two events the host pushes itself from `FileEditor` (`editor.contentChange`,
`editor.jumpToLine`) rather than through an `onGrant` — `editor.contentChange` carries the whole file.

The channel (`$lib/extensions/channel.ts`) also grants pairs no manifest declares: `theme.update`
alongside the always-granted `theme.get`, `editor.removeFooterButton` + `editor.footerButtonClick` with
`editor.addFooterButton`, and `board.removeColumnButton` + `board.columnButtonClick` with
`board.addColumnButton`. `frontend/src/lib/extensions/__tests__/capability-consent.unit.ts` is
what fails when a new capability is neither described in `permissionDescriptions()` / classified in
`DANGEROUS_PERMISSIONS` (the two lists the install dialog reads) nor listed in the test's own
`HOST_INTERNAL_CAPABILITIES`, so a capability has to be classified before it can be granted quietly.

## Host-Rendered Controls and the Save Dialog

Extension UI arrives in one of two shapes. A **frame** is content: the host mounts the extension's own
document into an anchor element. A **control** is host DOM the extension asks for by name, and it answers
back through the same channel.

A board column header is one flex row of small icon buttons. A sandboxed frame inherits no stylesheet and
is height-0 until `ui.setSize`, so a button there is host-rendered and never a frame. `Column.svelte`
styles it with a `:global(.ext-column-btn)` rule, the way `EditorFooter.svelte` styles `.ext-footer-btn`.

**The board mount.** `Board.svelte` mounts `projectBoard` frames into a 0×0 anchor inside `.board` and
tears them down with the board. A board extension draws nothing in the board, so the anchor has one job:
it gives the frame a home inside `.board`, which is how a capability finds the board it was mounted in. A
point with no anchor mounts no frame — `renderSlot()` warns and returns — so declaring one grants nothing.

**`board.addColumnButton`** puts a button in the header of the column its argument names. The name is
checked against `$lib/constants/columns.ts`, the one table the board, the task view's section headers and
the bulk-move menu all read. An unknown column is refused, as `types.ParseStatus` refuses a column the
server cannot show. A button is keyed by extension, column and id. Re-declaring an id renames the button
in place, so a rename cannot reshuffle the row.

**The row belongs to the column first.** A per-extension cap and a cap across every extension
(`handlers/board.ts`) hold the row, and `.header-right` wraps rather than clipping. Each accessible name
reads `<label> (<extension name>)`, because two extensions' buttons in one row are otherwise identical.
The column carries `.is-empty` while it holds no task, and an extension's button hides under it — the
condition `.clear-btn` already follows.

**A press carries what the column holds.** The board publishes each column's task summaries keyed by the
frame's anchor, and the press posts `{ id, columnId, tasks, total }` under a row bound and a title bound.
`total` is the column's real count, so a bounded payload is never read as the whole column.

**`dialog.save` is the only way an extension's bytes reach the machine.** It opens the `ui.modal` shell
with an attachment, and the host page performs the download when — and only when — the person presses the
button. The answer to the call says whether they did, and the dialog counts against `MAX_OPEN_MODALS`.

**The attachment is text or bytes, never both.** `text` is written as UTF-8; `bytes` is written as posted,
and is only ever an `ArrayBuffer` or a view onto one — the byte shapes structured clone carries, over
memory the host owns outright. A plain array is refused, because it coerces `256` down to `0`; a `Blob` is
refused because reading it puts an await between the bound and the dialog. The two
bodies are not interchangeable: over half of a gzip stream is above `0x80`, which the encoding step
carrying text rewrites rather than carries, and an uncompressed tar reaches the disk intact only by the
luck of its octal-ASCII headers. `MAX_DIALOG_FILE_BYTES` bounds either body, measured before the dialog
opens and before any blob exists. A call naming both bodies or neither is refused, not resolved by picking
one, and `extHost.dialog.save` (`frontend/public/host-client.js`) forwards whichever it was given, so the
host settles it alone.

**No frame is given `allow-downloads`.** The session cookie is `HttpOnly` and SameSite=Lax
(`backend/server/auth_handler.go`), and a download started inside a frame is not a top-level navigation,
so the attribute would leak no session — `backend/server/middleware.go` states why the frame is
cross-site. What it would buy is a file named by the extension, of a type it chooses, with no press in
front of it. A preview frame's sandbox does vary with its capability, because there the grant names the
thing it may reach (`docs/preview.md` → Postures); a save has no such bound to name.

**`chat.getRows`** reads one task's conversation. The messages route answers 25 of a conversation's
answers at a time (`store.MessageWindowMax`), so the read is a walk, and one call of it is bounded —
`MAX_CHAT_ROWS` rows and `MAX_CHAT_BYTES` of them (`handlers/chat.ts`). The task is never a free argument.
It is the task the mount names, or one the host handed that frame when a button it owns was pressed — the
posture `BinaryPreviewModal.svelte` holds for a file.

A call that names no page gets the whole conversation, and is refused past either ceiling: an answer that
presents itself as everything may not be short. A call that names `maxRows` or `before` gets one bounded
page as `{ rows, hasMore, before }`, and asks again at that cursor until `hasMore` is false. The bound is
on one call, never on the conversation: a bound that stops a caller short and hands it no cursor makes the
unreadable half of a transcript the half the person was shown.

- `before` is always a cursor the messages route issued (`X-Messages-Before`), never one the host minted.
  A row's `rowid` never reaches this side, so a stop lands on a window boundary, and a first window
  heavier than the page has room for is read again at the same cursor and fewer answers.
- One answer heavier than either ceiling is handed over rather than made unreachable, and ends the page.
- `maxRows` above `MAX_CHAT_ROWS` is the ceiling. A page cannot be wider than a call may be.
- The rows of one page are in the order they were written. Pages arrive newest-chunk-first, because the
  route's cursor walks backwards, so reading order is the pages concatenated in reverse arrival order.
- Only the newest window is mirrored in the offline cache, so a page below the first that answers from
  there is refused rather than spliced under the rows already handed.

`extHost.chat.getRows(taskId, opts)` (`frontend/public/host-client.js`) forwards the paging arguments only
when given, so an extension written against the whole-conversation answer keeps getting one.

**A dialog the extension keeps.** `ui.modal` given an `id` is addressable. `ui.modalUpdate` rewrites its
title, its body and its button labels while the extension's own work is still running, and
`ui.modalClose` takes it away. The three partners ride on `ui.modal` (`frontend/src/lib/extensions/channel.ts`):
a dialog you opened is yours to repaint, to remove, and to hear the press of, so one manifest line buys the
whole surface and the install card says nothing more. The open call still resolves when the dialog closes,
so a run that must go on working does not await it — it listens for `ui.modalButtonClick`, which carries the
`id` of the button the person pressed, or `null` when they dismissed the dialog. The header's ×, Escape,
the backdrop and a close the extension asked for all report `null`; a close the extension asked for
reports nothing, because it already knows.

The dialog is `document.body`'s, so the 0×0 board anchor clips nothing (`Board.svelte`), which is the mount
that most needs to be seen. What the person reads as the readout is text the extension composes in the
body: there is no bar, no gauge and no ARIA progressbar argument, because a capability named after one
thing is a capability only one thing can use.

**A repaint writes text, never structure.** `updateExtensionModal` assigns `textContent` into nodes the
dialog already has, so focus and scroll position survive and the sanitizer is never reached
(`docs/markup-sanitizing.md`). The button set is fixed at open, so a patch naming a button the dialog does
not have is refused rather than quietly dropped. Every bound is refused, never truncated: the message, the
title, the label and the id each have one in `modal.ts`, and the footer holds `MAX_MODAL_BUTTONS` at most.
The repaint rate is not bounded here: every update is an ordinary capability call, inside the channel's
per-mount budget.

**An addressable dialog names its own buttons and carries no attachment.** The save's bytes are fixed at
open, so the button the person presses is the button they agreed to; a dialog that repaints could change
what a button is called under that press. `dialog.save` is unaffected, and the shell refuses the
combination. `ui.modalUpdate` on an id that is not open is refused by name, which is how a run learns the
person already dismissed it, and `ui.modalClose` on such an id is a no-op so a run that lost that race still
ends cleanly.

**The header is the host's chrome, and every dialog has one.** `showExtensionModal` writes the header row
with or without a title, and puts the app's own close button in it. The button is the `.close-btn` of
`frontend/src/lib/styles/shared.css`, the mark of `frontend/src/lib/assets/icons/close.svg`, and the
`app.close` catalog name. It takes the dismissal path — resolves false, reports `null`, writes no save —
because a dialog the person cannot dismiss with a pointer is a lock. The extension's own buttons sit in
`[data-ext-modal-footer]`, which is how a test tells the two sets apart.

**Who is speaking is the host's copy.** The "Shown by ⟨name⟩" line and each button's accessible name are
written from the extension's name when the dialog opens, the way a column button carries its owner. No
argument of an update reaches either, so a repaint cannot make one extension's dialog read as another's, or
as the app's. One extension holds `MAX_LIVE_DIALOGS_PER_EXTENSION` of them at a mount, and every one counts
against `MAX_OPEN_MODALS`: a surface that stays open is a surface the person must be able to dismiss, and
the count is what stops a loop of long runs locking the UI.

**A dialog never outlives the frame that can answer its buttons.** `channel.destroy()` calls
`closeExtensionModals`, the rule `cleanupColumnButtons` already holds for a button in a column header. The
dialog is host DOM, so the run ends with the frame and the readout goes with it.

Tests: `frontend/src/lib/extensions/__tests__/board-column-buttons.unit.ts`,
`frontend/src/lib/extensions/__tests__/dialog.unit.ts`,
`frontend/src/lib/extensions/__tests__/live-dialog.unit.ts`,
`frontend/src/lib/extensions/__tests__/modal.unit.ts`,
`frontend/src/lib/extensions/__tests__/chat-rows.unit.ts`,
`frontend/src/lib/components/__tests__/column-extension-button-row.unit.svelte.ts` and
`frontend/src/lib/services/__tests__/ui-injector-channels.unit.svelte.ts`. `make test-frontend-diff` is
the command that fails when one of these rules stops being true.

## Bytes Across the Channel

**Bytes cross the channel outside the JSON, in both directions.** Out of the host: `post()` round-trips
through JSON to strip Svelte `$state` proxies, and a `Blob` run through it arrives as `{}` — the extension
would render an empty file and be told nothing went wrong. A capability whose handler returns a `Blob`
(`fs.getBytes`) is answered on its own frame, `{ type: 'bytes', id, byteLength, blob }`, which
`frontend/public/host-client.js` resolves the way it resolves a `response`; structured clone carries it by
reference, so nothing encodes the file. Arming, the grant check and the sliding-window budget gate that
path as they gate every other post. Which file is answered is the mount's decision: the frame chooses only
`working` or `base`. Into the host: a `call`'s args arrive by structured clone, so the `Uint8Array` a frame
posts to `dialog.save` is the array its handler receives, and normalizing inbound args through `JSON` would
leave an object keyed by index in its place.
`frontend/src/lib/extensions/__tests__/bytes.unit.ts` is what fails when either direction is routed back
through the stringify, and `frontend/src/lib/extensions/__tests__/dialog.unit.ts` when the posted bytes stop
being the bytes written.

## Install Model

Extensions are git-pinned (`author`/`repo`/`commit`/`subdir`). The server clones the repo, checks
out the specific commit, and materializes the subdirectory into `./extensions/<author>/<name>`.
Install via Settings → Extensions → "Install from Registry".

**Source and Registry:** Source lives in `../MIKE-extensions/<type>/<name>/`. The `registry.json`
is **generated** via `python3 scripts/gen-registry.py` after any commit.

**Atomic Install:** An install only succeeds if the image is built successfully. The image is built
in a temporary context before the record is written. If the build fails, the checkout is deleted.
A directory without a corresponding record is treated as installable via `GET /api/extensions/local`.

**Repair:** Missing installations are re-materialized at startup. If `manifest.json` is missing or
unreadable, the server re-checks out the pinned commit (`backend/extensions/repair.go`). Local
installs (no `repo`/`commit`) are not re-fetched.

**Isolation:** Bundle all runtime libraries (e.g., ESM npm packages) **inside the extension folder**.
The core `frontend/` workspace must not depend on an extension's runtime.

**Tests:** Extension tests live in the extension's own `tests/` directory and use Playwright from
the frontend workspace. Shared logic should be in a plain script loaded by both the extension
and its tests.
