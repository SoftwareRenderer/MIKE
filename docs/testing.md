# Testing Conventions & Mock LLM

Read this when writing or debugging e2e or unit tests. `AGENTS.md → Testing` keeps the commands and the short rules; this file holds the environment, the conventions, the mock-LLM fixtures and the tests that fail only under load.

## What each lane proves

Three runners, three sizes, re-measured by their own commands: `go test -list '.+'` over the Go scope, the
bun summary from `npm test`, and `npx playwright test --list`.

- **Go** — 2,753 test functions in 477 `*_test.go` files: the server, the store, git, the sandbox argument
  list, and every decision the browser cannot stage.
- **bun test** — 5,123 cases in 406 `*.unit.*` files: component state, the api layer's requests, and the
  pure decisions the app makes.
- **Playwright** — 360 tests in 83 specs: only what needs a browser or the real backend — a real route, a
  real gesture, real git.

### One rule, one lane

The cheapest runner that can stage the condition owns it. A payload rule belongs in the unit lane, a server's answer
belongs in the handler's Go test, and a browser-only fact stays a spec. A copy in a costlier lane cannot
fail, so it is deleted rather than kept as insurance.

A deletion that moves a rule leaves the surviving test's name behind, and each of these is asserted in one
place:

- A bearer token's scope, its refusal outside the scope, and the immediacy of a revocation:
  `backend/server/token_auth_test.go`. No spec sends an `Authorization` header.
- The multi-select confirmations, each naming the count and the selected titles:
  `multi-select-bar.unit.svelte.ts` for Start, `bulk-task-actions.unit.svelte.ts` for Delete.
- The Sandbox Configuration dialog's sections, its draft rules and its Save request:
  `sandbox-config-{draft,payload,ports,pair-rows}.unit.svelte.ts` and
  `frontend/src/lib/api/__tests__/projects.unit.ts`. What the saved row means to a container is
  `backend/sandbox/containerenv_test.go`.
- An archive's format being decided by its bytes: `backend/archive`'s
  `TestCompressedFileThatHoldsNoTarIsRefused`; the viewer's refusal note by `archive-listing.unit.svelte.ts`.
- The language offer's decision: `locale-offer.unit.svelte.ts`.
  `i18n-first-run-offer.spec.ts` keeps only the offer that reaches the screen.
- The dependency-directory grant's refusal: `backend/extensions`'s
  `TestHandleSetDependencyCache_RejectsWhatIsNotAGrant`, and the dialog keeping that sentence on the field in
  `frontend/src/lib/components/ConfigModal/__tests__/extensions-dependency-cache.unit.svelte.ts`.
- The card's merge-conflict badge: `card-streaming-badge.unit.svelte.ts`, which is the one place the flag is
  staged. What the merge itself decides is `backend/exec/sync_merge_test.go`.

### The shapes the suite refuses, re-measured

A spec's `readFileSync` reads a file the spec wrote, never a component's source. No spec contains
`test.skip(`, `test.fixme(`, `test.fail(` or an `isVisible({ timeout })` read used as a wait; the one
`test.skip` is inside `requireSandbox()`. Every `[role="dialog"]` locator — 24 sites — carries a content
filter.

## E2E conventions
- Use descriptive filenames in `frontend/tests/e2e/` and shared helpers in `helpers.ts`.
- Use `test.describe.serial()` for tests sharing state, and unique identifiers (`Date.now()`) to prevent interference. Wait for selectors instead of using arbitrary delays (except for drag-and-drop, which is slow in headless mode).
- **Mock LLM is the default**: tests use pre-recorded fixtures, not the real endpoint. Handle slow or unavailable LLM responses gracefully.
- **The lane's chat is unfolded.** `global-setup` stores `focus_on_messages: false` on both lane servers, because
  the specs here read tool cards and the pending band of a call still running, which "Focus on messages" hides
  behind one counted line (`docs/api-contract.md → A folded turn is one line`). The folded chat stays the
  fold's own tests: the unit-lane fold suites and `focus-messages-scroll.spec.ts`, which stores the preference back
  on. `collapse_reasoning` is left at its default (on), so a spec that wants the streamed text stores `false`
  and waits for the read-back — the way `collapsed-reasoning.spec.ts` already drives it.
- LSP specs must not depend on a language server being installed. `editor-hover-definition.spec.ts` fakes the `/api/lsp` socket and answers `/api/extensions` internally, requiring no installation.
- Do not gate a spec on an installed extension. The suite replaces the extension list and `global-setup` wipes the database, so such a gate answers "skip" and the spec is silently never run.
- The gopls-gated e2e spec and the two `tsserver`-gated Go specs were removed; the remaining gap is documented. `lsp-integration.spec.ts` required `gopls` on the host and as an extension, leading to frequent skips on clean machines. One test skipped itself when no completion list appeared, meaning it couldn't fail even with gopls present. Multi-project connection is unit-tested in `$lib/utils/__tests__/lsp-connection-manager.unit.ts` (routing) and `backend/lsp` (transport). The editor's completion list currently lacks an automated check, and nothing drives a real language server end to end.
- **Config-modifying tests** (e.g., settings, models, shortcuts) must run in the `isolated` project. Add the spec name to `ISOLATED_SPECS` in `frontend/playwright.config.ts`.
- **The harness serves `frontend/dist` from disk** using a development build (`go run .`). `global-setup` does not rebuild it. E2E runs test the last `npm run build`, not the current `src/`. Unbuilt frontend changes will not be reflected in test results. Build before running tests. To verify a fix, revert the change, rebuild, and ensure the test fails before accepting the green result. The only case that doesn't register as a test failure is when `frontend/dist` is missing `index.html`. In this case, the server fails to boot, and specs see `ECONNREFUSED` on port 3000.
- Do not write tests that grep a component's source code. `readFileSync('../Foo.svelte')` followed by `expect(source).toContain('…')` doesn't catch real bugs, breaks on renames, and duplicates `npm run check`. Assert on rendered output or behavior instead. One-off debug probes were removed; follow the recipe below instead.
- **Prefer `isolatedProject()`** for tests touching the board, task state, or per-project config. Call it at the top level, then use `gotoProject(page)` and `getProjectId(page)`. This provides each worker with its own project (a fixture repo copy and two seed tasks). Project isolation is per-worker, not per-file, because `fullyParallel` distributes tests across workers. Do not use `isolatedProject()` for tests asserting on the global view (e.g., sidebar project list, add-project flow).
- Specs that start tasks or send chat messages must own their own project. The executor queues turns per project; using a shared project causes answers to queue behind other workers' tasks. This results in `.btn-send` remaining invisible in the losing spec. Using isolated projects prevents this and ensures each task has its own worktree.
- The `sandbox_enabled` flag is not for temporary use. The explorer uses this flag to decide between `mountPath` and `projectPath`. Enabling sandboxing on a shared project can cause concurrent specs to fail with `path outside allowed project directory` errors from `/api/fs`.
- Assert the directory, not just that a list exists. `/api/fs` resolves the project *from the path*. An explorer holding a stale folder therefore asks for a path outside the current project and gets 400 `path outside allowed project directory` — the panel then shows an error and never retries. `ExplorerView` reseeds its folder when `projectPath` changes; a spec that clicks into the tree should pin the directory it means (`.file-browser-path-input` value) before clicking.
- Never `.project-item` + `.first()` once per-worker projects exist — that is somebody else's project. Use `selectProject(page, projectId)`. The same trap in a path: a worktree is named by project **and** task (`getWorktreePath(projectId, taskId)`); a helper that returned "the first entry in the worktrees dir" found another worker's task, so it is gone.
- A spec that stages or commits in a PROJECT directory must own that project (`isolatedProject()`). `git add`/`git commit`/`git reset` in the shared `/tmp/kanban-test-repo` races with the other specs' index writes, and it showed up as *unrelated* specs losing their `.file-browser-list` — the explorer's listing is a live `git status` and it does not retry after an error. Worktree git (`gitWithRetry`, `writeFileInWorktree`) is already per-task and needs nothing.
- **A branch picker's choices come from the api layer, never from the route's names.** The route answers
  shortened refs, and only the side that ran git can tell a remote-tracking `origin/main` from a local
  `feature/main` (`docs/api-contract.md → The branch listing names its holder`). The explorer once had a filter
  of its own (`!b.includes('/')`), and it dropped every namespaced local branch. That left row assertions
  running against `master` alone, where they cannot fail. `explorer-header-overflow` now measures its long ref
  through `PROJECT_BRANCH`, a slashed name, so any such filtering is the red it reports.
- **A rule about what a payload means belongs in the unit lane, not in a spec.** Staging a payload in the e2e lane
  takes either a route stub, which asserts against your own fixture rather than the server, or a database row.
  And the lane cannot stage one against a developer's own server. `global-setup` takes port 3000 from
  whatever holds it, boots against the dev data directory, and deletes the `kanban.db` it finds there, sessions
  included: no API revokes a session and no API deletes the file. So the payload rules live in
  `src/lib/components/__tests__/*.unit.svelte.ts`, where the branches route is a prop. The server's half
  belongs in the handler's Go test. The spec keeps only what git itself can stage: a worktree really holding a
  ref, and a real refusal over an untracked file.
- **A spec that switches sandboxing on for its own project starts a container**, so `requireSandbox()` covers the file. `/api/fs` answers a container spelling only while the server honours the sandbox, and each task of that project asks podman for a container. A spec that merely saves sandbox settings reads one column and must not call it.
- The two file browsers are one component (`FileBrowserView`) whose listing answers to two names. Every listing is `.file-browser-list` and every row `.file-browser-item`. The task explorer's listing and rows carry `file-list` / `file-entry` as well, because that is the name its specs locate them by (the props are `listingClass` / `rowClass`, and `file-drop.css` matches either). Drop the second name and no gate fails — only `editor-line-task`.
- `toHaveCount(0)` is not a visibility check. It counts attached nodes. An element the component builds with the card and reveals by unhiding its row is attached the whole time — the hover card's "Go to Definition" button is one. Say `toBeHidden()` for "not on screen yet", and keep `toHaveCount(0)` for a node the code never creates.
- `[role="dialog"]` is not a selector here. BaseModal, `CommitDiffOverlay`, `TerminalPanel` and BOTH explorer views carry `role="dialog"`, and every ChatMessage's edit `<dialog>` has it implicitly. So the bare locator is a strict-mode violation whenever a chat or the explorer is mounted, and `expect(x).not.toBeVisible()` then proves nothing. Scope by content: `[role="dialog"]`.filter({ has: page.locator('.commit-textarea') }), or the login gate by its own `.login-modal` class.
- Which control you actually need (each of these was a silently-wrong assertion): the Changes panel lists `.changes-file-row`s and the `.diff-row-clickable`s only render for the *selected* file. And an UNTRACKED file has no line diff until staged, so a "click diff line" test must `git add` first. `FileBrowserView` (the listing both explorers render) uses class `.new-file-input` for BOTH its new-file and new-folder rows (disambiguate with `[aria-label="New folder name"]`; the folder button is `.new-file-btn[aria-label="Create new folder"]`, NOT `nth(1)`, which is New file). The review bar has three `.btn-commit-done` buttons — only `.btn-commit-and-done` opens the commit dialog, and it is gated on STAGED changes while a trailing *user* chat entry makes it render "Resume" instead (`waitForTurnAnswered`). That Resume stays hidden while a turn is still arriving.
- Offline = abort `**/api/**`, not `context.setOffline(true)`. The offline screen (`App.svelte`'s `hasLocalCache` branch, from `session-boot.svelte.ts`) exists for "app booted, API unreachable, cache available"; going fully offline takes the document down too, so you assert on Chrome's error page.
- `locator.isVisible({ timeout })` does not wait — Playwright's own types say so ("does not wait for the element to become visible and returns immediately"). So `const seen = await x.isVisible({ timeout: 10000 }).catch(() => false)` is an *immediate* read dressed up as a wait, and it goes false under load while passing alone. Write `x.waitFor({ state: 'visible', timeout: 10000 }).then(() => true).catch(() => false)`, and keep the bare `isVisible()` only where "right now" is the actual question (a must-not-be-thet-yet check). Fifteen such sites were fixed in one sweep.
- Never click coordinates captured earlier. `boundingBox()` then `mouse.click(x, y)` lands on a neighbour once the board re-renders (diff stats arrive, heights change) — use `locator.click({ button: 'middle' })`, which re-resolves the box when it acts.
- A loop hint is persisted as a `user` row (`handleLoopDetected`), so `locator('.chat-message.user').last()` is not the message a spec typed. Find the row by its content.
- A reader parked at `scrollTop` 0 is held by Chromium's own scroll anchoring, not the app's: disabling `settleOnRow` still passes. Measure a reader on a row of their own, below the edge.
- **A frame with a wheel in it proves nothing about the app.** An insertion and a wheel landing in the same frame can absorb the wheel, so the reader's notch is gone with nothing to attribute it to. Judge an app write, or a row that moved with no input, on the frames where no gesture arrived. `chat-window-scroll.spec.ts`'s fling does it that way; the version that counted every frame failed on Chromium's own composition.
- The older-page fetch fires on a scroll event, not a timer. A spec already parked at the top edge gets no second page; wheel away and back to ask again. The one exception is the fold: with "Focus on messages" on and nothing tall enough to scroll, the layout asks instead — `focus-messages-scroll.spec.ts`.
- Timeouts: `expect` 30 s / test 90 s (`frontend/playwright.config.ts`). One server answers every worker, so an executor turn queues behind the other workers' turns; assertions that wait on it need slack and cost nothing when green. Where a spec waits on something slower still (the explorer's `git status`, a file-picker listing) say WHY next to the raised number.
- `test.fixme(title, fn)` marks a test whose *expectation* is unverified — never a flake mask. Fixing the six that were here turned up six test bugs (wrong directory, wrong button, wrong line of the file, `[role=dialog]` ambiguity), not six product bugs.

- Heavy fixtures get a dedicated repo — specs that create large files or mutate the working tree must NOT write into the shared `/tmp/kanban-test-repo` (other specs' `git add -A && git commit` races with them). Init a dedicated repo (e.g. `/tmp/kanban-test-repo-<name>`), create its project in `beforeAll` (use `browser.newContext({ storageState })` — `page` is not available in `beforeAll`), delete both in `afterAll`, and wrap the describe in `.serial`. See `editor-wrap-highlight.spec.ts`.
- global-setup sets a **local git identity** on the test repos — don't remove it: commit-and-done passes
  an identity only where the project's row or the server's environment names one, and with neither git
  refuses the commit ("Committer identity unknown") and those e2e tests fail.

## Tests that fail only under load

**Concurrency is part of the environment, not an optimization.** `workers: 4` is measured, not guessed. Six workers run the suite in ~2.7 min instead of ~3.0 and pay for it with 1-4 failures per run that rotate between specs (chat-core, chat-messages, diff-viewer, link-like-rows — every one of them green alone and in pairs). One lane server answers all the workers and queues executor turns, so under six workers "wait for the task to go idle" is a race against everyone else's turns. Any new turn-bound wait must say so in its budget (use the `waitForSendButton(page, timeout)` turn budgets in `helpers.ts`, not the 30s `expect.timeout`).

- **A spec that starts a turn owns its project.** A `createTaskViaApi()` call auto-starts a turn, so a spec that names it — or `/send`, `/start`, `sendMessage` — without `isolatedProject()` queues behind every other worker's turn. That queue is the rotation named above, and the gate is `frontend/e2e-ownership.py` (`npm run check:e2e-ownership`, run by `make test-frontend`). It measures against a frozen register: a new offender fails the run, and so does a register entry whose spec has since been converted. A spec that POSTs a project of its own, and never names `getProjectId(`, counts as owning one. The register holds 2 specs: one sits on the isolated lane, one worker with its own server, and one asserts the sidebar's project list, which must not gain a project. A spec that asserts the **global** view stays out of the register for that reason. The gate reads the API spellings, so a task created through the Create Task modal starts a turn it cannot see — `mode-select` keeps its isolated lane for that reason without a register entry.
- **`make test-e2e` is the lane, `make test-e2e SPECS=chat-messages` is the loop** (setup and teardown are ~4 s beside the spec). Both build the frontend first and refuse to run without `MIKE_ENCRYPTION_KEY`, and `global-setup` refuses a `frontend/dist` older than `frontend/src` — the servers serve the build from disk, so a forgotten `npm run build` otherwise runs every spec against the previous frontend. `make test-e2e-diff` is Playwright's `--only-changed`, which selects touched **spec** files only: a spec has no import edge to the `src/` file it drives, so a source change selects nothing and the full run stays the claim for it.
- **A full run's failure count is a property of the machine.** The box that froze `workers: 4` sees 0-1 failures in ~3 min. An 8-CPU box sees 12-20 in ~7.5 min, and every one of them is green under `--last-failed --workers=1`. So read a red full run as "which turn was not admitted, and by what", and only then as "which wait is too tight".
- **A red that is green alone is not automatically this rotation.** Before believing the queue, read the lane server's log for the task the spec waits on and find when its turn actually ended. A wait that outlasts the turn by a minute was never queued — it is a screen that did not learn, which is what `threads.spec.ts` was doing for a long time (`docs/reconnection.md → A row reading the board's copy cannot be ordered against`).
- **A queued send paints one notice.** Two failing writes paint two, and the `.error-card` locator in `offline-send-queue` is then a strict-mode violation. Both notices carry the same sentence, so no content filter separates them. It is green at one worker; a busy full run is where it appears.
- **A reload asked of the page in the same breath as an IndexedDB write loses that write.** The delete is issued and never lands. Measured on the composer's image tray: the transaction is created, the navigation arrives first, and it reports neither `complete` nor `abort` — the record waits after the reload. Nothing in the app holds the renderer's turn open, so a spec that reloads without waiting is testing Chromium's scheduling. Wait for the store to say what the gesture said (poll it, as `chat-draft-attachments-stay-deleted` does before its reload), and let the reload measure the read. `make test-e2e SPECS=chat-draft-attachments-stay-deleted`.
- **A turn-bound wait can be waiting at the memory gate, and an unreleased task is what closes it.** A live task is charged against `exec.MemoryGate` while it exists. Every container it owns costs `max(held, cap)`, and the cap is `types.DefaultSandboxMemoryLimitMB` (1024 MB) for every project this harness creates. One capacity covers every worker on the lane server, so a file that starts one turn per test and releases nothing closes the gate against its own later tests. At 13 live containers against a 14379 MB capacity the log reads `running 0, queued 3`. A queued turn issues no LLM call and renders nothing, so no budget in the waiting spec outlasts it. `clearTasksAfterEach()` releases them per test. `docs/sandbox-runtime.md → The memory budget` owns the rule.
- **A run leaves the machine as it found it.** Teardown deletes the fixture repos with the rest of what it owns, then prints `leftovers: paths=… containers=…` so a survivor is named rather than assumed. It removes the sandbox containers of this harness too, judged by what a container mounts and never by its name: a name filter would reach the developer's own project containers. A spec that makes a path of its own under `/tmp` removes it in that spec's own `afterAll`.
- **A parallel-mode file runs its own `afterAll` between groups of its tests, not once at the end.** Teardown that empties shared state therefore needs a matching readiness gate. `isolatedProject()` re-seeds its project before every test for that reason, and a spec that wants a sparse board empties it inside the test.
- **A test may not skip itself out of a failed expectation.** "No worktree appeared", "the registry did not answer", "no completion list showed up" are the regressions a spec exists to catch, and a `test.skip()` there turns them green. Skip only for a prerequisite global setup cannot provide — `requireSandbox()` (`frontend/tests/e2e/helpers.ts`), for a spec that starts a container, is the one left — and say which in the skip reason. The quieter version of the same trap is a helper that hands back `null` and a test that `return`s on it: one file carried seventeen of those, so seventeen tests had not run in weeks, and their locators went stale behind them unread. A helper succeeds or throws.
- **The browser's own link action is pressed up to three times.** A middle click whose `mousedown`, `mouseup` and `auxclick` all reach a connected `<a>`, with nothing prevented, still produced no tab in 6 of 120 measured clicks. The renderer answered an `evaluate` in 3 ms, and no tab arrived even 40 s later. `middleClickTab` (`link-like-rows.spec.ts`) re-presses: one dropped press is Chromium's, three dropped presses are this app's. Everything else about those anchors is asserted without a gesture — the `href`, and the same URL loaded directly.
- **A temp path a spec creates is named for the worker that created it** (`process.env.TEST_PARALLEL_INDEX`). Two workers that re-create one fixed directory are two workers deleting what the other is browsing. That is how `file-editor` lost its File @ Mention cards and its folder-exists error at 2 workers.
- **Nothing a spec creates may live at module scope.** A worker that only loads a file to collect its tests runs the module and runs no hook. One leftover directory per run was the dependency-cache spec's own grant target, made by a top-level `mkdtempSync`.
- **A conversation a spec measures inside is built by global setup, not by the test.** `chatFixture()` (`frontend/tests/e2e/helpers.ts`) reads `/tmp/kanban-test-chat-fixture.json`, which setup writes after seeding its own project with `CHAT_ROWS` messages. Seeding belongs there because the wait belongs there: 200 sequential POSTs inside the first test of a file is a fixture that times out on a server every worker queues turns on. A fixture setup builds is read by specs and never deleted by them.
- **Row count is not what buys scroll height.** Opening a chat paints one window of rows whatever the task holds behind them, and the server answers five rows per older page, so `CHAT_ROWS` of 60 is a dozen pages of reader. The spec asserts the scroll-height-to-viewport ratio before it measures, rather than assuming it.
- **A spec that parks a route on the conversation taxes the spec beside it.** One lane server answers every worker, and a held `page.route` over the older-page read keeps that server seeding and answering while its neighbours measure pixels. `chat-window-scroll.spec.ts` gates the first older page to prove the go-to-first control lands without it; at that file's 200-row seed the anchoring test beside it — tolerance 60 px — started failing. The gated test seeds 80 rows: enough that the opening page and the window differ.
- **A condition over a recording is anchored at the moment it is called.** "Nothing was written in the last three frames" is already true the instant you ask. A wait that counts from the start of the recording therefore returns at once, and its caller reads a sample taken before whatever it just set up.
- **A wait over a recording is bound to the entry its event caused, not to everything after it.** The return signal `comeBack()` dispatches is deduped for `RETURN_DEDUPE_MS` (2 s, `$lib/utils/tab-return.ts`), so one press can be refused outright. Another arrives on its own inside any generous budget: a starved page reads as a suspension. That clock also decides which baseline a later read names, so no premise about it survives the lane. `sync-return-freshness.spec.ts` therefore waits for the digest, for a window read issued after it, and for the row written while the window was unread. Its waits answer with the reason they are still waiting, and re-press the gesture until the screen takes it.
- **A read a spec holds must be released inside its bound.** `getTaskMessages` ends at `RECOVERY_READ_TIMEOUT_MS`,
  and a timeout answers as no answer (`docs/reconnection.md → Which reads are bounded, and which are not`). A body
  fulfilled after that lands on nothing, and the spec reads its own guard as a product failure.
  `return-lagging-window-read.spec.ts` arranges its return late in a 20 s tool call for that reason.
- **A measurement window is counted in frames.** A frame is one opportunity for the app to move the viewport, so contention costs seconds and not claim. `chat-scroll-jitter.spec.ts` fails with `only 6 frames were sampled` when it had too few, rather than reporting a quiet number.
- **A spec that opens Settings names the tab it works in.** The Settings control opens the tab the update dot points at (`docs/auto-update.md`). The dot comes from the pass that runs at boot: `updateCheck.start()` sits in `loadAppData`, which both boot paths reach. So it can be lit before a spec clicks anything — that is how `settings-provider.spec.ts` timed out waiting for `.provider-card-header` with the About panel on screen. Click the `button.tab-btn` you need, the idiom `settings-api-tokens.spec.ts` already uses. The routing rule belongs to `settings-update-dot.spec.ts`.
- **A spec does not uninstall a published extension it installed.** Deleting the row deletes the directory, and for an extension seeded from the sibling repo (`LOCAL_EXT_PUBLISHED` in `tests/global-setup.ts`) that directory is the source every other spec's `install-local` reads. `html-preview.spec.ts` owns html-preview's deletion; a second file that installed the same extension tolerates `409 already installed` and leaves it in place. The complement is the spec's own fixture. A capability no published extension carries — a byte reader, a preview for a suffix nobody ships — is authored into `extensions/<author>/<name>` by the spec itself. It is removed with its row in `afterAll`, and the author directory goes with it once empty: `binary-preview.spec.ts` and `extension-frame-channel.spec.ts` are that pair.
- **A Browse or Installed extension card is addressed by `data-identity`, never by its display name.** Identity is author+name (`$lib/utils/extension-identity`), and `extensions/` is per-machine and gitignored. A developer's own install can therefore display a fixture's name while being a different extension: two cards, one name, and a `hasText` locator that breaks on that machine only.

## Passkeys in the e2e lane

There is no test password and no test-only credential, so anything that needs a session **drives a real WebAuthn ceremony**: `frontend/tests/helpers-auth.mjs` launches Chromium, attaches a CDP **virtual authenticator** (`WebAuthn.addVirtualAuthenticator` with resident keys and user verification, which is what the server's ceremony asks for), walks the login form, and hands back the session cookie and CSRF token. `global-setup.ts` pairs both lane servers this way and writes the result to the storage-state files the projects read. The pairing code comes out of `/tmp/kanban-test-server.log`, from the same boxed boot banner an operator reads on a fresh install: `pairingCodeFromLog` matches its `PAIRING CODE` row, and that row is owned by `auth.PairingBanner`. A data directory that already holds a passkey prints no such banner, and that is what a `readPairingCode` failure means.

- **`browser.newContext()` is not a signed-out browser.** Playwright applies the project's `use` options to every context a test creates from the `browser` fixture — `storageState` and `baseURL` included — so a bare `newContext()` starts **signed in** and the login gate never appears. A spec that needs a device which has never paired uses `signedOutContext(browser)` from `helpers-auth.mjs`.
- **Name the lane by its project, not by the address bar.** `page.url()` is `about:blank` before the first navigation, and `helpers-auth.mjs` takes an absolute base because it mixes navigation with raw API calls. `laneOrigin()` reads the project's `baseURL`, which is the difference between the chromium lane's 3000 and the isolated lane's 3001.
- **A mint is not free.** A lane server holds three live pairing codes (`pairingMaxLive`, `docs/passkeys.md`), so a file that mints in every test runs serially, and `mintPairingCode` waits out a full cap rather than raising it. The product rule stays whole; the harness waits.
- **The ceremony routes are rate limited like any login route**, so the lane servers start with a raised `MIKE_LOGIN_RATE_LIMIT` — a dozen ceremonies a minute through one address is the lane, not an attack. The budget a real install gets is pinned by `backend/server/rate_limit_test.go`.
- The ceremony spec is `login.spec.ts`; the Settings surface is `settings-passkeys.spec.ts`, which holds the About tab's Sessions section too (isolated, since both register and revoke the credentials other specs' sessions are made of).

## Mock LLM server

`frontend/tests/mock-llm.js` (Node, port 9999). Selects a fixture by request body (tools present + message keywords). Fixtures: `frontend/tests/fixtures/` — JSON arrays of OpenAI streaming SSE chunks.

Disable: `MIKE_USE_MOCK_LLM=0 npx playwright test` (real LLM endpoint).

Fixture format — one entry per SSE `data:` frame:

```json
{"choices": [{"delta": {"content": "Hello"}, "finish_reason": null}]}
```

Tool calls use `delta.tool_calls` with `finish_reason: "tool_calls"`; the final frame has `finish_reason: "stop"` plus `usage` (incl. `prompt_ms`/`predicted_ms`).

**Recording a new fixture:** run with `MIKE_USE_MOCK_LLM=0` and capture the real SSE stream (browser DevTools Network tab or server logs). Save it as a JSON array in `frontend/tests/fixtures/`, and add keyword routing in `mock-llm.js` if needed.

**Pin the fixture you mean: `llm-fixture:<name>` in the prompt.** Keyword routing is not reachable from a normal task prompt: the plan-first skill is in **every** system prompt, so the `isPlanMode` branch answers first and a spec that asks for "edit" gets `create_task`. That is why several chat specs asserted against the wrong tool card for their whole life — and why the fix is a pin, not a reordering — `fill` a prompt like `edit 1749… llm-fixture:tool_call_edit_file`. That reachability is a property of the tree: `prompts/skills/plan-first/` is tracked, so a checkout has a plan route (`docs/skills.md`). A tree that drops the package answers `isPlanMode` false, the keyword table decides, and `editor-line-task`'s real-time-streaming test waits 30 s for a `.tool-call-entry` that never arrives. Extra packages under `prompts/skills/` stay local, and installing one costs no Go gate: the prompt test in `backend/exec` refuses the project's own container mount, never the mount root. A checkout whose home *is* `/home/sandbox` still passes `go test ./backend/exec/` with a skill installed. **A pinned tool-call fixture also needs its operand**: the tool runs in the task's worktree. The e2e repos hold only a README, so a fixture that edits `src/lib/utils/format.ts` fails on a missing file unless the spec writes it first (`writeFileInWorktree`, task-scoped). And the task's **creation** prompt must stay keyword-free: `edit-file-<ts>` matches the mock's `\bedit\b` route, so the initial turn replays that same fixture with the same static tool-call id — and the second card *replaces* the first, so the count the spec waits on never grows.
One pin answers for both names a task is given. The naming request that writes the model's title writes the words its branch is named by (`docs/git-operations.md → One slugifier for every name derived from user text`), and its answer is the fixture the pin selects. A spec that needs a long task branch pins `title_branch_long`, whose second line is the five words whose slug is the whole budget, and gives the task a prompt long enough to have asked for a title at all. The spec that fails when that line stops filling the budget is `explorer-header-overflow`.
Names and their chunk delays live in `FIXTURES_BY_NAME` (`text_slow` keeps its 100ms delay — pinning it at 1ms streams the whole turn in ~16ms and any mid-stream wait fails forever). An unknown name logs a warning and falls through, so a typo is visible rather than mysterious.
**A spec whose waits assume the turn ENDS must pin `text`** (or another terminating fixture). A plan-mode answer keeps starting work, the task never returns to idle, and no wait budget is big enough. A red that survives the pinning is not this story — see the bullet on reading the server log above.

Two measured behaviours that chat specs keep getting wrong, both worth designing around:
- **`.awaiting-llm` means "request sent, nothing back yet"** — it is *absent while chunks arrive*. So `slow-start` (a 3s warm-up) is what makes the indicator assertable, a second message sent during the warm-up leaves no indicator window at all, and a send that interrupts a live stream never re-enters it. "Streaming" is observable as *stop button up, indicator gone*.
- **A task auto-starts**, so its own initial prompt/turn is in the chat before the test's first message. Pin that turn with `llm-fixture:text` when the send's own turn must be the one holding the tool calls, and wait for `waitForTaskState(page, projectId, taskId, notInFlight)` rather than for `.btn-send`. Name the entry the send produced by what it carries — its tool, its arguments — not by `.last()` or by a count. A count rises for any card, including one this send caused nothing, and the turn answers with a card of its own after the one the test is looking at.

### Reading a turn from the store, not from the screen

Four facts about the read model decide whether a turn assertion can pass, and a spec that guesses them waits out its budget on a predicate that was never true. They live in `frontend/tests/e2e/helpers.ts`; call the helpers instead of re-deriving them.

- **`…/messages` answers a bounded window.** Five units by default, 25 at most (`store.MessageWindowDefault`, `MessageWindowMax`), oldest trimmed, and the `X-Messages-More` header says a row was cut. So a length is not progress: it sits at 5 whatever you send. A body read off a non-2xx or an empty 200 is `null`, and `?? 0` reads that as zero, which fails at the top of a loop that waits to fall. Compare row ids instead — `messageRows()` reads that route. And match the posted row by id, not by position: the window slides, and a fast answer is the newest row before the first read after the send, so a wait that demands the newest row be the reader's own never clears. `sendTurn` remembers the ids from before the POST and looks for a new `user` row among them.
- **A finished run is `review` plus `idle`.** `failed` means failed, not finished. `in_progress` survives a Stop, where only `execution_state` moves to `paused`, so neither column alone answers "is it still running". `notInFlight` and `runHasEnded` are those two questions, and `terminalTurnStates` in `backend/stream/app_stream.go` is their server-side mirror.
- **A send that arrives mid-turn is absorbed, not rejected.** HTTP 200, and the answer the spec waits for belongs to the previous turn. `sendTurn` waits for idle, asserts the send was accepted, waits for its own user row, then for a newest row that is not one. A turn that ends waiting on `ask_question` has no answer row, and the helper says so.
- **A worktree write while the turn still runs is lost** — the agent's commit does not stage it. Write files after `notInFlight`, and pin the auto-started turn with `llm-fixture:text` when a prompt must not reach the plan route; `docs/auto-answer.md` is what answers an `ask_question` stop from the parent's context.

- **A reload that flushes the offline queue waits for `navigator.onLine` first.** The flag clears asynchronously. A page that boots while it still reads offline holds the persisted queue for an `online` event that fired before the app was listening to anything, so the wait never ends and no budget fixes it. `goOnline(page)` in `helpers.ts` is the two lines; a spec that reloaded after `setOffline(false)` without them failed 2 of 3 runs at 1 worker and passes every run with them.

`stopReading` and `comeBack` are the same argument about the visibility harness: emulating a vision deficiency does not restore visibility, so a return test that ends with it proves nothing about what came back.

## The frontend unit suite

`frontend/scripts/run-unit.sh` is the one command for the lane: it names every `*.unit.*` file under
`src/` to `bun test`, which runs them under jsdom in parallel worker processes, each file with a fresh
global object and module registry. `make test-frontend`, `make test-frontend-diff` and `npm test` all go
through it, so there is one command to correct when the lane moves. `frontend/bunfig.toml` holds what Bun
reads from a file — the jsdom environment, the two preloads, and `root = "src"`. The rest are flags rather
than `bunfig` keys because Bun accepts an unknown key there and ignores it. `root` is not decoration: the
ignore patterns are a no-op in Bun 1.5.0 — `--path-ignore-patterns`, and its `bunfig.toml` twin, match
nothing — so without `root` a bare `bun test` here walks `tests/e2e/` and tries to run the Playwright specs
as unit tests.

**Bun is a dependency of the gate.** `make test-frontend` runs the lane through `scripts/run-unit.sh`, which
exits 1 with `no bun on PATH` rather than skipping, so on a machine without the runner `make check` stops at
the frontend gate. `examples/kanban.Dockerfile` installs it from the latest release, and the installer needs
`unzip` to do so. On a machine of your own: `curl -fsSL https://bun.sh/install | bash`, or point the build at
a copy you already have with `make test-frontend BUN=/path/to/bun`.

Two preloads carry what the runner does not provide. `tests/bun/svelte-loader.ts` compiles Svelte: Bun has
no framework support of its own and lists browser mode as unsupported, so `@sveltejs/vite-plugin-svelte`'s
work belongs here — `compile()` for `.svelte`, `compileModule()` for the runes in `.svelte.ts`.
`tests/bun/setup.ts` patches what the lane has always needed and jsdom does not provide: the `<dialog>`
`showModal`/`close`, `createImageBitmap`, a per-file `BroadcastChannel`, and the clipboard cleared per
test.

`make test-frontend` runs the suite and then the gates below. The suite is ~35 s of its time; the slowest
gate is `check:types` at ~8 s, and it is one `svelte-check` pass shared with the type-check.

Two devDependencies outlive the runner that needed them, and each has one reason: `vitest`, because the
lane's files `import from 'vitest'` and `svelte-check` reads that package's `.d.ts` to type them — Bun
resolves the name itself, so nothing runs it; and `jsdom`, which the runner's `environment` loads by name.

`frontend/knip.json` names the unit files in its `entry` list. The runner comes from `bunfig.toml`, which
knip reads. What it does not guess is the `*.unit.ts` name: without those patterns every export that only a
test reads, and both dependencies above, come back reported as dead.

**The lane's files name no runner's API.** They `import from 'vitest'` and never reach for a `Bun` global, so
one file reads the same whatever runs it — which is what lets the lane change runner without touching 407
files. `npm run check:types` holds that: this project installs no Bun ambient types, so `bun:test` and `Bun`
resolve to nothing and the check fails. `frontend/scripts/typecheck.sh` refuses a run where `@types/bun` or
`bun-types` has appeared, because installing those types is the one edit that would quiet the rule without
touching a test. The runner's own glue is the exception, and it says so: `tests/bun/` names Bun freely, and
`tsconfig.json`'s `include` keeps it out of the check.

### Which environment a unit file runs in

- **Every unit file gets a browser, and no file opts out of it.** The environment comes from `bunfig.toml` alone. `bun test` reads no per-file `// @vitest-environment` comment: with the configured default switched to `node`, a file carrying `// @vitest-environment jsdom` still got no `window`. The 47 files that carry the pragma document a need rather than set one.
- **What makes the claim hard is a guard, not a use.** A module that tests `typeof indexedDB` takes its empty branch where no browser exists: `storage.ts` declines IndexedDB, `utils/diagram.ts` returns `''`, `i18n/runtime.svelte.ts` returns early. Such a test stays green and pins a path no browser ever takes, so the claim has to hold for every module the file reaches, at any depth — including `.svelte` modules and packages whose constructor touches `document`. Two tests passed this way with the browser gone: one with `showModal` throwing into an unhandled rejection, one asserting `-1` where the browser answers `1`.
- **A unit file that imports a module using Svelte compiler macros must be `.svelte.ts`** (or `.unit.svelte.ts`). The loader compiles only what a `.svelte` name claims, so a plain `.ts` file reaches a `$state`, `$derived` or `$effect` body that never got compiled and the macros do nothing there. The lane accepts both spellings, so the wrong one runs and fails to pin the reactivity it appears to be testing.
- **Components mount for real.** Mount callbacks run. A suite that needs a component to arrive inert says
  so itself — `file-browser-folder-url.unit.svelte.ts` mocks `svelte`'s `onMount` — rather than relying on
  the runner to still every component. Reading a listing that only ever loaded on mount is how a test
  comes to pin a behaviour the app does not have.
- **`--parallel=8 --isolate` is what makes the run both fast and safe.** Parallel is the speed; `--isolate`
  is what keeps `storage` and the i18n runtime from leaking between files. Without `--conditions=browser`
  Svelte resolves its server build and every mounted component dies on `lifecycle_function_unavailable`.
  Re-measure from `frontend/` paired in one run — `bash scripts/run-unit.sh --parallel=8` beside
  `bash scripts/run-unit.sh --parallel=1` — because this box runs other people's jobs and an unpaired
  figure is worth nothing. A trailing flag overrides the script's own, so `--parallel=1` really is serial.
  Measured once on this box: the runner alone is 1.7× — 105 s serial against vitest's 180 s — so the eight
  workers, not the runtime, are most of the speed.

### A test names the catalog key, never the words

`src/lib/i18n/en.ts` is data. A test whose expectation holds an English sentence the catalog owns is a second copy of the catalog that has to be edited in step with it, and every failure this class produced said the same thing: the app is fine, the string got shorter. `frontend/copy-literals.py` (`npm run check:copy`, run by `make test-frontend`) fails the build on it, and `npm run check:copy-test` pins the gate itself in both directions.

- **Naming the key is the fix, and it is the stronger claim.** `expect(button.textContent).toBe(t('app.login.signInPasskey'))` says *which text feeds this control*; `toBe('Sign in with a passkey')` says only what it happens to say now. The first survives a rewording and fails when a control starts reading the wrong key; the second survives neither.
- **Reaching a control by its rendered name stays legal.** A selector, a `footerButton(container, 'Remove')`, a `getByText` — the gate reads only the *expected* side of an assertion. Reaching something by its name is a technique; asserting the name is a claim about wording.
- **A count asserts which arm was chosen, not which words it reached for.** `expect(t('board.card.fileCount', { count: 2 })).toBe('2 files')` is a wording pin. Build the expected side from the table instead — `en[key].one.replace('{count}', '1')` — and the claim is which arm the count selected, with the two arms required to say different things so that comparison cannot pass vacuously.
- **Which count selects which arm is the runtime's claim, and it needs a locale to be testable.** In English `count === 1 ? 'one' : 'other'` and `Intl.PluralRules` answer identically for 1, 2, 0 and a fraction. An English-catalog assertion therefore cannot tell a plural-rules regression from a naive branch — breaking the runtime that way left the suite green. The falsifiable form lives in `i18n/__tests__/runtime.unit.svelte.ts`, where a registered pack's rules differ from the branch and a marker table makes an off-by-one arm unmissable.
- **Deleting the wording can leave an assertion comparing a `t()` call with itself.** `expect(t('a.b')).toBe(t('a.b'))` is green forever and says nothing. The copy rules cannot see it, because a `t()` call is masked on purpose, so the gate reports the self-comparison. There is no fix for it: no behaviour sat under the words. The assertion goes, and the test with it when that assertion was the test.
- **A fixture must not be catalog text.** A mocked toast, a server's error string and a snippet's button label are the test's own bytes; when one happens to equal a catalog value, the test starts asserting that value and the gate reports it. Move the fixture, not the assertion.
- **A negative assertion names a key too.** `not.toContain('Some old sentence')` passes forever the moment that sentence is reworded, which is how an absence stops being tested without a single test failing. Write `not.toContain(t('a.b.c'))`.
- **What the gate cannot see** is copy a test wrote *before* a rewording: it knows the catalog as it is, not as it was. The 17 failures one `refactor(i18n): simplify strings` commit produced were exactly that stale set, and each was matched to its key by hand.

## Frontend cleanliness gates (run by `make check`)

`make test-frontend` ends with five gates over `frontend/src`:

- **`npm run check:dead`** — knip over the **production view**: unused files, exports, exported types, duplicate exports, unlisted imports, unused dependencies. An ignored test file stays a *user* of what it imports, so a symbol kept alive only by its own unit test is not an issue there; the seam rule below is what sees it. A configuration hint never changes knip's exit code, so the `make test-frontend` step reads its output instead and fails on a `knip.json` entry knip does not need. The three shapes are an `ignore` pattern matching nothing, an `ignoreDependencies` entry for a dependency knip already resolves, and a redundant `entry` pattern.
- **`npm run check:dead-surface`** — `frontend/dead-surface.py` measures what knip's own exemption hides and what no linter counts: an export alive only for its unit test, the tag that outlived the seam it was written for, and a CSS declaration line copied into a second stylesheet. The section below owns both rules and what the count is for.
- **`npm run check:types`** — `frontend/scripts/typecheck.sh` runs `svelte-check` on `tsconfig.unused.json`, which adds `noUnusedLocals` and `noUnusedParameters` to everything `tsconfig.json` says. That file extends it and changes no `include`, so this one pass sees every error `npm run check` would see and `make check` runs this instead of both. The script fails on any `ERROR` from svelte-check except the two `is declared but …` messages naming a `_`-prefixed name, which are `$effect` subscription reads, and it refuses a run that analyzed no files.
- **`npm run check:fetch`** — `frontend/scripts/check-fetch.sh` fails on a `fetch(` in any `*.svelte` or `*.ts` file under `src/` outside `src/lib/api/`. The API layer owns credentials, the CSRF token and the reading of a failed request, so a second caller answers one outage in its own words: a bare `TypeError`, no offline flag raised, and no queued write. Two skips are named and reasoned inside the script — a test file, whose `fetch(` is a stub or an adversarial payload string, and `src/lib/i18n/load-pack.ts`, which must read a missing pack as English-plus-a-report instead of as going offline (`docs/i18n.md`). An exempt path that has stopped fetching fails too, so the exemption list cannot rot. The pattern wants a call position, so prose naming `fetch()` — one capability description does — is not a request. A scan that finds no file to scan is a failure, not a clean run.
- **`npm run check:copy`** — `frontend/copy-literals.py` fails on a unit-test expectation naming text `src/lib/i18n/en.ts` owns, or comparing a `t()` call with itself. It reads only expected sides and skips anything inside a `t()` call. It follows a matcher a formatter left on the next line. It refuses a wildcard match on a value that is almost all placeholder: `'{from} → {to}'` would otherwise match any string containing ` → `. And it bounds how far one `{placeholder}` may stretch, because `'{count} more'` is otherwise "any text ending in ` more`". `npm run check:copy-test` pins each of those decisions in both directions.
- **`npm run check:colors`** — `frontend/scripts/check-colors.sh` fails on a colour a theme cannot reach, in a component or a stylesheet under `src/`. Four spellings count: a hex literal, an `rgb()`/`rgba()`/`hsl()` literal, a colour keyword (`color: white`), and a `var(--token)` glued to a hex alpha pair — that last one stops working the moment a theme answers the name with `rgb(…)`. Alpha over a token is `rgb(from var(--token) r g b / a)`. `src/app.css` holds the palette, a colour that is *data* for JS lives in the `*.ts` modules that mirror it, and the script's header holds the reasoning and the one exception.

### The dead-surface gate

`frontend/dead-surface.py` is two measurements with different politics: one must read zero, the other is a number the reader reads. It prints both on every run, green included, so the run makes the claim and the exit code only repeats it.

**An untagged test-only export is a finding.** A declaration is test-only when no *other* production file names it and at least one unit file names it. Nothing in the app reads it: the `export` exists so a test can reach an internal. That is a seam, and a retained seam says so on its declaration.

```ts
/** @knipignore The coalescing tests measure this window; nothing in the app reads it. */
export const MIRROR_COALESCE_MS = 1500;
```

There is no allowlist, so the permission dies with the symbol and the seam count moves only when the code moves. knip cannot make this call itself. `ignore` in `knip.json` keeps an ignored test file's imports counting as usage, and `tags: ["-knipignore"]` exempts a tagged declaration from the unused report, so a tag changes no verdict in knip.

It does cost a line: knip prints one *tag hint* per retained seam, because an ignored test file already counts as a user of what it imports. A hint never moves knip's exit code, so `check:dead` passes `--no-tag-hints`. A tag is free to knip's verdict and binding here: an untagged seam fails the run, and the tag's one-line reason is what a reviewer reads.

**A tag whose subject the app reads is a finding.** The tag says nothing in the app reads the declaration, and another production file naming it falsifies that. So the tag is reported, and the run fails until the tag and its reason are deleted. This is the direction that stops a permission outliving the seam it was written for, as a stale allowlist entry does in `scripts/deadcode-check.sh`. A tag is left alone where no other production file names the declaration, because some declarations are exported for a reader outside the browser.

**Naming is textual, which is the safe direction.** A production file names a symbol when the identifier appears anywhere in it outside a comment, a quoted string or a `<style>` block — a template-literal hole and a Svelte mustache included. A barrel and the English catalog name what they carry without being measured, so a symbol the app reaches through `index.ts` is not a seam. An export no file names at all reaches its consumer through a signature, and `npm run check:dead` owns that question.

**The CSS count is a ceiling, not a target.** Every `src/**/*.css` file and every `<style>` block is cut into declaration runs: the text up to the `;`, or up to the brace that closes it. Comments and whitespace are stripped, a string literal becomes `S`, a hex colour `I`, and a custom property keeps its name — two tokens of the same property are two rules, not one rule copied twice. A declaration held by more than one block contributes every occurrence past its first.

That number cannot be zero and is not meant to be. `display: flex` alone is written in many blocks, because a scoped `<style>` cannot reach another block's rule and a shared class trades a duplicate line for an unscoped selector. The script prints the count on every run and labels it "reported, not gated".

**The count gates nothing.** A scoped `<style>` block repeating `display: flex` costs the reader nothing, and no number of copies makes a rule wrong. A new copy is a judgement, not a finding, so the number is printed and the exit code stays quiet about it. `--verbose` prints the biggest groups with two `file:line` pairs each, which is how a copy that wants to be one shared class gets found. A tree that repeats one declaration in two stylesheets passes, and so does the same tree after a third copy.

**Checking this.** `cd frontend && npm run check:dead-surface-test` asserts each rule in both directions. The seam that must be reported is reported; the barrel, the re-export and the signature that must not be are absent. The tag the app falsifies is reported; the seam's own tag and the same-file-only tag are not. A copied declaration raises the count, and two rules that merely resemble each other do not. A gate that stopped measuring fails here first.

**Names starting with `_` are exempt, deliberately.** `$effect(() => { const _v = uiInjector.getPointVersion(); … })` subscribes by *reading*; the value is never used and the read is the whole point. TypeScript exempts `_`-prefixed parameters natively but not locals, so the script filters them — deleting one of those declarations unsubscribes the effect. An unused positional argument that must stay for its position gets the same prefix, which is also TypeScript's own exemption.

Knip traps, each measured on this tree:

- **Never pass `--production`.** It breaks module resolution, and knip then names every runtime dependency (22 of them) as unused.
- **The config lives in `frontend/`.** knip takes the workspace root from the config file's directory, so `-c /tmp/knip.json` analyzes a different tree and reports different numbers.
- **A tag hint is not an issue type.** `exclude: ["tags"]` answers `Ignored unknown issue type "tags" in exclude` and silences nothing; the switch is `--no-tag-hints`.
- **`cycles` stays out of `include`.** `src/lib/components/Card.svelte` imports itself so a subtask renders with the same markup, so the cycle it reports is intended structure. (It is not a resolution artifact: the self-import is on line 9 of that file, not in `components/Card/`.)

**What neither gate sees.** A declaration read by something outside the JS module graph: `AppStreamEventType` in `src/lib/api/events.ts` is exported for the archgate `wsevents` rule, which locates the union by the text `export type AppStreamEventType` (`scripts/archgate/rules_routes.go`) and errors if that text is gone. Knip reports that type as unused the moment its tag goes, so the tag is knip's to require. `frontend/dead-surface.py` allows it because no production file outside `events.ts` names the declaration, which is also why it cannot require one. Both gates are also blind to an object property nobody reads, a CSS class no template uses, and a REST route the UI stopped calling.

## Diagnostic scripts (ad-hoc investigation)

For request-pattern/race investigation, write standalone Playwright scripts in `frontend/tests/` as `.mjs` files run against a live dev server: `make run` then `node frontend/tests/<script>.mjs`. The dev server serves https on the local CA, so a script defaults its `BASE` to `https://localhost:3000` and launches the browser ignoring certificate errors, as the existing scripts do. Use `page.evaluate()` for API calls (CSRF token from `/api/auth/session` for POST/PUT/DELETE), `route.fetch()` + `route.fulfill()` for interception, `Date.now()` offsets for timing, and `page.screenshot({ path: '/tmp/debug.png' })`.

knip's `project` is `frontend/src`, so nothing under `frontend/tests/` is measured: a probe nobody names is dead code no gate sees. A retained probe is named here in one line, and its own header carries how to run it and what only a live browser answers.

- `frontend/tests/paste-intake-check.mjs`: Live check of a real `ClipboardEvent` reaching the chat input, and the three buckets one paste fills.

## E2E failure patterns

- **`ERR_CONNECTION_REFUSED`** / wrong-protocol response: stale processes from an interrupted run hold the ports — run the cleanup block in `docs/testing.md → A run must leave nothing behind`.
- **A card is two cards for ~200ms after a column move.** The fade keeps the node leaving the old column attached while the node arriving in the new one fades in from opacity 0. An unscoped `.card[data-task-id]` — or the `.card-open-link[href*="task=…"]` beside it — therefore matches twice, and a strict-mode action fails mid-test. `cardInColumn()` in `helpers.ts` names the column; a `toHaveCount(1)` on the task's cards waits for the move to finish drawing. Measured window: 210ms, and up to 3 matching cards when a second move lands inside the first.
- **A drop onto In Progress starts the task** (`HandleMove` → `startUnderSchedule`), so a spec that drags a card there has started a turn and inherits everything that waits on one. One of them is a card that leaves the column again ~1s later. Drop onto Review when the spec wants a move and not a run; `npm run check:e2e-ownership` cannot see this one, because no `/start` is ever called.
- **The harness launches the app before your test does.** The first API call a page makes runs through `getOrigin()` in `helpers.ts`, which navigates to `/` while the page is still on `about:blank`. The app lands that entry on a project of its own choosing. A test that counts history entries or presses back is then measuring an entry it never made, so drive a fresh tab (`context.newPage()`) whose first navigation the test itself performs.
- **A panel container is visible before its content is.** `.git-graph` is on screen while the history panel still reads "Loading commits…". Counting `.git-commit-row` right after it answers 0 for a repo that has commits — wait for the first row, not for the container.
- **A spec that is green alone and red in a full run is sharing a repository.** Two specs `git add` in the same checkout and one loses with `index.lock: File exists` or an ENOENT worktree. Give the spec its own repo (`isolatedProject()` / a dedicated fixture repo) instead of adding a retry.
- **A spec that depends on the plan-first skill runs on a fresh clone:** `prompts/skills/plan-first/` is tracked, so the mock's `isPlanMode` branch fires there too. The same class still bites a **local** extension: specs that install one need it present under `extensions/` (also gitignored) — `GET /api/extensions/local` lists nothing else and the helper reports `not in local extensions list`.
- **`waiting for locator('.project-item')`**: test project not created — check global-setup logs. **`waiting for locator('.card')`**: no tasks exist.
- **Drag-and-drop flakes:** headless is slow — add `waitForTimeout` after the drag, increase the predicate timeout.
- **Mock LLM routing wrong:** check keyword matching in `mock-llm.js` and the fixture files.

## Test environment

Two dedicated test servers with isolated databases plus one shared mock LLM, fully managed by `frontend/tests/global-setup.ts` (torn down and rebuilt each run):

| Server | Port | Data dir | Purpose |
|--------|------|----------|---------|
| Main | 3000 | `/tmp/kanban-test-data` | `chromium` Playwright project (default tests) |
| Isolated | 3001 | `/tmp/kanban-test-data-isolated` | `isolated` project (serialized, 1 worker) — config-modifying suites; see `ISOLATED_SPECS` in `frontend/playwright.config.ts` |
| Mock LLM | 9999 | — | shared; `frontend/tests/mock-llm.js` |

**Both lane servers serve TLS** — the server has no plain-HTTP mode to run. Each boots its own local CA into the data directory named on its command line (`docs/tls.md → Certificates on disk`), so both projects' `baseURL` is https and the browsers get `ignoreHTTPSErrors`: a spec measures the ceremony, not the certificate chain of a machine that trusts nothing. The node side of the harness does verify. `laneRequestOptions` in `frontend/tests/lane-tls.ts` reads the lane server's `tls/mike-ca.crt` for the port a request names and refuses when that file is missing, so the lane exercises the same file the pairing dialog offers a device.

Test repos live at `/tmp/kanban-test-repo` (+ `-2`), worktrees at `/tmp/kanban-test-worktrees/`.

The registry is pinned to a local fixture (`frontend/tests/registry-fixture.json`) so registry e2e never hits the hosted registry. The servers read `/tmp/kanban-test-registry.json`, which setup writes from that fixture with the i18n pack's `__I18N_PACK_COMMIT__` placeholder resolved to the HEAD of the local git repo it builds from `tests/fixtures/i18n-pack-repo` — a git-pinned install needs a commit that exists.

A spec that installs a **published** extension with `install-local` needs its directory on disk, and the product is what removes it: **deleting an extension deletes its directory**. So setup seeds the published sources from `../MIKE-extensions` where absent, and refuses the run naming the path when the sibling checkout is missing. Otherwise the run after an uninstall reports `install-local failed (404): <name> not in local extensions list`, which reads as a code regression.

Test servers are spawned via `go run .` and **inherit your shell environment** — export `MIKE_ENCRYPTION_KEY` before running e2e, or global-setup fails with "Server on port 3000 did not start within 15000ms".

Each child writes its own output to a file rather than to the terminal: `/tmp/kanban-test-server.log`, `/tmp/kanban-test-server-isolated.log` and `/tmp/kanban-test-mock-llm.log`, removed by teardown with the data directories. They are what a turn-bound failure is read from, because Playwright keeps only the browser's own snapshot: the servers print `memory budget:` every supervisor tick along with every pause and resume, and the mock prints the fixture every request was routed to. `MIKE_LOG_LEVEL` reaches them from the shell, so a diagnosis can ask for `debug` without a code change.

They also start with `MIKE_DISABLE_UPDATES=1`, so no run is ever a browser that owes the release opt-in. The boot pass would ask the question of every fresh context, and a yes there means an outbound check to the manifest host. `disabled` is the posture the client stops on — no dot, no question (`docs/auto-update.md`). A spec that wants the dot stubs `/api/updates/status`, as `settings-update-dot.spec.ts` does.

### A run must leave nothing behind

`globalTeardown` is `tests/global-teardown.ts`, whose default export is *only* teardown — naming `global-setup.ts` there re-runs setup at the end of every run and leaves a server pair, lock and database nothing will stop. Verify after any change to setup/teardown: `pgrep -xc mike` → 0, nothing listening on 3000/3001/9999, no `/tmp/kanban-test-data*`. Teardown stops servers by **identity** (`--data-dir <dir>`): they are `setsid go run .` grandchildren, so the port owner is not the process that should stop, and `lsof -ti:PORT` also answers with clients.

If a prior run was interrupted, clean stale state first (stale processes hold the ports — symptom `ERR_CONNECTION_REFUSED`, or last run's server answering where this run's was meant to boot — and a stale lock makes global-setup run teardown instead of setup):

```bash
lsof -ti:3000,3001,9999 | xargs kill 2>/dev/null
rm -f /tmp/kanban-test-setup.lock
rm -rf /tmp/kanban-test-data /tmp/kanban-test-data-isolated /tmp/kanban-test-worktrees
```

## Go unit test environment

- **A Go test is deterministic and starts nothing it did not ask for.** `testServer(t)` gives an isolated server (`backend/server/server_test.go`), `t.TempDir()` gives its files, and no test opens a network socket it did not create itself. A test that reaches a real provider, podman daemon or hostname is testing the machine, not the package.
- **A prompt test asserts what the caller supplied and which branch ran, not the words a template chose.** A pin on a sentence a `.tmpl` holds reports the operator's rewording as a regression. Such a test is removed rather than updated. `backend/prompts`' tests keep the render, the values the caller supplied and the mode branch. `go test ./backend/prompts/` is what runs them.
- **A green package is not proof about code that only runs inside a task.** `backend/exec`'s own tests never start a task, so an `executionState` locking bug stays invisible until `-race` runs over the package that does start one — `./backend/server/`. That is why `make check-race` names a package list rather than trusting each suite.
- **No `MIKE_ENCRYPTION_KEY` is needed.** The secret box is injected (`crypto.New` in `NewServer`) and no package reads the variable, so `go test ./backend/...` runs with it unset — a test that needed one once failed with `crypto: MIKE_ENCRYPTION_KEY environment variable is not set` instead of a readable failure. A test that needs a box derives one: `backend/config` shares a single package-level box and `backend/crypto` a `testBox`, because the KDF costs hundreds of milliseconds on purpose and a derivation per test would dominate the suite.
- **No global git identity is needed**, so `make check` never depends on the developer's config: every fixture commits through `backend/testutil/testgit`, which puts `-c user.name` / `-c user.email` on every command. A `Committer identity unknown` failure names a fixture that shelled out to raw `git commit` — fix the fixture, do not set `user.email` globally. Do **not** set `init.defaultBranch` to `main` globally either: fixture repos then collide with their own `git worktree add -B main` and a batch of `backend/api` tests fails in setup, which looks exactly like a regression.
- **`git stash push` with `index.lock` held answers some git versions with exit 1 and no output at all** (measured on git 2.43.0, with both a tracked change and an untracked file). `backend/git`'s `TestPushStashCarriesGitReason` asserts that git's own refusal reaches the error, so it fails on such a host while the product is fine: `PushStash` cannot carry a reason the subprocess never printed. Confirm with `git init && echo x > f && git add f && git commit -qm one && : > .git/index.lock && git stash push -m x; echo $?` before reading anything into the red.
- **The MCP server in the tests is the SDK's own.** `backend/mcp` serves `mcp.NewStreamableHTTPHandler` over `httptest` and pins it to `mcp.Era`, so the suite proves the pinned era, the declined capabilities and the address rule with no socket outside localhost. One test answers the handshake era instead, and the refusal it produces is the product's, not the SDK's (`docs/mcp.md`).
- **Three container questions, and a test belongs to exactly one.** `sandboxcheck.Require(t, image)` asks whether a container starts. `sandboxcheck.RequireAvailable(t, mgr)` asks whether the product's own gate is on — the question a claim about a *honoured* sandbox needs. `sandboxcheck.RequireBuild(t)` asks whether this host can build an image at all. A test that reads a sandbox setting, or asserts a refusal that never reaches podman, belongs to none and must run. `backend/testutil/sandboxcheck/sandboxcheck.go` holds the three, and its package comment holds the wording.
- **A host where no container can start skips the tests that need one, in words.** `sandboxcheck.Require(t, image)` asks `sandboxruntime.ProbeSandbox` once per process — one throwaway container built from `GVisorCreateArgs` — and skips with podman's own reason. `IsAvailable` cannot catch it: a host whose podman storage will not initialise still reports `runsc` healthy, then fails every create with exit status 125 (`docs/sandbox-runtime.md → Two availability probes, one sweep`). `make sandbox-probe` asks the same question by hand, `make check` prints its answer before `go test`, and e2e global setup prints it once for the specs. That printed line answers the image and the runtime, not a container start: a host whose store refuses every create reads `sandbox: usable` from it while `sandboxcheck.Require` skips the tests it speaks about, so the skip reason is the answer to believe. Gated this way: `backend/sandbox`'s container tests and `backend/server`'s `TestTaskOperatingModeRemount`. `backend/extensions`' `TestExtensionImageSource` asks the same image-exists question and is not gated: the manager answers it through `imageProbe`, so the test states the store it decides over. A test that only reads a sandbox *setting* is not gated: it has no environment prerequisite and must run. Ask the question with the product's arguments. A bare `podman run --runtime=runsc ubuntu:latest echo ok` fails on a host that runs MIKE's sandboxes fine — it dies on SELinux and on `cgroup.subtree_control: permission denied`. `sandboxruntime.GVisorCreateArgs` answers both (`--security-opt label=disable` and its two `--runtime-flag` values), which is why the probe starts from it. Never ask it by running `go test ./backend/sandbox/` beside a live server: that package's `TestMain` removes every `kanban-sandbox-*` container on the host (`docs/sandbox-runtime.md → Two availability probes, one sweep`). A graph-driver refusal is a different question, and no runtime flag reaches it. `sandboxcheck.RequireBuild(t)` asks that one once per process — one throwaway `podman build` — for a test that stages an image of its own, and skips with podman's own reason.
- **An image a test needs is staged, never pulled.** `stageFixtureImage` (`backend/sandbox`) builds it from `BaseImage` under `sandboxcheck.RequireBuild`, so the hostile property is the test's own declaration. `Require` answers no image-exists question at all: a missing image still proves the sandbox usable. A `Require(t, ref)` naming an image nothing pulls is therefore a red on a clean machine, which is the mistake these two came back from. Tests: `TestCreate_OverridesImageEntrypoint` (an `ENTRYPOINT` to clear), `TestATaskContainerFromAnImageThatDeclaresAVolumeLeaksNone` (a `VOLUME` to not leak). A test that stages from an image a person's build would have fetched (`requireHostImage`, `backend/sandbox/build_e2e_test.go`) is `RequireBuild` plus the image-exists question asked of podman directly, and skips naming the ref it could not stage from.
- **A build-lane test whose build is refused before podman is called is not gated.** `TestBuildWaitsForTheBudgetBeforeItStartsAnything` holds on a host whose storage fails every create: the budget wait comes first, so a builder gate would silence the ordering it exists to prove. Ask of every gated test which host question it cannot answer.
- **The mount root a test needs is injected, not created.** `sandbox.SetMountRoot` aims the container mount at a temp directory. A test then stages a checkout at the very path its own container mounts at, which no unprivileged test could build under the product's root. `docs/confinement.md`. Test: `TestSetMountRootAimsAndRestores`.
- `backend/startup`'s defaults test clears every variable the ladder reads, so an exported `MIKE_DATA_DIR` or `DANGER_ZONE` — the normal state of a deployed container — cannot change what it measures. Every other startup test sets only what it asserts and inherits the rest.
- The Pi agent adapter's unit tests live in `../MIKE-extensions/agent/pi` and are run there — they are **not** part of `./backend/... ./pkg/...`.
- **A stream test floods only a subscription it waited for.** A frame sent before the server applies the subscription is buffered for that subscription's replay rather than delivered live. A replay trimmed to the connection's budget is a different decided behaviour: reported, connection kept (`TestStatsFrameOnAFullReplayKeepsTheConnectionOpen`). So `TestAConnectionThatMissedFramesIsEndedSoTheClientResyncs` waits on `awaitTaskSub` before its 200 frames. A connection's own first frame is the same proof from the wire. `docs/api-contract.md → The conversation is a window, not the thread`. On a machine pinned by eight busy loops the ungated shape fails about a fifth of its runs: `go test ./backend/stream/ -run TestAConnectionThatMissedFrames -count=200`.
- **A run that ended is not a thread that is complete.** `failTask` persists the task with `execution_state = failed` and writes the `error` row afterwards, so a test that polls the state and then reads `TaskMessages` once can read between the two writes. It fails under load saying `no error row stored` while the roles it prints a moment later (a second read) include the row. Wait for the row as well as the state; `backend/exec`'s `TestLLMCrashMidTurnWithToolCallLeavesNoPartialTurn` does.
- **`make check-race`'s `RACE_PKGS` is not the whole concurrency surface.** It now carries `./backend/lsp/`:
  its per-workspace writer goroutines and its two retirement timers are reached from callbacks that take the
  same locks the editor's sockets do. `backend/lsp`'s
  `TestSecondInitializeDuringFirstResponseRouting` shows a lock-order bug only under `-race`: one
  `initialize` reaches the language server across an overlapping second one, and every client is answered with
  its own id. It still omits `./backend/term/` and `./backend/httputil/`, and the tests that need the detector
  live in those two.
  `backend/httputil`'s `TestKeepalive*` measure the pinger against the socket's one writer. It is serialised by the write mutex, never queues behind a held lock, and resumes when that lock is released.
  `backend/term`'s multi-client resize tests are the terminal's share. Run `-race` over any of them you touch.
- **The shell's `GIT_CONFIG_*` reach a Go test that builds that very list.** A host that pins `safe.directory`
  this way makes `backend/git`'s `TestSubmoduleEnvRefusesRedirects` report two `GIT_CONFIG_COUNT` entries, and
  its message then claims git would fetch with redirects on. That claim is unreachable: `os/exec` keeps the last
  occurrence of a duplicated key, and `git.Env` appends its own count last, so the child reads the fence's. The
  run is green with the three variables unset:
  `env -u GIT_CONFIG_COUNT -u GIT_CONFIG_KEY_0 -u GIT_CONFIG_VALUE_0 go test ./backend/git/ -run TestSubmoduleEnvRefusesRedirects`.
- **A `t.TempDir()` red naming `directory not empty` is a Go load failure, not an e2e one.** A goroutine still
  writing into the directory when the test body ends wins the race against cleanup.
  `backend/server`'s `TestCommitAndDoneLeavesAConflictToBeResolved` was green over 4 runs at `-count=1` and red
  once inside a full `make check`. Read it the way the load section says: green alone, red under load.

