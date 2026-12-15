# Extension lifecycle: install, image, delete, repair

The general rules that reach this subsystem are in `AGENTS.md → Security`. Dependency-cache grants have their own file:
`docs/extension-dependency-cache.md`.

## Install is atomic and answers as a stream

- The image is built **before** `store.Create` (`installInBackground`); a `type: lsp` entry with neither
  image nor Dockerfile is refused (`installNeedsImage`); a failure after `CheckoutExtension` deletes the
  checkout through a deferred guard. A directory with no row is listed by `GET /api/extensions/local` as
  installable under the manifest it shipped with.
- A **local folder may declare `"image"`** in its manifest (`ExtensionManifest.Image`). The one mapping
  `localRegistryEntry` carries it, because a folder has no registry index entry to carry one. It is never
  pulled at install, only on first sandbox start.
- `installDockerfile` treats a read failure as an error, never as "no Dockerfile". The update path refuses
  an LSP whose new commit ships neither, instead of keeping the previous commit's image under new code. A
  record that predates the rule is repaired lazily at `Create` (`persistDerivedImage` →
  `ExtensionStore.SetImageRef`).
- The three long-running operations (`POST /install`, `POST /install-local`, `POST /{id}/update`) answer
  as **SSE** streams (`streamOperation`). There is **no** build-progress route: build/update output
  reaches the browser as `build_progress` **task WebSocket** events (`types.WSTypeBuildProgress`, from
  `exec/loop_helpers.go`).
- `streamOperation` **keeps draining the operation's channel after the client goes away**, because the work
  runs in its own goroutine. A reader that stops reading strands it mid-flight: no row is ever written, and
  the name stays claimed in `inFlightOps`, which answers "install already in progress" to every later
  attempt with nothing in the UI able to say why. Test: `stream_client_gone_test.go`.
- `installInBackground` emits its **terminal event last**, after the rollback of its own checkout and
  after `inFlightOps.end`, because a client told "install failed" immediately re-lists or retries.
  With the event first, `GET /api/extensions/local` offers the ghost folder the rollback has not deleted
  yet and the retry is refused as already in progress. Test: `install_report_order_test.go` (20 rounds — one
  round passes whenever the removal happens to win).
- Tests: `backend/extensions/image_build_test.go`, `local_install_image_test.go`, `fake_podman_test.go`.

## There is no default image

The image is either what the record declares or what a successful build of the extension's own Dockerfile
produces; anything else is an error from `extensionImageSource` (`backend/extensions/sandbox.go`) with no
container created. `ubuntu:latest` behind an empty `image_ref` produces the worst failure a language
server can have: a container that starts, reports running and holds no server, so the editor's LSP never
resolves and nothing says why.

## The build context is created by this package, and it is the jail

`BuildExtensionImage` (`backend/extensions/image_build.go`) stages a temp context holding the Dockerfile
and the bridge at `sandbox/sandbox-bridge`, then runs
`podman build -t <ref> -f <ctx>/Dockerfile <ctx>`. It never uses the server's working directory as the
context.

- Both published extension Dockerfiles `COPY sandbox/sandbox-bridge`, so the context must contain that
  path — and building from the CWD lets an unrelated `.dockerignore` filter the bridge out of it
  (`no items matching glob … 1 filtered out using .dockerignore`), which breaks every language server at
  once.
- The context is also the jail: a Dockerfile fetched from a registry must not be able to
  `COPY data/kanban.db` or `COPY .git`, which the repo root as context would have allowed but for ignore
  rules written for a different build.
- `TestBuildExtensionImage_RealBuildSurvivesADockerignoreBelow` holds that against real buildah.

## Deleting an extension deletes its directory

`extensions/<author>/<name>` is not a cache: UI code is served from it, agent adapters' WASM and binaries
load from it, and `GET /api/extensions/local` lists it as installable.

- The browser half is the service worker: extension assets are cached `NetworkFirst` as the offline
  fallback, so `uiInjector.registerFromExtensions` drops the `kanban-extensions` cache whenever the
  installed set moved (`services/sw-cache.ts`) — a cached body is the extension's *previous* code, running
  in a frame the host armed and granted.
- That cache covers the `/extensions/` tree and nothing else. The matchers are
  `frontend/scripts/sw-routes.ts` — workbox answers with the **first** matching route, and it reads no
  `Cache-Control` (`cacheableResponse`'s status list is the only gate), so which URLs the worker takes
  over is decided there and nowhere else. `/api/extensions/...` is not the tree: `NetworkFirst` answers
  from the stored body whenever the network is slow, and an API answer about what is installed has no
  usable old version. Tests: `src/lib/services/__tests__/sw-routes.unit.ts`.
- A deleted row with its files still present is a deleted extension that keeps executing and returns under
  its own name with the manifest it was installed with.
- `removeExtensionFiles` (`backend/extensions/remove.go`) derives the path from the **stored record**
  through `extensionDir` — never from a request field — and the delete is contained twice: lexically
  inside the extensions root, and again with symlinks resolved (an `extensions/<author>` that links
  elsewhere must not delete what it points at).
- Because every reader derives the directory that way, `install-local` **refuses** a folder it cannot read
  back. A local install is materialized in place while the record stores the *slugged* author, so an author
  folder that is not its own slug would install "successfully" and then 404 every asset it serves (a
  translation catalog, a stylesheet, a UI module) with the extension installed and enabled. An emptied
  author folder goes too.
- Removal runs **after** the row delete, so an unremovable directory cannot make an extension
  undeletable; a failure is reported as `leftover` in the response (rendered by `ExtensionsTab`) and a
  `LEFTOVER FILES` log line, because invisible files are still served.
- `deleteExtension` (`backend/extensions/handler.go`) is the one path that takes an extension away —
  sandbox, scoped storage, row, then the files its record names. `HandleDelete` and the project deletion
  that owns a development row (`DeleteDevRows`) both run through it; neither states a subset of those
  steps, and neither answers with the other's status code.
- Updates are unaffected — `CheckoutExtension` removes the destination first.
- Test: `backend/extensions/delete_files_test.go`.

## A row that outlived its files is repaired at startup, from its own pin

A missing directory with its row present is an enabled extension that silently does nothing — a UI
extension's iframe 404s, so its document never boots or registers what it exists for, while
`GET /api/extensions` still reports it installed and enabled.

`RepairMissingFiles` (`backend/extensions/repair.go`) runs once at startup from `main.go` (off the boot
path, never joined to shutdown). It derives each directory through the same `extensionDir`, reads "no
readable `manifest.json`" as missing (a half-written checkout has a directory), and re-checks out **the
record's** pinned commit via `CheckoutExtensionContext` — never a newer one, which is an update the user
asks for.
A row with no `repo`+`commit` (`local` installs are materialized in place, so their files *were*
the install) or a name that is not a directory name is logged, not fetched. Detection is startup-only, so
files deleted while the server runs stay broken until the next start. Test:
`backend/extensions/repair_test.go`.

## A local install has no update path

`install-local` materializes in place — `installInBackground` points `targetDir` at the folder it found — so
the row and the folder are one thing, and the row records no `repo`+`commit`. Nothing then offers that row a
newer copy. `HandleUpdateImage` answers 400 for a row whose `install_source` is not `registry`, and
`repairRefusal` declines to restore it. The folder is the only copy there is.

Deletion follows the same derivation: `removeExtensionFiles` (`backend/extensions/remove.go`) removes the
directory for every row, local included. **Uninstalling an unpublished extension deletes the author's
working copy.** Copy the folder out first, or keep the source elsewhere and install from a copy of it.

A row under the development namespace is the case this path does not cover: it has no folder to
materialize and no folder to lose, because its bytes come from a repository the server made and a
project that outlives the row. `docs/extension-authoring.md` owns that loop.

### What an edit to the folder reaches

Nothing watches the extensions tree, so a change lands the next time a reader opens the file.

| Edited | When the new bytes are used |
| --- | --- |
| Anything served from the tree — UI module, entry document, stylesheet, catalog JSON | next request: `/extensions/` is a file server over the directory (`backend/server/routes.go`) |
| An i18n catalog | next extension-list load (`frontend/src/lib/i18n/load-pack.ts`) |
| A translated prompt template | next turn: `applyOverlay` parses the pack's files per render (`backend/prompts/overlay.go`) |
| An agent adapter's WASM or binary | next run: `loadWasmAdapter` reads it from the folder (`backend/agent/loader.go`) |
| An `llm` mappings file | next extension change, when `CollectLLMMappings` re-collects it (`backend/server/server.go`) |
| `manifest.json`, and everything derived from it | never — see below |
| An LSP server's own code, or its `Dockerfile` | only once the image ref is absent — see below |

`manifest.json` is read at install and stored on the row; only the install path, the registry update path
and the startup repair read it again, all of them through `readManifest` (`manifest_read.go`). That reader
reads and decodes and nothing else — each caller words its own failure, because which situation failed is
the actionable half of the message. `PUT /api/extensions/{id}` patches display text, config and sandbox
additions, and never opens the folder. A version bump therefore changes nothing, and neither does a
capability, a `config_schema` entry, an egress domain, a `file_types` list, a `css_url` or a contributed
tool's definition.

The service worker holds the `/extensions/` tree `NetworkFirst` (`frontend/scripts/sw-routes.ts`), so an
online browser asks the server; the stored body is only the offline fallback.

Two levers move what is derived from that snapshot without a restart:

- **Toggle the extension** (disable and re-enable, or save its configuration). `SetOnExtensionChanged`
  (`backend/server/server.go`) reloads the agent registry, re-collects the LLM mappings, re-resolves the
  prompt overlay and broadcasts `extension_change`.
- **Reload the browser tab**, which re-reads the installed list and re-registers the UI and CSS halves.

To land a manifest edit, delete the row and `install-local` again — with the folder copied out first. To
rebuild a local language-server image, remove the image (`podman rmi`): `persistDerivedImage` records the
ref after the first build and `ensureExtensionImage` builds only when the host lacks it.

`GET /api/extensions/check-updates` matches a row to an index entry **by name alone**, so a local row
sharing a published name is listed as updatable and the update it invites is refused.

## Egress and REST surface

- `POST /{id}/proxy` is the egress path an **extension's own script** calls; a contributed tool and the
  pre-save probe reach the network through the same policy in `extensions.Egress`
  (`backend/extensions/egress.go`). That policy enforces the manifest's domain allowlist beside the
  operator's configured address, resolves the manifest's header templates, refuses redirects and caps the
  response.
- **The proxy never echoes the upstream's `Content-Type`.** `proxyContentType` keeps `application/json`
  because that is what the client branches on, and answers `text/plain` for everything else, since the bytes
  are served from MIKE's own origin.
- The proxy route passes **no address grants**: loopback is reachable only for an address
  a person typed, which is `docs/extension-tools.md`.
- `POST /{id}/test-url` is a probe of an address a person is about to save: same policy, and it writes
  nothing, so it is classified as a request-scoped read (`server/sideeffects.go`).
- Routes: `/api/extensions` (list/get/update/delete), `PATCH /{id}/enabled`, `GET /registry`,
  `GET /local`, `GET /check-updates`, `GET|PUT|DELETE /{id}/storage` (the namespaced KV store behind
  `extHost.storage.*`), `PUT /api/extensions/{id}/dependency-cache`.
- Outbound HTTP goes through `backend/httputil/client.go`: `NewClient` follows redirects,
  `NewSingleAttemptClient` refuses them. The refusal is the security control — the domain allowlist is
  checked against the URL the caller asked for, so following a redirect reaches a host nothing validated.
  Don't build an `http.Client` at a call site. Test: `backend/httputil/client_test.go`.
- A call to a URL someone else chose is `httputil.DoOutbound` (`outbound.go`): it is the single place that
  builds the request, applies the caller's headers and reads the answer under `MaxUpstreamBodyBytes`. The
  `http` archgate rule is why `net/http` stays in `backend/httputil` and `backend/server`, and why a domain
  package holds a typed answer instead.
- The egress transport takes **no environment proxy** (`egressTransport` sets `Proxy = nil`): the peer of
  a proxied connection is the proxy, so the address rule would clear the proxy and say nothing about the
  extension's target. Test: `backend/httputil/egress_test.go`.
- Nothing here reaches the network until a person said yes, at install or at a development load: the same
  three conditions decide both, and `docs/extension-authoring.md → The access question` owns the load half.

## A byte read is consented as a suffix list

`fs.getBytes` is the one capability whose grant is a file format the core has never heard of. It is
described in `permissionDescriptions()` and deliberately left out of `DANGEROUS_PERMISSIONS`: it asks for
nothing the person did not put on screen, so it opens no install dialog and refuses no development load.

- **What is consented is the list, not the file.** `capabilities.ui.file_suffixes` is validated at install
  (`UIConfig.Validate`, `backend/extensions/manifest_validate.go`): a bare lowercase suffix — no dot, no
  slash, no duplicate. A value that could name a path is refused there rather than honoured later, so the
  list read in the dialog is one the byte route can only answer exactly.
- **The stored row is the authority in both directions.** The host reads its suffixes to decide whether a
  preview frame exists, and `GET /api/fs/read?kind=bytes` reads them to decide whether the bytes exist. Disabling the
  row stops serving; no request field, frame message or client-side list widens either answer.
- **A broad list is what the person is agreeing to.** An extension that declared `env`, `json` or `md` can
  have the opened file's bytes read by its own code, because the file it is showing is the file it asked for.
  The project-plus-task jail and the `.git` refusal still hold; per-file consent does not exist. Neither does
  a host-side sanity check on a format header — that is the extension's duty, and it is written down in
  `docs/extension-authoring.md`.
- **Which file is answered is the host's rule, not the route's.** `fs.getBytes` takes `side` alone; the
  project, task, path and ref come off the mount the person's click built
  (`frontend/src/lib/extensions/handlers/fs.ts`). The route asks only the suffix, the jail and the size,
  and never whether a preview is open. The frame is an opaque origin under `connect-src 'self'`, so it
  sends nothing out by itself — that needs a permission this section does not cover (`network.proxy`, or a
  preview page served with `preview.serveNetwork`).

Tests: `frontend/src/lib/extensions/__tests__/capability-consent.unit.ts` for the classification, and
`backend/server/handler_fs_bytes_test.go` for the refusal a suffix no enabled row declares. That the byte
read asks nothing is a fixture in each half of the paired consent test (`backend/extensions/consent_test.go`,
`frontend/src/lib/utils/__tests__/extension-consent-gate.unit.ts`). Those two are what fails if one side's
dangerous list drifts from the other's.

## LSP capability gates

`manifest.capabilities.lsp` — three gates, each toggled per extension in Settings → Extensions →
LSP Features, all **independent** of each other. `editor_enabled` and `tool_calls_enabled` default to
enabled; `chat_diagnostics_enabled` defaults to **disabled** (see below).

- `editor_enabled` gates the *browser's* LSP features: the server only stores and serves the flag, while
  `lsp-connection-manager.isLSPAvailable()` decides whether a channel opens. **It is not a highlighting
  gate**: `editor-language.resolveFile()` answers the file type, wire id and syntax profile from
  `extension-manager.getEnabledLSPExtensions()` (installed and switched on, gate or no gate), because a
  grammar is data the manifest shipped and the toggle is sold as "diagnostics, completions, go-to-definition,
  and hover". The gate reaches the rest of the editor as the single `ResolvedFile.editorLSP` field, which
  nothing but `isLSPAvailable` reads.
- `tool_calls_enabled` gates the *agent's* LSP tools and is enforced server-side
  (`ExtensionRegistry.IsToolCallsEnabledForFile`, checked before an LSP tool runs).
- `chat_diagnostics_enabled` gates the turn-boundary pass that hands the files a turn edited to their
  language server and feeds `publishDiagnostics` back to the model as an advisory. Enforced server-side in
  `exec.filterDiagnosticFiles`, which drops every candidate whose extension has not opted in, so an
  ungated workspace yields no files and therefore **no server attach, no handshake, no manifest-change
  recycle** — the pass never starts. The browser never reads it. **Its default is the opposite of the two
  above: absent means off**, because the pass costs a language-server round trip per edited file, so a
  fresh install diagnoses nothing until a person ticks the box per language. `ServerConfig.ChatDiagnostics`
  carries the verdict from the one `ExtensionRegistry.Lookup` a caller already makes, so no second read of
  the extension store decides it.

Neither agent-side gate routes anything: which server a file reaches is the manifest's `file_types[]`
(`LSPConfig.MatchesFile`), and a per-extension flag only filters that answer. With gopls off and tsserver
on, a turn touching Go and TypeScript files diagnoses the TypeScript ones alone. An LSP tool call needs
nothing from this gate either — `LSPRequest` calls `ensureDocSync` for itself, so `references`, `hover`
and `rename` still see the on-disk text with chat diagnostics off. Test: `TestFilterDiagnosticFiles`
(`backend/exec/diagnostics_test.go`), whose case "an extension that did not opt in contributes nothing" holds the flag.

## Changelogs

An extension may ship `CHANGELOG.jsonl` next to its manifest (one JSON object per line, oldest→newest:
`{"hash", "version", "description"}`), published to `<registry-base>/<author-slug>/<name>`.
`GET /api/extensions/check-updates` returns entries newer than the installed commit (anchored on the
first hash match); no match / no file / fetch error → empty `changelog` (best-effort, never blocks update
detection). UI: `.update-changelog` in the "Updates Available" section of `ExtensionUpdatesPanel.svelte`.
Key files: `backend/extensions/changelog.go`, `FetchChangelog` (`registry.go`), `HandleCheckUpdates`; the
rendered entries, their order and their hash chips are `ConfigModal/__tests__/extension-updates-changelog.unit.svelte.ts`,
and the row that must not wrap under a long name is e2e `extension-changelog.spec.ts`.

## UI injection scopes

Components call `renderSlot(scope, context)` on mount. Scopes → components: `task-card`→Card,
`file-editor`→FileEditor, `project-board`→Board, `task-chat`→TaskChat, `project-sidebar`→Sidebar,
`file-browser`→dir picker modal, `create-task`→CreateTaskModal. The extension *module* contract, the CSP
and the `exthello` handshake: `docs/ui-extensions.md`.

## Key files

`backend/extensions/` — domain types, `store.go` (SQLite), `registry.go`
(FetchIndex/FetchManifest/PullImage/BuildImage), `sandbox.go` (refcount lifecycle), `handler.go` (REST),
`changelog.go`, `manifest_validate.go`. `backend/lsp/extension_manager.go` — extension-driven LSP
discovery (LSP availability = installed extensions). Frontend:
`services/extension-manager.svelte.ts`, `ui-injector.svelte.ts`, `$lib/api/extensions.ts`,
`ConfigModal/ExtensionsTab.svelte` and the `Extension*` components beside it, whose Edit-dialog draft is
`ConfigModal/extensions-draft.svelte.ts`.

## Publishing a change an install can see

A registry entry pins one commit, and an install materializes that commit's whole extension subdirectory. A
pin therefore holds only while that commit still holds this content: the manifest the entry is projected
from, *and* every other file under `<type>/<name>/`. Any commit that changes a file there moves the entry to
HEAD on the next `python3 scripts/gen-registry.py`; a commit that changes nothing there leaves the pin where
it was, so a run that touches nothing stays stable. `--check` fails while the registry names an older tree
than HEAD, so a published pin cannot go stale quietly. `make test-gen-registry` runs both directions.

Nothing else has to change for a fix to reach a person. A git-pinned extension is offered an update because
the stored commit differs from the entry's (`HandleCheckUpdates`), not because the version moved —
`UpdateAvailable` is the fallback for a source the registry does not pin. Bump `version` when the Browse
card, the changelog and the image tag have to say something different too.

`featured` is the one index field no manifest declares. A curator sets it in `registry.json` itself and the
generator copies it forward from the previous file, so deleting the key by hand is the way to delete it.

## Checking this

`go test ./backend/extensions/` covers install, repair, deletion and the refusal that keeps a local install
from being overwritten.
`python3 scripts/gen-registry.py --check` answers for the registry text an install reads.
`make test-gen-registry` answers for the generator that writes it.
