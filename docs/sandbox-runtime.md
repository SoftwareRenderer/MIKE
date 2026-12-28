# Sandbox runtime: boot, containers, podman arguments

The general rules that reach this subsystem are in `AGENTS.md → Security`. This is how the runtime implements them, and what was
measured on a real host.

## Where a task runs is one column

`project.sandbox_enabled` is the only record of where a task runs, and nothing re-checks it later. A
sandboxed task whose bridge is missing is answered with an error; it never falls back to the host. That
refusal is the whole boundary, so a fallback is the bug that removes it. `DANGER_ZONE=1` permits
*disabling* sandboxing for a project. It never gates execution.


## Boot configuration is a single injected value

- `sandboxruntime.Boot{SweepStaleContainersAtBoot, AgentPath}` is created once in `server.NewServer` from
  `startup.Config` and passed to `NewSandboxManager`, `NewExtensionSandboxManager`,
  `NewRegistryClientWithBoot` and `sandboxruntime.NewRuntimeWithBoot` — the last is the **only** Runtime
  constructor, ensuring there is no boot-less form.
- A default (zero) `Boot` value disables the host sweep, so a test binary or an ad-hoc caller cannot delete a live
  server's containers by forgetting a variable.
- An image build needs the bridge path too (the registry client stages it into the build context), which
  is why the boot reaches `NewRegistryClientWithBoot` and not only the two managers.
- Tests: `pkg/sandboxruntime/runtime_test.go`
  (`TestBootDeclinesTheHostSweepByDefault`, `TestAgentBinaryPathPrefersTheWiredPath`).

## Two availability probes, one sweep

- `Runtime.GVisorAvailable(tag)` is used by both `SandboxManager.checkAvailable` and the extension
  manager's probe — they must be consistent to ensure both task and extension sandboxes agree about whether
  the host can run gVisor. It is a **presence** probe: `runsc` in PATH, `runsc --version`, `podman` in PATH.
  Product availability stays with it, because a startup that started a container to find out would put a
  container launch on every boot.
- `Runtime.RunscVersion()` keeps the `runsc --version` answer for the life of the `Runtime`, so the boot log
  and the About row read one probe. It reports presence only: runsc prints its version even when the
  `gvisor-bin/` sidecars are missing, which is why `scripts/install-gvisor.sh` looks for them and runsc does
  not. `SandboxManager.GVisorVersion()` carries it to `/api/config` as `gvisor_version`, which Settings →
  About → System Info prints, or "Not installed" when no runsc answers. A server that never probed sends no
  field, and the row goes. `go test ./pkg/sandboxruntime/ -run 'TestRunscVersion|TestGVisorAvailable'` and
  `go test ./backend/config/ -run TestConfigResponseReportsTheGVisorVersion` hold both halves.
- `Runtime.ProbeSandbox(ctx, image)` is the second question — **did a gVisor container run?** — and answers
  it with one throwaway container: `GVisorCreateArgs`, `--network none`, no mount, no capability, `start -a`
  of `/bin/true`, removed in every path. The container is named `mike-sandbox-probe-<pid>`, outside the
  `kanban-sandbox-` family the boot sweep and the e2e teardown act on by name. An image the host does not
  have is reported as usable: the store answered, so the sandbox works and the missing image is someone
  else's failure (`ImageAvailabilityError`). Presence-only would miss the measured broken host: runsc
  installs fine on a nested/overlayfs root whose podman storage cannot initialise, and that host refuses
  every create with exit status 125. `scripts/sandboxprobe` exposes it as a command and
  `backend/testutil/sandboxcheck.Require(t, image)` as the test skip; `docs/testing.md → Go unit test
  environment` owns when a test may use them.
- `Runtime.CleanupStaleContainers(tag, nameFilter)` is the shared startup sweep that is best-effort and
  bounded to 15 seconds (prefixes `kanban-sandbox-` / `kanban-ext-`); neither manager should re-implement the
  logic for listing, parsing, and removing containers.
- `staleContainerNames` does not remove containers that are **running**: the sweep removes leftovers,
  never a live sandbox. If a container survives after its task row is gone, it survives a restart, which is why
  task and project deletion are the primary ways to stop containers (`docs/storage.md`,
  `AGENTS.md → Security`).
- `backend/sandbox`'s `TestMain` calls its own `cleanupStaleTestContainers`, which uses `podman rm -f` on every
  `kanban-sandbox-*` on the host, whether running or not — so a live server's task and project sandboxes are
  deleted by `go test ./backend/sandbox/` even when it runs no test at all. Running this package's tests
  beside a live server is therefore destructive. Scoping the sweep to a test-owned prefix would be the fix,
  but has not been implemented because not every test names its container `test-*`.

## The container environment

`containerEnvArgs` (`backend/sandbox/containerenv.go`) turns the project's Sandbox Configuration envs plus an
agent extension's declared `sandbox_env` into `-e` flags, project config appended last so it wins a
clash.

- **A flag like `-e NAME` without a value is not supported.** Every assignment comes from
  `types.SandboxEnvArgs([]types.SandboxEnv)` (`backend/types/env.go`), which can only emit `KEY=VALUE`
  and errors on a malformed key, and `Create` refuses the container on one. `podman -e NAME` copies the
  *client's* value of `NAME` into the container, so a project that declared a variable's name without a
  value would export whatever the server had.
- **The `exec` command does not accept its own environment flags.** The container create is the only place
  an `-e` is emitted: past the container name podman parses no more flags, so an exec-time `-e` names the program to run
  (`execCommandArgs`).
- Invent no other variable: no `PATH` (an `-e` overrides the image's `ENV PATH`, which dropped a
  custom image's tooling) and no container-wide `TERM` (the terminal sets `TERM` on its own
  `podman exec` in `shellExecArgs` — it belongs to the TTY session, not the sandbox).
- Tests: `backend/sandbox/containerenv_test.go`, `backend/sandbox/hostenv_test.go`. The last runs a real
  gVisor container and asserts a host variable reaches it **only** if allowlisted to the podman client —
  the probe variable must be one a host could set, or the test passes vacuously.

## Podman argument construction

`ValidateContainerPath`, `ValidateCapability`/`ValidateCapabilities`, `GVisorIsolationForCaps` and the
`GVisorCreateArgs`/`AppendCapabilities` pair live in `pkg/sandboxruntime`, next to
`ValidateProjectName`, and every caller that builds container arguments goes through them:
`extensions/mount_policy.go` calls them, `sandbox.Create` refuses before the container exists, and
`types.ValidateSandboxMount`/`ValidateSandboxAdditions` check a project's Sandbox Configuration on
create and `PUT` (400 naming the field).

- `GVisorCreateArgs` is the standard configuration that both builders use as a starting point (byte-identical up to their
  own `--workdir` / `--network none`). `AppendCapabilities` is the only way to append a `--cap-add`:
  it runs `GVisorIsolationForCaps` (runsc **and** `--cap-drop ALL`) first and refuses the whole grant
  otherwise, so no ordering mistake can reach podman.
- The name format is determined by the caller and is handled differently by design: a task rejects its whole
  capability list (a project row is operator configuration), while an extension sandbox ignores a single
  malformed name and grants the rest.
- Because a project row can predate the rule, `Create` refuses again at container creation rather than
  trusting stored config.
- **`--image-volume ignore` is in the shared preface.** An image that declares `VOLUME` makes podman create
  an anonymous volume for every container built from it, and `rm -f` leaves that volume behind. Each leftover
  spends one of podman's 2048 volume locks permanently; at 2048 the host refuses every create, including
  those of projects that declared no volume. MIKE owns no volume: every mount is a bind through
  `BindMountSpec`, and an explicit bind survives `ignore`.
- **`podman build` takes no `--runtime` flag** (`backend/extensions/image_build.go`), so an extension
  Dockerfile runs on the host runtime with podman's default caps — the one place "gVisor runs it" is
  not true.
- Tests: `pkg/sandboxruntime/podman_args_test.go`, `backend/sandbox/create_args_test.go`,
  `backend/extensions/sandbox_test.go`, `backend/api/project_sandbox_settings_test.go`,
  `TestTaskSandboxIsolatesWhatACapabilityGrantAssumes`, `TestBuildExtensionCreateArgs_CapabilityPosture`,
  `TestATaskContainerFromAnImageThatDeclaresAVolumeLeaksNone`,
  and each builder's `…BeginWithTheSharedPreface` test, which fails the day one re-inlines the posture.

### A task worktree's git pointer is pinned read-only

- **Every task container must have the pin established to start.** `sandboxruntime.WorktreeGitPointerMount` returns the
  `-v` pair that mounts `<worktree>/.git` read-only at `<mountPath>/.git`, and `sandbox.Create` appends
  it after the worktree's own mount. A container that cannot establish it is rejected.
- The worktree is bind-mounted `rw` and a linked worktree's `.git` is a plain file inside it, so the
  guest can rewrite it. That file names the gitdir every later **host** git command reads, and git
  executes configuration: `filter.<name>.clean` runs when git compares a file to the index, which is
  what the editor's gutter marks and the diff panel ask for. No configuration key closes that hole,
  because the config that executes is the one the pointer names — `git.Env` holds what the
  environment can pin instead (`docs/git-operations.md → One command constructor`).
- **If the git pointer is missing or is not a regular file, the container is rejected** rather than a mount skipped:
  a task worktree is always a linked worktree, so a directory with no pointer is not the shape `Create`
  was asked to sandbox.
- **Project containers do not receive a pin.** Their mount is the checkout itself and the terminal around it is a
  person's own, where `git commit` writes into the repository's `.git` directory by design. `IsProjectKey`
  is the switch.
- `sandboxruntime.VerifyWorktreeGitPointer` is the pre-flight companion to the mount: the pointer's
  `gitdir:` must name a directory **under** `<projectGitDir>/worktrees/` once cleaned. Text that keeps
  the admin prefix and walks out of it with `..` names a directory git reaches after its own cleaning.
  The check is omitted if `<projectPath>/.git` is not a directory — a project that is itself a
  worktree or submodule names its gitdir in a file, so the expectation does not exist for it — and the
  pin still applies there.
- **A populated submodule adds a second pointer of the same kind**, at `<submodule>/.git`, also inside the
  read-write mount. `sandboxruntime.SubmoduleMounts` pins each one read-only, and the container is refused
  when a pointer is missing, is not a regular file, or names a gitdir outside `<projectGitDir>/modules/`
  (`VerifySubmoduleGitPointer`, the twin of the check above).
- **Each ancestor directory of a submodule is bound too, in the worktree's own mode.** A bound path survives
  only because it is a mount point: write gives `EROFS`, unlink and rename `EBUSY` at any capability. That
  protection does not reach the directories above it. Pin the pointer alone and a guest renames
  `vendor`, then lays its own pointer down at `vendor/lib/.git`, where the next git command reads it. A
  submodule at the worktree root needs no ancestor bind: its parent is the container's worktree mount point.
- **The submodule's content keeps the worktree's mode.** `contentMode` is the mode the worktree was given, so
  a read-write worktree keeps writable submodule files and plan mode keeps them read-only. Only a `.git` is
  read-only regardless: it is never content. A mount that lies about its mode is worse than a writable one.
- **The set is derived, never remembered.** `git.SubmodulePaths` reads the task's own commit, so a container
  rebuilt for an operating-mode change, an extension-config change or a dead agent carries the same pins.
  A create path that cannot read the set declines the rebuild and leaves the running container alone.
- Tests: `backend/sandbox/git_pointer_test.go`, and `TestWorktreeGitPointerMountIsReadOnly`,
  `TestWorktreeGitPointerMountRefusesWithoutAPointer`, `TestVerifyWorktreeGitPointer` in
  `pkg/sandboxruntime/podman_args_test.go`, plus `pkg/sandboxruntime/submodule_mounts_test.go`.

### A task container's git is granted the worktree it mounted

- **Every task container gets the grant.** `sandboxruntime.GitTrustArgs` returns the `-e` entries that name the
  worktree's in-container path as a trusted directory, and `Create` appends them after the container's own
  environment. `gitTrustArgs` (`backend/sandbox/create.go`) is its only caller.
- The worktree reaches the guest as a bind mount, so its owner is whoever wrote it on the host — the server's uid, or
  the root of an earlier container. A git in the guest under another uid refuses every command it is given with
  `detected dubious ownership`, taking the model's diff, its staging and its log at once.
- **The grant names the path git names.** git compares a trusted directory exactly, so a parent of the repository does
  not cover it. The entry is the container's worktree path (`MountPath`), never the host path it was mounted from.
- **It continues the operator's numbering instead of restarting it.** A project that configured numbered git entries of
  its own keeps them, because podman keeps only the last `-e` for a name. `GIT_CONFIG_COUNT` is derived from the entries
  that will be read. A numbering this cannot read refuses the container: guessing costs either the operator's keys or
  the grant.
- **A project container gets none.** Its mount is the checkout itself and the terminal around it is a person's own, where
  a repository git refuses is news they want. `IsProjectKey` is the switch, as it is for the pointer pin.
- **This is not the server's grant.** The image grants the server's git every repository uid in `/etc/gitconfig`
  (`docs/docker.md`); that file is not in the sandbox image, so the container answers for its own git here.
- Tests: `pkg/sandboxruntime/git_trust_test.go` for the numbered form, the merge with a configured numbering, and the
  refusal; `backend/sandbox/git_trust_test.go` for a task container carrying it and a project container not carrying it.

### Capabilities are judged by shape, not name

`capabilityPattern` (`pkg/sandboxruntime/podman_args.go`) accepts `^[A-Za-z][A-Za-z0-9_]*$` and nothing
else, so a capability is a word and cannot be anything else.

- The structural validation is the primary defense. `--privileged`, `--cap-add` and `SYS_ADMIN ALL` are each *text a person
  or a manifest put in the capability field*, and each reaches podman as an argument to `--cap-add`, which
  no runtime makes safe. A name list would not help: the request is rejected because the value carries a flag, a space
  or a separator.
- `ValidateCapabilities` reports the first value it cannot accept, naming it, so the operator sees which
  entry was refused rather than a list of accepted ones.
- What a name *means* is decided elsewhere: `AppendCapabilities` refuses the grant unless the isolation
  posture is already there (`docs/sandbox-runtime.md → Podman argument construction`). The runtime is what the
  safety rests on: under `runsc`, a guest holding `SYS_ADMIN` still cannot write through a read-only bind mount,
  see a host PID, or bind-mount the host tree. A denylist of names was measured away as not being that boundary.
- Tests: `TestValidateCapabilityRule` (the table carries `--privileged`, `--cap-add`, `-v` and
  `SYS_ADMIN,ALL`), `TestGVisorIsolationForCaps`, `TestAppendCapabilitiesRefusesAnUnisolatedGrant`.

## What a task container binds besides its worktree

Three reads a task cannot do through the bridge still need a mount. All three are `ro`, and none of them
is configurable — what a person can widen is `SandboxMounts`, declared per project in its Sandbox
Configuration.

- `<project.Path>/.git` at its own absolute path, so git can resolve refs and worktree metadata from the
  worktree's pointer file.
- The bundled skill packages at `sandbox.SkillsMount`, from `sandbox.SkillsDir()` (`prompts.SkillsDir()`).
- The project's own skill packages at `sandbox.ProjectSkillsMount`, from `SandboxOpts.ProjectSkillsDir`.
  `ProjectOpts` fills it with `prompts.ProjectSkillsDir(project.Path)` — the same call the prompt builder
  makes, because the bind and the listing are one contract. `docs/skills.md → What must stay true`.
- Both skills binds are built by `readOnlyBindArg`, which emits **no mount** when the directory is
  missing: an optional directory nobody created is not a container failure. A directory that appears
  after the container exists is not bound into it — the container is created at run start and stopped at
  run end, so the gap is inside one run.
- Tests: `backend/sandbox/projectskills_test.go`, `backend/sandbox/git_pointer_test.go`.

## Extension sandbox mounts

`backend/extensions/mount_policy.go`:

- Host mounts must resolve inside the policy's roots: workspace dir, registered project paths,
  extensions dir, system temp dir, `MIKE_EXT_MOUNT_ROOTS`.
- **Only the extensions dir, the temp dir and the `MIKE_EXT_MOUNT_ROOTS` extras may be mounted
  read-write.** The workspace dir, the registered checkouts and anything borrowed from a project's
  Sandbox Configuration are forced to be read-only (`ro`). `MountPolicy.ForceReadOnly` does that
  regardless of what the manifest asks.
  Manifests are provided as text from the registry and the workspace holds every task's worktree.
- Container paths must match `^/[A-Za-z0-9._/-]+$` — `:` or `,` would rewrite the podman mount spec.
- Enforced on `PUT /api/extensions/{id}` **and** at install time: a manifest that self-grants a bad
  sandbox is rejected, not persisted.
- `ExtensionSandboxManager.MountPolicy()` adds the host paths every project declares
  (`ListProjectSandboxMountPaths`) as roots and pins anything under them — plus the workspace dir and
  every registered project path — to `ro`. `withExtraRoots` carries those pins, so widening the root set
  for one handler cannot un-pin another root.
- `MountPolicyForExtension` adds a grant only for its own extension, so an extension cannot self-grant one.
  The policy that install and `PUT` validate against never contains anyone's grant, but it does contain the
  borrowed roots: the read-only pin, not the root list, is what stops a manifest turning one into a write.
  `adaptProjectMounts`
  mirrors the *union* over projects (global paths like `/go` for everyone, task-root-relative ones only
  for their owning workspace), so a new project changes the mount set once instead of on every switch.
- An agent extension's mounts come from the grant a person saved for it (`docs/agent-extensions.md`),
  never from its manifest and never from a project's Sandbox Configuration, so `sandbox.Create` runs each
  of them through `types.ValidateSandboxMount` beside the project's declared mounts, before the
  availability probe. An entry with one end missing is skipped: it builds no mount.
- A granted directory that does not exist yet is created here (0755, the same as a project's own mount),
  which is what makes an `rw` grant writable inside the guest. No `:U` option and no userns mapping is
  involved, and the directory ends up owned by the server's user, which is what a rootless container's
  root maps to.
- Tests: `backend/extensions/mount_read_only_test.go`, `backend/sandbox/create_args_test.go`.

## Podman subprocesses

- Every podman subprocess comes from `sandboxruntime.PodmanCommand`/`PodmanCommandContext`, which set
  `Env: PodmanEnv()` and `cmd.WaitDelay` (`PodmanWaitDelay`, 10 s) together.
  `TestPodmanCommandIsTheOnlySpawnPoint` walks the tree and fails on any other podman spawn, because a
  spawn outside it has neither the WaitDelay nor the scrubbed environment. It bites because the bridge
  connection's LSP child inherits those very pipes.
- Where no caller can cancel, `subproc.Watch` reports instead of bounding: 30 s for container
  management, 2 min for `pull`, 5 min for `build`. The long-lived bridge `podman exec` is not watched,
  because a connection open for hours is not a slow operation. A wedged rootless podman holding its own
  database lock is otherwise a caller that never returns with nothing in the log naming what it waits
  on. This is the same instrument the git-family locks use: report, keep waiting. No podman operation
  has a deadline.
- Shutdown order follows from that rule — a session's shell dies while its container can still receive it
  — and the stage list itself is `docs/lifecycle.md → Shutdown Stage List`.
- Tests: `TestTerminalManagerClose`, `pkg/subproc/subproc_test.go`,
  `TestPodmanLabelNamesTheOperation`, `TestPodmanCommandSetsEnvAndWaitDelay` (the bound beside the
  constant it bounds), `pkg/sandboxruntime/podmanenv_test.go`.

## A project image builds inside a sandbox container

Why the build is a container and not a host `podman build`: `docs/adr/0002-…-over-a-commit-subtree.md`.
This section is the mechanism.

- **The context is a subtree of a commit, never a working tree.** `StageBuildContext` runs
  `git archive <commit> -- <root>` and writes the entries into the build's scratch directory, so untracked
  files — `.env`, a private key, whatever a person was mid-edit on — cannot be build input. The commit is
  `HEAD` of the project checkout, read once, and the Dockerfile is read from that same commit
  (`CommitFile`), not from disk. Symlinks, devices, fifos and hard links in the tree are refused rather than
  followed, and both the entry count (`fsutil.CopyMaxEntries`) and the byte total are bounded before a byte
  is written. The archive is piped from git straight into the extractor rather than held whole, so a large tree
  costs disk and not the server's memory. The extractor reads to the end of the stream, so an archive cut short
  fails the build instead of staging a smaller tree (`TestGitArchiveDrainsWhatTheExtractorLeftUnread`).
- **The default context is the directory holding the Dockerfile.** That is the smallest subtree that
  answers `COPY`, so a `COPY` of anything above it is refused with its line number, its source, and the
  field that would widen it: `sandbox_build_context`. The field holds a repository-relative path, stored in
  one spelling by `NormalizeBuildContextValue`. It never holds a host path. `/etc`, `~`, `$HOME`, a drive
  letter and any `..` segment are refused at the API, before a container exists.
- **The container is one-shot and its posture is narrower than a task container's.** Its grant is
  `--cap-drop ALL` plus `sandboxruntime.BuilderGrant`: the set the nested builder hands each `RUN` step. It
  reads **none** of the project's Capabilities — that row is about the container the agent runs in, and a build
  is not the agent. The project's memory limit and environment do come from the project. Every inherited mount
  is **read-only**, even a row that says `rw`. No port is published.
- **A build has a network, and it does not read `sandbox_network_isolation`.** That switch is about the agent:
  can the thing editing my code phone home. A Dockerfile installing its dependencies is MIKE's own plumbing
  doing what a person wrote, so coupling the two made the switch mean "your builds cannot install anything".
  The cost is this, and it is not repeated in Settings: an isolated project still has build-time egress. What
  stays bounded is what a build can *read*. Measured 2026-10-30 through the product's own arguments, a `RUN` step fetched a
  public page. A Go test reaches no network, so the permanent test
  (`TestBuildReachesTheNetworkEvenForAnIsolatedProject`) asserts the route exists even for an isolated project.
  A guest reaches the internet but **not the host's loopback**: the gateway is the CNI address, so a build
  cannot call MIKE's own API.
- **Three binds:** the staged context read-only at `/mike-ctx`, the
  output directory read-write at `/mike-out`, the base archives read-only at `/mike-base`. None of the three
  reaches a `RUN` step: the step's filesystem is the image being built, not the container running the builder,
  so a `RUN` that writes to a bind path fails with "nonexistent directory" — measured. The handoff is
  one-way in both directions: `RUN` reads the context only through what a `COPY` put in the image, and writes
  only into the image.
- **The grant is fixed, and it is tested as a whole.** `BuilderGrant` is the fourteen names the nested builder
  asks for. `BuildGrant` — `SETUID`, `SETGID`, `SETFCAP` — is the measured minimum inside it: each of the three
  is necessary, every pair failing at the `/proc/<pid>/uid_map` or `gid_map` write.

  Adding privileges is **not** monotone, and what breaks is a set with a *hole* in it. Docker's recommended
  defaults build, with or without `CHOWN`. A wide grant including `SYS_ADMIN` builds **until `CHOWN` is taken
  back out of it**, and then extracting the base layer fails at `lchown /etc/shadow`: a grant wide enough moves
  buildah off the user-namespace path, and that path needs `CHOWN`. Measured 2026-10-31, the recommended
  defaults **minus `KILL` and `NET_BIND_SERVICE`** fail at `setting "RLIMIT_NOFILE" limit to
  soft=1048576,hard=1048576 (was soft=524288,hard=524288): operation not permitted`. Denied the set it wants,
  buildah takes the path that also raises a hard limit, and a rootless gVisor guest cannot raise one without
  `CAP_SYS_RESOURCE`. `podman create` says which names it refused, and a successful create
  swallows the line.

  So a candidate grant is tested whole, never derived from a set that worked, and the shipped answer is a named
  constant nobody assembles. A build has no capability list to widen. A `RUN` step needing a privilege outside
  the set is a build this venue declines rather than one the list grows to cover, and `buildFailureHint`
  says exactly that instead of handing over buildah's line.
  `TestARunStepNeedingMoreThanTheBuildGrantSaysSo` holds the refusal through the product's own argument path.
  `make build-probe` re-runs the whole ladder and reports every grant it tried, its decisive stage measuring
  the shipped set; `pkg/sandboxruntime/buildprobe.go` holds the sets and the reading beside it.
- **A build books its memory the way a task turn does.** The amount is the limit the container is created
  with, and a project with no limit books nothing — one rule, not a second ladder. It is taken before the
  container exists and released when the build ends, after the context has been staged: a build that never
  gets room has started nothing and written one directory. The route in is an injected `MemoryAdmission`, because
  a build belongs to no task and the supervisor that charges a live container to the budget never sees it.
  A build that has to queue for a slot under `MIKE_BUILD_MAX_CONCURRENT` is waited for ahead of any of it,
  so a waiting build holds neither memory nor disk.
- **One preparation per image runs at a time, and whoever arrives mid-build waits for it.** The in-flight
  table in `backend/sandbox/image.go` is keyed by the resolved image ref. All three ways an image gets made
  reach it: a task's `EnsureImageForProject`, a terminal's, and the Build button's `BuildProjectImage`.
  Two builds of one image would book the memory twice and retag the same name over each other. Joining is
  decided **before the host is asked whether the image exists**: a rebuild leaves the bytes it is replacing in
  place, and a container started off those is what the wait exists to prevent. A waiter hears what the
  preparation announced and the lines after it, and takes its answer: a failed build is reported to it, not
  retried by it, and nothing is cached, so a later caller tries again. `buildProjectImageDirect` is the only
  builder, and only the holder of a key may call it — a builder that consulted the table would wait on itself.
  `TestEnsureImageForProjectWaitsForTheImagePreparationAlreadyRunning`,
  `TestMakeProjectImageAnnouncesThePhaseItWorksOn`,
  `TestBuildProjectImageJoinsTheBuildAlreadyRunning` and `TestImageOpJoinersShareTheInFlightResult` hold it.
- **A preparation is bounded by its own context, and the Cancel button cancels that context.** A task and an
  opening terminal wait behind a build, and closing a dialog has never stopped one.
- **The caller that holds the key records the context its work runs under, and `CancelImagePreparation` cancels
  that one.** Whoever started the build takes the failure, the way it takes any other failed build. Nothing
  starts the build again without being asked.
- **Both long podman subprocesses carry that context: the attached `start` and the pull.** `WaitDelay` bounds a
  subprocess's output pipes, and only a cancelled context bounds the child.
- **A build in flight is watched through the in-flight table, not through a log kept for the purpose.**
  `WatchImagePreparation` joins that preparation, hands over the phase it announced and every line after it,
  and reports how it ended. It starts nothing, and what a viewer missed before it arrived is kept nowhere.
- **A viewer that is too slow to keep up loses lines, and never stalls the build.** The queue is bounded and
  drops instead of blocking. A viewer that leaves stops its own reading and leaves the preparation running.
  Tests: `TestWatchImagePreparationCarriesTheRunningBuildToALateViewer`,
  `TestWatchImagePreparationLeavesTheBuildAloneWhenItsViewerGoes`,
  `TestWatchImagePreparationDropsRatherThanStallingTheBuild`,
  `TestCancelImagePreparationStopsTheBuildAndReportsItCancelled`.
- **The builder is nested buildah, and MIKE models no instruction.** Inside the guest: storage `vfs`, root
  and runroot under `/var/tmp/mike-build` (a `vfs` layer written under a guest tmpfs fails its own xattr
  reads), `bud --isolation chroot --pull=never`, flags before the context.
- **The builder's temp directory is the writable bind.** Every build since buildah v1.44 begins by mounting an
  overlay over the build context, and `$TMPDIR` is where that mount's upper lives. The guest takes only a tmpfs
  or a gofer filesystem as an overlay upper, and its root is the overlay gVisor mounted itself, so a `mount`
  there is refused with `invalid argument` before step 1. The guest command exports
  `TMPDIR=/mike-out/buildtmp` (`sandboxruntime.BuildTempDir`), the host makes that directory inside the watched
  output tree, and the guest never creates one, so a missing bind fails naming the path it could not find.
  `TestBuildsTempDirIsTheBindAndNotTheGuestsOwnRoot` holds the argv, `make build-probe` is the tripwire when a
  host's builder image moves, and docs/adr/0002 holds the measurement.
- **The builder ref floats, so the version that built is recorded with the build.**
  `BuilderImageDefault` is a `:latest` tag, fetched by the host only when it is absent, and the nested builder
  changes with it. `io.buildah.version` rides on the build's opening log line, so a build that stopped working
  is searchable by the image it ran on.
- **The file is read for its image refs and judged for nothing else.** `backend/sandbox/dockerfile.go`
  answers one question: which images must the host fetch. Every stage's base, and every `COPY --from` naming
  an image, deduped in file order — the guest never pulls, so a ref missed is a build that dies pulling it.
  The Dockerfile is untrusted text that builds inside gVisor, so MIKE does not read which commands it runs and
  does not ask a person to bless them: containment is the control. Everything the parser does not read is the
  builder's, and the file reaches the builder unchanged.
- **The nested builder image is fetched by the host, the way a base is.** `runBuildContainer` creates its
  container with `--pull never`, so that image cannot arrive any other way: `ensureBuilderImage` fetches it
  before the create and says so in the stream. `docs/docker.md → Limits an operator meets` for what that costs.
- **The instruction whitelist was measured away.** An earlier version refused instructions, flags and path
  shapes it had not read. The builder jails those shapes itself. It resolves a `COPY /etc/passwd` and a
  `--mount=type=bind,source=…` *under the context directory*, clamps an escaping `COPY ../x` inside it, gives a
  `--mount=type=secret` no secret store and `--network=host` no interface, and builds `ARG`, `SHELL`, `VOLUME`,
  `HEALTHCHECK`, `RUN --mount=type=cache` and multi-stage files. So the whitelist bought refusals
  and a false story about where the safety lives.
  `TestBuildAcceptsInstructionsTheSandboxAlreadyLimits` and
  `TestBuildRunsAMultiStageDockerfileOverTwoImages` hold the two halves.
- **A Dockerfile names images by registry spelling, so it cannot name one off this machine's store.** A short
  ref is qualified the way Docker qualifies it: `docker.io/library/…`. The local-store lookup
  (`ResolveImageRef`) is deliberately not applied to it, because that lookup exists for *stored* settings,
  where a short name really is a local build. Applying it to repository text let a tracked `FROM my-runner:1`
  copy any image on the host into the project — measured, no network involved. An image in the host's store is
  bytes no sandboxed process can reach. `TestBuildCannotNameAHostLocalImageByShortName` holds the rule. An
  explicit `localhost/my-runner:1` still builds, since that line is something a person reviewed.
- **Two refusals stay, each because MIKE would otherwise say something false.** `--platform`: the host
  pulls, so the build gets this host's architecture. `# escape=` with a non-default character: it moves where
  one instruction ends, so MIKE would read a different file than the builder does.
- **A base a `$variable` names is resolved, not refused.** MIKE hands the builder no `--build-arg` of its
  own, so a build arg's only possible value is the `ARG` default written in the same file. Measured: a stage
  that re-declares the arg bare sees that default with nothing passed in. So the parser reads the same line the
  builder reads, and fetches what it names. The archive arrives tagged with the qualified ref and with the
  file's own spelling, so the guest's second expansion finds it under `--pull=never` and nothing needs
  pinning. `TestBuildResolvesAnArgNamedBaseInASandbox` proves the two readings agree.
- **An `ARG` names a base only from above the first `FROM`** — that is the builder's scoping, measured on
  both engines. A default written below the `FROM` is empty inside the stage, for anything but a bare
  re-declaration, and it can never name the image a stage builds on. An `ARG` written with no `=` has no
  value, and a base naming it is refused by name — MIKE cannot fetch what has none. Defaults expand lazily,
  bounded, and never from the environment.
- **The artifact is pushed out as bytes; `podman commit` is never the path.** The guest's writes are
  invisible to the host's storage because `GVisorCreateArgs` sets `overlay2=root:self`, so a host-side commit
  would produce an image that silently omits every `RUN` step. The guest runs
  `buildah push … docker-archive:/mike-out/image.tar`; the host runs `podman load -i` on that file.
- **The load is ordered so a refusal costs the project nothing.** The build record is read off the loaded
  image *before* anything is retagged onto the project's name, so an image no MIKE build produced never
  holds it. The builder's tag is then dropped by **name** with `podman untag`. The image the build replaced
  is dropped **by id**, and skipped when that id is the one that just landed: a build whose base and steps
  changed nothing loads to its predecessor's id. `images -q` prints a bare hex id and
  `image inspect` prints the same id prefixed `sha256:`, so the comparison is `sameImageID`, and an exact
  string compare there reports one image as two and deletes the project's new image. Every removal is
  allowed to fail with a `Warn`, and the function's last act is to confirm the project's name resolves to
  the image it just built — with `--pull=never` on container creation, a lost name is a task that cannot
  start. `podman load` is also where the `mike.base-image` digests become durable: they are the answer to
  "which bytes", which a floating tag cannot give.
- **A refused load takes its image back out of the person's store.** `podman load` lands the archive under
  the name the archive carried. A refusal after that — an unreadable report, an unusable name, a missing or
  mismatching build record — would otherwise leave a whole image under `mike-build:latest`. No name reaches
  it, and nothing is ever asked to remove it. The removal is deferred, so no refusal path has to remember it,
  and it stands down the moment the project's own name lands on the image.
- **Only an image carrying MIKE's build label is MIKE's to delete.** `RemoveProjectImage` removes a project's
  name when the image under it carries `mike.build-cache-key`, and leaves anything else exactly where it is.
  The name is a spelling a person can put in `sandbox_image` themselves, and a pull they chose is theirs to
  keep. That proof is what lets a project be renamed without orphaning the image its old name held. It is
  also what lets a project whose Dockerfile field was cleared still lose its last build when the row goes.
- **The base image arrives as a gzipped archive, and leaves the scratch when the guest has read it.** The
  guest is never the one that fetches, so the host exports the resolved `FROM` ref with `podman save` and the
  guest imports it. The archive is a docker-archive under a gzip, written by this process rather than by a
  second subprocess. The plain file holds barely over a third of its own bytes: 138 MB against 52 MB on
  `node:20-alpine`, 8.1 MB against 3.8 MB on `alpine:3.20`. The gzip costs about 100 MB/s beside a build
  whose own steps take minutes. The pinned builder's own reader accepts it, because `buildah pull
  docker-archive:…tar.gz` imports to the id the plain file gives and `podman load` accepts the same file.
  docs/adr/0002 holds both numbers. Each base prints one marker line when its import finishes, and the host
  deletes that archive on the word. The guest never opens it again, and a file left there makes the peak the
  archives *and* the image archive rather than the larger of the two. A base the host does not have
  is pulled by the **host** through the ordinary qualified-ref path and handed in; the guest never pulls, and
  a base the host cannot fetch is a refusal naming the ref.
- **The build's cache key is `(commit, context tree OID, Dockerfile bytes, base refs)`**, stamped on the
  image as the `mike.build-cache-key` label and read back by `ImageCarriesBuild`. A tag that moves on the
  registry does not change that key. `mike.base-image` records the digests the build actually used, which is
  the only answer to "which bytes": MIKE pulls a base it does not already have, so a floating tag means "this
  host's copy" until something refreshes it.
- **Nothing survives a build.** One owner, one deferred block: the container and the scratch directory go
  on every exit, and a refusal counts as an exit. The archive is deleted as soon as it is loaded, and on a
  failed load too, which leaves the previous image in place. `kanban-build-*` is a boot-swept family and
  `SweepScratch` clears the scratch root at boot. That root is the **worktrees root**, never the data
  directory: a build must not be able to write beside the database or the TLS keys. A refusal leaves the same
  empty scratch root a success does, which
  `TestBuildRemovesItsContainerAndScratchOnEveryExit` checks. A cleanup failure is a `Warn` naming the
  leftover, never a fatal.
- **The output is watched, not trusted.** `Watch` samples the build's bytes every 2 s and stops the build
  past the cap; the in-guest store is uncapped by design (tmpfs rejected it), so the archive is the number
  supervised. The builder's temp directory is a subdirectory of that same tree, which is why it
  is a bind rather than a tmpfs: its bytes fall under the cap beside the artifact's. The cap is
  `MIKE_BUILD_OUTPUT_LIMIT_MB`, resolved once at boot and injected beside the scratch root; its default is
  8 GiB because that directory holds the image twice over — the archive first, then what the host's store
  grows by when it loads the archive. The build names the number on its own stream when it starts and again
  when the build trips it, because the log line is not on the reader's screen.
- **Two numbers are reported, because the cap covers one directory and the build writes four.** The capped
  figure is the output tree; the build's own footprint is the whole scratch directory, which also holds the
  staged context and the base archives MIKE wrote itself. Reporting only the capped one tells a person their
  build cost less than it did, so `BuildResult` carries both (`scratch_peak`, `output_peak`). A walk that
  runs out of its budget never decides the cap — the tick is skipped — and marks the reported figure with a
  `~`, because a floor is not a measurement. What no host path can report is the nested builder's `vfs` store
  inside the container's own writable layer: it is the largest write of a build, `podman inspect` has no
  `Size` field for a created container to ask it, and `ps -s` walks the store per sample. It is outside both
  numbers, and this is the sentence that says so.
- **A disk that plainly cannot hold the build is refused before it writes.** The context's bytes are known
  from `git ls-tree`, and a base's from the store's own `image inspect`. Each is asked of
  `fsutil.DiskUsageFor`, which reads the filesystem the scratch root lives on, and a refusal names the bytes
  needed, the bytes free and the path. A filesystem that cannot answer has no opinion rather than a refusal.
  The cap is not asked for up front: a build needing 200 MB on a machine allowed an 8 GiB cap is a build that
  should run.
- **How many builds run at once is unset.** `MIKE_BUILD_MAX_CONCURRENT` bounds it across projects; the
  default is no bound, because the per-image in-flight table already stops two builds of one image and the
  memory budget already prices a build. A person watching two builds fill a disk sets it, and a bound logs
  itself at boot while its absence does not.
- Tests: `backend/sandbox/build_e2e_test.go` runs a real build and checks three things — committed bytes
  reach the image, a `RUN` step's output survives the load, nothing is left behind. The gate-side tests are
  `backend/sandbox/dockerfile_test.go`, `backend/sandbox/buildcontext_test.go` and
  `backend/sandbox/build_test.go`. The cap is `TestScratchWatchStopsTheBuildPastTheCap` and
  `TestSetBuildOutputLimitMBDecidesTheCap`; its resolution is
  `TestBuildOutputLimitMBRefusesAnythingButWholeMegabytes`. `make build-probe` (`scripts/sandboxprobe --build`) re-measures the grant
  and sweeps its own `mike-build-probe-*` family, since it deliberately lives outside the product's sweep.

- **The project's image retires with its folder.** `SandboxManager.RemoveProjectImage` drops the name
  `ProjectImageName` carries when a deletion takes the checkout that image was built from, so an artifact no
  row can boot from is not left in the store. `images -q` is asked first: most projects never ran a
  Dockerfile build, and their deletion is ordinary. A project configured with an image of its own keeps it —
  that name was chosen outside MIKE and may be shared. The refusal half of the rule is
  `docs/api-contract.md → A project deletion may take the folder`; the tests are
  `backend/sandbox/remove_project_image_test.go`.

## A container's memory record, and what the user is told

- **Held memory is `anon + shmem` from `memory.stat`** — `sandboxruntime.CgroupMemory.HeldBytes`, the
  definition every number in this subsystem rests on. `shmem` carries the gVisor guest's RAM, so an
  `anon`-only reading reports a fraction of what a sandbox holds. `file` and `kernel` are excluded, and a
  missing `anon` line is *no data*, never 0 MB; a missing `shmem` line is 0.
- **`memory.peak` is not a source.** The high-water is MIKE's own: `MemoryTracker` keeps `peak` per
  container, raises it from each sample, never lowers it, and `Forget` drops it with the container.
- **Sampling follows the container, not the task's status** (`backend/stream/sandbox_stats.go`): a task idle
  with its container alive still holds RAM the budget must see. Only a container whose ID names no task row
  (the project's `proj:` terminal container) is skipped. Two ticks share one sampler — 500 ms to sample
  (`DefaultSandboxSampleInterval`, also the budget's clock), 2 s to broadcast a value that changed. The final
  reading is taken before the container is removed, so a run's peak is its high-water and not its last sample.
- `oom_kill` dies with the container, so `Stop` hands `(peak, oomKills)` to `Store.RecordTaskSandboxMemory`
  before the removal: the one writer of `tasks.sandbox_memory_peak_mb` and `tasks.sandbox_oom_kills`. An ID
  naming no row is a no-op, and a reading that produced neither number reports nothing rather than erasing a
  previous run. `UpdateTask` owns neither column but reads both back, so broadcasting the row it just wrote
  cannot clear a measurement taken during it (`docs/storage.md → The schema is created whole`).
- **A stored peak means *the last run*.** It estimates nothing and is used by no admission decision.
- **What needs a person's attention is decided once**, in `frontend/src/lib/utils/memory-stats.ts`: an OOM
  kill, or a peak that reached the limit. Running near the limit is pressure, not an alert — it colours the
  bar and the shield dot orange and asks for nothing. Red outlives the run because the numbers that produced
  it do.
- **A dismissal is a column on the task row**, not a record in the browser that clicked: `POST
  …/memory-alert-ack` through `Store.DismissTaskMemoryAlert`, then the task broadcast. It is the same path a
  status change travels, so one operator with a phone and a laptop sees one answer. The ack keeps the three
  numbers the alert showed and covers an alert when the limit matches and neither counter is worse, so a
  worse run announces itself again. The comparison is by numbers and not a timestamp: a container's counters
  only rise and `sandbox_stats` carries no time. A task that hits an identical cap in a later run stays
  dismissed — nothing on the row distinguishes the runs, and a per-container run token would re-arm it.
- Tests: `backend/sandbox/memory_peak_test.go`, `backend/sandbox/memory_accounting_test.go`,
  `backend/extensions/memory_accounting_test.go`, `pkg/sandboxruntime/memorystats_test.go`,
  `backend/stream/sandbox_stats_test.go`, `backend/api/task_memory_alert_test.go`,
  `frontend/src/lib/utils/__tests__/memory-stats.unit.ts`,
  `frontend/src/lib/components/__tests__/{task-header-sandbox-dot,sandbox-panel-memory,card-memory-pill}.unit.svelte.ts`.

## The memory budget: what admits a task, what pauses one, and what it can take back

- **One rule**, in `exec.MemoryGate`: `mikeMB + reservations + candidate ≤ capacity`. `mikeMB` is what MIKE
  itself costs — every container it started plus its own process. Capacity is
  `MIKE_MEMORY_BUDGET_PCT` (default 90) percent of **installed** RAM, computed once at startup in
  `backend/server` and handed to the gate, to `ConfigStore.SetMemoryBudget` for the About tab and to the
  startup log line. `/proc/meminfo` has exactly one reader in the tree (`meminfoMB` under `readMeminfoMB`),
  and `/proc/self/status` likewise (`selfRSSMB` under `readSelfRSSMB`).
- **`mikeMB` is the sum of three accountants** (`memoryBudget.Measure`). It counts task containers and the
  project-level `proj:` terminal containers (`SandboxManager.MemoryAccounting`, over the `active` map
  that holds both), the extension sandboxes (`ExtensionSandboxManager.MemoryAccounting`), and the server
  process itself (`selfProcessAccountant`, `VmRSS` — no cgroup, so held and charge are one figure). An
  unreadable `VmRSS` adds nothing and warns once, not once per tick. Each container costs `max(held, cap)`
  (`sandboxruntime.ChargeMB`): a capped container pays its cap, an uncapped one what it holds, an unreadable
  one its cap alone — "unreadable" is not "free". Caps are recorded at container creation (`capsMB`,
  `extensionSandboxState.memLimitMB`), because the row that carried the limit can change while it runs.
- **`heldMB` travels with `mikeMB` for the log, not the rule.** The gap between them is what makes a
  `paused (frees 2048 MB)` line readable when the container behind it holds 25 MB.
- **The reservation a task acquires lives only across the container's creation.** `acquireMemSlot` reserves
  the project's configured limit — the cap the container is about to get, never a mean of other tasks'
  history — and `confirmMemReservation` spends it once `Create` has registered the container.
- **A non-sandboxed run books the same number and keeps it to the end of the run**, because its agent CLI is
  memory MIKE started with no cgroup to measure. An uncapped project reserves 0 and is admitted only while
  the budget is *under* the ceiling.
- `RunningSandboxedTasks` lists only sandbox-enabled projects, so a host run's reservation is one the
  supervisor cannot give back — it returns when the run ends, and only then.
- **An unread host is never read as an empty one.** If `MemTotal` or `MemAvailable` is missing, the tick
  reports "not measured" and the gate admits on its reservation ledger rather than admitting everything.
- **Pause is the last resort and picks the cheapest victim**, one per tick; a task with no live container is
  costed at the reserve the budget already carries, never at zero. Trigger 1 is a non-empty queue; trigger 2
  is `MemAvailable` under 5 % of `MemTotal` (`memoryAvailableFloorPct`), which pauses with an empty queue and
  logs at `Warn`, naming the task and what it waits on. Resume happens only when
  `InUse() + reserve ≤ capacity`, so a resume cannot immediately re-queue.
- **A queue with nothing in flight is the wedge.** Every megabyte the budget counts can belong to a
  container of a task waiting on a person. Their reservations went back when they went idle, no user action
  is coming, and the pause pool (`inFlightStates`) has no victim.
- **The supervisor can take such a container back, and `reclaim_idle_sandbox` decides whether it may.**
  The preference lives in Settings → Task and is off unless stored true.
  `ConfigStore.ReclaimIdleSandbox` is read on the tick that decides, so the setting needs no restart.
- **It runs only after the in-flight pause branch declined for want of a victim**, one container per tick,
  the idle-longest first. A candidate comes off the supervisor's clock alone: idle past
  `defaultIdleSandboxGrace` (5 min) and held by no terminal session.
- **`MemorySupervisor.reclaimIdleSandbox` picks and `TaskExecutor.reclaimSandbox` releases.** The action
  reads the row before podman is touched: a start that landed in between refuses the release, and so does a
  charge with no task row behind it. A refused candidate does not spend the tick — the next idle one is
  asked. A task that lost that race is healed by `recoverBridgeForTask`, which creates the container from
  scratch when it is gone.
- **What is taken back is the container only, and it is silent.** `status`, `execution_state` and
  `memory_supervisor_paused` keep their values: a pause would arm the auto-resume and start a turn nobody
  asked for. No note is recorded, so the task reads exactly as it did.
- **`Stop` still writes the run's final peak**, so the card's memory figures survive the release.
  `sandbox_stats` follows containers, so the panel falls back to that recorded peak, as it does after any
  stop.
- **What the task loses is what lived inside the container** — installed packages, `$HOME`, `/tmp`, a
  daemon it started. Forwarded host ports are ephemeral per create, so a published port gets a new URL. The
  worktree, its `.mike-uploads`, git state and checkpoints are bind-mounted and unaffected.
- **The idle clock is the supervisor's own observation, not a column.** `updated_at` moves on unrelated
  writes, and `moved_at` predates every turn since the card last changed column. Neither one answers "how
  long has this container been waiting".
- **`idleSince` stamps a container the first tick that sees it not in flight**, and keeps stamping while the
  preference is off. So switching the preference on asks which containers have waited over five minutes,
  instead of waiting five more.
- **The clock drops a container that goes away**, which is what makes a recreated one a new arrival. A
  restart restarts the clock; that errs towards leaving a container up.
- **A live terminal holds its container** (`TerminalManager.HasSession`, wired in `backend/server`). The
  shell inside belongs to the person who opened it, and a closed tab is not permission to kill it.
- **A charge with no task row is nobody's to take** — the project's `proj:` terminal container stays up.
- Tests: `backend/exec/memory_supervisor_test.go` (the order, the grace, the untouched row, the hold, the
  clock), `backend/term/terminal_test.go`, `backend/config/config_test.go` (off unless stored). Which runs
  are pauseable at all is `types.ExecutionState.InFlight`, whose SQL spelling `store.inFlightStates` is
  held to the same set by `TestInFlightStatesSQLIsTheGoSet` in `backend/store/tasks_test.go`.
- **Both transitions write to the task's own history, because the paused row cannot say it.**
  `noteMemoryPause` / `noteMemoryResume` (`backend/exec/memory_supervisor.go`) record a `system` note on the
  current thread through `systemNote`, whose rule lives with the role: a system row is display-only, since
  `groupTaskMessages` drops it when it rebuilds the conversation.
  The row's `kind` (`memory_pressure` / `memory_resumed`) is what the card is worded and coloured by:
  `systemNoteText` renders the sentence from `en.ts` and `severity: "warning"` selects the yellow card, so
  the kind strings and `chat-entries.ts` must agree case for case. The stored `content` stays English because
  an API client reads it. **Order is the
  rule:** the pause note goes *after* `SetMemorySupervisorPaused`, because it promises the auto-resume that
  flag arms, and a failed stop or start records nothing. The same note corrects `tasks.output` through
  `SetMemoryPressurePausedOutput`, one guarded statement whose guard is
  `execution_state = 'paused' AND memory_supervisor_paused = 1` — that guard doubles as the ownership check,
  because whoever acted next owns what the task says about why it stopped. The `status` frame's `activity`
  line stays "Task paused by user": the SPA reads it only for its `Pulling ` prefix.
- **`HostMemoryTight` and admission are deliberately independent**, which costs an admission that a tight
  host will go on to pause. Below
  the 5 % floor the supervisor pauses; below what the kernel tolerates the host memcg killer takes a whole
  `runsc` sandbox rather than the over-allocating guest process (the failure `docs/testing.md → Tests that
  fail only under load` records).
- **Extension sandboxes are bounded** (`DefaultExtensionMemory`, above any measured language-server peak):
  an unbounded one is invisible to the budget until it has already grown. The limit field reads three ways —
  0 is "no opinion, take the default", positive is that bound, negative is no bound — in the manifest and in
  the stored config alike, so declaring a limit is never overwritten by the default.
- **A killed language server is read from the container, not its cgroup.** The `oom_kill` counter goes with
  the cgroup, as it does for a task sandbox above, so once the container has exited it reads zero and all
  that is left is "not running". `ExtensionSandboxManager.DeathCause` reads the container record instead:
  `OOMKilled`, exit code, status and finish time. The limit it reports is the *configured* one, the only one
  still knowable. The operator is told which extension to open in Settings, and the footer's memory row
  carries the limit. A container that stopped for another reason keeps its own wording: only the kernel's
  verdict is reported. A proved death also clears the cached liveness verdict, or `extensionLivenessTTL`
  keeps handing the dead container to every later caller.
  `go test ./backend/lsp/ -run TestAKilledLanguageServer` kills a container at a 32 MB limit and checks all
  of it.
- **The shared containers count, but not against a task.** One `kanban-ext-<author>-<name>` sandbox per LSP
  extension and a project's `proj:` terminal container sit inside `mikeMB` and never inside a *task's*
  recorded peak, which is its own container only. Extension sandboxes outlive the task that started them
  (`ExtensionStopGracePeriod`) and a terminal container is released by its holders, so attributing them to a
  task would charge one run for another's.
- Tests: `backend/exec/memory_gate_test.go`, `backend/exec/memory_supervisor_test.go`,
  `backend/server/memory_budget_test.go`, `backend/store/tasks_test.go`, `backend/store/schema_test.go`.

## The cap is the enforcement point, and it has a floor

- `ApplyMemoryLimit` writes `memory.max` and `memory.swap.max = 0`, and leaves `memory.high` at `max`
  (clearing one an older build may have left). Nothing bounds the overshoot between samples except admission.
- `types.DefaultSandboxMemoryLimitMB` is the cap `Store.CreateProject` gives a row that arrives without
  one, and it resolves it onto the caller's struct too, so the created project answers with what was
  stored. A stored 0 means no cap; `frontend/src/lib/utils/memory-stats.ts` mirrors the number.
- A cap set far below 128 MB does not mean "the runaway process dies"; it gets a dead sandbox. A project
  configured that low is answered by the container's exit, and `TestMemoryLimitEnforced` holds the floor.
- Tests: `TestMemoryLimitEnforced` (asserts the process-dies-not-the-sandbox behaviour at 128 MB),
  `backend/sandbox/memory_peak_test.go`.

## A container's network record, and what the user is told

- **Every networked task container carries its own relay, and the relay is the measurement.** The
  gVisor guest answers no `NETLINK_SOCK_DIAG`, and the host sees only bytes the relay already
  counted. So the old host-poll lane (`sock_diag` attribution over pasta's relayed sockets) is
  deleted together with the ptrace guard it read beside: one path in, one ledger. The relay is
  `pkg/netrelay`, run as `mike --netrelay` in a supervised child process per container — never in
  the server process. runsc attaches to it over `--network-proxy-path`: one SOCK_SEQPACKET Unix
  socket at `/tmp/mike-netrelay/<container>.sock`. Each read or write is exactly one raw IPv4 frame
  of the container's primary interface. L3 only — no ARP, no Ethernet, no L2 byte inflation.
  A networked container whose relay is not listening fails to start at `podman start` with runsc's
  own UDS refusal; MIKE removes the container and refuses the create. There is no degraded mode:
  a container is never left running with networking the relay does not carry.
- **The peer at the socket is verified, because the socket is the whole boundary.** `SO_PEERCRED`
  must answer the server's own uid, and `/proc/<pid>/cmdline` must name the pinned runsc binary
  (`Boot.RunscPath`, `MIKE_RUNSC_PATH` — `docs/configuration.md`) carrying the exact
  `--network-proxy-path=<this socket>` argument. Podman is told to execute that same binary via
  `--runtime`, and `make sandbox-probe` reports the runsc that answers on this host and whether it
  understands the flag. A stale runtime that lacks the flag cannot silently carry the task: the
  create fails at the flag, not at the boundary.
- **The ledger is the record.** `pkg/netrelay/table.go` keys one flow by
  `(proto, guest ip:port, peer ip:port)`. A row is born at its first byte, never at a bind: a
  listener with no traffic produces no rows. `rx_bytes` is what the guest received and `tx_bytes`
  what the guest sent, counted at packet time; each run's totals are the sum of its live and closed
  rows, and the combined task frame adds those run totals. Closed flows stay in a bounded history and
  refusals in a blocked list (folded per destination within a run by `foldNetworkBlocked`). Every cap that bites — flow-table,
  fragment, session, pending-open, malformed
  — carries an overflow counter in the snapshot, and `stopNetRelay` logs them at stop so a
  truncated list reports itself twice.
- **The child pushes, the server forwards.** One JSON line per event on the child's stdout:
  `ready` (the create may start the container only after it), `snapshot` every
  `netrelay.SnapshotInterval` with the whole ledger, `dead` with the reason. The server persists each
  snapshot in `task_network_runs`, keyed by task and run ID, including the terminal `dead` ledger; a
  killed child falls back to its last snapshot at stop. `NetworkStats` merges those durable runs with
  the current live ledger: a matching run ID replaces its stored snapshot, earlier runs become closed
  history, and totals add without counting a snapshot twice. The sampler
  (`backend/stream/sandbox_stats.go`, `DefaultSandboxNetworkSampleInterval`) forwards that combined
  frame and publishes only what changed. A subscriber gets the latest durable frame beside the memory
  one, including after a reload or server restart. A relay that dies while its container is expected to run is
  logged and stops that container — a killed relay leaves the guest up with silently dark
  networking, which the server refuses to present as a quiet container.
- **No data, no section.** An isolated container, or a task that never touched the network, shows no
  network section; a zero is never emitted for a flow nobody measured. Rows and totals already
  persisted for an earlier run remain visible after Done and after a restart.
- **The panel paints the whole ledger.** One row per run, peer address and state. Rows one peer was
  reached over within one run become a single row with their bytes summed. Equal peers from different
  runs stay separate and carry a run label. Nothing is dropped for the screen's sake — live
  rows, closed rows and refusals share one scroll region — so the table caps above are the only bound
  on the list. `groupFlowsByPeer` in `frontend/src/lib/utils/network-stats.ts` folds rows by run, peer,
  protocol and state;
  `make test-frontend-diff` fails when the folding stops holding. Live rows, closed rows and refusals are
  one table shape — one header, one column grid — and a refusal's state and byte cells stay blank. A UDP/53
  row wears a `DNS` pill: green when its peer is the relay's guest resolver (`169.254.1.1`, the nameserver
  runsc hands the guest) or is in `dns_servers`, the operator-configured upstream resolver list, and orange
  for any other DNS peer. TCP/53 and rows without protocol information get no pill. ICMP has no ports, so
  its rows name the bare address with an `ICMP` pill, never `ip:0`.
  `frontend/src/lib/components/__tests__/sandbox-network-panel.unit.svelte.ts` fails when the three drift
  or the badge colors and exclusions stop holding.
- **Phase 1 carries only traffic the container starts.** A networked task container that asks to
  publish a container port is refused at create, loudly. A published door the relay never sees
  through is not published quietly; the isolated lane (`--network none`, no relay) keeps `-p`
  mapping as before.
  Inbound accept-and-map for previews is open work, as are IPv6 (v1 is IPv4-only; other ethertypes
  are refused) and labelling DoH or DNS-over-853 destinations, which the plain-DNS intercept cannot
  name.
- Tests: `pkg/netrelay/` (frame fuzzing, the whole-flow table, UDP and TCP round-trips with the
  refusals, fragment reassembly, DNS labelling, child supervision with an impostor peer).
  The host-attribution tests of the deleted poll lane are gone with it.
  `backend/stream/sandbox_stats_test.go` holds the ledger-forwarding rules. Gate:
  `go test ./pkg/netrelay/ ./backend/sandbox/ ./backend/stream/`.

## The Network Allow-list is carried by one relay per container

- **One column, one container, one relay.** `project.sandbox_network_allowlist` stores rule strings,
  and `project.sandbox_network_enforce` is the operator's switch deciding whether that list judges
  the container. Off — the default — the stored entries stage what would be allowed and the relay
  lets everything through; on, a refused destination never reaches the host.
  Validation and normalization are `types.NormalizeSandboxNetworkAllowlist`: hostnames, one leftmost
  wildcard, addresses, CIDRs, optional port or range. Refused: a lone `*`, loopback, unspecified,
  multicast, link-local, and the sandbox's own gateway and resolver addresses or any network
  swallowing them. The relay judges only the task's agent container — contributed tools, MCP calls
  and image builds run outside it. With network isolation on, `--network none` is the whole story
  and the allow-list is neither shown nor enforced.
- **A judgement is a packet decision, not a syscall verdict.** The relay dials the host itself: a
  flow passes only if `pkg/netguard`'s policy (shared with the old guard: `policy.go` is the kept
  half; `watch.go` is gone) allows the destination. A refused TCP SYN is answered with a RST and a
  blocked row; refused UDP sends nothing to the host and is not metered as tx. Traffic that passes
  is metered; attempted bytes a refusal stopped are not counted as delivered. The policy file is
  written per container by `buildNetGuardPolicy` and read once by the child; the child gets no
  environment.
- **DNS is the relay's own service, and its labels are authoritative on the plain path.** The guest's
  resolver port never leaves the relay. It forwards the query to the host's own resolv.conf servers
  (no hardcoded resolver) and injects the answer back into the guest as if the container's resolver
  sent it. Flows whose destination an address in that answer matches gain its name as their label.
  The parser is
  `pkg/netguard.ParseDNSResponse` — bounded walks, compression-pointer hop limits, refusal of
  malformed names — reused, not re-parsed per lane. A truncated answer is retried over TCP/53.
  Fragmented or extension-headered DNS frames answer nothing: half a label is worse than none.
  A destination reached without the plain resolver — a literal address, DoH, DNS-over-853 — keeps
  its address as its label. There are no reverse lookups anywhere, and a name is display text only:
  verdicts, folding and matching stay on the address.
- **ICMP and fragments have one policy each, chosen for what the relay can honour.** Echo requests
  are answered as the sandbox gateway and other ICMP types are counted and dropped — the guest's
  ping works and no ICMP tunnels to the host. UDP fragments reassemble under caps before the policy
  judges them; a TCP fragment is counted and dropped, because a stream proxy has no use for a
  headerless segment tail and a silent pass would meter bytes it cannot own.
- **The TCP plane is a stream proxy, not a per-packet forward.** The relay terminates the guest
  connection as its own server side and dials the peer as its own client. It owns the injected
  sequence numbers, retransmits unacknowledged guest bytes within a pending bound, honours the
  MSS from options, respects zero windows, and tears down with FIN/RST. A host dial that fails
  after an allowed SYN gets a RST, so the guest learns the truth instead of hanging. Caps here —
  concurrent sessions, pending opens — refuse with counters, never silently.
- **The relay obeys flow control rather than the guest's enthusiasm.** gVisor's proxy link
  advertises a scaled window (65535<<7) it does not honour: flooding past what its buffer
  admits drops segments with no duplicate ack and no SACK, and recovery waits a full retransmit
  timeout. So the relay caps unacknowledged bytes at 256 KB per connection, applies the SYN's
  window scale to the advertised mantissa, and pauses its host reads while its own queue is
  above half a cap. A guest that never drains is back-pressured end to end, not reset; the
  idle cap closes it. Measured 2026-12-19 through the product binary: a 64 MiB downlink crossed
  in 1.45 s (371 Mbps) and the uplink in 3.83 s (137 Mbps, the guest's writer gating it), both
  byte-exact, zero retransmits, 5.8 s of relay CPU over both bulk phases. UDP through the same
  path measured 5,415 pps of round-trips and 105,865 pps of flood (867 Mbps).
- **Fail closed where enforcement lives.** A relay that cannot start refuses the create whatever the
  switch says — the relay is the boundary even when the list is only staged. With the switch on, a
  relay that dies while its container is expected to run stops that container; the task pays for
  the host's malfunction, with the reason in the log. With the switch off, container stop still
  happens for a dead relay (the guest has no networking either way) and refusals never appear.
  An observing policy that also carries rules is refused at load: a file claiming to enforce
  nothing beside an allow-list is a writer bug, not input.
- **DNS and loopback pass unmetered by policy**: the container's resolver traffic must work or no
  name resolves, so port 53 and loopback destinations are infrastructure, not allow-list entries.
- Tests: `pkg/netguard/policy_test.go` covers observe refusal and allow-all; `pkg/netguard/dns_test.go`
  the captured wire payloads, malformed sets, and 4000 random bytes that must not panic.
  `pkg/netrelay/` holds the refusal, labelling, flow-control and supervision cases; `backend/sandbox/netrelay.go`
  owns the child lifecycle and durable snapshot hand-off; `frontend/tests/e2e/sandbox-network-relay.spec.ts`
  carries a real container session through the relay and reads its rows back in the panel. Gate:
  `go test ./pkg/netguard/ ./pkg/netrelay/ ./backend/sandbox/`.
