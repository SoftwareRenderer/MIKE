# AGENTS.md

When a rule changes, update the file that owns it. Keep this file short and point to the subsystem doc.

## Project Briefing

MIKE is a self-hosted, TLS-only kanban and LLM task executor. One Go binary serves the API, the board WebSocket, the SPA and the executor. Tasks edit per-task git worktrees. Sandboxed tasks run in gVisor containers through podman; projects with sandboxing disabled run on the host by explicit operator choice. The operator reviews the result in the browser.

## Repo Map

- `backend/` — Go server: API, executor, LLM client, git/worktrees, sandbox and extensions.
- `frontend/` — Svelte 5 SPA built with Vite to `frontend/dist`. Release binaries embed that build.
- `pkg/bridge/` — sandbox-bridge protocol and client. `pkg/sandboxruntime/` — podman/gVisor runtime.
- `extensions/` — installed extension state. Do not hand-edit it. Source is `../MIKE-extensions/`; its `registry.json` is generated.
- `Makefile` — build, run and test entry points. `data/` holds the SQLite DB, TLS material and traces. `prompts/` holds prompt templates and bundled skills.
- `Dockerfile`, `compose.yaml` and `.env.example` — deployment.
- Configuration comes from flags and the process environment. `.env` is a Compose/deployment input, not a file loaded by the Go binary. `make run` supplies a development-only encryption key. Host allowlisting can use `--allowed-hosts` or `MIKE_ALLOWED_HOSTS`; see `docs/configuration.md`.

## Non-Negotiables

- In this checkout, do not run Git write commands. The operator and harness own staging, commits, stash, checkout, worktrees, merges and cleanup. Read-only Git is allowed: `git status`, `git diff`, `git log`, `git show`, `git rev-parse` and `git branch --list`. Test helpers may use Git inside isolated fixtures.
- Never leave the server running after a crash or panic. Stop it first.
- `make check` is the general gate. Run it before claiming done, and run the relevant race, e2e or performance lane as well.
- For application Go package commands, use `./backend/... ./pkg/... .`. Never use `./...` for repository-wide scans. Script-specific Make targets are exceptions.
- For concurrency changes, run `make check-race`. It uses a fixed `RACE_PKGS` list. For a touched package outside that list, run `go test -race <package>` explicitly. `make check-race RACE_PKGS=<packages>` can override the list.
- Use `make run` for the background dev server and restart it after an e2e run.
- Verify tool output, not the expectation. Re-run the measuring command after a change and quote its result.
- Keep a visible not-done list in `TODO.md`. It is gitignored; durable plans belong in `docs/`.

Before editing commit, merge or delivery code, read `docs/commit-and-done.md`. Its staging, conflict, publish and Done invariants are subsystem-specific.

## Commands

```bash
make build                 # binary + frontend
make bridge                # rebuild the committed sandbox-bridge
make bridge-check          # verify the bridge stamp
make run                   # background dev server
make stop                  # stop it
curl -sk https://localhost:3000/api/config  # 401 JSON = up

make check                 # general gate
make lint                  # static checks
make test                  # Go + frontend unit tests
make test-go               # Go unit tests
make test-frontend         # frontend unit tests + gates
make test-diff             # touched Go packages
make test-frontend-diff    # affected frontend unit files
make check-race            # fixed race package set
make test-e2e [SPECS=chat-messages]  # needs MIKE_ENCRYPTION_KEY
make test-e2e-diff         # touched e2e specs
make sandbox-probe
make build-probe           # optional; pulls a builder image
make perf                  # optional performance lane
```

Use `make help` for the full target list.

- **Frontend:** `cd frontend && npm run check && npm run build`, then hard refresh. A developer's build serves `frontend/dist` from disk; no server restart is needed.
- **Backend:** `gofmt -w <touched files>`, `make build`, then restart. After any edit under `pkg/`, run `make bridge` and `make bridge-check`.
- A `-tags release` binary serves its embedded frontend. Verify a packaged artifact by unpacking it.
- Logs go to server stdout. See `docs/testing.md` for e2e logs, ports and teardown. The flight recorder can be inspected with `go tool trace -http=:8080 data/kanban.trace`.

## Project Contracts

Use the Go and Svelte best-practice skills for generic style. This section holds only MIKE's project-specific contracts.

### Backend contracts

- Resolve configuration once at startup: flags beat environment variables, and environment variables beat defaults. Hard failures name the variable. Soft switches and fallbacks follow `docs/configuration.md`.
- Use `pkg/keylock` with one named domain type per domain. Task and project IDs share an alphabet, so separate tables prevent domain fusion. Keep lock tables private and follow `docs/locking.md` for wait and lock-order rules.
- Register shutdown steps in construction order and register base contexts with reasons; see `docs/lifecycle.md`.
- Use `pkg/logging` for runtime diagnostics. Startup fatal exits in `main` use `log.Fatalf` before the serving cleanup path exists. Never use `log.Fatalf` on a `Serve()` error; run signal cleanup and exit 1.
- Use `httputil.Fail` or `httputil.Fault` for server faults and `httputil.JSONError` for handler-chosen validation refusals. See `docs/api-contract.md`.
- Decode partial updates into pointer fields. Use typed inbound frames and flat outbound maps. Put atomic multi-statement writes in `Store.tx`; see `docs/storage.md`.
- Start git only through `backend/git`: `git.Command`, `git.CommandContext`, `git.Run`, `git.CommandWithIdentity` and `git.RunWithIdentity`. Never start git with `os/exec` at a call site. See `docs/git-operations.md`.

### Frontend contracts

- Do not duplicate state that the server can answer. Read server-owned rows and windows back from the server or store.
- Keep IndexedDB access in `frontend/src/lib/storage.ts`; never touch IndexedDB from a component. Pre-paint `localStorage` hints and the `sessionStorage` reload guard are documented exceptions in `docs/i18n.md` and `docs/frontend-updates.md`.
- Format with the active locale, but keep sorting locale-independent. Never cache a locale-derived value at module scope. UI phrases are catalog keys in `$lib/i18n/en.ts`.
- Keyboard navigation must move real DOM focus. Project rows and task cards must be real links.

## Testing

- Use the cheapest lane that can stage the behavior: Go unit tests for server and pure logic, frontend unit tests for component and pure decisions, and Playwright only for browser or real-backend behavior.
- Do not write source-grep tests or skip a test because an expectation failed. Skip only for a prerequisite that global setup cannot provide, and name that prerequisite in the skip reason.
- Use `sandboxcheck.Require`, `RequireAvailable` or `RequireBuild` as appropriate in Go, and `requireSandbox()` in e2e. A host that cannot start a container skips with podman's reason; it must not hide a product failure.
- Config-modifying specs use the `isolated` project. A spec that runs an executor turn owns its project and releases its tasks.
- Read turns by row id with the helpers in `frontend/tests/e2e/helpers.ts`, not by row count or status alone. Filter dialog locators by content.
- Go tests use isolated fixtures such as `testServer(t)` and `t.TempDir()`, with no external network or unrequested sockets.
- A frontend test importing Svelte compiler macros must be `.svelte.ts`. Inject SQLite write failures with a `RAISE(ABORT)` trigger, not a production hook.
- After changing e2e setup or teardown, verify processes, ports and `/tmp`. Environment prerequisites and load-sensitive tests are in `docs/testing.md`.

## Security

Read `docs/confinement.md`, `docs/sandbox-runtime.md`, `docs/git-operations.md`, `docs/markup-sanitizing.md`, `docs/passkeys.md` and `docs/api.md` before security-sensitive changes.

- File endpoints stay jailed to the named project and task, with lexical and symlink-resolved containment checks. Never use the workspace root as a project jail. The no-project jail defaults to `$HOME` plus declared directories; `MIKE_ALLOW_ROOT_FS=1` is an explicit widening.
- Subprocesses use the `git.Env`, `sandboxruntime.PodmanEnv` and `agent.SafeAgentEnv` allowlists. Never pass the server environment wholesale at a call site. Other environment reads and exceptions are documented in `docs/configuration.md` and `docs/confinement.md`.
- A sandboxed task with a missing bridge refuses host fallback. `DANGER_ZONE=1` permits unsandboxed operation and host-shell environment widening; it never gates execution.
- Container arguments and capabilities go through `pkg/sandboxruntime`. MIKE does not use `podman commit`. Image builds use the fixed `BuilderGrant` and serialize preparation per image; the separate build limit bounds different images.
- Validate refs, clone transports and submodule addresses. Private submodule ranges require `MIKE_ALLOW_PRIVATE_SUBMODULE_HOSTS=1`; loopback, link-local and unspecified addresses remain refused, and redirects stay off.
- Extension egress goes through the proxy route. Sanitize untrusted markup. Refuse plaintext secrets in requests instead of persisting them in the offline queue.
- MIKE uses passkeys rather than login passwords. Bearer tokens have narrow route scope, and TLS remains the only serving mode. See `docs/passkeys.md`, `docs/sessions.md` and `docs/tls.md`.
- Task and project deletion use the single deletion path. `ON DELETE CASCADE` deletes rows only; cleanup failures are reported by name.

## Known Gaps

- A red `./...` is not automatically a regression. `extensions/` is installed state and can add packages outside the gate; reproduce before attributing it.
- A green package is not proof for code that runs only during a task. Use the race lane for concurrency changes.
- `deadcode` needs every main as a root. `scripts/deadcode-check.sh` currently omits `./scripts/perfprobe` from `ROOTS`; its gate does not cover that main until the root is added.
- Some tests fail only under load. Read `docs/testing.md` before treating a load-only red as a product regression.
- Auto-summarization and `fitRequestToWindow` need a reported context window. A provider without one gets neither.
- `WaitDelay` bounds output pipes, not the child. A long-running subprocess needs a cancelled context as well.
- An LSP extension's `environment` check has no health verdict. Translation packs overlay `*.tmpl` prompts, not `prompts/skills/`.

## Writing a Doc

`AGENTS.md` holds cross-cutting rules. `docs/<subsystem>.md` owns subsystem rules, mechanisms and checks. `docs/adr/` owns decisions and proof. Every indexed doc names a command that fails when its claims stop being true. Run `make docs-check` after documentation edits.

## Docs Index

Read the owning file before editing that subsystem.

| File | Owns |
|---|---|
| `docs/adr/README.md` | ADR format and index |
| `docs/performance.md` | Performance lane |
| `docs/configuration.md` | Configuration and startup resolution |
| `docs/docker.md` | Container deployment |
| `docs/sandbox-runtime.md` | Sandbox runtime |
| `docs/sandbox-bridge.md` | Sandbox bridge |
| `docs/skills.md` | Skill packages |
| `docs/confinement.md` | Path and environment confinement |
| `docs/locking.md` | Locking and waits |
| `docs/context-window.md` | Context-window budgeting |
| `docs/storage.md` | Storage and transactions |
| `docs/git-operations.md` | Git execution fence |
| `docs/lifecycle.md` | Startup and shutdown |
| `docs/api-contract.md` | API and frame contracts |
| `docs/lsp-transport.md` | LSP transport |
| `docs/markup-sanitizing.md` | Markup sanitizing |
| `docs/extension-lifecycle.md` | Extension lifecycle |
| `docs/extension-authoring.md` | Extension authoring |
| `docs/extension-tools.md` | Contributed tools |
| `docs/mcp.md` | MCP |
| `docs/extension-dependency-cache.md` | Dependency-cache grants |
| `docs/subtask-schedule.md` | Subtask scheduling |
| `docs/typography.md` | Typography |
| `docs/testing.md` | Test environment and conventions |
| `docs/tls.md` | TLS |
| `docs/sessions.md` | Session storage and UI |
| `docs/passkeys.md` | Passkeys and pairing |
| `docs/api.md` | Bearer-token API |
| `docs/threads-checkpoints.md` | Threads and checkpoints |
| `docs/commit-and-done.md` | Commit and delivery |
| `docs/auto-answer.md` | Automatic answers |
| `docs/languages.md` | Language metadata |
| `docs/i18n.md` | Internationalization |
| `docs/ui-extensions.md` | UI extensions |
| `docs/preview.md` | Preview routes |
| `docs/agent-extensions.md` | Agent extensions |
| `docs/navigation.md` | Keyboard navigation |
| `docs/notifications.md` | Notifications |
| `docs/subtask-outline.md` | Subtask rows |
| `docs/link-rows.md` | Project and task links |
| `docs/reconnection.md` | Reconnection and offline queue |
| `docs/llm-streaming.md` | LLM streaming |
| `docs/frontend-updates.md` | Frontend updates |
| `docs/auto-update.md` | Automatic updates |
| `docs/licensing.md` | Licensing and notices |
| `docs/logging.md` | Logging |
| `docs/adding-a-preference.md` | Preference recipes |
| `docs/documentation.md` | Documentation rules |
