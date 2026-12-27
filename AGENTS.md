# AGENTS.md

This file is read on every task, so it holds only what every task needs. It covers what this is, the
commands, the style, the testing rules, the security rules, and where to read next. A subsystem's
rules live in the file that owns that subsystem — read it before editing the subsystem. Mechanism,
tables and test lists belong in `docs/`, not here. Why a rule is this shape lives in `docs/adr/`
(start at `docs/adr/README.md`).

When you learn something, *replace* the stale sentence — here, or in the doc that owns it. A rule
that needs a paragraph is a rule in the wrong file.

## What This Is

A self-hosted kanban of coding tasks. One Go binary serves the API, the board's WebSocket, the SPA,
and the executor that runs an LLM turn per task. Each task edits its own git worktree inside a
gVisor container, driven through podman. The operator reviews the result in the browser. Everything
runs on the operator's own machine against real repositories.

## Repo Map

- `backend/` — Go server: API handlers, exec loop, LLM client, git/worktrees, sandbox, extensions.
- `frontend/` — Svelte 5 SPA (Vite) built to `frontend/dist`, which `assets.go` embeds. No dev
  server in the normal workflow; *Commands* lists what a rebuild needs.
- `pkg/bridge/` — sandbox-bridge protocol/client. `pkg/sandboxruntime/` — podman/gVisor runtime.
- `extensions/` — **installed** extensions (`<author>/<name>`), materialized by the installer and
  deleted with the extension. Do not hand-edit it. The source is `../MIKE-extensions/`, whose
  `registry.json` is generated.
- `Makefile` — build/run/test entry points. `data/` — SQLite DB, TLS certs, trace files. `prompts/`
  — LLM prompt templates, which the binary also carries, and the bundled skill packages.
  `Dockerfile` + `compose.yaml` + `.env.example` — deployment.
- `.env` is the only source of the encryption key, and of any `MIKE_ALLOWED_HOSTS` widening beyond
  the `localhost` default.

## Non-Negotiables

- **Never commit.** The operator commits manually.
- **No git command that writes data is yours to run.** Staging, commits, stash, checkout, worktrees,
  merges and cleanup belong to the harness. Read-only git is fine and expected: `status`, `diff`,
  `log`, `show`, `rev-parse`, `branch`.
- **Never leave the server running** after a crash or panic — stop it first.
- **`make check` is the gate.** No CI file exists, so nothing else catches a regression. Run it
  before claiming done.
- **Run
  `make check-race` over the Go packages you touched**, never over a change with no Go files in it.
  A package's own green tests prove nothing about code that only runs during a task.
- **Scope every Go command**:
  `./backend/... ./pkg/... .` — never `./...`.
- Run the dev server in **background** (`&`), and restart it after an E2E run.
- **Verify the tool output, not the expectation.** The commonest false "done" is an agent believing
  a tool result that matched what it expected. Re-run the measuring command after the change and
  quote its output.
- Keep a visible "not done" list in `TODO.md`. It is gitignored, so a plan worth keeping belongs in
  `docs/`.

### Commit and Done — what the server does

The server owns the click, the commit and the merge. The lines below state its guarantees and the
invariants to keep when editing that code.

- **A run's commit stages the task's work; the click's commit takes the index the person left.**
  `CommitAndMerge` runs `git add -A` in the task's worktree, because the checkpoint that otherwise stages
  a turn never runs for the turn that ends in `request_review`. `HandleCommitAndDone` stages nothing:
  there the operator's index is the instruction, and `git add -A` is the bug.
  **`docs/commit-and-done.md → What a commit takes — the run's and the click's`**.
- **A merge or a publish that did not run is never reported as delivered.**
  Both lanes read the task's branch through `branchToDeliver`. Only git's own wording for a name that resolves
  to nothing may skip one; a git that refused the repository is a failure the person sees.
  `git.GitNamesNothing` is that one decision.
  **`docs/commit-and-done.md → A merge or a publish that did not run is never reported as delivered`**.
- **A merge conflict interrupts the click; it does not cancel it.** Only the recorded click
  (`ArmCommitAndDone`) authorizes that merge.
- **A task is marked Done only when its work reaches where it lands.** A merge delivers it to the target
  branch. A project that takes changes through a review publishes the task's branch instead, and catches the
  base branch up into the task first. **`docs/commit-and-done.md → The push lane`**.
- A run the operator did not start is not left waiting in Review on a text-only turn. The parent's
  context answers it, as it answers `ask_question`; where nothing can answer, the row's output names who
  was missing. **`docs/auto-answer.md`**.

## Commands

```bash
make run    # background dev server, https on the local CA (dev-only key; boot prints a pairing code)
make stop   # pkill the server
curl -sk https://localhost:3000/api/config   # 401 JSON = up; -k because the CA is not in the trust store
```

```bash
make check | make lint | make check-race                 # gate / static half / -race over the lock packages
make sandbox-probe                                       # can a gVisor container start on this host?
make build-probe                                         # can one build an image? minutes; pulls a builder image
make test-go | make test-frontend                        # Go unit / bun test + the frontend gates
make test-diff                                           # only the touched Go packages
make test-frontend-diff                                  # only unit files importing a touched file
make test-e2e [SPECS=chat-messages]                      # e2e lane (mock LLM); needs MIKE_ENCRYPTION_KEY
make test-e2e-diff                                       # only the e2e specs this tree touched
cd frontend && npm run check:dead-surface                # untagged test-only exports; duplicated-CSS count
cd frontend && npm run check:e2e-ownership               # a spec that starts a turn owns its project
python3 scripts/gen-registry.py --check                  # registry.json matches the manifests and pins
make test-gen-registry                                   # the generator's own tests, both directions
make test-podman-state                                   # the image entrypoint's sweep of podman's transient state
make test-deadcode                                       # the dead-code gate's three passes, both directions
make perf | make perf-update                             # performance lane vs its frozen baseline; docs/performance.md
```

- **Frontend:** edit `frontend/src/` →
  `npm run check` →
  `npm run build` → hard refresh. No server restart: a developer's build serves `frontend/dist` from
  disk.
- **Backend:** edit `backend/` or `pkg/` →
  `gofmt -w` the touched files →
  `make build` → restart.
- **Rebuild the committed `sandbox-bridge`** after any edit under `pkg/` —
  `make bridge-check` fails otherwise.
- A
  `-tags release` binary must run the frontend it was built with. Verify a packaged artifact by
  unpacking it, not by refreshing a browser tab.
- Logs go to server stdout or `/tmp/kanban.log`; grep them by `component=` and `task_id=`. Worktrees
  live under `.worktrees/`. A stale frontend needs a rebuild and a hard refresh. An E2E connection
  failure usually means a stale process on port 3000, 3001 or 9999; restart with
  `make run`. The flight recorder is always on:
  `go tool trace -http=:8080 data/kanban.trace`. Ad-hoc probes: `docs/testing.md`.

## Code Style

### Go

- **Flags beat env vars, and env vars beat defaults.** The ladder resolves once at startup into an
  immutable config. A consumer receives that decision and never re-reads a variable.
- A malformed value **stops startup and names the variable**, before anything else happens. An empty
  value means unset; an opt-in switch needs exactly `1`.
- Only `main.go` and `backend/startup` read `MIKE_*` — the `env` archgate rule holds that. Every
  variable, the flag twins and the exceptions: **`docs/configuration.md`**.
- **Keyed locks come from `pkg/keylock`, with one named domain type per domain**, embedded by value.
  Task IDs and project IDs share an alphabet, so one shared table merges the two domains.
- **Lock tables never leave their package** — accessors return a release function, never a mutex.
- **Never hold a mutex across a `Wait` for a goroutine that takes it.** A goroutine that wins a lock
  after its caller timed out must release it.
- **Do not add a seconds-scale bound to a git-family lock.** The wait is usually legitimate. A
  wedged section reports itself through the slow-wait report.
- **A wait the operator abandoned ends with their request.** The watched form takes the caller's
  context and reports the wait abandoned. Only a wait is abandonable, never a hold.
  `docs/locking.md → Watched Waits`.
- `executionState.sandboxMu` is a **leaf lock**: taken under `taskMu`, never the reverse. Domain
  names, timeouts and watched-wait wiring: **`docs/locking.md`**.
- **Shutdown is a declared stage list.** Register a component's stop step where the component is
  constructed, so construction order is shutdown order. **`docs/lifecycle.md`**.
- **The `ctxroot` archgate rule registers every base context with a reason.** The TLS/plain
  first-byte sniff must not run inside `Accept()`. Both: `docs/lifecycle.md`.
- **Never `log.Fatalf` on a `Serve()` error.** Run the signal cleanup path, then exit 1.
- **Every diagnostic goes through `pkg/logging`**; a `log.Printf` in non-test code is a regression.
  `component` is one of the constants in `pkg/logging/logging.go`, and `task_id`/`project_id` are
  attributes lifted with `With`. **`docs/logging.md`**.
- **Level policy:** `Error` when the fault reaches the operator, `Warn` when the run continued,
  `Info` for a state change worth keeping, `Debug` for chatter. Do not raise a line to `Error`
  because its text says "failed".
- Tests capture with `logging.TestSink()`, never `log.SetOutput`, which captures nothing.
- **A server fault answers with MIKE's own message, and the cause goes to the log.** `httputil.Fail`
  and `httputil.Fault` are the only places a status is chosen *from an error*. `httputil.JSONError`
  carries a status the handler already chose, the shape of a validation refusal.
- **A partial update decodes into pointer fields**, never a `map[string]any` behind type assertions.
  **`docs/api-contract.md → Partial updates decode into pointer fields`**.
- **Inbound frames are typed; outbound frames are flat maps** built where they are broadcast. Read
  `msg.task_id`, not `msg.data.task_id`. **`docs/api-contract.md`**.
- **A multi-statement write that must land entirely runs in `Store.tx`**; anything outside `tx`
  states its reason at its definition. **`docs/storage.md`**.
- **An exported declaration has a reader outside the file that declares it.** Unexport it, or list the
  reader — the one sentence naming what reads it — in `OVERBROAD_ALLOWLIST` at
  `scripts/deadcode-check.sh`. That list is the reason's only home; a comment beside the declaration is
  a second one. Pass 3 measures it, and `make test-deadcode` holds the measure.
- **One slugifier** turns text the operator typed into a name, and its matching parser sits beside
  it. **`docs/git-operations.md`**.

### Comments: one home, plain words, only what the code cannot say

A comment earns its lines by holding what the code cannot say: an **invariant**, a **non-obvious
why**, or a **contract** two languages must keep agreeing.

Delete on sight: history and defence — the commit message owns that. Delete a rule restated per call
site; write it once at its definition and point at it. Delete paraphrase of the code.

Write them flat: no advocacy, and no adjectives making the argument. A test title names what breaks
if the behaviour regresses, never what the change fixed. A reference to another function is written
`Foo()`; the name a doc comment starts with is its subject, not a reference, and stays bare. Measure
the pile with
`git diff HEAD -- <files> | grep '^+' | grep -cE '^\+[[:space:]]*(//|/\*|\*)'`. When that count
rivals the added code, the change has too many comments.

### Frontend

- **Svelte 5:** `$state`/`$derived`/`$derived.by`/`$props`, and `get` from `svelte/store` for the
  Svelte 4 stores still in use — no version bumpers, no `$effect` mirrors. Reactive services live in
  `$lib/services/`, helpers in `$lib/composables/`, pure functions in `$lib/utils/`.
- **An element's teardown is an `{@attach}`, the component's own is an `$effect`.** An observer, an
  element's own listener, a placement measurement or an injected slot attaches to the element it
  belongs to. A `window` or `document` listener, a socket, a registration or a store subscription is
  the component's, and its effect carries a one-line comment naming which kind it is. A `use:` action
  reaches a template only through `fromAction`. A collection mutated in place is a `SvelteSet` or
  `SvelteMap`; one only ever assigned is `$state.raw`, and the site says which.
- **A screen never holds a state the server can answer better.** A clone's row, a folded turn, a
  conversation window and an unanswered tool call are each read back from the server or the store.
  `docs/link-rows.md`, `docs/api-contract.md`, `docs/reconnection.md`.
- **Focus on messages folds a run of tool work into one counted line, and never a tool that
  speaks to the operator** — the line is the only way back to what it hides, so it is a button,
  not a label. Its wait row opens the run when pressed, and that opening is the screen's own:
  leaving the task folds it back. The line is never the whole transcript: when the fold would hide every row and
  no message is on screen, the rows draw unfolded
  (`docs/api-contract.md → The line is never the whole transcript`). A row behind the line says nothing else: no
  model stats, no timestamp, no delete, no regenerate. The band under the conversation belongs to the turn: it
  reserves no room at rest, and while a turn runs it is one row that no frame of the turn
  resizes, floating over the pad the transcript keeps for it.
  `docs/api-contract.md → A folded turn is one line`.
- **All client-side storage goes through `frontend/src/lib/storage.ts`**; never touch IndexedDB from
  a component. `docs/reconnection.md`.
- **Formatting follows the active locale; sorting never does.** Never cache a locale-derived value
  at module scope. Phrases are catalog keys in `$lib/i18n/en.ts`, never literals. `docs/i18n.md`.
- **Keyboard navigation moves real DOM focus.** Targets come from pure resolvers, never a parallel
  "highlighted" store. `docs/navigation.md`.
- **Project rows and task cards are real links**, and never a fake context menu.
  `docs/link-rows.md`.
- **A form reflows to its own width, never the window's.** A size container decides when an add-row
  stacks into one field per line, and every control below that width is 44px. The 768px `isMobile`
  breakpoint is for app chrome, not for a row's arithmetic.
  `frontend/src/lib/styles/sandbox-config.css` holds the arithmetic; the phone block of
  `frontend/tests/e2e/sandbox-config-form.spec.ts` fails when it stops holding.
- **CJK typography is scoped to `:lang()`.** `docs/typography.md`.
- Diff text is parsed once in `$lib/utils/diff-parser.ts`, and a diff row is identified by its text,
  never by its gutter number.
  `docs/api-contract.md → Diffs`.

## Testing

- **A spec exists only if it needs a browser or the real backend.** Component state belongs in
  the unit lane. Never write a `readFileSync` + `toContain` "test". A rule that two lanes can stage stays
  in the cheaper lane. Name the surviving test where the deleted one lived.
- **A spec skips only for a prerequisite global setup cannot provide**, and says which in the skip
  reason.
- **A test runs only where its container can start:**
  `sandboxcheck.Require(t, image)` in Go, `requireSandbox()` in e2e. A host whose storage cannot
  initialise skips with podman's own reason; it never fails. `RequireAvailable` gates a claim about
  a *honoured* sandbox; `RequireBuild` gates one that stages an image.
  `docs/testing.md → Go unit test environment`.
- **Config-modifying specs run in the `isolated` project.** **A spec that runs an executor turn owns
  its project and releases its tasks when the test ends.** An unreleased task blocks the admission
  gate for the tests after it.
- **Read a turn from the store by row id, never by a length or a status.**
  `frontend/tests/e2e/helpers.ts` owns the rules: `messageRows`, `sendTurn`, `notInFlight`,
  `runHasEnded`.
- **`[role="dialog"]` is never a unique locator.** Filter it by content.
- **Go tests are deterministic**: `testServer(t)`, `t.TempDir()`, no network.
- A frontend test file importing Svelte compiler macros **must** be `.svelte.ts`; plain `.ts` does
  not see them.
- A test that needs a write to fail halfway installs a SQLite `RAISE(ABORT)` trigger, never a hook
  in production code.
- The e2e harness leaves nothing behind: verify processes, ports and `/tmp` after touching setup.
- Environment prerequisites, the port table, teardown and the load-sensitive tests:
  **`docs/testing.md`**.

## Security

### Host confinement

The server process enforces these, so they hold for non-sandboxed projects too.

- **File endpoints are jailed to the project plus the task the request names**, never the workspace
  dir. Containment checks the lexical **and** the symlink-resolved path.
- **A paste between two trees jails each side to its own scope**, and the two root lists are never
  merged.
- **A file request never moves, renames or deletes a project checkout or a task worktree**, nor a
  folder holding one. One refusal (`fsutil.guardRemoval`) serves all three. A move between two trees
  copies under the copy limits before it deletes.
  `docs/confinement.md → File endpoints`.
- **A jailed read opens the file the check named**, not the name — `fsutil.OpenVerified`. A process
  that owns the directory can replace those bytes between the check and the open.
- **The no-project file flow is jailed to `$HOME` plus the declared directories**, decided once at
  startup and injected.
- **Two host reads sit outside the tool path** (LSP document sync, a project's Dockerfile) and are
  jailed where the path is accepted.
- **Nothing is read or captured without a limit.** Apply every limit before the bytes are read.
- **No subprocess inherits the server environment.** Exactly three allowlists, one per family:
  `git.Env`, `sandboxruntime.PodmanEnv` and `agent.SafeAgentEnv`.
- **`os.Environ()` appears in three places**, each with its own reason. They are the operator's own
  host terminal under `DANGER_ZONE=1`, the keep-filter in `pkg/subproc` that builds every allowlist,
  and the server's own re-exec on restart.
- **The git author identity is accessor-only and layered per project.** A commit path carries
  `git.ProjectIdentity(...)` onto the command line *and* into the child's environment.
  `docs/confinement.md → The git author identity`.
- Mechanisms, helpers and tests: **`docs/confinement.md`**.
### Sandbox and git

- **Where a task runs is one column, `project.sandbox_enabled`, and it is not re-checked.** A
  sandboxed task with a missing bridge gets an error, never a host fallback. That refusal is the
  whole boundary. `DANGER_ZONE=1` permits *disabling* sandboxing; it never gates execution.
- **The Network Allow-list confines only the task's agent container**, carried by a per-container
  userspace relay that runsc attaches to over `--network-proxy-path`. The relay carries every packet
  the container starts: a relay that cannot start refuses the container, a relay that dies stops it,
  and network isolation ignores the list entirely.
  **`docs/sandbox-runtime.md → The Network Allow-list is carried by one relay per container`**.
- **Container arguments come from one package.** `pkg/sandboxruntime` owns validation and the only
  way to add a capability. **A capability is judged by its shape, never its name:** `--privileged`
  is an argument, and it is refused.
- **The container environment is only what was configured**, from one builder. Do not invent
  defaults.
- **A task worktree's git pointer is pinned read-only into its container**, and a task container
  that cannot pin it is refused.
- **Extension sandbox mounts are an allowlist, and borrowed roots are read-only** however the
  manifest asks. A manifest is text from the registry, not a grant from the operator.
- **The bridge is stdio-only:** no listener and no port. Interactive terminals bypass it.
  **`docs/sandbox-bridge.md`**.
- **A project image builds in a one-shot gVisor container** over a staged subtree of the commit,
  never the working tree. One image builds at a time.
- **Plan mode's read-only bash is a tool description, not a filter.** `runBash` checks no command,
  so the read-only mount plus the sandbox hold a planning turn. Do not add a command allowlist.
- **MIKE runs no
  `podman commit`, and assembles no capability grant.** Boot, the sweep, environment construction,
  capabilities, mounts, podman subprocess rules and the image build: **`docs/sandbox-runtime.md`**.
- **In code that runs git, `git.Command`/`git.CommandContext` are the only way this repo starts
  git.** The execution fence cannot be bypassed from a call site.
- **Client-supplied refs are validated and fenced, and clones use only allowed transports.** A
  stored `commit_hash` is an object id, validated where it is accepted.
- **A submodule URL is judged as written, as every address it resolves to, and as every form git may
  dial it in.** Loopback, link-local, unspecified and private ranges are refused, and redirects stay
  off.
- **The execution fence pins every setting that names a program by key.** A program the repository
  chooses *by name* has no key to pin. The read-only git pointer is what stops that.
- Fences, worktrees, the stash bracket and the accepted consequences: **`docs/git-operations.md`**.
### Egress

- **An extension's only egress is the proxy route**, which enforces the manifest's domain allowlist,
  refuses redirects and caps the response. Never build an `http.Client` at a call site.
- **A contributed tool is data, and its address is a grant.** The only origin it may contact is the
  one stored in a `config_schema` property of type `"url"`. It runs in the server process.
- **MCP: the address the operator typed is the only widening**, and it still goes through the egress
  client. The operator can freeze the registry (`MIKE_RESTRICT_MCP=1`).
- **A stored MCP header is spent only on the host the row that stores it names**, and never echoed
  back.
- **`/extensions/` serves no dot segment**, because the tree holds git repositories.
- **A development load that declares egress or a host folder is refused until the operator
  acknowledges it.**

### Markup and secrets

- **Everything the app did not write goes through `$lib/utils/sanitize`**, including LSP hover,
  completion and signature documentation. `html-sinks.py` fails when its own sink list misses one.
  `docs/markup-sanitizing.md`.
- **A `class` is a stylesheet rule, not a label.** Untrusted markup keeps only the classes a
  renderer this app feeds emits.
  `docs/markup-sanitizing.md → Class Adoption and the Stylesheet`.
- **A request carrying a plaintext secret is refused rather than queued**, because the queue is
  persisted. `docs/reconnection.md`.

### Sessions, tokens and TLS

- **Passkeys, not a password.** MIKE stores no login password. A route that opens a session on any
  other proof is a regression.
- **A pairing code authorizes one registration and authenticates nothing.**
  `MIKE_ALLOW_PAIRING_LOGIN=1` is the one exception: it spends the code on the session instead of on
  a credential. `docs/passkeys.md`.
- **The rpID and origin come from the request**, so one install holds a different credential set per
  hostname. A bare IP address is refused as a relying party.
- **`--reset-passkeys` is the only way out of a lost device.** It deletes passkeys *and* sessions,
  and refuses a data directory a running server holds.
- **Session tokens come from `crypto/rand` and are stored hashed.** The cookie's `Secure` flag is
  decided per request, and logout clears with the flag it set.
- **`/api/sessions*` are session-authed, CSRF-guarded and never public.** Their responses carry no
  token.
- **A bearer token is a second credential with a narrower scope.** It authenticates only the routes
  in `tokenScope`, never falls back to a session cookie, and cannot mint or revoke tokens.
  Ceremonies and pairing: **`docs/passkeys.md`**. Storage and the Settings UI:
  **`docs/sessions.md`**. Issuance and the route allowlist: **`docs/api.md`**.
- **TLS is the only mode**, and a certificate is not the gate. Reachability is the listen address
  plus Host pinning. `docs/tls.md`.

### Release, licence and deletion

- **The release check is the only place where downloaded bytes become running code**, so it is
  opt-in and never applies itself. It refuses an install that is not an unpacked release directory.
  **`docs/auto-update.md`**.
- MIKE is Apache-2.0, and our licence does not change a dependency's licence. **No GPL/AGPL
  dependencies**; MPL-2.0 is fine (do not modify MPL-2.0 files); an Apache-2.0 dependency with a
  NOTICE requires its content in ours. Never remove a dependency's header or NOTICE. Build-only
  dependencies stay out of the distributed artifact.
- The rule is about what MIKE **links**: the programs the runtime image installs (podman, crun,
  runsc, git) are separate executables, not dependencies. Regenerate the notices whenever a
  dependency changes: **`docs/licensing.md`**. Each extension carries its own `LICENSE`, `NOTICE`
  and `THIRD_PARTY_NOTICES.md`.
- **Deleting a task is one path:** deleted events, every teardown step for its subtree, one prune per
  project its rows lived in, and one board broadcast. No caller states a subset of those steps.
- **Deleting a project deletes its tasks**, roots first, then its container, terminal session,
  worktree directory and the development extension rows beside its repository. The startup sweep
  skips running containers, so nothing else removes them.
- **Cleanup failures are reported, not fatal.** The leftover is logged by name.
- **`ON DELETE CASCADE` deletes rows, nothing else.** Containers, worktrees, branches and uploads
  are stopped by the deletion path, not by the schema.
- **A project's folder goes with it only when the row says MIKE wrote it — cloned or initialized — and
  the operator typed that folder's name.**
  `docs/storage.md → The one folder a deletion may also take`.

## Known Gaps — Do Not Trust These

- **A red `./...` is not your regression** until you reproduce it. `extensions/` is installed state,
  so an installed tree adds packages no gate covers, and on a clean checkout `./...` is green.
- **A green package is not proof** —
  `docs/testing.md → Go unit test environment`.
- **`deadcode` needs every main as a root.** `scripts/deadcode-check.sh` holds them, and a missing
  root reports live code as dead.
- **Some tests fail only under load** — read
  `docs/testing.md → Tests that fail only under load` before believing a red that names them.
- **Auto-summarization and `fitRequestToWindow` both need a reported context window.** A provider
  that reports none gets neither, so an oversized turn reaches it anyway. `docs/context-window.md`.
- **A `WaitDelay` bounds a subprocess's output pipes, not the child**; only a cancelled context
  bounds the child. A long-running subprocess needs both.
- **An LSP extension's `environment` check decides nothing** — no health verdict exists to read.
  `docs/extension-dependency-cache.md`.
- **A translation pack overlays `*.tmpl` prompts, not `prompts/skills/`** — skill bodies stay
  English. `docs/i18n.md`.

## Writing a Doc

`AGENTS.md` holds the general rule, `docs/<subsystem>.md` holds that subsystem's rules and
guideline, `docs/adr/` holds the decision and its proof. Put new detail in the file that owns it,
and name the one command that fails when the doc stops being true.
**`docs/documentation.md → What a doc owes the reader`**.

## Docs Index

Read the file before editing that subsystem. It holds the rules, the mechanism, the history and the
tests this file leaves out.

| File | Subsystem |
|---|---|
| `docs/adr/README.md` | what belongs in a decision record, its shape, and the index of the records that exist |
| `docs/performance.md` | the performance lane: what it measures, the board it seeds, the baseline ratchet, and the profiles it writes |
| `docs/configuration.md` | every env var, the flag twins, startup resolution, the archgate exceptions, the release packages |
| `docs/docker.md` | the three build stages, the gVisor bundle and its sidecar tree, the flags and volumes a container needs, first boot, the limits an operator meets |
| `docs/sandbox-runtime.md` | where a task runs, boot injection, the stale sweep, container environment, podman args, capabilities, mount policy, the git pointer pin, memory caps and admission, the per-container network relay and its flow ledger, the network allow-list, podman subprocesses |
| `docs/sandbox-bridge.md` | bridge connections, LSP session binding, wire IDs, payload limits, upload lifetime |
| `docs/skills.md` | the two skill roots a task is listed from, the paths it is told to open, same-named packages |
| `docs/confinement.md` | path jails, the no-project host jail, size and output caps, subprocess environments |
| `docs/locking.md` | keylock domains, accessor shape, lock order, watched waits, `sandboxMu` |
| `docs/context-window.md` | the prompt budget, what each trigger measures, the cause rule, the `minKeptTokens` floor and its notice, an unreported window |
| `docs/storage.md` | what is in `tx`, the schema and its DDL, `ON DELETE CASCADE`'s limit, stored timestamps, `schemaStep` stamps, file permissions, ID generation |
| `docs/git-operations.md` | command construction and execution fence, worktree layout, stash identity, ref/clone/hash fences, submodules, slugify |
| `docs/lifecycle.md` | construction order = shutdown order, the base-context registry, the TLS listener |
| `docs/api-contract.md` | who may talk to whom, frame shapes, route verbs, partial updates, diff contract, error vocabulary, headers, endpoint ownership |
| `docs/lsp-transport.md` | the `/api/lsp` socket's bounds, one ordered writer per workspace, exactly-once answering, the browser's wait ceilings |
| `docs/markup-sanitizing.md` | sanitizer deltas from DOMPurify's defaults, the sink audit, `Icon.svelte` |
| `docs/extension-lifecycle.md` | the install directory, install/build/delete/repair, SSE ordering, egress, capability gates, changelogs |
| `docs/extension-authoring.md` | the `_dev` namespace, the loaded copy, the authoring bundle, the create path |
| `docs/extension-tools.md` | contributed-tool grammar, the `url` grant and its loopback exception, the pre-save probe |
| `docs/mcp.md` | the pinned era and who enforces it, the caps, the declined capabilities, one attempt, the elicitation rule, the Test action |
| `docs/extension-dependency-cache.md` | the `dependency_cache` grant, `ro` mounts, `environment` check |
| `docs/subtask-schedule.md` | the paused branch, the unfinished-children rule, and which starter a child goes through |
| `docs/typography.md` | CJK font chains and how to verify them with pixels |
| `docs/testing.md` | test environment, teardown, e2e conventions, mock-LLM fixtures, load-sensitive tests |
| `docs/tls.md` | certs/SANs, distribution, proxy + `Host`, weak-password and cookie rules |
| `docs/sessions.md` | session storage shape, `/api/sessions*` responses, Settings → About UI |
| `docs/passkeys.md` | the two ceremonies, pairing codes, ceremony tickets, `--reset-passkeys`, the boot pairing banner |
| `docs/api.md` | the bearer-token surface: provisioning, the route allowlist, what each route does |
| `docs/threads-checkpoints.md` | branch vs snapshot layers, checkpoint pinning/restore, fork inheritance |
| `docs/commit-and-done.md` | what the click does, conflict arming, which files never get committed |
| `docs/auto-answer.md` | `Autostarted` provenance, which stops are answered from the parent, the advisory row |
| `docs/languages.md` | `language` vs `language_id`, `syntax` as data, identifier shapes, where language knowledge lives |
| `docs/i18n.md` | the derived-language rule, which pack is the UI language, catalog load and failure policy, pre-paint cache, locale offer |
| `docs/ui-extensions.md` | `/extensions` serving + CSP, channel handshake, install model |
| `docs/preview.md` | preview routes, ref rewriting, nav record, iframe isolation |
| `docs/agent-extensions.md` | adapter interface + events, the persisting event, WASM memory model, new-adapter recipe |
| `docs/navigation.md` | board + task-view arrow-key resolution |
| `docs/notifications.md` | the Review-arrival rule, the counts ledger, the permission policy |
| `docs/subtask-outline.md` | subtask row order and shape, the wave rule, the row's two lines, the row badge rule |
| `docs/link-rows.md` | project-row/task-card markup, click routing, known limitation |
| `docs/reconnection.md` | WS reconnect, the offline queue and mirror, which reads are bounded, in-flight truth |
| `docs/llm-streaming.md` | provider silence and what measures it, the per-provider ceiling, retrying a quiet provider, keeping the socket honest, the wire a provider is dialled on and what both lanes owe the caller, the model's sampler overrides and what a blank one sends |
| `docs/frontend-updates.md` | stale-asset detection, the build-id tag contract, prompt-mode worker, the day gate |
| `docs/auto-update.md` | the release manifest, the opt-in ladder, the install shapes that refuse, staging and restart |
| `docs/licensing.md` | the licence policy, what MIKE links, and the commands that regenerate the notices |
| `docs/logging.md` | the `pkg/logging` shape, the component vocabulary, the level policy, `TestSink` |
| `docs/adding-a-preference.md` | the recipes for a shortcut or a `*bool` preference |
| `docs/documentation.md` | what a doc is for, the four questions it answers, the nine rules of the docs gate, the long-sentence budget |
