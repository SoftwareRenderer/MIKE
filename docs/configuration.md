# Configuration: flags, environment, startup resolution

The general rules that reach this subsystem are in `AGENTS.md → Project Contracts`. This is the reference for every variable, flag, and the resolution process.

## Resolution

Configuration is resolved **once** at startup. Consumers receive the final decision and do not re-read variables.

- **Resolution Order:** Flag $\rightarrow$ Environment $\rightarrow$ Default. All values are resolved in `backend/startup` and injected as immutable values into consumers.
- **Failure:** Values that cannot be safely defaulted stop startup and name the variable or flag.
  `Resolve` performs no side effects; data directories and TLS material are created later.
- **Empty Values:** Ordinary set-but-empty variables are treated as unset. A provider-key entry named by
  a provider file is the exception: an empty value is reported by name.
- **Opt-in Switches:** Exact-value-1 switches stay off for other values and warn for non-empty values
  other than `1`. `MIKE_DISABLE_UPDATES` also treats `0` as a quiet off value.
- **Sandbox Cleanup:** `MIKE_SANDBOX_SKIP_STARTUP_CLEANUP` suppresses the stale container sweep; any non-empty value disables the sweep.
- **Access:** Configuration resolution lives in `main.go` and `backend/startup`. `main.go` also stamps
  git identity from `GIT_*`; subprocess filtering and the other environment reads are documented in
  `docs/confinement.md`.
- **Warnings:** Soft refusals use the documented fallback and are stored in `startup.Config.Warnings`;
  `main` prints them once at boot.

## One active server per process

MIKE's deployment model is one server in one process. Package-level configuration setters are
process-wide, not per-`Server`: `NewServer` installs the resolved message and sandbox limits, while
`main` installs logging, prompt-template, and git identity state. `prompts.SetOverlay` may change the
active pack during extension changes, but it still changes one process-wide overlay rather than an
overlay belonging to each server.

Do not run two active servers in one process with different configurations. The last setter wins for
every instance, and package-level sandbox and prompt state is shared as well; there is no isolated
multi-server configuration mode. Tests may build servers sequentially, but must shut each one down and
restore any global state they change before building the next. The boot wiring is covered by
`TestBootedServerEnforcesTheConfiguredMessageCeiling` and
`TestProcessWideMessageCeilingIsInstalledAtBoot` in `backend/server/body_limit_test.go`.

## Variables with a `--flag` twin

Eleven of the twelve flags have environment twins; **flags win**:
- `--port`/`MIKE_PORT`
- `--listen`/`MIKE_LISTEN`
- `--data-dir`/`MIKE_DATA_DIR`
- `--worktrees-dir`/`MIKE_WORKTREES_DIR`
- `--frontend-dist`/`MIKE_FRONTEND_DIST` (dev-only)
- `--allowed-hosts`/`MIKE_ALLOWED_HOSTS`
- `--log-level`/`MIKE_LOG_LEVEL`
- `--tls-cert`/`MIKE_TLS_CERT`
- `--tls-key`/`MIKE_TLS_KEY`
- `--file-size-limit-mb`/`MIKE_FILE_SIZE_LIMIT_MB`
- `--providers-file`/`MIKE_PROVIDERS_FILE`

One flag has no environment twin:
- `--reset-passkeys` (one-shot operation; deletes credentials)

`--reset-passkeys` is the only flag with one spelling: a variable that selects a wipe runs it at
every restart. Every other host path a deployment points at is readable from a container's
environment.
`--worktrees-dir` is a runtime override and is not persisted to the database.

## The table

| Env Var | Description |
|---------|-------------|
| `MIKE_ENCRYPTION_KEY` | Required. Combined with the `installation_salt` (written on first boot), it derives the AES-256-GCM data key once per process using argon2id. If the key is incorrect, startup fails and names the affected providers. |
| `MIKE_LOGIN_RATE_LIMIT` | Ceremony and pairing-code budget per client IP per minute (default `5`). Cannot be disabled; invalid values fall back to `5`. |
| `MIKE_ALLOW_PAIRING_LOGIN` | Exactly `1` lets a valid pairing code open a session on a browser that cannot create a passkey. One code still buys one thing: the session instead of the passkey. Closed, the code buys a registration and nothing else. **`docs/passkeys.md → Pairing-Code Sign-In`**. |
| `MIKE_REGISTRY_URL` | Extension registry index URL. Falls back to `https://registry.getmike.dev/registry.json`. Bare paths are resolved as local files relative to the CWD. |
| `MIKE_UPDATE_URL` | Release manifest URL. Falls back to `https://getmike.dev/download/version.json`. Must use `https` (except loopback) and include a host. **`docs/auto-update.md`**. |
| `MIKE_DISABLE_UPDATES` | Exactly `1` disables all release updates (checks, downloads, and installs). Overrides stored preferences. **`docs/auto-update.md`**. |
| `MIKE_TRUST_PROXY` | Exactly `1` enables `X-Forwarded-For` and `X-Forwarded-Proto` headers. Use only behind a trusted reverse proxy. |
| `MIKE_RESTRICT_MCP` | Exactly `1` freezes the MCP server registry; no servers can be added, edited, or removed via Settings. **`docs/mcp.md`**. |
| `MIKE_RESTRICT_STAT_RESET` | Exactly `1` prevents resetting cumulative token counters via API or Settings. |
| `MIKE_ALLOW_PRIVATE_SUBMODULE_HOSTS` | Exactly `1` widens the address screen a submodule URL is checked against to the private ranges, for a host whose git server lives on one. The loopback, link-local and unspecified refusals stay. **`docs/git-operations.md → Submodules`**. |
| `MIKE_PROVIDERS_FILE` | Path to the operator's provider file, which owns the provider list and freezes the provider settings. Defaults to `providers.json` inside the data directory — see Operator-supplied provider file below. |
| `MIKE_PROVIDER_KEY_<NAME>` | A provider API key, named by a provider file row's `api_key_env`. The family is captured once at boot; a file that asks for one that is unset or empty stops the boot naming it — see Operator-supplied provider file below. |
| `MIKE_LISTEN` | Socket address for the API. Defaults to `127.0.0.1`. Use `0.0.0.0` or `::` for all interfaces. |
| `MIKE_ALLOWED_HOSTS` | Extra comma-separated hostnames accepted in the `Host` header. `localhost`, `127.0.0.1`, `::1` and the listen host are accepted without being listed, so unset means loopback-only; the container entrypoint defaults it to `localhost`. Rejections result in HTTP 421. **`docs/tls.md`**. |
| `MIKE_EXT_MOUNT_ROOTS` | `os.PathList` of extra host roots that extension sandboxes may bind-mount. |
| `MIKE_LOG_LEVEL` | Log verbosity: `debug`, `info` (default), `warn`, or `error`. Invalid values cause startup to fail. |
| `MIKE_TLS_CERT` | Path to the certificate this server presents. With `MIKE_TLS_KEY` it replaces the leaf the local CA signs; both or neither, and a pair that cannot be loaded stops the boot. **`docs/tls.md`**. |
| `MIKE_TLS_KEY` | Path to the private key beside `MIKE_TLS_CERT`. **`docs/tls.md`**. |
| `MIKE_AGENT_PATH` | Absolute path to the `sandbox-bridge` binary. Tried before executable-relative searches. |
| `MIKE_RUNSC_PATH` | Absolute path to the runsc binary the task sandboxes run on. Resolved once at startup and pinned: podman is told to execute exactly this binary (`--runtime`), the relay's peer verification recognises no other, and `make sandbox-probe` reports it. An executable file or nothing; a value that is not one stops the boot. **`docs/sandbox-runtime.md → A container's network record`**. |
| `MIKE_BUILD_RUNSC_PATH` | Absolute path to the runsc binary the image-build lane runs on, for a host where one release carries task sandboxes and a different one carries buildah under runsc. Empty runs the build lane on `MIKE_RUNSC_PATH` — the single-runtime answer. **`docs/sandbox-runtime.md`**. |
| `MIKE_NETRELAY_PATH` | Binary that carries the internal `--netrelay` mode. Default: the server's own executable, which is the product answer; the override exists for a test binary, which has no main flags. An executable file or nothing. **`docs/sandbox-runtime.md`**. |
| `MIKE_SANDBOX_SKIP_STARTUP_CLEANUP` | Any non-empty value suppresses the boot sweep that deletes stale `kanban-sandbox-*` and `kanban-ext-*` containers. |
| `MIKE_MEMORY_BUDGET_PCT` | Percentage of installed RAM (default `90`) available for all sandboxes. Invalid values (outside `1-100`) cause startup to fail. **`docs/sandbox-runtime.md`**. |
| `MIKE_BUILD_OUTPUT_LIMIT_MB` | Disk cap of one image build's output directory, in whole megabytes (default `8192`). That directory holds the finished image as an archive beside the builder's own temp directory, so a build costs about twice the size of the image it produces. Zero, a negative and anything unparseable refuse the boot naming the variable. **`docs/sandbox-runtime.md`**. |
| `MIKE_BUILD_MAX_CONCURRENT` | How many sandbox image builds may run at once across projects. Unset or `0` is no bound (the default): the per-image in-flight table already stops two builds of one image, and the memory budget and the disk cap are per build. A negative and anything unparseable refuse the boot naming the variable. **`docs/sandbox-runtime.md`**. |
| `MIKE_FILE_SIZE_LIMIT_MB` | Largest file this server moves, in whole megabytes (default `20`): what a person attaches, what a diff paints as a picture, what an extension renders as bytes, and what a commit hands the archive reader. One number because those are one question. A negative flag or an unparseable/non-positive environment value refuses boot naming the source; a zero flag means unspecified. The browser reads the resolved value from `/api/config` rather than carrying its own copy. **`docs/api-contract.md → Reading one file: text, a picture, or bytes`** |
| `MIKE_GC_DRY_RUN` | Exactly `1` reports branch GC decisions without deleting data. |
| `MIKE_PPROF` | Exactly `1` serves `net/http/pprof` on `localhost:6060`. |
| `MIKE_FRONTEND_DIST` | **Dev only.** Serve SPA from this directory (default `./frontend/dist`) instead of the embedded copy. Refused in `-tags release` binaries. |
| `DANGER_ZONE` | Exactly `1` allows disabling sandboxing for projects. Does not gate execution. |
| `MIKE_ALLOW_ROOT_FS` | Exactly `1` allows no-project file endpoints (e.g., directory picker) to reach any host path. Otherwise jailed to `$HOME` and workspace/extensions dirs. |
| `GIT_AUTHOR_NAME` / `GIT_AUTHOR_EMAIL` | Who commits are authored as, as this server's identity. A project's `git_author_name` / `git_author_email` answers ahead of it; an unset half leaves the repository's own `user.name`/`user.email` to decide. **`docs/confinement.md → The git author identity`**. |
| `GIT_COMMITTER_NAME` / `GIT_COMMITTER_EMAIL` | The committer half of the same identity, taken before `GIT_AUTHOR_*` variable by variable. |

## Operator-supplied provider file

`providers.json` is a provider list the operator writes and the server reads once, at boot. While it
exists it is the provider list: the `providers` row of the config table is neither read nor written, so
removing the file and restarting returns what the install held before. Its path comes from
`--providers-file` → `MIKE_PROVIDERS_FILE` → `<data-dir>/providers.json`. Only an absent file at the
default location means unlocked. A file that the flag or the variable names, and then cannot be opened,
parsed or validated, stops the boot naming the path. The file carries no secret, so it is safe to
commit, back up, or bake into an image.

```json
{
  "providers": [
    {
      "url": "https://openrouter.ai/api/v1",
      "api_key_env": "MIKE_PROVIDER_KEY_OPENROUTER",
      "models": ["anthropic/claude-sonnet-4.5"],
      "concurrency": 2
    },
    { "url": "http://localhost:8080/v1", "models": ["llama-3.1-8b"] }
  ],
  "worker_provider": "http://localhost:8080/v1",
  "worker_model": "llama-3.1-8b",
  "utility_provider": "http://localhost:8080/v1",
  "utility_model": "llama-3.1-8b"
}
```

- A bare top-level array is the provider list with no default pair. An unknown top-level key is refused
  by name, and so is a file that lists no provider.
- `url` is required and must be `http` or `https`; a row needs at least one model; two rows may not share
  a url or an id. `agent://` rows belong to the extension registry and are refused here.
- `interface` is optional and names the wire that row's requests are written in: `openai` (the default) or
  `anthropic`. Anything else stops the boot, naming the provider. An absent key means `openai`, so a file
  written before the field exists loads unchanged. **`docs/llm-streaming.md → Provider Interfaces`**.
- **No plaintext key.** `api_key` is refused by name, pointing at `api_key_env` as the only spelling. Its
  value is a variable of the `MIKE_PROVIDER_KEY_` family, spelled in full. `backend/startup` captures the
  family once, by iterating the process environment there; `backend/config/providers_file.go` reads no
  variable itself.
- An `api_key_env` whose variable is unset or empty stops the boot, naming the variable, the provider and
  the file. What it holds is re-sealed with the box under the purpose the stored rows use, so the masking
  and `ProviderAPIKey` answer a file row exactly as they answer a stored one, and no plaintext copy sits
  in the cached snapshot.
- `worker_provider` / `utility_provider` match a row's `id`, `url`, `name` or `display_name`. Half a pair,
  a pair naming nothing the file offers, or a model the named provider does not list is a boot refusal
  naming the file. A row must list at least one model, so every pair can be checked.
- **Frozen surfaces.** `POST /api/config/test-connection` and a non-`agent://`
  `POST /api/config/fetch-models` answer 403. `PUT /api/config` still saves preferences but refuses a
  changed provider list, and `SaveModelContextWindow` returns without writing. `PUT /api/tasks/{id}` and
  the queued-message handler refuse a `llama_server_url` the file does not list.
- **A run dials only a listed endpoint.** `ProviderAllowed` is the one decision, and it is taken where the
  pair is chosen: `prepareTaskExecution` before the task row is claimed, and `applyModelSwitch` before the
  client is swapped. Every client, and the context-window probe behind it, then sits downstream of a
  checked resolution. A row written before the file arrived refuses at start rather than being re-pointed
  at the worker default; a person re-picks from the model selector.
- The browser reads `providers_restricted` from `/api/config` and shows the list read-only — no add,
  remove, drag, edit, Fetch Models or Test Connection — each dead control carrying the reason in its
  title. The chat and utility model selectors stay live, because a person may pick any provider the file
  offers.

`go test ./backend/config/ -count=1` holds the loader, the graft and the probes; `go test ./backend/exec/`
holds the dial fence.

## Reachability is not the certificate

Reachability is determined by `MIKE_LISTEN` and Host pinning (`MIKE_ALLOWED_HOSTS`), not the SAN set. See `docs/tls.md` for certificates and `docs/passkeys.md` for credentials.

## Distribution

`make package` creates `dist/mike-server-<version>-<os>-<arch>.tar.gz` and associated checksums/metadata. The version is derived from the git tag or the `VERSION` variable.

**Binary Properties:**
- Built with `CGO_ENABLED=0` (uses modernc.org SQLite).
- Archives are byte-comparable: sorted names, zeroed owner and group, no gzip timestamp, and every
  member's mtime pinned to the release instant. `docs/auto-update.md → The release instant`.
- The SPA is embedded into the binary via `go:embed`. In `-tags release` builds, `MIKE_FRONTEND_DIST` is disabled.
- The prompt templates are embedded the same way and the shipped `prompts/` directory still answers for
  its own names, so an install that loses a template still renders. `docs/i18n.md → Prompt templates`.

**Archive Layout:**
- `mike-server` (executable)
- `extensions/` (README only)
- `prompts/` (the templates a task is prompted from, and `skills/` — the skill packages it is offered)
- `sandbox/` (`sandbox-bridge`)
- `examples/` (the sample sandbox Dockerfiles; the server reads neither of them)
- Licences and README.

Extract, `cd` into the directory, and run.

The version is available via `/api/version`. Checksums are provided in `dist/sha256sum.txt`. See **`docs/auto-update.md`** for details on the update check.
