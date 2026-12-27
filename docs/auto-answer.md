# Auto-Answer

Use this guide before modifying `automatedAnswers` (`backend/exec/executor.go`), `ask_question` handling, the text-only stop in `finalizeTextTurn` (`backend/exec/loop_turn.go`), or `autoAnswerTextStop` (`backend/exec/loop_helpers.go`).

Subtasks run on behalf of their parent. When a subtask calls `ask_question`, the system walks to the root ancestor and uses that task's context to generate an answer and continue the run. For a direct child, the root ancestor is its parent. Only two specific stop conditions are auto-answered.

## Eligibility: The `Autostarted` Flag

`Autostarted` (column `tasks.autostarted`) tracks a task's origin for the current run. It is reset by `StartTask` on every start. It distinguishes whether a task was started by a direct user action or automatically by the system:

| The run began when… | `Autostarted` |
|---|---|
| Start, retry or drag on **this** task (the three routes that start one, all through `startUnderSchedule`), or a real user send through `HandleSend` | false |
| Start or drag on its **parent**, or on a task whose subtasks run instead — every handler and route that starts a branch reaches `StartReadySubtasks`, which starts what `subtasksToStart` picks | true |
| Sibling continuation after another task finished, or the parent's own start once all children are done (`AutoStartNextSibling`) | true |
| The memory supervisor resumed it after a memory pause (`resumeProvenance`) | whatever the paused run recorded |

`subtasksToStart` is that pick: every startable descendant under the **Run subtasks in parallel** setting, and
the single deepest one without it.

The memory supervisor picks tasks to resume based on memory cost, not origin. Therefore, `resumeProvenance` preserves the `Autostarted` status from the paused run. This prevents a task started by a user from being auto-answered after a memory pause.

Starting a parent automatically enables auto-answering for its entire subtree. Tasks started directly by a user are never auto-answered. A real user send to a subtask clears its `Autostarted` flag: the person is now involved, and subsequent stops wait for that person. System-generated loop hints are not user messages and do not clear the flag.

Auto-answering requires a parent chain with a root ancestor. The guarantee below covers **act mode**. In `plan` and `explore` the run's output is the deliverable and its approval is the person's, so those modes wait for them: `finalizeTextTurn` never continues a planning or exploring run on an automated answer. `ask_question` is still answered in those modes, because answering a question is not the same as continuing a run on someone's behalf.

## The Answering Process

The system makes a non-streaming LLM call without tools. It uses `prompts/answer_question.tmpl` (the root ancestor's title and prompt) and `answer_question_user.tmpl` (the questions). Intermediate ancestors do not supply the answering context. The endpoint is a ladder, best first: the root ancestor's pair, the subtask's own pair, then the Utility pair (`utilityTarget`). A task row keeps the pair it was created against, so an ancestor's row can name a provider the operator has since removed, re-pointed, or switched to an agent, while the descendant's own turn dials a pair that still works. A pair that is incomplete or whose URL is an agent endpoint is skipped; a pair whose call fails hands the question to the next one. Only when every pair has failed is the question forwarded to the user. `answerTargets` owns the list and `automatedAnswers` walks it.

The model must answer with numbered options (e.g., `1) … 2) …`). `splitNumberedAnswers` validates these markers; decimals are ignored. A response of nothing counts as that pair failing, so the next pair is asked. Any numbering error or missing segments is a failure of the answer itself — the next pair is not asked to guess, and the question is forwarded to the user.

## Shape 1: `ask_question`

The answer replaces the original `ask_question` tool result: the `toolResult` output is overwritten, the database row is updated via `UpdateTaskMessageToolResult`, and a new `tool_result` frame is broadcast. `ToolCall.svelte` identifies these as automated answers. If auto-answering is declined, the task moves to review.

A call the server sent back for information (`mcpAsk` on the `toolResult`) is the same shape with one
difference: the sentence is not the answer, it is the *question* a server asked. The reply is handed to
`completeMCPAsk`, which dials the server again with it and writes the server's own answer into the row.
A reply that does not cover what the server declared required is not sent: the question goes to the
person instead, since guessing at a server's form is theirs to answer, not the parent's.

When `StartTask` finds a successful `ask_question` at the end of an autostarted child's thread, it sends
that stored row through the same settler before the first LLM call. A queued user message suppresses the
answer. A result that already differs from `args.question` is left alone, so a restart does not answer the
same question twice. Person-started children keep their questions for the person.

## Shape 2: a turn that ends with only a message

For a question stop, `finalizeTextTurn` first settles the turn (marking it as review, releasing the slot, and sending a `complete` frame), runs auto-summarization, and processes any queued user messages. `autoAnswerTextStop` runs last, ensuring that a real user message always takes precedence over an automated answer. A statement-only stop is handled in the act-mode loop branch: the detector records its system hint, then an eligible autonomous child is answered before the next LLM call. Loop hints never count as user involvement. On a successful answer, the executor:

- writes the answer as an **advisory** row (`kind: "auto_answer"`, `flushAdvisories`). This prevents the summarizer from mistaking the automated answer for a user message. `toAPIMessage` treats advisories as user messages for the model's context, and the row is persisted. The UI uses `advisoryLabel` for the card title.
- reclaims the running-task slot (`syncTaskSlot`), re-establishes the run claim (`persistTaskClaiming`), broadcasts `status/running`, and triggers the next LLM call (`turnNextLLMCall`).

It returns `turnWaitIdle` to maintain the settled turn, or `turnStop` if the slot wait was cancelled. This happens before `AutoStartNextSibling`, as a continuing run has not yet finished its branch.

When `StartTask` finds an assistant-last thread for an eligible autostarted child, it carries that prose into `executeTask` as an initial text stop. Trailing `IsLoopHint` rows are skipped when finding the last meaningful message, so a hint cannot hide the assistant stop; a real user row still takes precedence. The executor answers prose-only messages, including statements without `?`, before acquiring run slots, writes the same advisory, and then enters the normal loop; a queued real user message takes precedence. If answering is ineligible or fails, the start settles to Review/idle as before. This path does not reclaim a slot because the start has not released one.

## Nobody Answered: the Row Says Who Was Missing

An autonomous run parks in Review only where a person is the one who can continue it, and the row then says why the run came there. Without that sentence the board reports a turn that finished on its own, and only the log knew the run was waiting for words. `waitingForReplyOutput` builds the wording and `task.Output` carries it:

| The answer did not happen because… | The row says |
|---|---|
| every answering pair failed, or none is configured | `Waiting for your reply — the parent's context could not answer: <cause>` |
| the reply did not cover every question | `… the answer covered N of M questions` |
| a server's own ask was not satisfied by the reply | `… the answer did not satisfy the question a server asked` |
| the run has no ancestor | `Waiting for your reply — this run has no parent context to answer from` |

Each of the three stops writes it. `settleAskQuestion` writes it before the `complete` frame, whose summary becomes "Agent has a question nobody could answer". `finalizeTextTurn` writes it through `explainAutostartedWait` after `finishIdleTask` settled the turn as a finish. `settleAssistantLastTask` takes the cause from the start path that could not answer. `answerTextStop` reports the cause beside its answer, and `textStopWaitCause` supplies the one case auto-answer never attempted.

A person-started run keeps its own wording: it stopped for the person who started it, and an answer failure there is something that did not happen.

## Limitations

The answering model only sees the root ancestor's title and prompt; it has no access to the subtask's history, flags, or tools. Merge decisions are handled separately: `auto_commit` and `auto_merge` are only used during `request_review`, which auto-answer does not trigger. `ArmCommitAndDone` remains the only way to authorize a merge. For example, a subtask with `auto_merge=false` will be auto-answered, commit its own branch, and wait in review without affecting the parent's branch.

Merging a child is the operator's opt-in, not the answering model's: `ApplyTaskCreationDefaults` carries the parent's `subtasks_auto_merge` into the child's `auto_merge`, `EnforceAutoMergePrerequisite` makes that imply `auto_commit`, and `settleReviewTurn` merges when the child calls `request_review`. A child whose parent never opted in lands in Review — the opt-in not taken, not a stuck run.

Two parked cases stay, both with the reason on the row. A **root task started by the scheduler** once its children finished has no ancestor, so nothing can answer it (`rootTaskForAnswer` refuses, and `textStopWaitCause` says so). A run whose `Autostarted` flag is false was started by a click, and its questions belong to whoever clicked.

Nothing caps the number of answers per run. The bounds are the loop detector (`maxLoopHints` fails the task) and cancellation; a failed merge or an unresolved conflict still waits for a person.

## Tests

`backend/exec/auto_answer_test.go` — the root-ancestor walk and broken-chain guards, the answering call, which pair answers when the ancestor's pair is unreachable, blank, or an agent endpoint, that a malformed answer is not asked of another pair, the answer grammar, question selection, and the stored-result restart guard. `backend/exec/auto_answer_parent_start_test.go` — a stored question answered for a parent-started child, left unanswered for a person-started child, and a parent-started child answered from its own pair while the root's pair is dead. `backend/exec/auto_answer_text_stop_test.go` — the text-only stop: continued and answered, unanswered when user-started or in plan mode, answered without reaching the merge, statement-only and trailing-hint restart cases using root context. A real user send suppresses answering. A parked run names who could not answer, for both shapes and for a run with no ancestor; the person-started wording stays. `backend/exec/duplicate_send_test.go` — a person's message identical to a loop hint is stored as real input rather than deduplicated. `backend/exec/stop_pause_test.go` — `TestStartTaskAssistantLastSettleIdle` keeps the person-started fallback. `backend/exec/tool_mcp_test.go` — the MCP ask that an auto-answer completes inside the turn. `chat-entries.unit.ts` titles the card. `memory_supervisor_test.go` pins that a resume keeps the provenance the paused run recorded. The executor specs drive real runs, so `make check-race` covers them. `frontend/tests/e2e/auto-answer-card.spec.ts` runs an auto-answered `ask_question` and measures the answer card. Its block carries `.tool-result`, the bash transcript box, so a missing reset hides everything past 120px.
