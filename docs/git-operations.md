# Git: argument construction, stash identity, transport

The general rules that reach this subsystem are in `AGENTS.md → Security`. This is the mechanism behind each fence.

## One command constructor family, and repo content never executes

- `git.Command`, `git.CommandContext`, `git.Run`, `git.CommandWithIdentity` and `git.RunWithIdentity`
  are the constructor and wrapper family for this repo's git processes. `TestNoGitSubprocessSpawnsOutsideGit`
  walks `backend/`, `pkg/` and `scripts/` to keep call sites behind it. The family centralizes `Dir`,
  the fenced environment and `WaitDelay`; identity wrappers add their identity flags and replace inherited
  identity variables. `_test.go` is exempt for a stated reason, not for churn: the control-case test must
  be able to spawn an **unfenced** git.
- `git.Env()` and `envWithPinned` pin `core.hooksPath=/dev/null`, `core.fsmonitor=false`, `core.editor=true`,
  `core.pager=cat` and `core.askPass=` via `GIT_CONFIG_COUNT`/`KEY_n`/`VALUE_n`. They first remove every
  inherited or caller-supplied `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_*` and `GIT_CONFIG_VALUE_*` entry, then
  append one complete fence. The count is derived from the list, so no second count or numbered key can
  survive beside it. `envWithPinned` is the one path that adds a key, taken by a submodule fetch for
  `http.followRedirects=false`. `--no-verify` is not equivalent — it has no
  effect on `post-checkout`, which `git worktree add` runs. `core.editor` is pinned to `true` and not to
  something that refuses, because `git merge --continue` takes its message from an editor and a refusing
  value would stop a person finishing a merge (`TestMergeContinueSurvivesTheEditorFence`). Accepted
  user-visible consequence: a `pre-push` hook does not run when someone clicks Push.
- The fence can only pin a key that has one name, so it does not reach a program a repository *selects*
  by name: `filter.<name>.clean` and `diff.<name>.textconv` come from the repository's `.gitattributes`
  plus its config, and run whenever git compares a working file to the index — which is what `git status`
  and `git diff` do. No key disables them. The control against a repository the task itself can write is
  the read-only git-pointer mount, `sandboxruntime.WorktreeGitPointerMount`
  (`docs/sandbox-runtime.md → Podman argument construction`).
- `credential.helper` and `core.sshCommand` are left alone on purpose: a helper or transport in the
  operator's own configuration is how a private HTTPS remote authenticates here, and a command-line pin
  would silence it for every project. A task container cannot reach them once the pointer is pinned,
  because the config that defines them is chosen by the pointer. `GIT_TERMINAL_PROMPT=0` is what keeps a
  remote that cannot authenticate from hanging the request.
- Every subcommand MIKE passes is a **literal builtin**, and that is a dependency on git's own rule
  rather than on anything here. Git expands an alias only where the word it was given is not a command
  it knows, so a repository's `[alias] status` never replaces the builtin `git status` runs. Verified on
  git 2.43 — with `-c alias.status=…`/`-c alias.diff=…`, `git status` and `git diff` ran the builtin and
  the alias never fired, while `-c alias.zz=…` with `git zz` ran the alias. So the fence holds while the
  call sites pass words no caller chose. A future call site that forwards a caller-changed word as the
  *subcommand* — a "run this git verb" parameter — would break it, and no test here would notice except
  one that defines an alias and asserts it did not run.
- Bounds: a **cancelled context** bounds the child, a **WaitDelay** bounds the output pipes after the
  kill, and neither substitutes for the other. `WithStash`'s bracket and the worktree watcher both
  involve processes that can outlive their caller (see `docs/locking.md`).

## Whose repository git will open

`git` refuses to open a repository owned by a uid other than its own, and that refusal says nothing
about the repository: `rev-parse --git-dir` answers 128 for it and for "no repository here" alike. A
refusal reaches a person as `path is not a git repository`, and git's own sentence, the one naming the
fix, is discarded.

The grant belongs to the image and never to the fence in `Env()`, because a fence is how every install
gets it. The fence pins hooks, `core.fsmonitor`, the editor, the pager and askpass, and leaves
`credential.helper` and `core.sshCommand` alone on purpose. So on a host running git over other
people's checkouts, the uid check is all that stands between a planted `.git/config` and a helper
running in this process. `docs/docker.md → How it is held`.

## The worktree layout

`<worktreesDir>/<projectID>/<taskID>`, derived in `backend/git` only: `worktreesRoot` →
`projectWorktreesDir` → `WorktreePath`, used by `CreateWorktree`, `RemoveWorktree`,
`RemoveProjectWorktrees` and `GarbageCollect`. `CreateWorktree` and `RemoveWorktree` both name the
directory from their own arguments instead of reading the task row, so the caller that knows a task's
project can always reach its directory, including while that task is being torn down.
`RemoveWorktree` takes a task's own directory;
`RemoveProjectWorktrees` takes the parent, which is what clears a directory a failed per-task removal
left behind. `--worktrees-dir` overrides `WorkspaceDir` at runtime and is not persisted to the DB
(`docs/configuration.md`).

### `.git/info/exclude`: what the repository hides from itself

Two things are MIKE's own and must never show in a project's status or be swept into a stash: the worktrees
directory when it lives inside the project, and a task's `.mike-uploads/`. Both are declared by appending a
pattern to the repository's **local** `.git/info/exclude` through `EnsureExcluded` (`backend/git/exclude.go`),
which writes each pattern once and never touches the project's own `.gitignore`.

Two facts about that file, both measured:

- **It lives in the common git dir.** A checkout made by `git worktree add` has a gitdir of its own, and git
  reads `info/exclude` from the shared one only. A pattern written under the per-checkout gitdir is a silent
  no-op, which is what the first version of this did for a project that is itself a worktree.
  `repoExcludeFile` asks git instead (`rev-parse --path-format=absolute --git-common-dir`);
  `TestEnsureExcludedFollowsAGitdirPointerToTheSharedGitDir` fails against reading the `.git` file by hand.
- **Patterns are relative to the checkout root, so they stay unanchored.** A task's worktree lives *below*
  that root, so `.mike-uploads/` — which matches at any depth — is the form that reaches it, and
  `/.mike-uploads/` would match the project root alone.

Tests: `backend/git/exclude_test.go` (idempotence, the shared git dir, and what git can and cannot do to an
excluded upload: `status`, `add -A`, `stash -u`, `clean -fd`, a checkpoint restore).

### Removing a worktree: directory, prune, branch

The registration in the project's `.git/worktrees/`, not the directory, is what makes a branch
undeletable: `git branch -D` answers `cannot delete branch 'task/x' used by worktree at …` while a
registration names the branch, and a `worktree prune` run while the directory is still on disk prunes
nothing. So `RemoveWorktree` goes directory → prune → branch, and no other order deletes anything.
The branch delete runs even when the directory could not be removed, and a refusal is returned with
what git printed (`deleteBranch`) — git writes its reason to stderr, and the caller's log line is the
only place it can surface. `PruneOrphanedBranches` prunes first too, under the project's worktree
lock (the one `CreateWorktree` takes, busy-skip-and-log like `GarbageCollect`), because the branches
it is looking for are the ones a worktree removed moments ago still holds. `GarbageCollect` runs only
at startup, so nothing else sweeps: a leftover is not self-healing.

The two halves split by who owns them. The directory is this process's to remove, so it goes even when the
project row is gone; only the prune and the branch, which need the repository, are refused then
(`TestRemoveWorktreeTakesTheDirectoryFromItsArgumentsAlone`,
`TestRemoveWorktreeTakesTheDirectoryWhenTheProjectRowIsGone`). The task routes never ask the branch column
whether to remove: they read it for the stash sweep alone. `CreateWorktree`'s rollback clears the name
after git wrote the directory, and a worktree whose row lost its name still holds its registration, which
is what keeps the branch undeletable
(`TestTaskDeleteRemovesTheWorktreeOfATaskWhoseRowNamesNoBranch`).
`deleteTaskTrees` sweeps the branches of every project its rows lived in — a subtask may name a parent in
another one (`store.AllDescendants`) — and deletes a descendant's row itself, because `parent_task_id`
is `ON DELETE SET NULL` and cascades nothing.

Branch names come back from `listBranchNames`/`ListProjectBranches` (`backend/git/branches.go`),
which reads `refs/heads/<prefix>*` with `for-each-ref`. `git branch --list` decorates its output —
`+ ` on a branch a linked worktree holds, `* ` on the current one — and anything compared against
that output misses both, which is how the branches the refusal produced stayed invisible to the sweep
meant to catch them. The glob is one path segment wide, the shape this repo writes (`task/<id>`,
`task/<slug>-<random6>`, `thread/<id>`), so a nested branch a person made under the same namespace is never
read as an orphan. A task branch is `task/<taskID>` or the words its model chose, `task/<slug>`. The random
tail appears only where that name was already taken. The GC keep-set (`taskBranchKeepSet`) matches live
task IDs, current branches, model names and legacy title slugs exactly or with a validated
`TaskBranchSuffixLen` tail. Task-named thread refs are live refs too, so an interrupted rename cannot make GC delete the only ref its Main row still names.

### Automatic branch renames and recovery

An automatic rename is one delivery contract, not a git-only operation. `RenameBranch` moves the ref under the
project worktree lock; `Store.ReconcileTaskBranch` then moves the task row and every task-named thread in one
transaction and records the old-to-new edge in `task_branch_renames`. Main with an empty or `NULL` `git_branch`
inherits the task name; fork branches named `thread/<id>` keep their own names. An interrupted git-first or
row-first state is finished by `tryApplyBranchName` or by missing-branch recovery, never by adopting an unrelated
branch. `TaskHoldingBranch` treats both task rows and task-named threads as claims.

`Store.ReloadTaskBranchCopy` is the shared stale-copy reload for `ResolveMainBranch`, `TaskDiffBaseline`, done-diff
materialization and the merge/publish lanes. It follows the current row or recorded rename, preserves an explicit
choice, and lets a current explicit row override a stale model-era copy. A different explicit branch keeps its own
missing-branch refusal. The sync digest carries `branch` as well as `branch_tip`, so a returning browser invalidates
a held row even when the rename happened while its socket was away.

Tests: `TestBranchToDeliverUsesRenamedBranchFromStore`, `TestBranchToDeliverRecoversInterruptedRename`,
`TestBranchToDeliverKeepsCurrentExplicitBranch`, `TestTryApplyBranchNameRecoversRowFirstRename`,
`TestTryApplyBranchNameDoesNotAdoptAnUnrelatedRenameSource`, `TestResolveMainBranch`,
`TestRenameTaskBranchRepairsEmptyMain`, and `TestHandleBranchesNamesTheWorktreeHoldingEachRef`.

**Tests:** `backend/git/worktree_layout_test.go` (the three-part removal, the decorated orphan, live
branches kept), `backend/git/branches_test.go` (both markers, slug prefix, one segment),
`backend/server/task_delete_branches_test.go` (single delete, a worktree with no branch name, Clear-all,
fork thread branch, and the sweep that keeps a live task's branch).

### A start whose worktree git refused

`CreateWorktree` makes the directory and the branch, and the branch is the command git refuses: `worktree
add` reaches the detached directory, then the checkout of the branch fails. An exit code alone tells the
person nothing they can act on, and the card simply goes back where it came from.

- **The reason reaches the person, not only the log.** `WorktreeCreateError` carries git's own line, and
  the route answers the click with it. A start that never began is never answered as one that did —
  `docs/api-contract.md → Errors`.
- **MIKE recovers once, and only from a registration whose directory is gone.** The checkout is retried
  after `git worktree prune`, which drops exactly those — what a worktrees volume replaced under a
  surviving repository leaves behind. `WorktreeHolder` is the question that tells the two states apart.
- **A branch held by a live checkout is someone's work.** It is reported as a conflict naming the path to
  release, and never moved by MIKE.
- **The refusal is written where the person finds it again.** `noteWorktreeRefusal` records a system row on
  the task's own history: the toast is gone after a reload, and a start the server made on its own has no
  toast at all. It notes the row whose start was asked for, which is the child when the parent's worktree
  is what git refused.

**Tests:** `backend/git/worktree_refusal_test.go` (the holder named, the prune that recovers, the reason
carried), `backend/api/task_start_worktree_test.go` (the move answered, the card reverted, the row kept).

## Submodules: share the person's copy, never re-fetch

The worktree is given its submodules from the repository the person already populated. A fetch of a
repository-chosen URL happens at import and at the person's click, and never from a task, which stops and
names what is missing instead.

- **Neither clone nor `worktree add` populates a submodule.** `git worktree add` leaves the path an empty
  directory, and `CloneArgs` is not `--recursive`. `git status` stays clean over an empty gitlink, which is
  why the loss is silent rather than noisy.
- **A linked worktree has a submodule gitdir of its own**, at `<gitDir>/worktrees/<admin>/modules/<name>`.
  So `git submodule update --init` inside one clones the `.gitmodules` URL again, per task — and it is also
  where **a project that is itself a `git worktree`** keeps its stores. `walkSubmodules` therefore takes the
  checkout's own gitdir (`checkoutGitDir`) as the store root rather than the common directory:
  a project added as a worktree of someone's clone has its copies under its admin directory and none in the
  common one.
- **git keys a store by the `.gitmodules` section, not by the path** (measured, git 2.43):
  `[submodule "shared-modules"] path = build-aux/flatpak/shared-modules` populates
  `<gitDir>/modules/shared-modules`. Deriving `<gitDir>/modules/<path>` reports that submodule as never
  populated — and the `submodule update --init` the refusal tells the person to run is then a **no-op**, git
  considering it populated already, so the task fails on every retry. `resolveStore` asks the person's own
  checkout for the gitdir its `.git` pointer names, and accepts the answer only inside that `modules` tree, which is
  what the container pins read-only. The path derivation — the shape `git submodule add` writes, section named
  after the path — is the fallback for a store whose checkout is gone.
- **A store whose working copy the person deleted cannot be opened at all**: git changes into the directory
  `core.worktree` names before it runs a single command. That state is refused with the sentence that fixes it
  rather than with git's complaint about a directory it could not enter.
- **What costs nothing is a linked worktree of the submodule's own shared store:**
  `git -C <gitDir>/modules/<name> worktree add --detach <worktree>/<path> <sha>`. No clone, no duplicate
  objects, no network. `PopulateSubmodules` (`backend/git/submodules.go`) does exactly this, walking nested
  stores at `<parent store>/modules/<name>`, parents first.
- **The listing comes from the commit**, `git ls-tree -r -z` on the task's own commit, never from a working
  tree. What an agent later writes cannot then choose which paths a container mounts. `SubmodulePaths` walks
  the same tree without creating anything, and every container — first start, mode change, recovery — derives
  its pins from it (`docs/sandbox-runtime.md → A task worktree's git pointer is pinned read-only`).
- **MIKE never parses `.gitmodules`.** `ensureCommit` answers a pointer whose commit the shared store lacks
  with one `git fetch` *in that store*, using the store's own remote, bounded by the turn's context. That
  address lives in a config file MIKE did not write, so it is screened like any other and fetched over
  `submoduleEnv`, and the project's isolation switch alone refuses it (`allowStoreFetch`), because that fetch
  leaves the machine from the server process. A store
  the person never populated stops the task and names the submodule, the checkout to work in, and the command
  to run there; the empty directory is never handed to the agent as if it were the code.
- **That fetch is a tail, not the common path.** `fetch.recurseSubmodules` is `on-demand` by default, so a
  person's own `git pull` already brings a submodule commit the new superproject history names. The tail is a
  bump committed locally, or a fetch that ran with recursion turned off.
- **Import is where a person is present for a repository's own URLs** — `InitSubmodules`, called from `HandleCreate`
  and `HandleClone`. It runs git's `submodule update --init <path>` for each gitlink the *commit* names, one
  level at a time under `fetchRounds`, and it spends the operator's credentials (`credential.helper`, their ssh
  agent) on a destination that came out of repository text. Never `--recursive`, even here: a nested
  `.gitmodules` arrives inside a clone, so MIKE has read no line of it and no screen has run on the addresses
  it names. Re-listing between rounds makes every contacted address one MIKE enumerated and judged. `--init`
  records the fetched URL in the person's `.git/config` and as the store's `origin`, which is why neither is
  trusted by provenance: both are read again and screened again the next time anything dials them. A submodule
  that will not fetch is reported and skipped, so an unreachable upstream never costs a person the project; the
  task that needs it names it. Each outcome is one sentence from `submoduleReporter`, read once by
  `types.RedactLine` there before it reaches a browser or the log — git quotes the address it reached back into
  its own words. Test: `TestSubmoduleReporterRedactsTheAddressItQuotes`.
- **The same verb answers one click.** `POST /api/projects/{projectID}/submodules/init` is `InitSubmodules`
  over the project's own checkout — the person asking for the state they were told to go and get. It is a
  click, which is what makes the fetch the person's own (`docs/api-contract.md → Submodules`).
- **A task start fetches nothing.** `prepareSubmodules` (`backend/exec/submodules.go`) lists what the task's
  own commit names and the person's checkout does not hold, and stops the task on
  `git.SubmodulesUninitialized`. Its rows carry each path, its redacted address and MIKE's reason, and the
  fail code is `submodules_uninitialized`, which the card answers with the button rather than a retry. A task
  reaching a repository-chosen URL would spend the operator's credentials on an address the repository's text
  chose, so the approval is a click in that chat and no project row grants it away in advance. The
  stale-pointer fetch of `PopulateSubmodules` is the one fetch a task leaves the machine for, and isolation
  alone refuses it (`allowStoreFetch`), because it dials a remote the person already approved.
- **Only the checkout's own gitlinks are fetchable.** A gitlink a *task's* commit names and the project's
  commit does not was put there by the model, and the model does not decide what MIKE downloads.
  `InitSubmodules` lists the gitlinks of the person's own checkout's HEAD, so such a row is never asked for;
  `CheckoutSubmoduleStates` is what a click may ask for.
- **No fetch asks git to recurse.** A nested `.gitmodules` is text that arrives inside a clone, so
  `fetchRounds` asks one level, re-lists, and asks again: a nested refusal is then a report, not a clone MIKE
  never judged. The import and the click are that one verb, and a nested refusal still leaves the level above
  it populated.
- **A submodule URL is screened before git sees it, and again as an address.** It is the one remote MIKE
  contacts on a repository's say-so, from the server process, outside every sandbox. `screenSubmoduleURL`
  refuses an empty or oversized URL, one naming no host, the loopback, link-local and unspecified addresses
  and any address a public name resolves to. `MIKE_ALLOW_PRIVATE_SUBMODULE_HOSTS=1` widens only the private
  ranges. A host that does not resolve is refused rather than handed over unchecked.
- **Every address git may dial for one submodule is screened, not the one `.gitmodules` happens to show**
  (`SubmoduleFetch.screenAddresses`). `git submodule update` dials the checkout's own
  `submodule.<name>.url` from `.git/config`, and falls back to `.gitmodules` only where that is unset. The two
  therefore drift apart as soon as a repository moves a submodule and nobody runs `git submodule sync` —
  measured: `.gitmodules` named one host while the clone went to the address `.git/config` still held. The
  checkout's answer and the store's `origin` are judged beside it, and any refusal stops the fetch. A listing
  whose two readings name different places says so, because the person decides from that row.
- **A redirect cannot answer for the screen.** `http.followRedirects` is pinned off for every submodule fetch
  (`submodulePinned`). An address git was handed can redirect to the loopback or the metadata address it was
  refused for, and git follows the first request's redirect by default.
- **Import leaves a checkout of the person's alone.** `git submodule update` checks the recorded commit out.
  Doing that to a submodule the person has committed into detaches their copy off their work: measured, their
  committed file vanished from the tree and HEAD moved back to the recorded sha. `checkoutStateOf`
  fetches only where the working copy is absent, counts one already at the recorded commit as populated, and
  reports a dirty one, a checkout standing on another commit, and content with no git pointer as left alone.
- **A submodule's transport is decided by `GIT_ALLOW_PROTOCOL`, read in the child git spawns to parse the
  URL.** A `-c protocol.file.allow=never` on the `git submodule` command line never reaches that child, and a
  pinned `protocol.file.allow=never` does not help either: an allowlist naming `file` beats it. So
  `submoduleProtocols` omits `file` from the clone's list, which is what refuses a `.gitmodules` entry pointing
  at a directory on this machine — measured against a host whose own configuration allows the transport. `ext`
  is absent from the list as well.
- **Removal mirrors the project's own.** The store keeps a registration per task ever given that submodule, so
  `RemoveWorktree` and `GarbageCollect` prune each store through `PruneSubmoduleWorktrees`, which sweeps from
  that same checkout's-own-gitdir root. The admin directory's name is never used: git derives it from the
  checkout's basename and disambiguates a repeat as `lib`, `lib1`, `lib2`.
- **What a sandboxed task cannot do is record a new submodule commit.** The store sits under the project's
  read-only `.git` mount, so `git commit` inside a submodule fails there. The submodule's *content* keeps
  the worktree's own mode, so an attempt shows up as dirty status instead of vanishing quietly.
- A project image build still omits submodule sources: `git archive` emits a gitlink path as an empty
  directory. Nothing about this section changes that.

Tests: `backend/git/submodules_test.go` — populated with the upstream deleted, nested stores, section names
that differ from the path, a project that is itself a worktree, a store whose working copy is gone, an
unpopulated store, and the prune. It fetches the stale commit, refuses a store remote naming a refused
address, and repeats a population that already happened. Its `InitSubmodules` tests fetch what is missing and
what the missing copy reveals underneath it, without asking git to recurse, and leave the person's checkout
untouched. They import despite an unreachable upstream, refuse a local submodule URL, refuse what the checkout
records behind `.gitmodules`, fetch only what the commit names and never what only a task's commit names, and
refuse a second arrival while one fetch holds the checkout. Its screen tests cover each refused address class
and what the widening reaches. `backend/exec/submodules_test.go` covers the refusal a missing copy gets, that
neither of the project's switches is what refused it, and that the person's own fetch ends it; and
`backend/api/project_submodules_test.go` that the listing and the click name the same rows the refusal named.

## Stash: the bracket and the identity

- Work that must run against a temporarily clean tree goes through `WithStash`
  (`backend/git/stash_bracket.go`) — the only home for the push/run/restore bracket, which the merge
  paths take rather than writing the sequence themselves. A bracketed section begins with
  `git checkout -f`, which silently reverts tracked modifications to HEAD when the tree is dirty.
  `WithStash` therefore **refuses to run the work when `PushStash` fails** (`ErrNothingToStash` is the one
  tolerated failure — there was nothing to take), and `fn` returns `ErrKeepStash` to leave the entry
  stacked for the turn that later resolves a merge conflict. The stash mutex is taken around the push and
  around the restore and held across neither, so `fn` may take the merge lock.
- **A stash entry is identified by hash, never by position.** `git stash pop` pops `stash@{0}` and has no
  idea who pushed it; the stack is shared by every worktree of the project *and holds the user's own
  entries*. Measured with MIKE's own labels: A pushes, B pushes, A pops → **A's worktree receives B's work
  and A's entry is left for B**, with no error on either side.
  - `PushStash` returns the created entry's hash (diffing the list); `PopStashByHash` applies by hash and
    **leaves an entry it could not apply** rather than destroying unapplied work.
  - Callers that never saw the push find it through `RestoreStashForTask`/`DropStashForTask`, whose
    identity is the `StashMessageFor*` label because it embeds the task ID.
  - Never a bare `git stash drop` (it discards `stash@{0}`, possibly the user's) and never a fallback to
    position when a hash cannot be found.
  - `git stash push` exits 0 having created nothing on a clean tree — `PushStash` returns
    `ErrNothingToStash` when `err == nil` and nothing was created.
- Two stash uses stay outside `WithStash` deliberately: `stashWorktreeState`
  (`backend/server/handler_thread.go`) hands the hash back for a later thread switch to restore, which a
  bracket scoped to one call cannot express, and `loop_agent.go` restores by label with no push of its
  own.
- **The restore keeps the work's staged/unstaged split.** A plain `git stash apply` brings a
  modification back unstaged (a new file stays staged), and commit-and-done commits the index only. So a
  task whose own worktree was merged into — a subtask landing in its parent — loses its edits to
  existing files from its own commit and then loses the worktree. `PopStashByHash` restores with
  `--index` and falls back to a plain apply only when the refused attempt changed nothing: measured, git
  answers `conflicts in index. Try without --index.` and leaves the tree untouched, so the retry cannot
  double-apply. A retry that also fails keeps the entry on the stack and the worktree conflicted.
- **A conflicted restore is reported, with the paths read from git rather than from its wording.**
  `PopStashByHash` checks `git diff --name-only --diff-filter=U` after a failed apply and returns
  `*RestoreConflictError` (the paths and the entry's hash, classified with `errors.As`) only when the
  index is unmerged. A conflict is a file a person has to resolve, a refusal left the tree alone, and
  git's phrasing does not tell them apart. What a caller does with it is
  `docs/commit-and-done.md → Commit and Move to Done` — the merge paths finish the task on it, which is why the git layer states
  it separately instead of returning one error for the bracket.
- **A refused apply is the other answer, and it is typed too.** `PopStashByHash` returns
  `*RestoreRefusedError` (the entry's hash and git's one-line reason) when the apply left the tree alone:
  the person looks in the stash, not at the files.
- **A directory already holding unmerged paths cannot be parked.** `git stash push` refuses it, printing
  one filename on stderr and exiting 1, so `PushStash` reads the same unmerged index *before* the push and
  returns `*PushConflictError` naming the files. The bracket must not proceed on that refusal — it opens
  with `git checkout -f` — and the person, not the server, is the only one who can clear it.
- Tests: `backend/git/stash_identity_test.go` (identity, the staged split, the conflicted restore, the
  typed refusal), `push_stash_test.go`, `stash_bracket_test.go`, `backend/exec/sync_merge_test.go`.
  The last uses its stash-ref injection instead of an index lock: a locked index blocks the forced
  checkout too, so the loss never happens and the test passes vacuously.

## A git write names every path it moved

Staging and discarding take a **list**: `POST …/git/stage` and `POST …/tasks/{taskID}/diff/stage` answer
`{"paths": […], "stage": bool}`, `POST …/git/discard` `{"paths": […]}`. One click is one request whatever
the size of the selection, and one acquisition of the project's index lock.

- **Every path is validated before any is written**, so a refused request leaves the index alone
  (`HandleProjectDiscardPaths` runs `repoFilePath` over the whole list; `batchPaths` refuses an empty list
  and an empty entry as a 400 naming `paths`).
- **The answer names the outcome per path**: `applied` holds the paths the write landed on, `failed` the
  ones it refused, each with MIKE's own sentence — git's words go to the log (`docs/api-contract.md →
  error vocabulary`). The batch ran, so partial refusal is a 200, not a 5xx: the caller reports counts and
  rereads git's own state rather than guessing from a status code.
- **A grouped git call is refused whole**, and git does not say which path it objected to — `git add` even
  stages nothing on the way out. So a refused group is retried one path at a time: a file deleted since the
  panel last read git costs only itself (`stagePaths`, `discardPaths`).
- **The panel reads the answer, not its own hope.** `DiffCache.stagePaths` marks the paths pending and
  moves a file between the Staged and Unstaged lists only from `applied` — never before the request is
  answered. `GitStatusPanel` does the same with its one reload.
- **The control that was pressed carries a `Spinner` until the answer lands.** The panel's own staging and
  discard controls are dead meanwhile: `gitWrite` in `GitStatusPanel`, `state.pending` in `DiffCache`. No
  whole-section action starts while a write is in flight either — a second batch would be judged against an
  index the first is still moving. The wait is named in words once per panel (`git.stageBusy`,
  `git.unstageBusy`, `git.discardBusy`, `diff.stagingBusy`), because a disabled control's own name still
  says only what the click would have done.
- Tests: `backend/api/git_stage_test.go`, `git_discard_test.go`, `changes-sidebar-write-busy.unit.svelte.ts`,
  `diff-viewer-stage-busy.unit.svelte.ts`, `diff-cache.unit.ts`.

## Discard: each path back to HEAD, or off disk

`POST /api/projects/{projectID}/git/discard` (`discardPaths`) reverts paths in `project.Path` — the checkout
every other Review Changes button writes to.

- **HEAD decides revert from delete** (`ls-tree -z --name-only HEAD -- <paths…>`): the index cannot answer
  it, a staged deletion holds no entry either. `-z` is what makes the names comparable — ls-tree quotes a
  path outside ASCII, and a quoted name never equals the path that was asked for.
- **Revert is `checkout HEAD -- p` alone** — it writes the index along with the worktree, so the staged half
  of an edit and a staged deletion both go.
- **Delete is `reset -q HEAD -- p`, then `clean -f -q -- p`, never `os.Remove`:** the reset unstages a file
  staged as new; clean skips ignored files and directories another repository owns.
- Nothing parks a discard's work — no stash entry, no snapshot ref — so the panel's confirmation dialog is
  the whole guard, worded from the status letter (`?`, `A`, `C`, `R` are the letters HEAD holds no path
  under). The per-block revert below asks no confirmation, and its guard is the toast's Undo.
- **Every control offering the write takes the answer from the batch result.** Review Changes and the
  project explorer each send one `discardProjectPaths` per click and report through `discardReport`. The
  explorer offers it from two controls, its row menu and its selection bar, which is that menu's touch
  equivalent. Both read the listing's one answer, `canDiscardSelection`, so the two never disagree about a
  selection. That answer applies `gitStatusAbsentFromHead` to every selected row, so no control can offer an
  untracked file's quiet deletion.
- **A discard is drawn as a revert, never as a trash can.** `UndoSign.svelte` is the shape every discard
  control draws — the same undo arrow the editor's Undo and a diff block's revert wear. `discard.svg` is this
  app's Delete shape and stays on delete controls only.
- Tests: `backend/api/git_discard_test.go`, the discard block of `git-status-panel.unit.svelte.ts`,
  `review-changes-discard.spec.ts`, `file-browser-discard-changes.unit.svelte.ts`, and the discard-shape
  cases of `changes-sidebar-context-menu.unit.svelte.ts`.

## Revert one change block: the lines the reader was shown, and no others

`POST /api/projects/{projectID}/git/revert-blocks` (`backend/api/git_revert_blocks.go`, `revertBlocks`) writes
one run of `−`/`+` rows back to HEAD while the rest of that file's edit stays. It is the Review Changes
panel's per-block control. Whole-file revert stays `discard` above, and a file that is not a plain
modification is refused here rather than half-handled.

- **A block's spans are its identity, and nothing else travels.** The request names
  `{path, staged, blocks}`, each block `{oldStart, oldLines, newStart, newLines}` — the numbers
  `DiffRow.Block` carried down to the panel. No patch text and no line content is sent back up.
- **The server re-reads the patch and matches spans exactly.** `git.RestrictPatchToBlocks`
  (`backend/git/revert_blocks.go`) finds each run in the bytes it just read and reports every span it did
  not find. A run the re-read patch does not hold is a 409 saying reload; the nearest run is never
  reverted instead.
- **Runs are located in patch bytes, never in parsed rows.** A row's text went through `fsutil.ToText`,
  which replaces undecodable bytes, and a patch line rebuilt from it would fail to apply — or apply
  somewhere else.
- **`git apply --reverse` is the only write.** `revertApplyFlags` is the one flag list
  (`--unidiff-zero`, `--whitespace=nowarn`); zero context is what keeps the write to the named run, since a
  hunk carrying context takes the lines around it too. The read that produced the patch carries
  `--no-ext-diff --no-textconv --no-color`, so no repository hook can rewrite the bytes that then get
  applied back. There is no `git checkout -p` and nothing interactive anywhere.
- **Every step is checked before any is applied.** Each synthesized patch runs through `git apply --check`
  (`--cached --check` for the index half) first, so a request that cannot be honoured costs nothing. Both
  halves are cut from one pre-read taken before any write, so the index never moves under the second patch.
- **One half at a time.** A file whose index and worktree each hold a different change has two answers to
  "which lines". Neither is the one the click named, so the request is refused with the sentence that says to
  revert one half at a time. Staging is per-file, so this state arrives from the terminal.
- **It holds the project's index lock**, the same `lockProject` that `stagePaths`, `discardPaths` and the
  commit take, so a revert is never judged against an index another click is moving.
- **Undo holds patch text in memory and nothing else.** `revertUndoStore`
  (`backend/api/git_revert_undo.go`) keys the cut patch by a `crypto/rand` token, with a TTL, a bound on
  entries and a bound on bytes, and remembers the project that minted it. No stash entry, no snapshot ref,
  no file under `data/`; a restart loses the open offers. The token is spent when its steps land, and a
  refusal does not spend it. Undo runs the same steps forward under the same lock, checked whole first.
- **The answer is the batch shape** (`applied`, `failed`, plus `undo_token`), so the panel reads it the way
  it reads a discard. A 200 always wrote the path; a refusal is a status carrying MIKE's sentence, with
  git's words left in the log.
- Tests: `backend/git/diff_blocks_test.go` and `backend/git/revert_blocks_test.go` pin the two readings of
  one patch against each other; `backend/api/git_revert_blocks_test.go` and
  `backend/api/git_revert_undo_test.go` cover the writes, the refusals and the token.

## A task's diff has one baseline

`(*WorktreeManager).TaskDiffBaseline(task)` (`backend/git/diff.go`) is the only way this repo names the ref a
task's diff, commit list and diff stats are computed against. It reads the task, its project and its current
thread, and returns one string. The chain is the commit pinned in `BaseCommit` at task start else the point
where the task's branch left the branch `BaseRef` names. A name that resolves to nothing falls back to the
divergence point, and a thread forked off the task branch takes the merge-base with the thread's branch. No
caller composes those steps, and none takes a `baseRef` argument for a task diff — `DiffManifest(task)` and
`WorktreeWatcher.Watch(taskID, projectID)` resolve it at compute time, because both outlive the moment they
were told about the task. A request naming a head ref — a checkpoint's diff — asks the same method; only a
caller's own `?base=` overrides it.

A baseline chosen somewhere else is not an error anywhere: it is a diff that shows commits the task never made,
under the stats of the comparison the panel actually ran. Two facts make that easy to reach. `BaseRef` is a
branch, and merges move it — which is why the chain takes a *fork point* out of a name and never its tip. A row
that never ran its own turn has no pinned commit to hold that tip still, so from it another task's merged work
shows as this task's deletions, and work the tip already carries shows as no change. `EnsureParentBranch` gives
a parent that never ran a turn a branch, so its subtasks have somewhere to merge. Its `BaseRef` came from the
create dialog as a branch name, and no turn ever ran to pin it, so that parent is the row whose panel shows
another task's deletions. A fork moves the baseline again, mid-session, while a watch is live.

`BaseCommit` has one writer: the executor's start, through `pinBaselineAndWatch`. A row that never ran a turn
of its own records none, and that empty value is what stops a deleted message or a thread switch from rewinding
its worktree over what its subtasks merged (`TestMessageDeleteNeverRewindsAParentsSubtaskWork`).

The one exception is a done task's canonical diff, which `stream.resolveDoneTaskBaseRef` pins to `BaseCommit`
by contract. That comparison is immutable and backs the stored snapshot and the board's stats, so it does not
follow the current thread; a checkpoint in the same forked task does, because it answers a different question
— what this thread had changed by then.

Tests: `go test ./backend/git/ -run 'TaskDiffBaseline|ResolveTaskBaseline'` — pinned commit against a moved
branch, a deleted base ref, a forked thread, a thread that *is* the task branch, and a live `base_ref` measured
from its fork point, where the committed half is also what the card counts as work. The panel's own answer is
`backend/server/divergence_baseline_test.go`, which reads `/diff` and refuses a manifest listing another task's
file or naming a branch as its base. `backend/api/git_diff_identity_test.go`,
`backend/stream/worktree_watcher_baseline_test.go` and `backend/api/checkpoint_diff_test.go` hold the routes
that once got it wrong.

## Client-supplied refs are validated, then fenced

`types.ValidateGitRef` (`backend/types/validate.go`) is deliberately tighter than `ValidateBranchName`
(no `~ ^ : ? * [ \`, space, leading `-`). `GET /api/fs` validates `?ref=` **and** passes
`--end-of-options` (git ≥ 2.24) before `<ref>:<path>` in `git show`, so a ref can never parse as an
option (`--output=/tmp/pwn` would create/truncate a file anywhere the server user can write).

## Clones speak only allowed transports

- `git.CloneArgs` puts `-c protocol.ext.allow=never` *before* `clone` (so the process parsing the URL
  gets it) and `git.CloneEnv` sets `GIT_ALLOW_PROTOCOL=http:https:git:ssh:file` +
  `GIT_TERMINAL_PROMPT=0` — enforced by git, independent of the user's `git config`.
- `git.ValidateCloneURL` mirrors it host-side: no leading `-`, no control characters, no remote-helper
  `::` transport (`ext::sh -c 'id'`), and a **case-sensitive** scheme check because git's own is
  (`HTTPS://` is refused as transport `HTTPS`).
- A clone source is **quoted back without its password**: `types.RedactURL` writes the log line and the
  progress message, so a source pasted as `https://user:token@host/` is not written down. Git redacts its
  own failure text; this covers the words MIKE writes.
- **Every** clone of a caller-supplied source goes through both halves — project creation
  (`api.prepareCloneTarget`) and the extension install (`extensions.CheckoutExtension`). Git's own
  refusal of `ext::` is a host default, not a defence (a host with `protocol.ext.allow=always` would run
  the payload as the server user). Use `git.CloneProtocolArgs()` for a clone that needs a bespoke flag —
  never drop the fence.
- Tests: `backend/git/clone_test.go`.

## A `commit_hash` is an object id, not a rev

`types.ValidateCommitHash` accepts 4–64 hex characters and nothing else, and is checked **where the value
is accepted** — `PATCH /projects/{id}/tasks/{id}/messages/{id}` stores `git_commit_hash` only after the
check — because that stored value is what the message-deletion path later hands to `ResetWorktreeTo`'s
`rev-parse --verify <hash>^{tree}` / `read-tree --reset -u <hash>` without re-checking it. Every hash MIKE
writes is `git stash create` output, so the rule costs no real request; without it
`{"git_commit_hash":"HEAD"}` discarded a task's work to restore a branch, and an option-shaped value
reached git as an option. Tests: `backend/server/handler_message_commit_hash_test.go`,
`backend/types/validate_test.go`.

## One slugifier for every name derived from user text

`types.Slugify` (`backend/types/slug.go`, `MaxBranchName` / `branchSlugMaxLen`) backs every name MIKE builds
from text. The functions beside it are judges and a parser, not copies of it, and none of them calls another
for its cap:

- **`types.BranchNameSlug` accepts a model's line for a task's branch or refuses it whole.** The line holds
  1..`BranchNameMaxWords` words — counted on what the model wrote, so `CI/CD` is one word even though it
  slugs to two — and what `Slugify` leaves is a ref that still has room for the collision tail. A line that
  breaks any of it returns `""`, which the caller reads as *keep the name you have*. Five words of a
  seven-word answer are a name the model did not choose, and git log would show it as if it had.
- **`types.SlugifyBranchName` truncates, because what it recovers is history** — a branch written before
  that budget existed. Cutting its tail there would drop the branch instead of the name.
- **`types.TaskBranchBases` and `types.TaskBranchMatchesBase` provide recovery names.** They match exact
  names and validated `TaskBranchSuffixLen` tails without guessing from an ambiguous final word. GC uses the
  same rule through `taskBranchKept`.

Non-ASCII letters are dropped, not transliterated. Never add a second copy of any of them.

The words come from the model that names the task, not from its title: `exec.generateBranchName` prefers
`task/<branch_name>` — the words `exec.TaskExecutor.NameTaskAsync` asked for and `BranchNameSlug` accepted —
and otherwise names the branch `task/<taskID>`, which `GenerateTaskID` already makes of three dictionary
words. A title never names a branch, whoever wrote it: the person's own typing, `autoGenerateTitle`'s first
line of the prompt and the model's own title are all titles. Nothing appends a tail to a name that was free;
`CreateTaskWorktree` appends one under the project's worktree lock, the one place that can tell a name is
taken. The model's answer arrives asynchronously, usually after the branch was named. It waits in
`tasks.branch_name`; `exec.tryApplyBranchName` puts it on the branch at the next safe moment — never while a
turn holds the worktree, and never once the work is done, committed by a click, waiting on a conflict, or
published to `origin`.
Tests: `backend/types/slug_test.go`, `backend/server/handler_fs_test.go`,
`backend/api/project_test.go`, `backend/extensions/registry_test.go`,
`backend/exec/executor_test.go` (`TestGenerateBranchName`), `backend/exec/task_naming_test.go`,
`backend/exec/branch_name_test.go`, `backend/git/worktree_branch_name_test.go`,
`backend/git/worktree_layout_test.go` (`TestBranchSweepsKeepModelNamedMainBranch`,
`TestBranchSweepsKeepTaskIDMainBranchWithCollisionTail`),
`backend/store/tasks_rename_test.go`.

## Publishing a task branch: `origin` only, never forced

A project that takes changes through a review publishes a finished task's branch instead of merging it. The
lane itself is `docs/commit-and-done.md → The push lane`; these are the git rules it must keep.

- **The remote is `origin`, or there is nothing to publish.** `git.RemoteName` is the only name the lane
  dials. It never adds a remote and never rewrites one, so the operator's own credentials are the only thing
  that reaches the repository.
- **No `--force`, and no `--set-upstream`.** `runPush` writes the refspec both ways —
  `refs/heads/<task>:refs/heads/<task>` — so the branch lands under the name the person will look for. A
  remote that already holds a different commit under that name refuses the push, and the refusal is what the
  person reads.
- **The catch-up fetch is bounded, and a failed one is not a refusal.** `fetchBranch` runs one
  `git fetch origin +refs/heads/<name>:refs/remotes/origin/<name>` under `pushFetchTimeout`: the base branch of
  a publish, and the branch a subtask's work is walked up to. `runPush` runs under `pushTimeout`. A cancelled
  context is what kills the child; `git.GitWaitDelay` only closes its
  pipes. Neither call rides a request's context, because the same code runs at the end of a turn.
- **git's own words are the diagnosis, kept in two sizes.** A refused push is logged in full and answered
  with `subproc.Summarize(out, subproc.AnswerMax)`, because the repository is the person's and the remote
  said why.
- **The address a project publishes to is read, never guessed.** `git.OriginRemote`
  (`backend/git/remote.go`) parses `git remote get-url origin` in every spelling a clone may carry. Any
  userinfo in the address is dropped there, so `Remote.String` and
  `GET /api/projects/{projectID}/git/remote` cannot repeat a credential someone wrote into a clone URL.
- **The stored credential has one destination, and the origin names it.** `git.Remote.APIBase` answers a
  GitHub server and nothing else: `https://api.github.com` for `github.com`, and `https://<instance>.ghe.com/api/v3`
  for a GitHub Enterprise Cloud Server whose clone host carries one label before `.ghe.com`. A name that only
  ends in that suffix, or holds it, is not a server. The token is spent at the answered address and nowhere
  else, through `httputil.DoOutbound` with redirects refused, and only to open the draft it was asked for. An
  opener handed no address refuses the call instead of picking one. A server at a private address is refused
  by that client, and the thread carries its reason.

Tests: `backend/exec/push_test.go` stages a local bare repository as `origin`, and
`backend/git/remote_test.go` covers every clone form including the credential written into the URL
(`go test ./backend/exec/ -run 'Push|MergeBranch' && go test ./backend/git/ -run Remote`).

## Which git calls carry a context

`git.GitWaitDelay` is the `cmd.WaitDelay` every constructor sets. What it buys is specific: after a child is
killed, `cmd.Wait` still waits on its **output pipes**, and a child that dies holding them (or a grandchild
that inherited them) would otherwise park the caller forever — the WaitDelay closes them and lets `Wait`
return. It does **not** stop a child that never gets killed, so a context-less `git` call hangs the request
to the completion of the TCP timeout, not of MIKE's patience.

A cancelled context therefore exists only where a caller has something worth cancelling: `git clone`
(`CloneContextWithProgress`, on the request context, so closing the tab stops it), pull/push (`handleGitRemote`, which
used to hold the per-project mutex for the full ssh timeout), and the extension install's
`clone`/`checkout`/`rev-parse`. The task branch's catch-up fetch and push (`fetchBranch` and `runPush` in
`backend/exec/push.go`) join that list, each under its own timeout: the same code runs at the end of a turn,
where no request is waiting. `HandleFetch` joins that list with a deadline of its own (`gitFetchTimeout`):
nothing in front of it waits on a click. The other ~60 local git call sites behind the three helpers (`Run`,
`gitRun`, `gitRunInGitDir`) are deliberately context-less: they run against a local repository, and
threading a context through them buys nothing at the sites that never block on a network.

## Ahead/behind: the status snapshot reads the last fetch, `git/fetch` is the one connection

`remoteAheadBehind` (`backend/api/git.go`) answers the Pull/Push numbers on
`GET /api/projects/{projectID}/git/status` with `git rev-list --left-right --count HEAD...@{upstream}`:
ahead then behind, read off `refs/remotes/…`. The status path therefore never opens a connection, and it
must not start one — the panel re-reads status on every silent reload of the changes list. A repository
with no upstream, a detached HEAD and an unborn branch all fail that rev-list, and each answers `0`/`0`
rather than an error: the status snapshot must still answer.

`POST /api/projects/{projectID}/git/fetch` is the only network read of the pair. It answers with the pair
and an `ok` saying whether the pair means anything now: `git fetch` under the project lock, on a context
bounded by `gitFetchTimeout`, then `remoteAheadBehind` while still holding that lock, so the pair it
returns is the one the fetch bought. A checkout whose HEAD tracks nothing is refused before a process
starts — there is nothing to count against. `GIT_TERMINAL_PROMPT=0` (`git.Env()`) is what turns a
credential prompt into an answer instead of a wedged request; the timeout is what bounds a remote that
never answers at all.

`GitStatusPanel` asks once, when it opens, and puts `—` beside Pull until an `ok:true` backs the number —
a pull or a push fetched too, so their numbers count as fresh. The Push number is shown whatever happened:
nothing the remote does moves `ahead` except a force-push.

Tests: `backend/api/git_test.go` — ahead, behind, and no-upstream on status, and `git fetch` moving the
behind count / declining without an upstream (`go test ./backend/api/ -run 'TestHandleStatus|TestHandleFetch'`).
`frontend/src/lib/components/__tests__/git-status-panel.unit.svelte.ts` owns the dash and the label.

## Checking this

`go test ./backend/git/` covers the command constructor, the execution fence, the stash bracket, the clone
transports, the diff baseline and the submodule share (`-run 'Submodule|Populate|Prune'`), and the block
grammar beside it (`-run 'Block'`). `go test ./backend/api/ -run 'RevertBlocks|RevertUndo'` covers the
per-block revert and its undo token. `make check-race` runs it again with the worktree locks watched.
