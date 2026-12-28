# Link-like Rows — Design Detail

Read this before modifying `App/Sidebar.svelte`, `Card.svelte`, `App/TopBar.svelte`,
`CardDetail/TaskHeader.svelte`, `ExplorerHeader.svelte`, `$lib/utils/app-link.ts`,
`$lib/services/url-router.svelte.ts`, or the click routing in `use-board-arrow-nav.ts` / `keyboard.ts`.
The general rules are in `AGENTS.md → Project Contracts`.

Sidebar project rows, task cards, both Explorer buttons and all four Terminal buttons are real links, so
the browser's own link actions work on them: right-click → *Open Link in New Tab/Window*, middle click,
*Copy Link Address*, status-bar URL. They use the same deep links the app writes (`?project=`,
`?project=&task=`, `&view=explorer`), in the order `write` in `$lib/services/url-router.svelte.ts` owns.
That module's `read()`, plus `loadAppData` and `restoreTaskFromUrl`, restore them; no backend route is
involved, because `/` is the only SPA document. The Terminal links are the one case where a tab shows
something other than what a click shows — see *Terminal buttons*.

**One module owns the address bar.** `write()` is the shell's only `history.pushState`/`replaceState`
call and `read()` its only reader of `location.search`; the screen a `view` names is its `applyView()`.
Two components push entries of their own: `Board.svelte` pushes a card's `task` before selecting it, and
`Chat/TaskChat.svelte` owns `thread`. So `write()` takes the params it preserves from the live address
bar, not from the state it last wrote.

## Project row

`App/Sidebar.svelte` renders `<a class="project-item" href="/?project=<id>" role="button"
tabindex="0">` — no nested interactive content, so the button→anchor swap is total. A plain click calls
`preventDefault()` and `onSelectProject`; **any modifier click is deliberately left uncancelled** so the
browser opens a tab or window. A cloning project gets **no href** (still focusable, still inert).
`role="button"` is kept, so Space is handled explicitly — a native anchor only activates on Enter.

## A project the app just made

Adding a project navigates to it, and to its board: `handleAddProject` and `handleCloneProject` in
`App.svelte` both reach `selectProject(p, push, { board: true })`, which names `project`, clears
`view`/`file`/`task`, and calls `applyView()` — the screen on screen belongs to the project the person
left. Switching between two projects the person has seen keeps that screen (the `view` `currentView()`
answers), so `board` is the caller's decision, not a rule inside `selectProject`.

**A created extension stops one screen further.** `handleOpenCreatedExtension` selects the project with
`board: true` and then writes the address naming its first task and awaits `restoreTaskFromUrl()`, so the
detail arrives over the board and Back returns to the board. The row shown is the board's, never the
create's response: a task the board does not hold is fetched for rather than rendered from memory.
`frontend/tests/e2e/create-extension-opens-task.spec.ts` fails when the screen stops being the task.

**A clone's row is selected before its project exists.** The placeholder id (`clone-pending-…`) is this
browser's own, so for a project whose `cloning` is set `selectProject` asks the server nothing: no board,
no cached mirror, no project subscription, no `lastProjectId` setting. When the clone answers, the real
project is selected with `push = false` — an address the server never served is a dead entry under the
back button.

**While a project is being added, its add-task slot belongs to the add.** `addInProgress`
(`src/lib/utils/board-pending.ts`) is the one reading that says so. It answers `null` for a row the server
has. For a `cloning` row it answers the bar's percentage, the lines the stream said, and — when the add
stopped — what git said. The newest line is the caption and the earlier ones sit above it, the submodule
outcomes among them. It reads the row the project list holds, never the selected object, which a clone's own
updates do not touch. `cloneBarPercent` decides when that number means anything: `git clone --progress`
counts objects received and prints its 100% before the deltas, the checkout and the submodules, so 0 and 100
draw an indeterminate bar instead. A stopped add keeps the number it reached. `Column` owns the suppression:
with `pending` set it renders the box in place of its `+ Create Task` button and in place of the header's
icon-only add; the create-task shortcut returns without opening the modal. A task created against
`clone-pending-…` would name a project the server has never seen. The sidebar's slim bar reads the same
`cloneBarPercent`, so one clone is never drawn two ways.

**A clone that fails keeps the screen.** The row stays selected, its bar stops where it was, and the box
holds the message with git's lines under it. Nothing there recovers the add: the person who typed the
address is the only one who can act on what git said. The box offers one action, Dismiss. It drops the row
(`discardPendingProject` in `App.svelte`), and a surviving project or the empty state takes the screen. The row is still not a link: it has no address to open. A click
on it re-selects it, which is how the message comes back after a look at another project. Its remove button
drops it too, and asks the server nothing. The add dialog is
not reopened over the message and the bottom toast is not used for this path: one place holds the reason.

Tests: `frontend/src/lib/utils/__tests__/board-pending.unit.ts` (what the reading answers) and
`frontend/src/lib/components/__tests__/column-pending-add.unit.svelte.ts` (that the slot changes hands and
comes back).

The add writes push, so Back returns to the project open at the click, on the screen it was showing.

## Task card: full-cover overlay, not a root anchor

The card root stays `<div class="card" role="button" tabindex="0" draggable>` and gets
`<a class="card-open-link" aria-hidden="true" tabindex="-1" draggable="false">`
(`position:absolute; inset:0; z-index:1`) as its last child.

A root anchor is not an option: a card's subtask outline rows are `Card`s themselves and every one holds
its own buttons, which would be anchor-in-anchor markup and would need `preventDefault()` in every
early-return branch to stop full-document navigations. `draggable="false"` keeps the **card** (not the URL)
as the HTML5 drag source, and `aria-hidden` keeps the card root as the only accessible name.

**Click routing:** the overlay's own handler always `stopPropagation()`, so the card root does not handle
one click twice, and it cancels navigation *except* when `isBrowserLinkClick()` says the browser owns it.
The card's multi-select toggle fires only for the bound modifier (`multi_select_click`, default platform
Ctrl/Cmd+Click); unbound modifier clicks reach the browser instead.

**Touch routing** (mobile, where the card is the only selector): a press that holds makes the first
selection, and once anything is selected a press on the card body toggles that card. A press whose finger
travels past `TOUCH_SCROLL_SLOP` is a scroll, and a scroll selects nothing. A touch keeps firing on the
element it landed on whatever is scrolling, so the travel is the only evidence the card gets; the flag
`handleTouchMove` sets is what `handleTouchEnd` reads. A `touchcancel` — the browser claiming the gesture —
is a scroll too, and drops the pending long-press with it. A swipe between columns otherwise flips whatever
card the finger happened to land on.

**Known limitation:** on a **queued** (offline-pending) card the lifted content covers most of the
overlay, so the link menu is only available over the card's padding.

## Explorer buttons

`App/TopBar.svelte` (`.explorer-btn`) and `CardDetail/TaskHeader.svelte` (the icon-only button, absent in
the floating view) are `<a class="icon-btn" role="button" tabindex="0" draggable="false">` carrying the
plain view link the button itself writes: `/?project=<id>&view=explorer` and
`/?project=<id>&task=<id>&view=task-explorer`. Deliberately the plain view only — no `review` /
`task-review` and no `file=` — so a tab opened from the button lands on the explorer, not on whatever file
happens to be on screen.

Neither button claims a modifier binding, so **every** modifier click is left uncancelled and no
`isBrowserLinkClick()` call is needed; a middle click is an `auxclick`, which no handler sees at all. The
two guards these buttons do need — leave a modifier click to the browser, and activate on Space because
`role="button"` gets no free one — are `handleLinkClick` / `handleLinkKeydown` in `keyboard.ts`, shared
with the Terminal links. `role="button"` keeps them announced as buttons
(`getByRole('button', { name: 'Open explorer' })` is used by two specs), and `draggable="false"` stops the
text inside the top-bar button from becoming a link drag payload.

## The explorer's held-branch row

The branch dropdown of `ExplorerHeader.svelte` lists what this checkout could switch to. A ref another
worktree holds is not such a choice — `git checkout` refuses it. Its row is a link instead, to the task that
holds the ref, and to that task's **file explorer**: the screen listing the worktree the branch stands in.
`taskExplorerHref` builds the address. `docs/api-contract.md → The branch listing names its holder` owns the
listing; this section owns the click.

The row is an `<a>`. A plain click hands the navigation to the owning screen: `ExplorerView`'s
`onOpenHeldBranch`, which `App.svelte` answers with `openTaskExplorerForTask`. A modifier click is left to
the browser, so the href is what a new tab reads.

**A write does not select a task.** `urlRouter.write` marks the address it wrote as already seen, so the
watcher that restores a task never fires for a navigation the app made itself. `openTaskExplorerForTask`
therefore awaits `restoreTaskFromUrl`, which is what puts the row on screen.
`frontend/tests/e2e/explorer-branch-switcher.spec.ts` fails when the press lands anywhere but that task's
explorer.

## What a close lands on

The × of an explorer writes the address of the screen behind it, then opens that screen. The close has to
make the app agree with the address it wrote: an explorer that arrived by address has the task detail
closed (`restoreTaskFromUrl`), and an address naming a task with no screen of its own *is* that detail.
`closeTaskExplorer` in `App.svelte` therefore writes `?project=&task=` with no `view` and sets
`uiStore.showCardDetail` from what `applyView()` answers.

- A **task explorer**'s × lands on that task's detail, including in a tab that opened on the explorer link.
- The **Review Changes** panel's × is the panel's own: it returns to the explorer it belongs to, and that
  explorer's × then follows the rule above.
- The **project explorer**'s × writes `?project=` with no `view`, which is the board, and restores the
  sidebar it auto-collapsed on a tablet.
- Both closes push, so the browser's Back returns to the explorer. Escape reaches the same close through
  `ExplorerCore.handleKeydown`.

## Terminal buttons

`App/TopBar.svelte`, `CardDetail/TaskHeader.svelte` (absent in the floating view, like the Explorer
button) and `ExplorerHeader.svelte` — the header both explorer screens share — carry the link
`$lib/utils/app-link.ts` builds: `/?project=<id>&view=terminal`, with `&task=<id>` where the button
belongs to a task. That file owns the param names, the href shape and `asksForTerminal`, because
`url-router.svelte.ts`'s `write` order and its `applyView` reader have to keep agreeing with it. The
anchor shape and click routing are the Explorer buttons' too.

**The link is a screen, the click is a panel.** A plain click still opens the panel over the current
screen (`uiStore.showTerminal`, which the URL never carries, so nothing goes stale when the panel closes).
Opening the link renders `view=terminal` — the terminal alone, with no sidebar, top bar, board or task
detail. `urlRouter.terminalOnly` is the router's; `restoreTaskFromUrl` and `handlePopState` restore it
through `applyView()`. `selectProject` must name `terminal` in the `view` it writes back, which is what
`currentView()` answers: that call *is* the launch rewrite, and a `view` it does not name is stripped from
the URL before the board arrives.

That screen renders `TerminalPanel` with `standalone`: permanent fullscreen, minus the chrome that only
makes sense for a panel over the board — the dimming overlay, the height handle, the close button, the
fullscreen toggle, the focus trap, the saved height, and the shortcut that closes the panel.
Nothing on the screen can open a second terminal or a task, so `boardShortcutsEnabled()` and
`terminalShortcutEnabled()` are both false there, and the document title is `app.title.terminal`.

Beside the port chip the header names the **container's writable mounts**. They come from the project
row's `sandbox_mounts`, not from the running container, and only the rows a container gets read-write:
a row that never chose a mode is writable, which is what `mountMode` in `backend/sandbox/sandbox.go`
does for a custom mount. A granted agent folder, the worktree bind and any `ro` row stay off the chip,
because it answers one question — which of my folders can this shell write. Nothing shows for a project
that is not sandboxed, whose shell is a host shell with no mounts. It prints **every one of them that
fits**, and counts the rest; a path is drawn whole or counted, never clipped. The widths come from a
hidden copy of the chip, so the stylesheet keeps the arithmetic. The filter and the fitting are pure in
`$lib/utils/terminal-mounts.ts`, where
`frontend/src/lib/utils/__tests__/terminal-mounts.unit.ts` holds them; the room itself is measured by
`frontend/tests/e2e/terminal-mount-chip.spec.ts`, because jsdom gives every element a width of zero.

The screen renders nothing until its target exists, because `TerminalPanel` chooses task vs project from
`appStore.selectedTask` at mount. It waits for the project, and for the URL's task when the URL names one.
It then creates the worktree with `initTask` — what `openTerminal()` does before it opens the panel — and
shows the loading screen meanwhile, or the failure sentence when the worktree cannot be created.

## Explorer file rows

A row in either explorer's file list can open its own window two ways: **Open in new window** in the file
menu, and a middle `mousedown` on the row (`button === 1`, cancelled so the browser's own autoscroll stays
out). `openInNewWindow` in `FileBrowserView.svelte` is the one function both gestures reach, and
`mousedown` is the event that carries the user activation a popup needs.

**The rows are `<button>`s, and that is deliberate.** The file list owns right-click: it calls
`preventDefault()` and draws its own menu, so the browser's link menu is unreachable on a row whatever the
markup. An anchor's remaining offer is a middle click that opens a *tab*, and a window is what this row
promises, so the handler cancels that default too. Keeping the row a button also keeps its
`role="treeitem"` semantics and its long-press multi-select untouched.

**The link is one the app already writes.** `explorerPathHref` in `$lib/utils/app-link.ts` builds
`?project=&[task=&]view=explorer|task-explorer&file=<path>`; the `isDir` argument marks a folder by ending
the value in `/`, and `parseExplorerFile` is the reader that tells the two apart. A folder link seeds the
listing and opens no tab. A file link opens the tab, and the new window merges it into the tabs IndexedDB
restores: both windows hold the same store, so a file link always arrives against a stored list.

**Both explorer screens take `initialFile`,** and each clamps it twice: `explorerPathRoots` with
`fileWithinRoots` decide which roots a `file=` may sit under (the checkout, the URL task's worktree, and
each container mount), and `ExplorerCore.isPathSafe` clamps again where the path is opened. The roots
question has one home: `explorerRootsFor` in `App.svelte`. `handlePopState` calls it, and
`urlRouter.declareFileRoots` holds it for every write, so an address never names a file its own project or
task cannot show. A switch of subject therefore drops the file the old subject held, and the explorer that
lands writes the one it restored. The `..` row is refused by both entrances through `rowIsSelectable`.

## The folder being browsed

The folder an explorer's listing shows is the address bar's, in the directory form a folder link already
uses: `…&view=explorer&file=<dir>/`. `navigateFolder` in `$lib/services/url-router.svelte.ts` writes it, and
`closeFile` there leaves the address naming the folder of the file that just closed — closing a tab is not a
move out of the folder.

**Every folder move the person makes is a Back entry**, so the browser's Back walks the trail one folder per
press and Forward walks it back. `FileBrowserView.svelte` holds no copy of the folder: it lists what
`initialPath` names and follows that prop when it moves, so Back, Forward and a folder link arriving in this
tab all come in through one door. It reports a move only when the person made it — a row, a crumb, a created
folder, a committed path field — and never for a reload of the folder it already shows. `ExplorerView.svelte`
and `TaskExplorerView.svelte` answer that report with `navigateFolder` and hold nothing of their own.

- The root writes no `file` at all, so an explorer nobody navigated keeps the address it arrived with, and
  Back from the first folder leaves the explorer instead of climbing out of the project.
- A file open is a Back entry in both screens, so Back returns to the folder the row was clicked in. Opening
  a file elsewhere therefore reveals that file's folder in the listing, which is what a Find-in-Files hit or
  a definition jump now does.
- The path field's text is the person's draft until Enter or blur commits it, which is what keeps a keystroke
  off the trail. `resolveWithinRoot` reads a committed edit as absolute when it starts with `/` and as under
  the root otherwise, and `..` cannot climb above the root.

## Tests

- `components/__tests__/link-rows.unit.svelte.ts` — hrefs, click/modifier routing, Space, cloning, and
  overlay attributes.
- `components/__tests__/card-touch-toggle.unit.svelte.ts` — the press that travels selects nothing, the press
  that stays toggles, and a cancelled gesture leaves no long-press armed.
- `components/__tests__/explorer-buttons-are-links.unit.svelte.ts` — both Explorer buttons.
- `components/__tests__/terminal-buttons-are-links.unit.svelte.ts` — the three terminal links and the link
  each explorer hands its header.
- `components/__tests__/file-browser-context-menu.unit.svelte.ts` — the file rows' window item, the URL it
  carries, and the middle-button gesture.
- `services/__tests__/url-router.unit.svelte.ts` — the address bar ↔ router state mapping: the param
  order, what an omitted param means, which navigation is a Back entry, the `file=` a destination
  cannot show, and the folder `navigateFolder` and `closeFile` leave in the address bar.
- `utils/__tests__/app-link.unit.ts` — the hrefs, the reader, the `file=` a folder is written as, and the
  file param's roots.
- `utils/__tests__/keyboard.unit.ts` — click bindings.
- `link-like-rows.spec.ts` (e2e) — middle click opens a real tab, left click navigates no document, the
  drag source is the card not the link, a second tab lands on the linked project/task/explorer, and a
  terminal tab holds a terminal and nothing else.
- `preferences-keyboard.spec.ts` (e2e, isolated) — rebinding frees Ctrl+Click.
- `task-explorer-close.spec.ts` (e2e) — a task explorer's × lands on that task's detail whichever way the
  explorer arrived, the Review Changes × keeps its explorer, and Back returns to the explorer the close
  left.
- `explorer-branch-switcher.spec.ts` (e2e, isolated) — the held branch row reaches the task's explorer, and
  lists the file only that branch carries.
- `components/__tests__/file-browser-folder-url.unit.svelte.ts` — the listing follows the folder the address
  bar names, a folder click reports one move, and the path field reaches the folder that was typed.
- `explorer-folder-back.spec.ts` (e2e, isolated) — Back walks the folder trail in both explorers, Forward
  re-enters it, and the Review Changes round trip comes back to the same folder.

## Markup and stacking contract

- **Selectors**: project rows use `.project-item`; task cards use `.card` and `.card-open-link`; explorer
  and terminal buttons use `.icon-btn`. Keep them tag-agnostic (`.project-item`, not
  `button.project-item`).
- **Stacking** (`Card.svelte`): `.card-title` is deliberately not lifted, so the overlay still covers the
  title; instead `.card-actions`, `.subtask-progress-bar` and `.subtask-list` carry the content rank
  (`var(--z-content)`), and `.card.queued > *` is scoped `> :not(.card-open-link)`. A root anchor is
  impossible for the reason in *Task card* above, and `docs/subtask-outline.md → How it is held` owns the
  row markup that forces it.
- **Never** replace these rows with `<button>`/`<div>` plus a faked context menu — the link menu is
  DOM-level and cannot be synthesized.

## Checking this

`cd frontend && npm test` covers the row and card markup in `link-rows.unit.svelte.ts`, and
`make test-e2e SPECS=task-explorer-close` covers the screen each close lands on.
