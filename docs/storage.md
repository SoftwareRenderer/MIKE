# Storage: transactions, schema, files

The general rules that reach this subsystem are in `AGENTS.md → Project Contracts`. This is the list of what is inside `tx`, what is deliberately
outside it, how the schema is created, and how an older database is completed by it.

SQLite, one connection (`SetMaxOpenConns(1)`) so the `PRAGMA`s apply everywhere; `store.Store.mu` is the
serialisation point. `NewStore` closes the handle on every initialization error; callers close a successfully
opened store. Reads that cross the package boundary use `Store.Query`/`Store.QueryRow` callbacks: the callback
scans while `mu` is read-locked, `Query` closes its rows before unlocking, and `QueryRow` requires the callback
to call `Scan`. A callback must not call back into the store. Tests: `TestQueryHoldsTheStoreLockThroughScan`,
`TestQueryRowHoldsTheStoreLockThroughScan`, and `TestQueryClosesRowsWhenScanStopsEarly`.

The other store tests are in `backend/store/` (`store_test.go`, `schema_test.go`, `schema_upgrade_test.go`,
`sessions_test.go`).

## One transaction per section that must land entirely

`Store.tx` (`backend/store/store.go`) is the only way such a section runs. Its callers are `SetActiveThread`,
`SwitchActiveThread`, `UpdateTaskBranch`, `ReconcileTaskBranch`, `DeleteThreadWithMessages`,
`CopyMessagesToThread`, `DeleteTaskMessagesAfter`, `DeleteProjectStats`, `ResetPasskeys`; `execer`
(same file, satisfied by both `*sql.DB` and `*sql.Tx`) keeps a helper's query text in one place.
`ResetPasskeys` belongs on that list because a reset that left a session alive would not have revoked
the device it claims to. It runs through `txContext`, which is
`tx` with a deadline from the caller. The `--reset-passkeys` command needs one: nothing above it can cancel,
and a database held by another process would otherwise hang the command forever. No other section takes a
context. A revocation or a commit that a navigated-away browser rolled back would undo the thing the request
was for.

Because the pool is one connection and `s.mu` is held across the section, a transaction buys **failure
atomicity, not isolation** — without it a `SetActiveThread` whose second statement failed leaves a task
with **no active thread at all**.

`SwitchActiveThread` is a section and not two calls: a failure between the two writes leaves the task named
after a thread no row flags active, with nothing logged to say which side to trust.
Test: `TestSwitchActiveThreadThatFailsLeavesTheTaskOnItsThread` — it aborts the task write, where
`TestSetActiveThreadThatFailsLeavesTheActiveThread` aborts the activating one.

The two delete paths that move a task — deleting its active thread, and deleting the row a fork's
checkpoint names — call it and stop at its refusal. The click answers a fault, and no branch delete, worktree
reset or broadcast after the switch runs. The branch of a thread whose row went stays behind for the branch
GC, which already treats a branch no thread names as an orphan.
Tests: `backend/server/handler_thread_switch_fault_test.go`.

A `*Locked` helper reads and writes through the `execer` it is handed, never through `s.db`. The pool is one
connection, so a second handle inside the section waits for the transaction that is running it — and `s.mu`
waits behind it, which stops every query in the process, not just this one.
Test: `TestCopyMessagesToThread_CutRowNotInSourceThread`.

What stays outside `tx` states its reason at its definition:

- `TransitionInFlightTask` is one statement.
- `CreateTaskMessage` must not lose a turn's message because a token counter failed.
- `SessionByToken`'s second statement is a throttled `last_seen` touch (60 s, `lastSeenInterval`) —
  the store serialises on one connection, so an unthrottled write makes every authenticated request a DB
  write.
- `initSchema` is one `Exec` of the DDL and it returns the error: a database whose tables cannot be
  created refuses the boot instead of being repaired underneath a request.

Mid-section faults are induced with SQLite `RAISE(ABORT)` triggers — never a production seam for tests.
Test: `backend/store/atomic_writes_test.go`.

## Project deletion

`store.DeleteProject` is one `DELETE FROM projects`: every child table declares `ON DELETE CASCADE` and
`PRAGMA foreign_keys = ON`. A hand-written child delete could only fail on its own, leaving the project
row standing over the children it already deleted — and a project ID is the slug of its path, so
re-adding the path finds its rows gone.

CASCADE is the **row** story only. `api.handleDeleteProject` deletes the project's tasks through
`TaskHandler.deleteTaskTrees` first, because a task owns a sandbox container, a worktree, branches and
upload directories that keep running with no row left to name them, and `staleContainerNames` skips
running containers — nothing else would ever remove them.

### The one folder a deletion may also take

`project.Path` is a directory this server reads but does not own, so the teardown above stops at its edge.
The exception is a folder this server wrote itself, and two columns say which rows those are:
`projects.cloned` for a checkout `git clone` wrote, and `projects.initialized` for a repository this server
wrote into a folder that was absent or empty. Only those two folders may be deleted with the project, and
both columns state one rule: **MIKE may delete a folder only when it wrote every file in it.**

Both columns are written by `createProjectFromRequest` and nowhere else, from which of this server's own
writes produced the directory. The two clone paths pass `folderCloned`. The `init_repo` form of
`POST /api/projects` passes `folderInitialized`: `prepareInitTarget` proves the folder absent or empty,
then `git.InitRepository` (`backend/git/init.go`) writes it — the same helper `POST /api/fs/init-git`
uses. No request field reaches either column. `init_repo` asks for the write, and the column records the
write. A refusal after it removes what was written (`unwriteProjectFolder`), so no row names a folder the
create did not finish. A project added from a folder the person already had, a folder
`/api/fs/init-git` initialized around the person's own files, and a development repository under
`extensions/_dev/` (whose author deletes it, `docs/extension-authoring.md`) get no grant, so their folder
is never deleted. A database file this build inherited gets both columns `0` from the shape pass: this
build cannot know which folders a clone or an init wrote, so it deletes none. The shape pass adds the
columns and no `schemaStep` exists for them — an older build reads them, ignores them, and treats a newer
row's folder as one it may not take.

- `api.removeProjectFolder` asks the boot's `HostRoot` again before it removes anything: the row's path is
  bytes in a database, and only the jail says where this server may write. A link or a non-directory at the
  name is refused — deleting a link is not deleting the folder whose name was typed.
- `protectedRoots` is what the tree may not hold: the jail's own roots, the worktrees directory, the
  directory holding this server's SQLite file (`config.ConfigStore.DatabaseDir()`) and the working
  directory. `fsutil.RemoveTree` refuses a folder holding any of them.
- The folder goes **before** the row, so a removal that fails leaves the project on the board to retry
  rather than a checkout no row owns and no screen can reach.

Tests: `backend/api/project_delete_data_test.go` (the refusals and the removal),
`backend/api/project_init_folder_test.go` (what earns the init grant and what is refused it),
`backend/store/projects_cloned_test.go` (each column reads back as it was written).

## The schema is created whole, and an older file is completed

- `baseSchemaSQL` (`backend/store/migrations.go`) declares every table, column and index the task, project,
  message, thread and stats reads use, and `applySchema` runs it on every start. The three credential
  tables are declared beside their own accessors (`sessionTable`, `apiTokenTable`, `passkeyTable`) under
  the same rule. Every statement is `IF NOT EXISTS`.
- A new column goes into `baseSchemaSQL`, in the order its scanner reads it. That declaration is the only
  place a column exists: the upgrade pass reads the same text back rather than keeping a second list.
- `task_branch_renames` records automatic old-to-new branch edges for one task. It is written inside the same
  transaction as the task and task-named thread reconciliation, and its task/project foreign keys remove the
  provenance with the rows. It is evidence for stale-copy recovery, not a second branch owner.
- `task_network_runs` stores one JSON relay ledger per `(task_id, run_id)`. `RecordNetworkRun` replaces only
  that run's snapshot as newer relay ticks arrive; `NetworkRuns` reads the runs oldest first. The task foreign
  key removes the history with the task. The complete rows survive Done, reloads and server restarts, and a
  later run is a new key rather than a reset of the earlier ledger.
- `applySchema` (`backend/store/schema_upgrade.go`) runs the statements in two passes with the `ALTER`s
  between them — tables, then the columns the file lacks, then the indexes. The order is the mechanism: an
  index naming a column this release adds fails on the very file being upgraded if it is created first.
- A column is the only thing the shape pass adds, and it compares by **name** — `checkColumns` never reads
  a declared type. What it refuses is what it cannot add: a declared column `ALTER` cannot fill for rows
  that already exist, and a name in `sqlite_master` holding anything but a table. Measured on this tree, a
  column renamed in the DDL is absorbed as an add, the old name left standing and unread. That is why a
  rename is a step and never an edit to the DDL alone.
- `backend/store/schema_test.go` compares each table's `PRAGMA table_info` against the column list its scan
  path selects, and walks each surviving read's query plan. An index dropped from the DDL fails a test
  rather than turning a lookup into a scan.
- `ALTER … ADD COLUMN` fills an existing row with the column's declared default, so a column that arrives
  after a release needs a default its scanner can read. `tasks.session_id`, `branch` and `output` declare
  `NOT NULL DEFAULT ''` for that reason, and `TestEveryColumnCanBeGivenToAnOlderDatabase` refuses a column
  that is none of addable, founding, or read as NULL.
- A column that arrived **nullable** is beyond that pass: the column is there, so no `ALTER` runs, and rows
  holding NULL fail every scan that reads the column as a value. `2026-10-26-tasks-null-to-blank` repairs
  exactly those three columns, and `TestARowThatArrivedWithNullsBootsAndReads` fails without it.

### What seals a project's token

- Three project columns decide how a finished task's work leaves the repository:
  `push_instead_of_merge` and `github_draft_pr`, both `INTEGER NOT NULL DEFAULT 0` and therefore addable by
  the shape pass, and `github_token`, which holds `NULL` when no credential is stored.
- `github_token` holds a sealed record and never text. `ProjectSecrets` (`backend/store/project_secrets.go`)
  is the only writer and the only reader, sealing under the `crypto.Box` this process was given at startup —
  the same key the provider keys and the extension secrets use.
- The purpose is its own (`project-github-token`) and the record is bound to the project's id, so one
  project's token does not open under another project's row, nor under a provider key.
- `NULL`, not `''`, is what makes a clear a clear: an empty string would read back as a stored credential of
  no characters. An empty token writes `NULL`, and `GitHubToken` answers "nothing to spend" for both NULL
  and a record that will not open.
- No key, no secret. Without a box the token is dropped where it would otherwise be stored in the clear, and
  the log names the project that lost it.
- The row never carries the credential. `scanProject` (`backend/store/projects.go`) reads the column into a
  local and sets `github_token_set`, which is all a read answers, and the write side takes
  `github_token` only on `PUT /api/projects/{id}`: absent leaves the stored one alone, empty clears it.

**Tests:** `backend/store/project_secrets_test.go` — the round trip, what reaches disk, and what a store with
no key stores.

### The marker, and the step ladder beside the shape pass

- The marker is one table, `schema_meta` (`backend/store/schema_meta.go`). Its `schema_version` row is written
  when it is missing or holds another marker layer, and left alone otherwise, so a file this build has already
  stamped takes no write at boot. The row says the file has been through a build that owns the layer; no such
  row says the file predates it. A file carrying 1..12 in `PRAGMA user_version` is a pre-release build, because
  only those ran the chain that wrote it, and the boot says so in words that name the columns nothing reads any
  more. `PRAGMA user_version` is read for that one sentence and never written,
  and `TestFreshDatabaseCarriesTheSchemaMarker` pins that a fresh file still reads 0 there.
- Structure needs no step. `applySchema` adds what a file lacks from the DDL alone, so a step that only
  added a column would state one fact in two places.
- The ladder is `schemaSteps` (`backend/store/schema_steps.go`): keyed steps for the work a column
  declaration cannot express — a rename, a rewrite, a value whose meaning moved. Keys are dated and
  registered oldest first, because two task branches collide on the next integer far more easily than on a
  name. A step runs once, records `step:<key>`, and a failure stops the boot naming the step and leaves no
  row, so the next boot tries again.
- A step is `OneWay` only when it destroys what an older binary reads — a rename or a drop, not a rewrite
  that leaves the row more readable than it was. A file marked with a one-way step this build does not have
  refuses the boot naming it; a file ahead of this build by an additive step boots with one `Warn`.
  `TestAFileFromTheFutureRefusesAStepItCannotUndo` and
  `TestAFileFromTheFutureBootsWhenTheStepOnlyAdded` are those two.
- The floor is the schema `v0.1.1` shipped, kept verbatim at `backend/store/testdata/schema-v0.1.1.sql`.
  A file with no marker row is trusted to be at least that, because `v0.1.0` and `v0.1.1` declare the same
  shape and no released build ran the deleted chain. `TestBaselineStaysASubsetOfTheDDL` is what fails the
  day the DDL stops declaring something the baseline declared, which is the day that trust stops holding
  and the floor becomes a refusal.
- A foreign key is never added to a table that predates it, because SQLite has no `ADD CONSTRAINT`. An
  upgraded file therefore keeps no `ON DELETE CASCADE` on its old tables; deleting a project removes its
  tasks through `deleteTaskTrees` before the row goes, and that is the invariant the deletion path holds.
- The sandbox measurement columns are absent from `UpdateTask`: `memory_supervisor_paused`
  (`SetMemorySupervisorPaused`), the pair `sandbox_memory_peak_mb` / `sandbox_oom_kills`
  (`RecordTaskSandboxMemory`), and the pair `sandbox_net_rx_total` / `sandbox_net_tx_total`
  (`RecordTaskSandboxNetTotals`). The memory values are written as a container is removed; the network
  values add each stopped run's final totals, so a quiet run adds zero and cannot erase earlier activity.
  A task copy read before those writes is alive during most runs. So `UpdateTask` returns the columns and
  puts them back into the struct it hands to the broadcast — otherwise the write would erase a measurement,
  and a card would lose the alert or network history the user has not seen yet.
- `memory_alert_acked` and its three numbers have one writer too, `DismissTaskMemoryAlert`, and the same
  read-back: a dismissal arriving while an executor holds a task copy must survive the copy's next
  `UpdateTask`. Neither writer touches `updated_at`, so neither a teardown nor a dismissal reorders the
  queues that read those columns. The flag is what says "someone dismissed it": `{peak 0, kills 2,
  limit 0}` is a real dismissal on a kernel without `memory.peak`, so the three numbers alone cannot
  carry it.
- `title_llm` is a property of the `title` string, so whichever write stores a title stores who wrote it:
  `SetTaskTitle`, and a person's title `PUT` with the mark cleared. A run's task copy puts both back from
  the stored row, so `UpdateTask` carries the column — a mark that outlived the title it described would
  name a branch after text nobody chose.

## An instant that SQL compares is fixed-width UTC

`ORDER BY`, `>=` and `<` on a stored timestamp compare **text**, so the text must be one fixed width and
one zone. `time.RFC3339Nano` is neither: it trims the zeros off the end of the fraction. And `Z` (0x5A)
sorts above every digit, so the earlier `…:07.3892121Z` came back **after** the later `…:07.38921216Z` —
which is how a chat could read its own turns the wrong way round. A zone offset is the other half of the
same fault: it repeats an hour of wall-clock time at a fall-back. `task_messages.created_at` is stored through `formatMessageTime`
(`messageTimeLayout`); `task_threads.checkpoint_message_time` through `ptrTime`, because
`ThreadsByCheckpointMessageTime` matches that column against a message's `created_at` rendered by its
caller. `rowid` breaks an exact tie, as `LastMessageInThread` already did; the listing queries do the
same. Tests: `backend/store/messages_time_test.go`.

The two sides of a comparison must also carry the same precision. `tasks.updated_at` is stored at whole
seconds, so an instant read back from it is up to a second early — and a second holds a batch of message rows.
A range over `task_messages.created_at` therefore never takes its floor from that column. A caller that needs
a floor captures the instant at the moment it decides, and
`TestSummarizationRedatesNothingThatPredatesIt` is what catches a floor read back instead.

`tasks.committed_at` is such a floor: the commit message is written from the thread rows after it
(docs/commit-and-done.md), so the column is stored through `formatMessageTime` rather than `ptrTime`, and
`backend/store/tasks_committed_at_test.go` pins that text.

The frame that names a message row carries this column's instant for that row — at whole-second precision,
which is all a printed label shows — rather than a fresh reading of the clock. The wire and the column
cannot then disagree about one row (`docs/api-contract.md → Frames`).

## A conversation is read in the order it was written

`idx_task_messages_thread_time(thread_id, created_at)` and `idx_task_messages_task_time(task_id, created_at)`
are what every `ORDER BY created_at, rowid` on `task_messages` reads through.
A single-column index on `thread_id` or `task_id` satisfies the `WHERE` and leaves SQLite to sort the whole
thread — every content column of it — in a temp B-tree, so the read costs the thread before it returns a row.
The windowed read (`TaskMessagePage`, `docs/api-contract.md → The conversation is a window`) is bounded by
its window only because these two carry the order.
A composite index covers what a
single-column one covers, so the DDL declares the composite alone and no insert pays for a second copy.
`EXPLAIN QUERY PLAN` is asserted, not assumed: `backend/store/messages_window_test.go`.

`idx_task_messages_user_thread(thread_id, created_at) WHERE role = 'user'` and its `task_id` twin are that
order cut to prompts, and `UserTurns` reads through them
(`docs/api-contract.md → The conversation is a window, not the thread`). Over the shared index the same read passes
every row of the turn below the prompt it is looking for, so its cost is the turn's length. A partial index
keeps `rowid` as its last key column, which is what lets the role filter keep the tie rule; putting `role`
in the shared index instead pushes `rowid` back and puts a temp B-tree in every conversation read. Tests:
`backend/store/messages_turns_test.go`.

## Free pages go back to the operating system

A database in SQLite's default mode gives back only the pages a delete emptied at the very end of the
file; every interior free page stays on the freelist and the file keeps that size forever. The live file
measured 360 MB with 152 MB of it pages no row uses. `backend/store/vacuum.go` owns both halves of the
answer.

- `NewStore` puts the file in `PRAGMA auto_vacuum = INCREMENTAL`. The conversion is a `VACUUM`, because the
  pragma is ignored on a file whose header has already been written. That rewrite is the last unbounded
  one the file ever pays — 791 ms for this install's 360 MB file, timed at the boot that converted it —
  and a new file takes the mode in microseconds. A refusal is logged and boot continues: such a database
  answers correctly, it just keeps the size of everything ever deleted from it.
- `StartVacuumSweep` truncates free pages in bursts on the server's base context. No shutdown stage names
  it, because the detached-work stage cancels it and the database closes after that stage.
- `vacuumFloorPages` keeps a truncation off the serialisation point until 16 MB is there to give back.
  `vacuumBurstPages` caps one hold at 43 ms, measured on this host's disk with the log it applies included,
  so a deeper mess unwinds over later ticks instead of in one hold.
- **A burst is not over when it returns pages.** In WAL mode the main file lags the page count, and
  SQLite's own auto-checkpoint waits for ~1000 dirty pages — a threshold reclamation never has to cross.
  `reclaimFreePages` therefore checkpoints, and checkpoints again *before* measuring: a page freed inside
  an unapplied transaction is not in the file's freelist, and `PRAGMA freelist_count` reads the file. A
  database holding 500 free pages measured `freelist_count = 0` until its log was applied.
- Incremental rather than FULL autovacuum. FULL moves pages inside whichever write next finds a freelist,
  so a task deletion's cost lands on the next unrelated insert with no bound anyone chose. Here the cost
  sits in one statement on a timer this package declares.
- Fragmentation is out of reach and stays out. A burst truncates pages no row uses at all; it cannot
  compact a page that is half empty. Only the boot `VACUUM` does that, which is why it runs once rather
  than never.

## File permissions

Data dir `0700`; `kanban.db` plus `-wal`/`-shm` `0600` (`backend/store/store.go`); `kanban.trace` `0600`
(`main.go`). `data/tls` is `0700`, its `*.crt` `0644` and its `*.key` `0600` — written owner-only even when
replacing a file that was not, by `writePrivateFile` in `backend/tls/tls.go`.

## IDs

Task and thread IDs (`backend/types/idgen.go`) draw dictionary words through `crypto/rand`
(`secureIndex`), never clock-seeded `math/rand` — they surface in URLs, branch names and worktree paths.
A failing system source panics rather than issuing a guessable ID. Shape: `word-word-word`
(`frost-amber-quartz`) for tasks, two words for threads (`GenerateThreadID()`), and the board URL is
`/?task=frost-amber-quartz`. Test: `backend/types/idgen_test.go`.

## Every upgrade is logged

- A boot that added a column to an older file logs which columns before it serves a request, under
  `component=store`, and says nothing else. Nothing in the app carries the news: an added column is a fact
  about the operator's file, and the board reads it from the same boot that wrote it.
- A step that ran logs its key, and the values it rewrote when it rewrote some. A boot that did nothing
  logs nothing, which is the assertion the quiet-reopen tests make.
- A database this binary created logs nothing, because every column the DDL declares is already there.

## Checking this

`go test ./backend/store/` covers the transaction boundary, the schema against its scanners, completing an
older file, the stored instants, the ID shapes and the free-page reclaim.
`-run 'Autovacuum|DefaultMode|ReclaimFreePages'` is the reclaim on its own;
`-run 'TestSchemaUpgradesAnOlderTableInPlace|TestEveryColumnCanBeGivenToAnOlderDatabase'`
is the upgrade path and the gate that keeps it open, and the first of those asserts the boot logged the
column names it. The refusal is
`-run 'TestSchemaRefusesAFileItCannotBringUp|TestSchemaRefusesWhatIsNotATable'`.
The marker, the ladder and what the boot says about a file older or newer than this build are
`-run 'SchemaMeta|SchemaMarker|SchemaStep|Baseline|Future|PreRelease|Nulls'`.
