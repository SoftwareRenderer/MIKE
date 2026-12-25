# The context window

A turn's request is assembled in `backend/exec/context_fit.go` and sent from the exec loop. This owns the
judgement of whether it fits: the budget, what is measured to compare against it, and what happens when the
answer is no. What a provider does with a request that arrives too large is not covered here — MIKE never
finds out, because the request was already made to fit.

## What must stay true

- **The request being sent is the thing measured.** That is what the provider counted for the conversation at
  its last call, plus every message appended since — a read appended after the last answer is exactly the
  bytes that overflow.
- **A predicted overflow is bounded before the call.** The oldest complete turns are removed and the projected
  request is measured again. A request that already fits is returned unchanged, including one between
  `promptBudget` and the hard window.
- **The provider's own count wins over a guess about it.** The estimate prices message text and tool call
  arguments by words and by bytes; the system prompt, the tool definitions and the provider's tokenizer are in
  no estimate. It decides only where a provider reports no usage.
- **One budget, read the same way by both triggers.** The prompt ceiling is `promptBudget`: a percentage of
  the model's window, the rest left for the answer. The same Settings value drives both.
- **A crossing is answered by its cause.** A conversation already over budget without its newest tool
  results is summarized; results that do not fit are trimmed. A summary drops everything older than the
  marker, so answering a batch overrun with one would delete the read the model just asked for.
- **A retained tool call keeps its result.** Bounding removes a complete oldest turn rather than leaving half
  a tool pair in the request.
- **Pinned rows are not trim candidates.** System, summarization, advisory, compaction-hint and Proceed rows
  remain in a bounded request.
- **Trimming never reaches storage.** The stored tool row, the reviewer's card and the conversation in
  `loopContext` keep every byte. Only the copy a call is built from is cut, and it is re-derived per call: a
  conversation rebuilt from the database hands the full result back, and must be trimmed again.
- **A trimmed result is cut once,** so its notice reports what the tool returned rather than what an earlier
  cut left.
- **Nothing is invented about a window nobody reported.** No window means no judgement: the gate sends what
  the conversation holds.

## How it is held

`fitRequestToWindow` is the one place a request's size is judged, and the loop builds every call through it.

`promptBudget` answers the largest prompt this window accepts, and `shouldSummarize` compares against it, so
the threshold and the ceiling cannot drift apart. `estimatePromptTokens` measures the assembled request as the
larger of a word count and a byte count, never as a tokenizer. The byte count is what makes whitespace-poor
output — a base64 dump, a minified JSON document, a megabyte on one line — cost something at all: priced by
words alone it reads as free and reaches the provider over its limit. The gate is deliberately pessimistic at
the margin — cutting too much costs the model one re-read, sending too much costs a refused request.

`classifyOverflow` splits the request with `conversationTokens`: what it would cost without the newest run of
tool results. Over budget with the batch gone means the conversation is the cause, and the loop emits its
persisted pre-compaction hint instead of compacting immediately. Once that hint has answered, `summarizeNow`
compacts the resulting conversation. Otherwise `trimToFit` shortens results, oldest first, each to the room
left, never below `minKeptTokens`, and each keeps a notice naming the route back: `offset` and `limit` for a
read, a narrowed re-run for a command. A cut ends on a line break, or inside a line too dense to fit one. A
cut is reported to the log with its `task_id` and the count dropped.

`reportedConversation` is where the provider's count enters. It adds the answer and the results appended
since that call to what the provider counted. The room `trimToFit` is given shrinks by whatever the estimate
could not see, because trimming against the estimate alone stops too late and reaches the provider over its
limit anyway. A summarization newer than that answer prices nothing: it replaced the conversation the number
described. `requestSplit` uses the same latest-assistant boundary, so a historical tool batch followed by a
text answer remains part of the conversation count.

While a compaction hint is active, the trim fallback uses the reported hard window rather than `promptBudget`.
The 90% threshold still decides whether to arm or run compaction. A hint request between those limits is sent
unchanged; tool results are trimmed only when the request exceeds the hard window. Once summarization is
installed, the ordinary prompt budget applies again.

`boundRequest` applies the final hard-window bound after tool-result trimming, and `summarizeContext` uses the
same helper with a measure of the rendered summarization prompt. It measures before cutting, removes oldest
complete turns first, and re-measures after each removal. If the pinned rows alone cannot fit, the checked fit
returns `errRequestDoesNotFit`; the loop releases its gate and sends no request.

A resumed run has made no call, so `conversationFromDB` carries over the count stored on the newest assistant
row. Without it the first call of every resumed run is priced by estimate alone, which is how a task that
already failed on window size fails again the moment it is retried.

Two triggers can ask for a summary in one iteration — the usage trigger `maybeAutoSummarize` and the cause
rule here. Both first pass through the same hint state, and actual compaction reaches the provider through
`summarizeNow`. `loopContext.summarizedAtLen` is the conversation length a summarization left behind; an
unchanged conversation neither summarizes nor emits another hint.

## The pre-compaction notes hint

Notes guidance is not part of the main system prompt. At the automatic threshold, and for a manual
Summarize request, MIKE persists a user-role row with kind `compaction_hint`. Its text names
`/tmp/notes_<taskID>.md` and asks the agent to write any notes it needs before compaction. The row is sent
through the normal hint event and is rebuilt from the message store after a restart.

The hint allows up to two agent response cycles. Only a successful `write_file` or `edit_file` result for
the notes path in the first cycle completes the notes phase early. A failed write, a write to another path,
or a text-only response uses the second cycle; summarization follows the second response even without a
successful write. Automatic compaction then runs after the notes phase, and manual compaction follows the
same sequence and answers its request when the summary is installed. A real user message supersedes an
unanswered hint and gets its turn first. If a manual request is still outstanding, a fresh hint follows that
input rather than compacting the interrupted conversation. An answered hint whose summary was not written
is completed when a run is restarted.

## The cut point

A crossing stops work that was still running, so a summary alone leaves the model holding a report of work it
never finished. `summarizeNow` therefore records a `context_cut` advisory right after the marker it installed:
the last few assistant turns, their reasoning, the calls they made and the first lines of what each answered,
capped with the oldest turn spent first. Both manual paths skip it — a person pressing Summarize interrupted
nothing.

It is a text reproduction rather than the real rows because the conversation a resumed run reads back opens at
its newest summarization row: rows sitting before that marker would be sent while the run lives and lost on
resume. The advisory is written after the marker, so `TaskMessagesFromSummary` hands both reads the same
conversation, and an advisory is the role that says *the model had to see this and the person never said it*.

Marker and note are one event, and the transcript reads them that way. The note carries the marker row's own
instant, so `ORDER BY created_at, rowid` puts it directly under the divider. Nothing can come between them —
even a message that arrived while the summary was being answered lands after both, because
`FixPostSummaryTimestamps` moves it past the pair. The instant that bounds that move is captured in
`applySummarization`, at full precision. Do not take it from `task.UpdatedAt`: that column stores whole
seconds while a message row stores nanoseconds, so the value read back sits before the summarization began and
moves the interrupted turn below its own marker. That is how a cut note came to read far below the divider it
explains.

Both halves reach a reopened chat from the read, not from the stream: the hub drops a frame once a row
answers it (`docs/reconnection.md → The Replay Buffer`).

`renderRecentContext` bounds it: a reasoning block keeps its end, where the conclusion names the next move,
and everything else keeps its start, where a call's file and a result's first lines live. A call left
unanswered when the cut came says so — that is where the work stopped. `trimToFit` never touches the note, so
the cap is applied as it is built. The note is for the run, not for the next summary: `formatChatHistory`
skips advisories, so a rolling summarization folds forward the summary rather than this echo of what it
replaced.

## The window nobody reported

A provider that reports no window, and answers no discovery request, leaves `contextWindow` nil. Then neither
trigger fires and a run that outgrows the model is refused by the provider and lands in Review as
`llm_request_rejected`. That is the accepted cost of inventing nothing: a guessed window would trim output
the model needed, on a number nothing told us.

## Checking this

`go test ./backend/exec/ -run 'TestPromptBudget|TestTrimToFit|TestFitRequest|TestGate|TestRunTrims|TestRenderRecentContext|TestContextCut|TestCompactionHint'` —
`TestRunTrimsAnOversizedReadBeforeTheProviderSeesIt` runs a task end to end and judges the bytes the provider
was handed. `TestRunTrimsWhatTheReportedUsagePutOverBudget` runs one against a provider that reported a usage
leaving no room at all. `TestFitRequestPricesAResumedConversationFromTheStoredCount` covers the resumed run,
which has no live usage to price by. `TestFitRequestTrimsADenseResultThatOnlyItsBytesPrice` runs one where the
oversized result is base64, which only the byte count prices. A gate that stopped being wired, or stopped
believing the provider, fails there rather than quietly. `TestContextCutNoteIsStoredAfterTheSummaryItExplains`
fails if the reproduction of the cut point goes missing from the read a resumed run makes,
`TestContextCutNoteIsReadBesideItsMarker` if a compaction and its note stop being read together, and
`TestSummarizationRedatesNothingThatPredatesIt` if the rows a summarization interrupted get pulled below its
marker. `TestRenderRecentContextDropsTheOldestTurnFirst` fails if the reproduction stops fitting the room it is
given.

`go test ./backend/exec/ -run 'TestHintProviderBoundary|TestSummarizeContextBoundsOversizedRequest|TestBoundRequest' -count=1`
covers the exact provider boundary, rendered summarization input and controlled unfitted result.
