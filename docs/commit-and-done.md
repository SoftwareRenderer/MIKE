# Commit and Move to Done

What the click does, how merge conflicts are handled, and which files are excluded from commits. Read before editing `HandleCommitAndDone` (`backend/api/task.go`) or the merge/commit logic in `backend/exec/merge.go`.

### Commit and Move to Done — unstaged/untracked files
- **Only staged changes are committed.** "Commit and move to done" (`HandleCommitAndDone`, `backend/api/task.go`) ignores untracked files. These files stay in the worktree and are discarded when the task is deleted.
- **Conflicts are handed to the model.** If a worktree has conflicts, it is not refused. `StageIndexedFiles` (`backend/git/stage.go`) ignores unmerged paths to prevent committing conflict markers. `HandleCommitAndDone` then arms the task via `ArmCommitAndDone` and prompts the model to resolve the conflicts.
- **Review summaries provide context.** The model uses `request_review` summaries to resolve conflicts. `ReviewContextFor` (`backend/exec/loop_helpers.go`) extracts these summaries for `prompts/merge_conflict.tmpl`. If no reviews exist, the task's title and description are used.
- **A review arrives with a summary, or it is not a review.** `runRequestReview` (`backend/exec/tool_dispatch.go`)
  refuses a call whose `summary` is absent or blank. `hadRequestReview` (`backend/exec/loop_turn.go`) is set only
  for an accepted call, so a refused one commits nothing and marks nothing Done. The turn runs on so the model can
  call again, and the consecutive-failed-turns breaker bounds that loop.
  `TestSummaryLessReviewSettlesNothing` and `TestExecuteTool_ConversationToolsAnswerTheModel` fail when either
  half is dropped.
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

## The push lane

A project can answer that its finished work leaves the repository as a published branch rather than as a
merge. Repositories that only take changes through a review answer this way; `project.push_instead_of_merge`
(`backend/types/domain.go`) is where that answer lives.

- **One place decides.** `pushesInsteadOfMerge` (`backend/exec/push.go`) is the only reader of the project's
  answer. `MergeBranch` consults it, so the click, the end of a run and the turn that finished a conflict
  cannot disagree about whether they merge or publish.
- **The task's shape decides whether the answer applies.** Only a task whose work would land on the project's
  base branch is published. A subtask still merges into its parent's branch, because the parent publishes
  that branch when its own click runs.
- **`auto_merge` decides nothing for such a task.** A run in a publishing project commits and stops; the
  branch waits in Review for the person. Publishing is a click, not a run's last act.
- **The catch-up survives, the push does not skip it.** `PushBranch` first merges the base branch into the
  task branch, under the same stash bracket a merge uses, so the review the person opens carries what the
  remote already holds. It reads `origin/<base>` after a fetch; a remote that will not answer is a thread
  note and a catch-up from the local base branch instead.
- **A conflict from the catch-up interrupts, exactly as a merge conflict does.** It is left flagged for the
  resolver and no branch is published over it.
- **Nothing is forced and no remote is invented.** The remote is `origin`, the refspec is written both ways,
  and a branch is never pushed `--force`. A project without an origin, or a remote branch that diverged, is
  refused with git's own words bounded (`subproc.Summarize`) and kept in full in the log; the task stays in
  Review.
- **A published branch is announced, not merged.** The thread note says `Branch <x> pushed to origin`, and
  the base branch keeps whatever it held.
- **The draft is a courtesy, never a condition.** `draftPullRequest` (`backend/exec/draft_pr.go`) opens a
  draft pull request only when the project publishes, asked for a draft, has a GitHub remote and holds a
  token. Its result is one thread note either way, and a draft that failed to open never undoes a push that
  landed. The credential is spent only on the GitHub server the origin names (`git.Remote.APIBase`), through
  `httputil.DoOutbound`, and is sealed at
  rest: `docs/storage.md → What seals a project's token`.
- **The button says which of the two the click does.** `commitTargetFor`
  (`frontend/src/lib/utils/commit-target.ts`) mirrors `ResolveMergeTarget` and `pushesInsteadOfMerge`, and the
  review bar, the card's move control and the commit dialog's confirm are all worded from that one answer.
  The preview stream's `metadata` frame carries the server's answer and re-labels the dialog. A screen that
  guessed wrong has mislabelled a button; the server's answer is what runs.

**Tests:** `backend/exec/push_test.go` for the publish, the catch-up, the two refusals and the subtask that
still merges; `backend/exec/draft_pr_test.go` for the request and the four answers that ask for it;
`backend/git/remote_test.go` for every clone form; and `backend/store/project_secrets_test.go` for what
reaches disk.

## Checking this

- `go test ./backend/exec/` verifies the arming rule, the Done conditions, and which turns the commit message is written from.
- `go test ./backend/types/ ./backend/api/` verifies base branch ownership.
- `cd frontend && npx playwright test commit-and-done-unstaged` tests the UI interaction.
- `cd frontend && npx playwright test commit-status-released` tests that a click on the board leaves the review bar's commit button idle.
- `cd frontend && npx vitest run commit-dialog-regenerate` tests when the dialog offers another message and what that click does to the field.
- `cd frontend && npx vitest run commit-target review-bar-commit-verb card-commit-verb commit-dialog-verb` tests that the button, the card and the dialog name the same hand-off — the branch merged into, or the branch published.
