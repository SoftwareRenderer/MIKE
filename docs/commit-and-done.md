# Commit and Move to Done

What the click does, how merge conflicts are handled, and which files are excluded from commits. Read before editing `HandleCommitAndDone` (`backend/api/task.go`) or the merge/commit logic in `backend/exec/merge.go`.

### Commit and Move to Done — unstaged/untracked files
- **Only staged changes are committed.** "Commit and move to done" (`HandleCommitAndDone`, `backend/api/task.go`) ignores untracked files. These files stay in the worktree and are discarded when the task is deleted.
- **Conflicts are handed to the model.** If a worktree has conflicts, it is not refused. `StageIndexedFiles` (`backend/git/worktree.go`) ignores unmerged paths to prevent committing conflict markers. `HandleCommitAndDone` then arms the task via `ArmCommitAndDone` and prompts the model to resolve the conflicts.
- **Review summaries provide context.** The model uses `request_review` summaries to resolve conflicts. `ReviewContextFor` (`backend/exec/loop_helpers.go`) extracts these summaries for `prompts/merge_conflict.tmpl`. If no reviews exist, the task's title and description are used.
- **Conflict resolution uses `git add -u`.** The commit that resolves a merge conflict (`commitConflictResolution` in `backend/exec/merge.go`) stages tracked files only, not untracked files.
- **Conflicts interrupt, but do not cancel, the click.** If a merge conflict occurs, the process pauses. Once resolved, the system merges into the target branch regardless of the `auto_merge` setting.
- **Click state is tracked in memory.** The server uses `ArmCommitAndDone` (`backend/exec/merge.go`) to remember that a merge was triggered by a user click. A task is marked Done only if it successfully reaches the target branch.
- **The queue badge the review bar spins on is the server's to clear.** The click fills the project's commit slot with a `commit_status` frame, and the handler's `defer` empties it. A commit made on a board card, in a second browser or replayed from the offline queue therefore cannot leave that bar spinning over a task nobody is committing. `docs/api-contract.md → The commit slot is released by the server, not by the click`; `commit-status-released.spec.ts` fails when the release is dropped.
- **Worktree exclusion.** If the worktrees directory is inside the project, `CreateWorktree` (`backend/git/worktree.go`) adds it to `.git/info/exclude` so it does not appear in `git status` or `git stash -u`.
- **Successful merges mark the task Done.** If the merge succeeds, the task is marked Done even if restoring the project's uncommitted work later causes conflicts. In this case, the system issues a warning, but the task remains Done.
- **Interruptions defer the commit.** If a turn is interrupted (e.g., by `request_review`), the commit and merge are deferred until the turn that finishes the work.
- **Assisted-by trailer.** The block is added only when `AssistedByEnabled` (`backend/types/domain.go`)
  says the project asked for one. A project may write its own line — `commit_assisted_by_line`, edited
  under Settings → the project's tab — and then that line is appended verbatim and alone: no model is
  named beside it. Left blank, each contributing model gets its own `Assisted-by: MIKE:<model>` line,
  named as it is configured; `buildAssistedBy` (`backend/exec/context.go`) keeps a `prefix/model` id
  whole, because the prefix is what tells two provider models apart. A message carries one block:
  `GenerateCommitMessage` (`backend/exec/merge.go`) appends it, and a fallback that already carries one
  says so. A typed line that holds a newline, or is longer than 255 characters, is refused
  (`types.ValidateAssistedByLine`).
- **The commit message is written from the thread's review summaries.** `ExtractCommitContext` (`backend/exec/context.go`) hands the generator the first user message plus every `request_review` turn. The working turns between them are not sent. A thread with no review has no summary, so its whole text is sent instead: every user and assistant message, and no tool call.
- **That window opens at the task's last commit.** `commitWindow` (`backend/exec/merge.go`) reads the thread and `sinceLastCommit` (`backend/exec/context.go`) keeps only the rows written after `tasks.committed_at`. Only this click stamps that column, and only when its commit landed. A reopened task's next message therefore names the work that followed the commit, never the bytes the branch already holds. A task nobody has committed keeps its whole thread; a committed task whose window says nothing gets its title and no provider call. The boundary is read from the stored row, not the caller's task copy, which a run can hold from before a click that committed mid-turn.
- **The generator's instructions are templates.** `prompts/commit_message.tmpl` says what a message must look like and `commit_message_user.tmpl` wraps the transcript; `buildCommitMessages` (`backend/exec/context.go`) renders the pair through `RenderCommitMessagePrompt` (`backend/prompts/prompts.go`), so an edited file beside the binary, or a translation pack, changes it. Neither call site fails a commit when the render fails: the task's title is the fallback.
- **The dialog can ask for another message.** The regenerate control sits on the line under the field. It appears only once a generation has finished. The click discards what the field holds and re-opens the preview stream. Each stream is a fresh model call: `HandleCommitPreviewStream` caches nothing and holds no single-flight. The Changes panel's project-level commit names no task, so it shows no such control.

- **A merge the person's own checkout blocks is answered 409, in words they can act on.** The click's merge
  parks the project's in-progress work, and that bracket can refuse twice. The checkout can already hold
  conflict markers, so nothing can be parked (`git.PushConflictError`), or the parked work can come back
  refused rather than conflicted (`git.RestoreRefusedError`). Both become `errs.Conflict` naming what to
  open: the conflicted files and whose checkout holds them, or the stash entry
  (`StashMessageForAutoMerge`) still holding their work. Any other merge failure is
  `errs.Operation("merge <task branch> into <target>", cause)` — the browser reads MIKE's sentence and the
  log keeps git's. One place writes them: `parkedWorkRefusal` and `mergeFault` in `backend/exec/merge.go`,
  and `httputil.Fail` stays the only place a status is chosen. `mergeFault` never re-writes a merge that
  delivered, because `errs.Operation` unwraps only to its class and would hide the sentinel
  `MergedDelivered` reads.
- **A refused restore leaves the task out of Done.** The merge landed, but the person's copy of a file is
  still only in the stash. The click names the stranded work, and the task waits in Review.

**Tests:** `task_test.go`, `backend/exec/merge_restore_test.go`, `backend/exec/merge_classification_test.go`, `merge_conflict_resolution_test.go`, `commit_and_done_test.go`, `backend/exec/commit_message_test.go`, `backend/store/tasks_committed_at_test.go`, `backend/git/worktree_test.go`, `backend/git/push_stash_test.go`, and e2e `commit-and-done-unstaged.spec.ts`.

### Where the work lands — the base branch

- **Root tasks own the base branch.** `base_ref` is the branch chosen for a root task. Child tasks merge into their parent's branch and do not have their own `base_ref`.
- **Subtask base branches are cleared.** `types.ClearSubtaskBaseBranch` (`backend/types/task_defaults.go`) removes the `base_ref` and `base_commit` whenever a task is assigned a parent.
- **Inheritance during creation.** A root task created via `create_task` inherits the base branch of the task that created it (e.g., a plan-mode run on `test` decomposes into `test`).
- **Merge target resolution.** `ResolveMergeTarget` (`backend/exec/merge.go`) ensures child tasks merge into their parent's branch (or the project's origin branch) and never their own `base_ref`.

**Tests:** `backend/types/task_defaults_test.go`, `backend/exec/create_task_test.go`, `backend/exec/edit_task_test.go`, `backend/exec/subtask_merge_test.go`, and `backend/api/task_test.go`.

## Checking this

- `go test ./backend/exec/` verifies the arming rule, the Done conditions, and which turns the commit message is written from.
- `go test ./backend/types/ ./backend/api/` verifies base branch ownership.
- `cd frontend && npx playwright test commit-and-done-unstaged` tests the UI interaction.
- `cd frontend && npx playwright test commit-status-released` tests that a click on the board leaves the review bar's commit button idle.
- `cd frontend && npx vitest run commit-dialog-regenerate` tests when the dialog offers another message and what that click does to the field.
