# The context window

A turn's request is assembled in `backend/exec/context_fit.go` and sent from the exec loop. This owns the
judgement of whether it fits: the budget, what is measured to compare against it, and what happens when the
answer is no. The reserve is a safety margin, not a tokenizer guarantee. `docs/llm-streaming.md` owns the
one bounded recovery after a provider still refuses the request.

## What must stay true

- **The request being sent is the thing measured.** The estimator renders the same prompt-bearing body as
  the sender for the active provider wire, including message framing, tools, reasoning and content parts,
  unfinished-tool-call handling, and provider adapter transformations. Response-only generation and transport
  fields are excluded. A read appended after the last answer is therefore charged with its rendered wire cost,
  not just its text.
- **Every known-window request is bounded before the call.** The outbound ceiling is
  `outboundPromptBudget`: the window minus half the portion outside the summarization threshold. At the
  default 90% threshold this is 95% of the window. The oldest complete turns are removed and the projected
  request is measured again; a request already inside the ceiling is returned unchanged.
- **A provider refusal gets one smaller recovery request.** The recovery rebuilds the outbound copy from the
  preserved conversation, keeps the latest user turn and complete tool pairs, and never runs summarization.
  A second refusal or a request that cannot be made smaller is surfaced.
- **The provider's own count wins over a guess about it.** The raw estimate is a heuristic over the rendered
  prompt payload, priced by words and by bytes. Successful normal completions can calibrate that heuristic
  from their reported `prompt_tokens`; the provider's count still decides where usage was actually reported.
- **The threshold and the outbound ceiling are separate.** `promptBudget` is the summarization trigger;
  `promptReserve` is half of the window outside that threshold, and `outboundPromptBudget` leaves that reserve
  for the answer. The same Settings value drives both.
- **A crossing is answered by its cause.** A conversation already over the summarization threshold without its
  newest tool results is summarized; results that do not fit are trimmed. A summary drops everything older than the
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

`fitRequestToWindow` judges the ordinary request, and the loop builds every initial call through it. Provider
refusal recovery uses `smallerRequestAfterRefusal` to rebuild a smaller outbound copy without running the
compaction gate.

`promptBudget` answers the summarization threshold, and `shouldSummarize` compares against it.
`promptReserve` takes half of `contextWindow - promptBudget`, rounded up, and `outboundPromptBudget` subtracts
that reserve from the window. At the default 90% threshold, a 1000-token window has a 900-token threshold, a
50-token reserve, and a 950-token outbound ceiling. `outputBudget` uses the same reserve for the answer.
`estimatePromptTokens` remains the text-only fallback for isolated callers without an LLM client. With a
client, `LlamaClient.EstimatePromptTokens` measures the assembled prompt-bearing request as the larger of a
word count and a byte count, never as a tokenizer. The byte count is what makes whitespace-poor output — a
base64 dump, a minified JSON document, a megabyte on one line — cost something at all: priced by words alone
it reads as free and reaches the provider over its limit. Image data is not charged as base64 text; its
provider-specific cost is left to calibration. The gate is deliberately pessimistic at the margin — cutting
too much costs the model one re-read, sending too much costs a refused request.

`classifyOverflow` splits the request with `requestSplitMeasured`: the actual request and the conversation
without the newest run of tool results. The history projection clears that batch's content while retaining
its tool rows, so the renderer does not invent a large unanswered-call result. Over the summarization threshold
with the batch gone means the conversation is the cause, and the loop emits its persisted pre-compaction hint
instead of compacting immediately. Once that hint has answered, `summarizeNow` compacts the resulting
conversation. Otherwise `trimToFitMeasured` shortens results, oldest first, each to the room left, never below
`minKeptTokens`, and each keeps a notice naming the route back: `offset` and `limit` for a read, a narrowed
re-run for a command. Trimming and the final bound use the same request measure; a cut is re-measured within
that one cut when wire framing makes the estimate non-additive. A cut ends on a line break, or inside a line
too dense to fit one. A cut is reported to the log with its `task_id` and the count dropped.

The provider's count enters through `requestEstimator.correction`: it compares the last reported prompt count
with the projected request before the latest answer, leaving only the unexplained difference to charge against
the next request. A summarization newer than that answer prices nothing: it replaced the conversation the
number described. The same latest-assistant boundary is used for a historical tool batch followed by a text
answer, so that batch remains part of the conversation count.

While a compaction hint is active, the same `outboundPromptBudget` ceiling applies. The hint changes when
compaction is armed or run; it does not make the hard window the sending target or add an estimation margin.

`boundRequest` applies the final outbound-ceiling bound after tool-result trimming, and `summarizeContext` uses
the same helper with a measure of the rendered summarization prompt. It measures before cutting, removes oldest
complete turns first, and re-measures after each removal. If the pinned rows alone cannot fit, or bounding
would leave no user turn, the checked fit returns `errRequestDoesNotFit`; the loop releases its gate and sends
no request. Recovery uses the same turn removal with the latest user turn preserved, and its limit is below the
refused request's estimate.

## Process-local calibration

Calibration is held in memory by the executor and is keyed by canonical provider URL, model and the client's
effective interface. Tool sets, reasoning effort and adapters change the rendered request rather than creating
separate calibration keys. A sample is recorded only after a successful normal streaming or non-streaming
completion with positive prompt usage; failed or cancelled attempts and missing usage do not update it. MIKE
makes no calibration requests and writes no samples or corrections to the database or provider configuration.

The estimate applies the running mean additive correction to the raw rendered-request estimate. If no usable
sample exists, or a correction would make the projection non-positive, it falls back to the raw estimate. That
fallback remains subject to the same known-window bound; calibration never disables the safety check.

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
unanswered when the cut came says so — that is where the work stopped. `trimToFitMeasured` never touches the note, so
the cap is applied as it is built. The note is for the run, not for the next summary: `formatChatHistory`
skips advisories, so a rolling summarization folds forward the summary rather than this echo of what it
replaced.

## The window nobody reported

A provider that reports no window, and answers no discovery request, leaves `contextWindow` nil. Then neither
trigger fires and no reserve is invented. If the provider refuses an oversized prompt with its structured
input-token error, the loop makes one smaller recovery attempt when possible. If no smaller request exists or
that attempt is refused again, the run lands in Review as `llm_request_rejected`. That is the accepted cost of
inventing nothing: a guessed window would trim output the model needed, on a number nothing told us.

## Checking this

`go test ./backend/exec/ -run 'TestPromptBudget|TestPromptReserve|TestOutputBudget|TestTrimToFit|TestFitRequest|TestGate|TestRunTrims|TestRenderRecentContext|TestContextCut|TestCompactionHint|TestCompletionCalibration|TestRequestSplitMeasured'` —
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

`go test ./backend/exec/ -run 'TestHintProviderBoundary|TestSummarizeContextBoundsOversizedRequest|TestBoundRequest|TestContextRefusal|TestSmallerRequestAfterRefusal|TestOrdinaryRefusal' -count=1`
covers the exact provider boundary, rendered summarization input, controlled unfitted result and bounded refusal
recovery. `TestContextRefusalDoesNotRetryAfterSecondRefusal` fails if a second refusal causes another request,
and `TestOrdinaryRefusalDoesNotUseContextRecovery` fails if an ordinary 4xx enters recovery.
