# Confinement: paths, environments, sizes

The general rules that reach this subsystem are in `AGENTS.md → Security`. These are the mechanisms, and they hold for **non-sandboxed**
projects too because the server process enforces them.

## Where a task runs is decided by a single setting

- `project.sandbox_enabled` is the whole answer: **on** means every LLM-initiated action
  (`read_file`/`write_file`/`edit_file`/`bash`, the LSP tools, the agent adapter) runs in the container
  and a missing bridge is an error rather than a host fallback. The **off** case runs those actions on the
  host, because turning a project's sandbox off *is* the operator's decision about that project.
- `DANGER_ZONE=1` is the permission to make that decision. Creating a project with sandboxing disabled,
  or switching one to unsandboxed, is 403 without it (`cannot create project with sandbox disabled — set
  DANGER_ZONE=1 to allow`, checked in `backend/api/project.go` against the injected
  `sandbox.DangerZone` — never a `Getenv` at the gate). It never gates execution.
- The flag has a second, deliberate meaning: it decides what a host terminal is *given*
  (`term.hostShellEnv`) — `os.Environ()` with it, because that terminal is the operator's own shell and a
  scrubbed one cannot run their ssh-agent/registry logins. `agent.SafeAgentEnv` without it, because a
  project row is not a grant of `MIKE_ENCRYPTION_KEY` to a shell.
- `toolEnv.hostGuard` (`backend/exec/tool_dispatch.go`) refuses `read_file`/`write_file`/`edit_file`/`bash`
  when a sandboxed task's sandbox callback is missing: a missing bridge is an outage, not a licence to
  work on the host behind the container. The LSP tools resolve their symbol through the same reader
  (`toolEnv.reader`), never a direct `os.ReadFile` of the worktree path. Nothing jails an *unsandboxed*
  task: its worktree join is the host, so `..` and absolute paths go where they name, by design.
- Tests: `TestSandboxedTaskWithoutBridgeRefusesEveryHostTool` (one table, every tool),
  `backend/term/host_shell_env_test.go`, `backend/exec/sandbox_file_access_test.go`,
  `backend/api/project_test.go`.

## File endpoints: the project plus the task the request names

`backend/server/handler_fs.go`:

- `validateFSPath` takes the resolved worktree root (`fsWorktreeRoot`) and allows exactly that directory
  and the project checkout — **never the workspace dir**. The workspace holds every project's task
  worktrees, so a workspace root would let one project-scoped read, write or mkdir reach any task on the
  host.
- `?project=` and `?task=` arrive uncorrelated, so `requireTaskOwnership` ties them
  (`store.Task(project.ID, taskID)`) before either is honoured. `resolveWorktreeForFile` calls it too,
  because the preview asset root is derived from the same resolution and a preview token is read without
  a session.
- **`GET /api/fs/search` chooses its own search directory.** When the request names a task it walks that
  task's worktree, after checking the path stays under the workspace dir. A task that has never run has no
  worktree directory, so it walks the project directory instead, because that is where the task's files are
  until it starts. `go test ./backend/server/ -run TestFSSearch` is the check.
- Both jails go through `fsutil.Contained`, which needs the lexical path *and* the symlink-resolved path
  inside a root: a task with an rw bind mount can plant `link -> /etc` in its own worktree and a lexical
  check reads through it. The preview asset root calls it too.
- **A paste between two projects is two jails, never one.** `POST /api/fs/copy` and `/move` take
  `fromProject`/`fromTask` for the tree the paths come from; `project`/`task` stays the tree being written
  into. Each side is resolved by its own `fsScope`, built only through `fsRequestScope` or
  `fsScopeForTask`, so `requireTaskOwnership` and `requireSandboxAvailable` run per side and a container
  spelling is translated by its own project. Each `fsTarget.roots` comes from its own scope alone: merging
  the two lists lets the destination's jail answer for a source read. `go test ./backend/server/ -run
  TestFSCross` is the check, and `TestFSCrossPasteCannotReachBeyondEitherJail` is reachable without malice
  — a person may clone one project inside another's folder.
- **No file operation takes away a tree MIKE owns.** `fsutil.guardRemoval` refuses a project checkout, a
  task worktree, any folder holding one, and every registered project's path. One refusal serves the
  delete, the move and the rename: a move deletes its source, and a rename relocates it just as
  completely. The list comes from `fsDeletionProtections`, and it is never the jail. A move between two
  trees goes through `fsutil.MoveAcrossTrees`, which copies under `CopyTree`'s limits before it deletes:
  `os.Rename` succeeds between two trees on one filesystem and pays neither.
  `go test ./backend/fsutil/ -run TestMove` is the check.
- **The jail names a file, and the open is checked against that name.** `fsutil.Contained` answers about
  a name; opening it is a second syscall, and the task owns the directory the name sits in. So the name is
  `Lstat`ed first and the opened file compared with that — `fsutil.OpenVerified`, refusing with
  `ErrSwapped`, or `OpenChecked` where nothing else reads that stat. It refuses a name that is not a
  regular file (`ErrNotRegular`) rather than opening it, because opening a FIFO waits for whoever writes
  to it. A *link* at a name `Contained` returned is named `ErrSwapped` rather than an irregular file — a
  jail never resolves to a link, so that is a swap, and the log line is the only place an attempt shows up.
  Surfaces: the working-tree read, a preview asset,
  the untracked content of a diff, `GET /projects/…/git/diff/file`, the LSP document sync's read, and
  the public `/extensions/` file server (`noEscapeFS`), which answers with no session at all.
  A write to an accepted name takes the same care for the same reason: `WriteFileAtomic` refuses a
  link standing at the name, where `os.WriteFile` would follow it out of every jail. A new directory is
  the same race one level up: `os.MkdirAll` resolves the path it is handed, so `POST /api/fs/mkdir`
  creates through the contained `Lstat`+`Mkdir` walk over the request's own roots (`projectFSRoots`),
  which is what the no-project jail already does — `TestFSMkdirProjectScoped`.
  `openJailedFile` is the same rule with the response mapping on top, which both byte kinds of
  `GET /api/fs/read`, `/api/fs/download` and the archive listing use. A tree walked a name at a time is the
  same race at every entry: the folder download's archive (`writeTarOne`, whose header comes from the walk's
  own lstat) and the host paste (`copyFile`), both in `backend/fsutil/`. A swapped name there is how a file
  outside the project reaches the browser, or lands inside it where the task can read it. The content half
  of `GET /api/fs/search` (`contentReader.scanFile`) is the third such walk. It reads a worktree the task's
  own agent writes into during a run and answers the matched lines to the browser, so a followed link there
  is a read primitive, not only a disclosure. No `/api/fs` route has a container
  branch. A sandboxed project's worktree is a host directory the container bind-mounts, so the listing,
  `mkdir`, `git init`, the download and the paste are all host reads or writes of a tree the task
  writes. `TestFSRoutesOfASandboxedProjectActOnTheHostBytes` pins that, and
  `docs/api-contract.md → The Explorer's file routes act on the host bytes` holds the rule.
  Tests: `TestOpenVerifiedRefusesANameThatChangedUnderTheCheck`, `TestUntrackedReadTargetHandsBackTheFileItChecked`,
  `TestFSReadRefusesANameThatIsNotARegularFile`, `TestReadDocForSyncRefusesANameThatIsNotAFile`,
  `TestOpenCheckedCallsALinkAtTheNameASwapNotAnIrregularFile`,
  `TestWriteTarOneRefusesANameTheWalkNoLongerRecognises`,
  `TestCopyEntryRefusesANameTheWalkNoLongerRecognises`,
  `TestContentReaderRefusesALinkOrAnIrregularNameAtItsPath`,
  `TestFSSearchContentSkipsANameThatIsNotARegularFile`.
- **The byte kind of `GET /api/fs/read` is a host read like every other file route.** It asks the same
  questions in the same order. `fsRequestScope` jails the request, `requireNoGitSegment` refuses before the
  open, `openJailedFile` opens the working tree, and a `?ref=` reads the project checkout's object database.
  What it adds is a gate in front of all of them: a suffix no enabled extension row declared is refused before
  the jail is asked anything, so a file every file route can read is still not a file anything may preview. The
  refusal reads the stored row, never the request. Tests: `backend/server/handler_fs_bytes_test.go`.
- **A container spelling is translated before the jail looks at it.** `validateFSPath` turns
  `/home/sandbox/<project>/…` into the host file it stands for — `sandbox.ContainerToHost` against the tree
  the request names, `project.Path` when it named no task — and jails *that*. The spelling is not a host
  path, and a checkout can sit at `/home/sandbox/<its own name>`, where the two spellings are one string
  and an answer returned unresolved never had its links read. A project with no container, another
  project's mount and a lookalike mount name take the same refusal: none of them names a file here.
  The mount root is one value asked through `sandbox.MountRootPath()`, so the bind that makes the mount and
  the check that judges a request against it cannot be given two answers. `sandbox.SetMountRoot` aims it
  for one process and nothing else — no flag and no variable reaches it — which is how a test stages a
  checkout at the mount's own path instead of creating `/home/sandbox` on the machine running it.
- **The host→container half refuses instead of guessing.** `fsSandboxPath` converts against the root with
  its symlinks resolved — the root `fsutil.Contained` accepted the path under — and
  `sandbox.HostToContainer` answers `(string, bool)`. A `Rel` between two different trees does not fail, it
  steps out with `..`, and `filepath.Join` cleans that away into a sibling of the mount. A path outside the
  tree the request named yields no container path and the handler answers `fsutil.ErrOutside`, like any
  other containment refusal.
  Tests: `TestValidateFSPathMountShapedHostPathStillResolvesLinks`,
  `TestFSSandboxPathRoundTripsThroughSymlinkedProjectPath`, `TestHostContainerRoundTrip`.
- **Whether a `filepath.Rel` landed inside its root is `fsutil.RelInsideRoot` / `RelBelowRoot`**, never a
  hand-written `..` test: the two differ by `"."`, the root itself, and the loose `HasPrefix(rel, "..")`
  also refuses the legal name `..foo`. Lexical half only — a jail adds `Contained` for the symlink half.
- **A write goes through `fsWriteTarget` then `writeContainedFile`** instead of repeating the steps:
  `fsWorktreeRoot` → `requireSandboxAvailable` → `ContainerToHost` → `validateFSPath` are each the jail
  for the next, so a handler that drops one — or passes `""` where the worktree root belongs — writes
  outside the project and still compiles.
- **`GET /api/fs/read` takes a repository-relative path for every kind, so it jails the join.** The diff
  surfaces hold paths relative to the repository root and pass those. The handler refuses an absolute or
  `..`-stepping path, joins what is left to `fsWorktreeRoot`'s tree, and hands the result to the same
  `validateFSPath`. Each kind adds its own rule about what a response may *be*: one map of image
  extensions, which is the permission and the `Content-Type` at once, or one suffix list from an enabled row.
  A request therefore cannot aim the route at a file that would run in the browser.
  Two things follow from reading a file a task is alive next to. The name is `lstat`ed and compared with
  the opened file, because the task owns the directory the check just resolved. And `ref` reads from
  **`project.Path`**: the tree the request names is the project's, not the task's, since worktrees share
  one object database and a done task has no worktree left to name.
  `docs/api-contract.md → Reading one file: text, a picture, or bytes`.
- **A download jails every path of the batch it names.** `GET /api/fs/download` takes a repeated
  `?path=`: the host or container paths the listing handed the browser. Each one is settled through
  `fsRequestScope` then `fsScopeTarget` before any of them opens, so a selection whose last row leaves
  the project streams nothing. A `.git` row is refused — the listing hides one, so reaching it takes a
  hand-built URL — and so is a path above the folder the first path sits in, whose archive name would
  walk out of the folder that was clicked. Inside the archive `fsutil.walkTree` holds the rules, which
  is the walk a copy takes: symlinks are written as links and never read through, and irregular files
  are skipped rather than opened. `docs/api-contract.md → Downloading a file or a folder`.
- **A containment refusal answers `fsutil.ErrOutside` and nothing else**, because every file handler
  answers with `err.Error()` and `fsutil.Contained` names both the path it refused and the path a
  symlink resolved to. The two paths go to the log. A repository can carry a symlink, so repeating its
  target would let the requester read the server's directory layout out of a 400.
- **A task's uploaded file is a host write into that task's worktree** (`exec.WriteTaskFile`, landing in
  `.mike-uploads/`), so it is not the path above — there is no container to translate a guest path through.
  It runs the same `fsutil.Contained` check against the worktree root before the bytes go, because the task's
  own actions can plant a symlink at that name, and writes `0600` into a `0700` directory.
  `docs/sandbox-bridge.md`.
- **The file jail is two halves so a batch can share one of them.** `fsRequestScope` settles what the
  *request* decides (`fsWorktreeRoot` → `requireSandboxAvailable`), `fsScopeTarget` settles what one *path*
  needs (`ContainerToHost` → `validateFSPath`), and `fsWriteTarget` is the two in order for a write with a
  single path.
  `POST /api/fs/delete|copy|move|rename` (`handler_fs_ops.go`) resolves **every** path of the batch against
  the one `fsScope` before anything is removed or written, so a selection whose last row is outside the
  project moves nothing. No path can be checked against a tree other than the one the request named.
  These four run on the host filesystem for a sandboxed project too — the bind mount's bytes are there,
  exactly as `POST /api/fs/write` — which is why the translation, not the request body, decides the host path.
- **Two refusals live inside the jail and are still refused.** One is any `.git` component
  (`fsutil.ErrGitPath` — including a worktree's `.git` *file*, whose removal no in-worktree command can undo).
  The other is a tree root or its ancestor (`fsutil.ErrProtectedPath`: the project's checkout and the task's
  own worktree, directories this server created and tears down elsewhere — `docs/commit-and-done.md`). Both are
  answered **per item**, beside the path they happened to, because a batch is a person's selection and one
  wrong row should not cost the rest of it. Only a containment failure, which is the jail rather than one
  row's bad luck, fails the whole request. A nested `.git` directory is skipped by both the size walk and the
  copy itself, so a folder that happens to hold a repository does not drag it along.
- **A save cannot change the repository's own state.** `gitSegmentRefusal` holds the `.git` refusal for
  every route that changes a file: `requireNoGitSegment` answers it for `POST /api/fs/write` and
  `POST /api/fs/upload`, `POST /api/fs/mkdir` asks it of the resolved target, and the batch routes report
  it per row. A read still opens `.git`, so the
  execution fence, not this refusal, is what outranks a `.git/config` that was already rewritten
  (`docs/git-operations.md`). Because the listing hides the name, this is what stops a hand-typed URL:
  `docs/api-contract.md → The directory listing's ignored rows`.
  `go test ./backend/server/ -run 'TestFSWriteRefusesAGitPath|TestFSMkdirRejectsAPathInsideTheRepository'`
  holds those routes.
- **Every bound runs before the bytes** (`backend/fsutil/ops.go`). A copy walks its tree and refuses past
  `CopyMaxBytes` (64 MiB), `CopyMaxEntries` (5000) or `CopyMaxDepth` (32). The copy loop re-counts as it
  writes: the walk is the refusal, and the running total is the bound against a tree a task is still writing
  into. A copy that fails removes what it wrote, so a refused copy leaves no half-tree behind. The request's own bound
  sits beside it: at most `maxFSOpsBatch` (100) paths, and the `name copy`, `name copy2` search stops at
  `uniqueNameMaxTries` (200). Without them a paste of `node_modules` is unbounded work inside one HTTP request.
- **The one file route with no size refusal is the one that captures nothing.** `GET /api/fs/download`
  answers a folder with a tar.gz written straight to the response through one 32 KiB buffer, and the
  compression middleware passes it through. The tree's size decides how long that takes, not how much the
  server holds. What the request keeps is `maxFSOpsBatch`, which bounds its shape. A person asking for
  their own tree is asking for the bytes.
- Tests: `backend/fsutil/ops_test.go`, `backend/server/handler_fs_ops_test.go`, beside the ones above.

## The no-project host jail

`GET /api/fs`, `mkdir` and `init-git` carry **no** `project` — the directory picker, and with it adding a
project or cloning into a path. `POST /api/projects` with `init_repo` is the fourth writer outside any
project: `api.writeProjectFolder` mkdirs and initializes through the same `HostRoot`, so a project folder
MIKE creates stays inside the limit the picker that chose it obeys
(`docs/storage.md → The one folder a deletion may also take`).
`fsutil.HostRoot` (`backend/fsutil/hostroot.go`) jails them to `$HOME`
plus the directories the operator declared at startup (workspace dir, extensions dir), or to any host
path with `MIKE_ALLOW_ROOT_FS=1`.

- It is built **once** in `NewServer` and injected into `api.NewProjectHandler`, so the picker and
  project create cannot disagree about what was declared.
- **The two workspace rules are not one:** the workspace dir is never a root for a project-scoped
  request, and it **is** a root for the no-project jail, where there is no project to protect against.
- Deliberately absent from the roots: the data directory (it holds `kanban.db` and `data/tls/*.key`, so
  browsing it is a private-key read) and the registered project paths (human-typed locations in the DB;
  including them would let one session browse every path this install ever touched).
- The jail uses `os.Root` for open/stat — `..` and a symlink resolving outside are refused in the kernel,
  with no check-then-use window. Creation goes through a per-component `Lstat`+`Mkdir` walk rather than
  `(*os.Root).MkdirAll`, because os.Root refuses every path involving a symlink and its `*PathError` is
  not the jail's 403; the walk refuses with `ErrHostRoot` and names the link. Reads fall back to
  `fsutil.Contained` on that same refusal, which is what keeps an inside-root link
  (`~/go -> ~/storage/go`) browsable.
- A clone refusal happens in `prepareCloneTarget`, **before** any byte is fetched, so a refused request
  leaves no partial checkout. The jail reaches the picker only through a refusal: `GET /api/home` answers
  the home it opens at and nothing about the jail.
- **A container answers this jail by choosing `$HOME`.** The image's deployment sets `HOME` to the
  checkouts mount, so the root the picker opens at is the tree agents edit — `compose.yaml` and
  `.env.example` carry that pair.
- Tests: `backend/fsutil/hostroot_test.go`, `backend/server/handler_fs_hostroot_test.go`,
  `backend/server/server_hostroot_test.go`, `backend/api/project_hostroot_test.go`,
  `backend/server/handler_fs_sandbox_test.go`, `backend/server/handler_fs_upload_test.go`.

## Two host reads outside the tool path

- `ensureDocSync` (`backend/lsp/extension_manager.go`) reads the file it is about to
  `didOpen`/`didChange` **with the server's own privileges** — the one host read left after `hostGuard`
  refused the tool's own. Its `filePath` is a tool argument joined to the workspace, so
  `readDocForSync` runs it through `fsutil.Contained` and then opens the file that check named. Without
  the first half a `..`-escaping `path` on an LSP tool call or a diagnostics pass reads any file the
  server user can open. Without the second half, the text sent to a language server inside the task's own
  container is whatever the task put at the name afterwards.
  The read is bounded before it happens: `readCapped` reads the size `OpenChecked` answered, and refuses a
  body over the resolved file limit the manager was handed at startup (`NewExtensionLSPManager`), so this
  read costs that number and not the file. A refusal warns and the request goes unsynced.
- A project's `sandbox_dockerfile_path` is read at build time the same way, and it is checked **where it is
  accepted** (`checkHostPath` on create and `PUT`), against the jail the Dockerfile picker browses. The
  reason is the one `types.ValidateCommitHash` gives: the stored value is what the later read trusts and
  never re-checks.
- Tests: `backend/lsp/docsync_test.go`, `backend/api/project_dockerfile_jail_test.go`.

## The git side's two working-tree reads

`repoFilePath` (`backend/api/git.go`) jails `GET /projects/{id}/git/diff/file`, whose working-tree
read follows a link committed into the repo even though `git diff` itself answers from the object
database. `git.UntrackedReadTarget` jails the `?full=1` re-read behind
`GET /projects/{id}/tasks/{id}/diff/file`, whose path came from `git status` — which lists
`key -> ~/.ssh/id_rsa` exactly the way it lists a file. Its answer is **the open file**, not a path: the
listing's path and the content read are separate steps, and the worktree belongs to the task. Both reads
are size-capped at `maxDiffFileBytes`; past the cap the cached window plus `truncated` is the answer.
Tests: `backend/api/git_diff_file_path_test.go`, `git_diff_file_full_test.go`,
`git_diff_size_cap_test.go`, `backend/git/untracked_symlink_test.go`.

## Nothing is read or captured unbounded

- `MaxBodyMiddleware(httputil.MaxRequestBodyBytes)` in `Server.middlewareChain` bounds every non-GET
  body (GET is skipped so the WebSocket upgrades stay upgrades): a declared length over the cap is
  refused up front, a chunked one by the wrapped reader. Most handlers (`git`, `fs`, `task`, `thread`)
  decode `r.Body` directly rather than through `httputil.DecodeJSON`, which has its own limit and answers
  **413** rather than "invalid request body" when the body was simply big. The routes that carry a message's
  attachments read at `httputil.MessageBodyBytes(fileLimit)` instead, which boot derives from this deployment's file
  limit, so the body a middleware admits and the body a handler refuses are one number.
- Outbound reads are capped too: an extension's answer (`httputil.ReadUpstream`, applied by
  `httputil.DoOutbound`) buffers a bounded response and answers it with a type of MIKE's own
  (`proxyContentType`), never the upstream's. A contributed tool's answer is bounded twice over — the
  manifest's own `max_results` / `max_snippet_chars`, then `toolresult.MaxCaptureBytes` on the rendered
  text, the same number a command's output is held to (`docs/extension-tools.md`). An MCP tool's answer is
  bounded the same way, and one server-sent event is refused past `httputil.MaxUpstreamBodyBytes` rather
  than buffered (`docs/mcp.md`).
- A subprocess's output is bounded where it is captured, not where it is shown: `toolresult.Capture`
  (`backend/toolresult/capture.go`) is the writer a sandboxed `Exec` hands its command and
  `streamLineWriter` does the same for the host bash path, both at `MaxCaptureBytes` with a trailing
  marker naming what was dropped. `toolresult.Truncate` runs *after* the whole output is in memory, and
  `find /` would have cost the server the run. A capture writer always reports the full byte count: a
  short one makes `io.Copy` stop and lose the rest silently.
- A failure quoted to a browser is bounded as lines, not as one sentence. `subproc.Tail` keeps the last
  `AnswerTailLines` lines within `AnswerTailMax` bytes: it is what a failed clone hands the board to read.
  `subproc.Summarize` stays the shape for a message that is one line. `pkg/subproc/subproc_test.go` is what
  fails when either stops bounding its input.
- **What a tool hands the model is capped again, whichever way it ended.** `maxToolResultBytes` bounds a
  `bash` result *before* its failure reason is prefixed: a command that exits non-zero emits the same bytes
  as one that succeeds. A `read_file` window is bounded after its `offset`/`limit` cut. The capture limit
  bounds the process; this bounds the conversation. This cut lands past the capture's own trailing marker,
  so where the capture dropped bytes, its count is reported to the log at this cut instead of reaching the
  model. `backend/exec/output_limits_test.go` is what fails when a path skips it.
- **Every kind of `GET /api/fs/read` prices its ceiling before the open**, and one number names them all but
  the editor's: `maxEditorBufferBytes` for the text half, this server's file limit
  (`MIKE_FILE_SIZE_LIMIT_MB`, **`docs/configuration.md`**) for a picture and for an extension's bytes. Each
  answers 413 from `os.Lstat` for a working tree and `gitBlobSize` for `?ref=`, so a request for a 4 GB file
  costs one subprocess instead of 4 GB. The byte kind streams — `io.CopyN` to that same number, so a file that
  grew between the stat and the read cannot stream past it — and the text half holds, because the bytes decide
  two of its statuses. Tests: `backend/server/handler_fs_bytes_test.go`, and
  `handler_fs_alloc_baseline_test.go` for the streamed answer costing the response's bytes rather than the
  file's.
- What crosses the sandbox bridge is bounded the same way: `protocol.MaxFramePayload` is checked before
  `ReadFrame` allocates from the declared length, `protocol.MaxReadBytes` is enforced in the guest *and*
  on the host's chunk collector (a stale bridge must not be able to stream past it), and a sandboxed
  `bash` captures through `toolresult.Capture` exactly like the host path. Numbers:
  `docs/sandbox-bridge.md`.
- **An archive is bounded three ways, each before the bytes are held.** Walking one costs time
  proportional to the compressed file, so `archiveWalkBudget` bounds a listing or a member read off the
  request context. A deadline bounds the work and not the accumulation, so `archiveMaxEntries` bounds the
  rows a listing collects: gzip packs tar's 512-byte headers hard enough that a small file can hold an
  enormous number of them. A walk that runs out of either answers the rows it reached with
  `truncated: true`. A committed archive is held whole, because the reader needs bytes it can seek and git
  answers with an object's bytes, so this server's file limit bounds it — probed with `git cat-file -s`
  first and again by the bounded read. A working-tree archive is read through the open file and answers to
  no such ceiling, and one decompressed member is bounded by `archiveMemberBytes` — its own number, because a
  member's size is what a small file can explode to, which is no person's upload size. Tests:
  `backend/archive/archive_test.go` and `backend/server/handler_fs_archive_test.go`.
- **A folder's size is walked under a budget.** `GET /api/fs/stat` prices a folder with
  `fsutil.TreeUsageFor` under `fsStatWalkEntries` and `fsStatWalkTimeout`, so an enormous tree costs one
  bounded walk inside the request rather than an unbounded one. A walk that runs out answers what it
  counted with `partial`; a tree it cannot read answers nothing, because a floor and a lie are different.
  Tests: `TestTreeUsageForReportsAPartialFigureAtTheEntryCap`,
  `TestFSStatReportsAPartialFolderWhenTheWalkRunsOut`.
- Tests: `backend/server/body_limit_test.go` (drives `middlewareChain`, because an unwired middleware
  protects nothing), `backend/httputil/decode_json_test.go`, `backend/extensions/proxy_limit_test.go`,
  `backend/toolresult/capture_test.go`, `backend/exec/bash_stream_cap_test.go`,
  `backend/server/handler_fs_size_test.go`, `pkg/bridge/protocol/frame_limit_test.go`,
  `pkg/bridge/agent/committed_bridge_test.go`, `backend/exec/output_limits_test.go`.

## Subprocess environments: exactly three allowlists

Each belongs to one subprocess family, and each returns the **whole** environment because assigning a
bare list to `cmd.Env` *replaces* rather than extends; extras are appended last (`os/exec` keeps the last
occurrence).

- `git.Env` — `HOME`/`SSH_AUTH_SOCK`/`GIT_*`/`LC_*`/proxy/trust-store, because git needs the operator's
  own configuration and credentials to reach their remotes. The execution fence is appended after the
  inherited environment, so an inherited `GIT_CONFIG_COUNT` cannot decide how many of the fence's numbered
  keys git reads. A submodule fetch adds its own pinned `http.followRedirects=false` to that same list rather
  than trailing a second one beside it (`envWithPinned`).
- `sandboxruntime.PodmanEnv` — the XDG/DBUS trio rootless podman genuinely reads, plus `CONTAINERS_*`.
- `agent.SafeAgentEnv` (`backend/agent/env.go`) — the only source of `cmd.Env` for an adapter's
  subprocess (`runner.go`) and its `--list-models` probe (`loader.go`):
  `PATH`/`HOME`/user/term/locale/proxy/trust-store (+ `LC_*`) plus the adapter's own extras.
  `os.Environ()` leaked `MIKE_ENCRYPTION_KEY` via `/proc/self/environ` to an
  extension-supplied binary, so never `cmd.Env = os.Environ()` here; add a variable only if an agent
  genuinely needs it. The pairing code is no exception in the other direction: it is memory-only, so it
  is never in this process's environment to inherit.
- The six proxy variables every family needs are one set — `subproc.IsProxyEnv` — because the reason is the
  same for all three: a private remote or registry behind an egress proxy stops resolving without them.
  A proxy variable one family reads and the others do not (`NO_PROXY_HOSTS`, podman) belongs in that
  family's own list, not in the shared one.
- `os.Environ()` survives in exactly one sanctioned place: `term.hostShellEnv` under `DANGER_ZONE=1`,
  because there the shell is the operator's own.
- Tests: `backend/agent/env_test.go`, `backend/git/env_test.go`, `pkg/sandboxruntime/podmanenv_test.go`.

## The git author identity

`git.SetAuthorIdentity` / `git.AuthorIdentity` (`backend/git/worktree.go`) are process-wide and
accessor-only: there are deliberately no exported `GitAuthorName`/`GitAuthorEmail` variables, because the
boot writes the identity while tasks are committing. A project answers ahead of it, one half at a time:
`git.ProjectIdentity(row.GitAuthorName, row.GitAuthorEmail)` is the single place the two are layered, and
`git.Identity` is what a commit path carries.

- **The boot stamps the server half from the environment and from nothing else** — `stampCommitIdentity`
  (`main.go`) through `git.AuthorIdentityFromEnv`, which takes `GIT_COMMITTER_*` before `GIT_AUTHOR_*`,
  each half on its own. A container with no gitconfig has nothing for git to resolve by itself: unstamped,
  `GIT_AUTHOR_*` reaches the author only and the commit is refused with `Committer identity unknown`, so
  the stamped pair is what answers the committer half.
- **What neither the project nor the deployment names stays the repository's decision.** The stamp reads no
  git configuration, so an unnamed deployment keeps the identity a repository configures for itself. The one
  `git config --global` read is the check that refuses to initialize a repository when neither the stamp
  nor that config names a person (`resolveGitIdentity`, `backend/server/handler_fs.go`).
- **A commit's identity reaches git in both places git reads one from.** git takes the author from
  `GIT_AUTHOR_*` **before** it reads any config, so a value this server inherited outranks the
  `-c user.name=` a command carries. Emptying one is not unsetting it: git refuses `empty ident name`.
  So `git.CommandWithIdentity` / `git.RunWithIdentity` / `WorktreeManager.GitRunInWorktreeOutputAs` take
  the four variables out of the child's environment and put back only the halves the identity names. A
  half nobody named is **absent**, which lets the repository's config answer. Both sinks come from the
  one `git.Identity`, so args and environment cannot disagree.
- **A command with no identity of its own keeps inheriting the server pair**, which is how `git stash`
  (a command that writes a commit object and has no person naming one) gets an ident at all. Only the
  commit paths listed below pass an `Identity`; `git.Run` and `git.Command` stay as they were.
- **The fields are a project row's, with the row's grammar.** `git_author_name` / `git_author_email` are
  two nullable columns set half at a time by `PUT /api/projects/{id}`: pointer fields, so absent is
  "leave it" and `""` is "clear it". `types.ValidateGitAuthorName` / `ValidateGitAuthorEmail` are where
  the grammar lives: printable text under a stated cap, and an email `net/mail` parses as an addr-spec
  with nothing around it. Both are validated before the first write and refused naming the field.
  Settings → <project> is the only writer in the UI.
- **Host-side only.** Every commit MIKE makes is made by the server process. A task container writes no
  commit at all: the project's `.git` is mounted read-only into it, so `git commit` there dies at the
  object write. A project container's terminal is a person's own shell, and its identity is their
  gitconfig's — the container environment is only what was configured, so nothing is injected there.
- **Every screen that names a committer answers from the same pair**, through
  `git.ProjectAuthorIdentity`: the project's half first, then the server's, then one config reader the
  caller scopes. `gitAuthorOf` (`backend/api/git.go`) is its one caller in the API, and every caller
  hands it the row it already holds. The project's git status, the commit preview's metadata and
  `GET /api/projects/{projectID}/git-author` all answer from it; the last is what Settings shows as each
  identity field's placeholder. The dedicated route is there so that form does not pay for the
  status snapshot — a working-tree read, HEAD, the ahead/behind count — to ask who a commit is authored
  as. When nothing names an identity the pair is empty, and the form says so in words.
- Tests: `TestStampCommitIdentityPutsTheEnvironmentOnEveryCommit` (root),
  `TestGitAuthorOfReadsTheProjectsOwnRepository` and
  `TestHandleGitAuthor*` (`backend/api/`), `TestAuthorIdentityFromEnv*`,
  `TestProjectIdentityLayersEachHalfOnItsOwn` and
  `TestCommandWithIdentityReplacesTheInheritedIdentity` (`backend/git/`),
  `TestUpdateProjectGitAuthor*` (`backend/api/`), `TestProjectGitAuthorRoundTrip` (`backend/store/`), and
  `TestCommitAndMerge_CarriesTheProjectsOwnIdentity` (`backend/exec/`), which is the one that commits for
  real.

## The address a person typed is a network grant

Two origins of an outbound address exist, and they are not equally trusted. An address this server chose —
an update manifest, a configured provider — goes out through the ordinary client. An address a **person
typed** is the permission to reach it, and it is also a risk: a typo is a dial into this host.

- An extension contributed tool may contact only the origin stored in the `config_schema` property of type
  `"url"` its `request.url` names (`docs/extension-tools.md`).
- An MCP server may be dialled only at the URL its row stores (`MCPServer.URL`), which
  `types.ValidateMCPServer` has already reduced to an http or https origin with no credentials in it.
- Both go out through `httputil.NewExtensionEgressClientGranting`, whose widening is the same for both and
  narrower than it looks: **loopback only**, for the typed host alone, with the link-local metadata address
  and every other non-public range still refused even when named. Redirects are refused outright, so one
  registered address cannot become a proxy into the local network. The grant is per client, which is why a
  granted call gets its own transport with keep-alives off.
- Neither runs in a task container, so a project's Network Isolation says nothing about either. The Sandbox
  Configuration states that, naming the extensions and the MCP servers the project enabled
  (`frontend/src/lib/utils/server-tool-network.ts`).
- Tests: `backend/httputil/client_test.go` and `egress_test.go` (the grant, the refusal, the metadata
  address refused while named), `backend/mcp/era_test.go` (the same rule through an MCP dial),
  `backend/mcp/probe_test.go` (the Test action dials what the form holds and nothing else).

## Checking this

`go test ./backend/api/ ./backend/fsutil/ ./backend/sandbox/ ./backend/server/` covers the jails, the
two-way path translation and the caps. `make check-race` runs the same packages with the race detector,
which is where a jail that holds only under concurrency shows it.
