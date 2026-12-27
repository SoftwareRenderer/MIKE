package exec

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	"mike/backend/git"
	"mike/backend/llama"
	"mike/backend/stream"
	"mike/backend/toolresult"
	"mike/backend/types"

	"mike/pkg/logging"
)

// imageExts is the set of file extensions staging accepts as image files.
var imageExts = map[string]struct{}{
	".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".webp": {}, ".bmp": {},
	".svg": {}, ".ico": {}, ".tiff": {}, ".tif": {}, ".avif": {}, ".apng": {},
}

func isImageFile(path string) bool {
	lower := strings.ToLower(filepath.Ext(path))
	_, ok := imageExts[lower]
	return ok
}

func unstageNewBinaryFiles(wm *git.WorktreeManager, taskID string) {
	out, err := wm.GitRunInWorktreeOutput(taskID, "diff", "--staged", "--numstat", "--diff-filter=A")
	if err != nil || len(strings.TrimSpace(out)) == 0 {
		return
	}
	paths := binaryPathsFromStaged(out)
	unstagePaths(wm, taskID, paths)
}

// Retry bounds for LLM streaming. llmRetryWindow caps how long a run keeps retrying at all: a
// provider that is unwell does not improve because four identical requests arrived in order.
const (
	llmRetryAttempts = 3
	llmRetryWindow   = 3 * time.Minute
)

// backoffFor gives the wait before the next LLM retry attempt, and is the default strategy.
func backoffFor(attempt int, err error) time.Duration {
	var le *llama.LlamaError
	if errors.As(err, &le) && le.IsRateLimit() && le.RetryAfter > 0 {
		return le.RetryAfter + time.Second + jitter()
	}
	// Waiting less than the observed silence just re-issues the request into the same slowness.
	var silent *llama.ErrStreamSilent
	if errors.As(err, &silent) && silent.Silent > 0 {
		return silent.Silent + time.Second + jitter()
	}
	return time.Duration(1<<attempt) * 2 * time.Second // 2s, 4s, 8s, ...
}

// llmIsRequestRejected reports a provider refusal. The retry loop is skipped because retrying the same
// request fails again.
func llmIsRequestRejected(err error) bool {
	var le *llama.LlamaError
	return errors.As(err, &le) && le.IsRequestRejected()
}

func llmIsContextWindowExceeded(err error) bool {
	var le *llama.LlamaError
	return errors.As(err, &le) && le.IsContextWindowExceeded()
}

// llmFailure pairs a failure code with the sentence a person reads. The codes separate a transient
// connection problem from a request the provider rejected for good.
type llmFailure struct {
	code     string
	sentence string
}

func classifyLLMFailure(err error) llmFailure {
	if llmIsRequestRejected(err) {
		return llmFailure{
			"llm_request_rejected",
			fmt.Sprintf("The model provider refused the request MIKE sent, so it was not retried: %v", err),
		}
	}
	if silent, ok := errors.AsType[*llama.ErrStreamSilent](err); ok {
		return llmFailure{
			"llm_stream_silent",
			fmt.Sprintf("%v, which reached the quiet-stream ceiling set for this provider. "+
				"Nothing was lost in transit: raise or clear that ceiling in Settings if the provider answers this slowly on purpose.", silent),
		}
	}
	return llmFailure{"llm_connection_failed", fmt.Sprintf("LLM connection failed: %v", err)}
}

// sendRetryHint records an interrupted LLM call and that the executor calls it again. It runs once per LLM
// call, not once per attempt.
func (te *TaskExecutor) sendRetryHint(projectID, taskID string, task *types.Task, streamErr error) {
	retryMsg := "Connection interrupted, retrying the request."
	logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("LLM call interrupted: %v", streamErr)
	note := systemNote{kind: retryNoteKind, content: retryMsg}
	row := note.record(te.store, taskID, task.CurrentThreadID)
	note.show(te.appStreamMgr, projectID, taskID, row, map[string]any{"error": streamErr.Error()})
}

// jitter returns a random duration between 250ms and 500ms, inclusive.
func jitter() time.Duration {
	return 250*time.Millisecond + time.Duration(rand.Int64N(251))*time.Millisecond
}

// loopContext holds the state a running conversation changes.
type loopContext struct {
	messages         []types.ChatMessage // full conversation (all messages preserved)
	assistantContent strings.Builder
	reasoningContent strings.Builder
	pendingToolCalls []types.ChatToolCall
	// toolCallStream holds the streamed tool calls of the current LLM call; the loop reads them back
	// through pendingToolCalls.
	toolCallStream llama.ToolCallAccumulator
	toolPaths      map[string]string // tool_id -> the path once it could be read from the args
	prevArgLens    map[string]int    // tool_id -> arg length, for detecting streaming updates
	finishReason   string            // LLM finish_reason from last stream ("stop", "tool_calls", etc.)
	detector       *loopDetector
	silence        *streamSilenceWatcher // announces a quiet provider for the whole run
	tracker        failureTracker
	mc             *modelConfig
	client         *llama.LlamaClient
	providerName   string
	contextWindow  *int
	sandboxEnabled bool
	// collapsedReasoning is this run's answer to the preference, read once so a run never changes its own
	// wire: the flusher, the held-text send and the row announcement all have to agree.
	collapsedReasoning bool
	// tools is the set this run offers. The operating mode picks the acting set, so a mode change that
	// recreates the container re-reads it.
	tools         []types.ChatTool
	callStartTime time.Time // start of current LLM call (for per-call Duration)
	usage         *types.ChatUsage
	// reportedPrompt is the token count the provider gave for the stored turn this conversation was rebuilt
	// from. A run starting from stored rows has made no call, so this is the only measurement of what that
	// conversation costs that was not estimated.
	reportedPrompt int
	// summarizedAtLen is the conversation length a summarization last produced.
	summarizedAtLen  int
	manualCompaction *summarizeRequest
	// compactionHintFailedLen suppresses an immediate retry after a failed compaction.
	compactionHintFailedLen int
	// pendingAdvisories holds lsp notes collected during tool execution
	pendingAdvisories        []advisory
	touchedFiles             []string
	shellMayHaveChangedFiles bool
	// lastDiagnosticsText suppresses re-injecting findings the model has already been shown.
	lastDiagnosticsText string
	// cost is this run's accumulated API price. newLoopContext() gives every run one; nil means no run
	// stands behind this context.
	cost *sessionCostLedger
	// attemptUsage sums what every LLM attempt of the current call reported, including a retry or an
	// abort, because the provider served those tokens. Only the streaming goroutine writes it; the main
	// goroutine reads it once the stream has ended, so no lock guards it.
	attemptUsage *types.ChatUsage
}

// foldToolCalls merges one frame's tool-call deltas into the calls of the current LLM call.
func (lc *loopContext) foldToolCalls(deltas []types.ChatToolCall) {
	lc.toolCallStream.Add(deltas)
	lc.pendingToolCalls = lc.toolCallStream.Calls()
}

// clearToolCalls drops the calls of an LLM call that will not finish — a retry, a cancellation, a user
// message that replaces the turn. What was accumulated would otherwise open the next call beside a call the
// provider already stopped sending.
func (lc *loopContext) clearToolCalls() {
	lc.toolCallStream.Reset()
	lc.toolPaths = nil
	lc.pendingToolCalls = nil
}

// resetTurnOutput drops what the last LLM call streamed. The four hold nothing the next call reads back, so
// a turn that is over leaves no partial answer behind in the conversation the next call is built from.
func (lc *loopContext) resetTurnOutput() {
	lc.assistantContent.Reset()
	lc.reasoningContent.Reset()
	lc.clearToolCalls()
	lc.finishReason = ""
}

// toolPath names the file a streaming tool call works on, for the browser's live label. The arguments grow
// every token, so a path is looked up once and remembered.
func (lc *loopContext) toolPath(toolID, args string) string {
	if p, ok := lc.toolPaths[toolID]; ok {
		return p
	}
	p := extractPathFromArgs(args)
	if p == "" {
		return ""
	}
	if lc.toolPaths == nil {
		lc.toolPaths = make(map[string]string)
	}
	lc.toolPaths[toolID] = p
	return p
}

// askQuestionResults maps each call that left a question for a person to its index in results: an
// ask_question that asked one, and an MCP call the server would not run until it is given something.
func askQuestionResults(pending []types.ChatToolCall, results []toolResult) map[int]int {
	m := make(map[int]int)
	ri := 0
	for i, tc := range pending {
		if tc.ID == "" || tc.Function.Name == "" {
			continue // incomplete call — skipped during execution, no result
		}
		// ri < len(results): a call can have no result row, and callers index
		// results with the mapped value.
		if ri < len(results) && (results[ri].mcpAsk != nil ||
			(tc.Function.Name == types.ToolAskQuestion && results[ri].success)) {
			m[i] = ri
		}
		ri++
	}
	return m
}

// storedQuestion holds a persisted question for settleAskQuestion().
type storedQuestion struct {
	call      types.ChatToolCall
	result    toolResult
	assistant storedRow
}

// storedQuestionFromMessage reconstructs an unanswered ask_question from a persisted tool_call row.
// It returns false for other rows, failed or empty results, and already-answered questions. The messages
// slice supplies the assistant row used to settle the question.
func storedQuestionFromMessage(messages []types.TaskMessage, msg types.TaskMessage) (*storedQuestion, bool) {
	if msg.Role != "tool_call" {
		return nil, false
	}
	toolID, name, rawArgs := parseToolCallRow(msg)
	if toolID == "" || name != types.ToolAskQuestion {
		return nil, false
	}
	var result struct {
		Output   string `json:"output"`
		Success  bool   `json:"success"`
		Duration int64  `json:"duration"`
	}
	if err := json.Unmarshal([]byte(toolResultText(msg.ToolResult)), &result); err != nil || !result.Success || result.Output == "" {
		return nil, false
	}

	call := types.ChatToolCall{ID: toolID, Type: "function"}
	call.Function.Name = name
	call.Function.Arguments = rawArgs
	var callData map[string]any
	_ = json.Unmarshal([]byte(msg.ToolCalls), &callData)
	args, _ := callData["args"].(map[string]any)
	if args == nil {
		args = parseToolArgs(rawArgs)
	}
	question := argStr(args, "question")
	if question != "" && result.Output != question {
		// An answer replaces the question in the stored result.
		return nil, false
	}

	assistant := storedRow{id: msg.AssistantMsgID, at: msg.CreatedAt}
	for _, candidate := range slices.Backward(messages) {
		if candidate.Role != "assistant" || assistant.id != "" && candidate.ID != assistant.id {
			continue
		}
		assistant.id = candidate.ID
		assistant.at = candidate.CreatedAt
		break
	}
	return &storedQuestion{
		call: call,
		result: toolResult{
			toolCallID: toolID, output: result.Output, messageID: msg.ID,
			args: args, rawArgs: rawArgs, success: true, duration: result.Duration,
		},
		assistant: assistant,
	}, true
}

// executeTask runs one task's LLM loop. It is launched with `go` and owns the run from there: it ends when
// the loop returns, and the defer below is the run's exit — done for the message type switch, finished for
// whoever waits to read this run's last write. It copies the setup because prepareTaskExecution's caller keeps
// using the struct afterwards (handleLazyStart, recovery, tests) while this loop reassigns setup.task and
// setup.taskSlotURL. The copy is the ownership rule, not a convenience — the pointers inside stay shared.
func (te *TaskExecutor) executeTask(shared *taskExecSetup) {
	setupCopy := *shared
	setup := &setupCopy
	if setup.state != nil {
		setup.state.closePreparation()
	}

	var lc *loopContext
	defer func() {
		if setup.state != nil {
			setup.state.closeDone()
		} else if setup.done != nil {
			close(setup.done)
		}
		// Signal exit last, even if the cleanup below panics: a caller waiting on it (StopTask) then
		// knows every write of this defer has landed.
		defer func() {
			// Prepared setups share exit channels with executionState; test setups may own them.
			if setup.state != nil {
				setup.state.closeFinished()
			} else if setup.finish != nil {
				setup.finish()
			} else if setup.finished != nil {
				close(setup.finished)
			}
		}()
		// Steps 2-6 of the ordered cleanup in loop_cleanup.go, which states why this order and no other.
		te.persistSessionCost(setup, lc)
		// Release the running-task slot when it is still held: an idle transition releases it, and an
		// agent provider never takes it.
		te.releaseTaskSlot(setup)
		// Return after releaseTaskSlot, so the supervisor sees the memory freed on the next tick.
		te.releaseMemSlot(setup)
		if r := recover(); r != nil {
			te.recoverTaskFromPanic(setup, r)
		}
		te.forgetTaskSetup(setup)
		te.releaseAssignedPorts(setup)
	}()

	// Queued user messages take precedence over stored stops.
	if question := setup.initialAskQuestion; question != nil && len(setup.userMsgChan) == 0 {
		if setup.ctx.Err() != nil {
			te.handleCancelledTask(setup.ctx, setup.task.ID)
			return
		}
		lc := &loopContext{pendingToolCalls: []types.ChatToolCall{question.call}}
		if te.settleAskQuestion(setup, lc, question.assistant, []toolResult{question.result}, nil, false) {
			return
		}
	}
	if setup.initialTextStop != "" && len(setup.userMsgChan) == 0 {
		if answered, cause := te.answerTextStop(setup, &loopContext{}, setup.initialTextStop); !answered {
			if setup.ctx.Err() != nil {
				te.handleCancelledTask(setup.ctx, setup.task.ID)
			} else {
				te.settleAssistantLastTask(setup, cause)
			}
			return
		}
	}

	// Both admission gates are taken before the container exists; acquireRunSlots says why.
	if !te.acquireRunSlots(setup) {
		return
	}

	// Reads, writes and edits inside the container go through the task's execution state, which this run
	// created when it started. If the task has been stopped or started again since then, this run ends here
	// without creating a container.
	state := te.ownExecutionState(setup.task.ID, setup.ctx)
	if state == nil {
		// A run released before it started is cancelled and removed without the task being marked
		// stopped, so the task is marked stopped here. When a new run took the task over, that run sets the
		// task's status itself.
		if setup.ctx.Err() != nil {
			te.handleCancelledTask(setup.ctx, setup.task.ID)
		}
		return
	}

	imageToUse, ok := te.openTaskSandbox(setup, state)
	if !ok {
		return
	}

	if te.configStore.IsAgentProvider(setup.serverURL) {
		logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("detected agent provider (url=%s), calling executeTaskWithAgent", setup.serverURL)
		te.executeTaskWithAgent(setup)
		logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("executeTaskWithAgent returned")
		return
	}

	lc = te.newLoopContext(setup)
	if req := setup.initialSummarizeRequest; req != nil {
		if req.ctx.Err() != nil {
			if req.resultCh != nil {
				req.resultCh <- req.ctx.Err()
			}
		} else {
			// Keep the request even when a real user row superseded the hint. That user gets the
			// first turn; the next idle pass issues a fresh hint for the manual request.
			lc.manualCompaction = req
		}
	}
	// A restart can find the hint answered but its summary not yet written. Finish that deferred
	// compaction before making another call; a manual request stays idle unless new input arrives.
	if answered, pending := compactionHintStatus(lc.messages, setup.task.ID); pending && answered {
		manual := lc.manualCompaction != nil
		proceed := nextCallProceeds
		if manual {
			proceed = compactionOnly
		}
		_, activeModel := lc.mc.get()
		te.summarize.summarizeNow(setup, lc, activeModel, proceed)
		if manual {
			te.finishIdleTask(setup)
			return
		}
	}

	// Publish the ledger, so a call priced outside this loop adds to the number the loop writes instead
	// of being replaced by it.
	te.taskMu.Lock()
	if state, ok := te.tasks[setup.task.ID]; ok && state.ctx == setup.ctx {
		state.costLedger = lc.cost
	}
	te.taskMu.Unlock()

	maxFailures := setup.task.MaxConsecutiveFailedTurns
	if maxFailures == 0 {
		maxFailures = 3
	}

	for {
		select {
		case <-setup.ctx.Done():
			te.handleCancelledTask(setup.ctx, setup.task.ID)
			return
		default:
		}

		// A model switch, an operating-mode change or a changed agent grant, each answered as it arrives
		// rather than at the next LLM call.
		if te.refreshRunConfig(setup, lc, state, imageToUse) {
			return
		}

		if te.intakeUserMessage(setup, lc) {
			return
		}

		lc.prevArgLens = make(map[string]int)
		lc.resetTurnOutput()

		// Keyed by the CURRENT provider: lc.mc follows a mid-run model or provider switch, while
		// setup.serverURL is only the start-time URL.
		gateURL, activeModel := lc.mc.get()

		// One LLM call: the gate slot, the stream, and the wait for its end. Every outcome is named, so an
		// unset one ends the run instead of settling a turn whose answer never arrived.
		switch te.streamTurn(setup, lc, gateURL, activeModel) {
		case streamContinue:
			continue
		case streamStopped, streamOutcomeUnknown:
			return
		}

		// Everything that follows an LLM call: persist the assistant turn and run its tool calls, settle
		// for the text answer, or record a reasoning-only turn.
		switch te.finalizeTurn(setup, lc, activeModel, maxFailures) {
		case turnNextLLMCall:
			continue
		case turnStop, turnOutcomeUnknown:
			return
		}

		switch te.waitForIdleInput(setup, lc, activeModel) {
		case idleResume:
		// idleStopped: handleCancelledTask already ran. idleOutcomeUnknown: nothing was decided, so there
		// is no queued input to make a call from.
		case idleStopped, idleOutcomeUnknown:
			return
		}
	}
}

// turnOutcome is how finalizeTurn tells executeTask what to do next: end the run, make the next LLM call
// now, or fall through to the idle wait for a user message. The last two must stay separate: collapse them
// into one "keep going" and the executor blocks waiting for the user after a turn that was supposed to run
// straight on to the next call.
type turnOutcome int

const (
	// turnOutcomeUnknown is what an unset turnOutcome reads as: no branch decided anything, so the loop
	// ends the run rather than waiting for a user on a turn that never settled. finalizeTurn never returns it.
	turnOutcomeUnknown turnOutcome = iota
	// turnWaitIdle: the turn is settled; block for the user before the next LLM call.
	turnWaitIdle
	// turnNextLLMCall: the context is ready for another call — tool results or a summarization landed, or a
	// user message interrupted the turn's tool calls and the loop folds it in next.
	turnNextLLMCall
	// turnStop: the run is over — cancelled, failed, loop-detected or max-turns reached. The branch that
	// decided it already persisted and broadcast the reason.
	turnStop
)

// toolDefinitionsFor lists the tools a task exposes. The operating mode chooses the acting set (plan and
// explore replace it), and contributed and MCP tools are appended to whatever the mode chose.
func (te *TaskExecutor) toolDefinitionsFor(ctx context.Context, task *types.Task) []types.ChatTool {
	var tools []types.ChatTool
	switch {
	case task.IsPlanMode():
		tools = llama.PlanModeToolDefinitions()
	case task.IsExploreMode():
		tools = llama.ExploreModeToolDefinitions()
	default:
		tools = llama.ToolDefinitions()
	}
	if te.lspMgr != nil && te.lspMgr.Registry().HasAnyLSPToolCallsExtension() {
		tools = append(tools, llama.LSPToolDefinitions()...)
	}
	tools = append(tools, llama.ContributedToolDefinitions(te.contributedSpecs())...)
	return append(tools, llama.ContributedToolDefinitions(te.mcpSpecs(ctx, task.ProjectID))...)
}

// mcpSpecs reads the MCP offer per turn, so saving a server or enabling one for the project takes effect on
// the next turn. A project that enabled nothing costs no dial.
func (te *TaskExecutor) mcpSpecs(ctx context.Context, projectID string) []types.ToolSpec {
	if te.mcpReg == nil {
		return nil
	}
	return te.mcpReg.SpecsForProject(ctx, projectID)
}

// contributedSpecs lists the contributed tools, read per turn so installing or configuring an extension
// takes effect on the next turn.
func (te *TaskExecutor) contributedSpecs() []types.ToolSpec {
	contributed := te.extTools.Contributed()
	if len(contributed) == 0 {
		return nil
	}
	specs := make([]types.ToolSpec, 0, len(contributed))
	for _, c := range contributed {
		specs = append(specs, c.Spec)
	}
	return specs
}

// rowsDurable tells the hub that the conversation up to here exists as rows, so its replay buffer keeps only
// what no row answers. Call it where a write succeeded: a row that failed to land leaves the frames as the
// only copy of what they say.
func (te *TaskExecutor) rowsDurable(projectID, taskID string) {
	if te.appStreamMgr == nil {
		return
	}
	te.appStreamMgr.DurableThrough(projectID, taskID)
}

// closingReasoningFrame is the frame that says a collapsed call's count is over, and the row that stores the
// reasoning behind it. The buffer hands the newest count frame to whoever subscribes next, so a call that
// left no closer reads to a view arriving later as reasoning still arriving. Whether the reader was shown the
// text decides nothing: the count went out either way. `complete` names only the run's last row, so the row id
// is also what keeps an earlier call of a multi-call turn openable before the thread is read again.
func closingReasoningFrame(row storedRow, reasoning string, collapsed bool) (types.StreamEvent, bool) {
	// A call that reasoned nothing announced no count, so there is nothing to close.
	if !collapsed || reasoning == "" {
		return types.StreamEvent{}, false
	}
	return types.StreamEvent{Type: types.WSTypeReasoningProgress, Data: map[string]any{
		"chars": len(reasoning), "message_id": row.id, "created_at": frameInstant(row.at),
	}}, true
}

// announceClosingReasoning asks where the row is written, so the closer is dated after the rows it belongs to
// are durable and survives the trim they trigger.
func (te *TaskExecutor) announceClosingReasoning(projectID, taskID string, row storedRow, reasoning string, collapsed bool) {
	frame, ok := closingReasoningFrame(row, reasoning, collapsed)
	if !ok {
		return
	}
	te.appStreamMgr.SendTaskEvent(projectID, taskID, frame)
}

// finalizeTurn handles what follows one LLM call: persist the assistant message and run its tool calls,
// settle on a text answer, or record a reasoning-only turn. Which shape it is, it decides here; each shape
// settles in its own stage.
func (te *TaskExecutor) finalizeTurn(setup *taskExecSetup, lc *loopContext, activeModel string, maxFailures int) turnOutcome {
	assistantText := lc.assistantContent.String()

	if len(lc.pendingToolCalls) > 0 {
		return te.finalizeToolTurn(setup, lc, assistantText, activeModel, maxFailures)
	}
	if assistantText != "" {
		return te.finalizeTextTurn(setup, lc, assistantText, activeModel)
	}
	if lc.reasoningContent.Len() > 0 {
		return te.finalizeReasoningTurn(setup, lc, activeModel)
	}

	// The provider finished the call and said nothing. An assistant row is what marks its prompt as
	// answered, so none is written, and the run cannot settle quietly here: the task would stay running with
	// no answer and no event to send.
	logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("LLM call produced no response (finish_reason=%q)", lc.finishReason)
	te.releaseTaskSlot(setup)
	te.failTask(setup.task, setup.projectID, "LLM provider returned no response", "llm_empty_response")
	return turnStop
}

// foldQueuedUserMessage rebuilds the loop context around a message taken off setup.userMsgChan. The
// detector's state goes first: new input breaks any pattern it was counting, and a rebuilt conversation
// leaves a stale text window behind. A regenerate truncates the assistant turns it replaces and appends its
// own message; anything else, a bare context change included, is rebuilt from the DB.
func (te *TaskExecutor) foldQueuedUserMessage(setup *taskExecSetup, lc *loopContext, um stream.UserMessage) {
	lc.detector.reset()
	lc.detector.clearHints()
	if um.Regenerate {
		lc.messages = truncateForRegenerate(lc.messages)
		lc.messages = append(lc.messages, userMessageToChatMessage(um))
		return
	}
	// Read the DB again to pick up the user message HandleSend already created and any deleted messages.
	// Nothing is appended: conversationFromDB already includes the message.
	lc.messages, setup.task, _ = te.conversationFromDB(setup.task, setup.worktreePath, setup.promptScope())
}

// adoptMessageModel points the run at the provider and model a queued message names.
func (te *TaskExecutor) adoptMessageModel(setup *taskExecSetup, lc *loopContext, um stream.UserMessage) {
	switched := te.applyModelSwitch(lc.mc, setup.task, setup.projectID, um.ServerURL, um.ModelName, switchFromMessage, lc.silence)
	lc.client = switched.client
	lc.providerName = switched.providerName
}

// claimProviderSlot makes the run hold the running-task slot for the provider lc names, and reports whether
// the caller must return: the wait was cancelled and handleCancelledTask has already reported the stop. A run
// already holding that provider's slot gets a no-op out of syncTaskSlot, so a caller claims the same way
// whether or not the message switched provider. An empty provider URL is a run that holds no slot and needs
// none.
func (te *TaskExecutor) claimProviderSlot(setup *taskExecSetup, lc *loopContext) bool {
	curURL, _ := lc.mc.get()
	if curURL == "" {
		return false
	}
	if te.syncTaskSlot(setup, curURL) {
		return false
	}
	te.handleCancelledTask(setup.ctx, setup.task.ID)
	return true
}

// reclaimRunning takes back what going idle gave up — the provider's running-task slot, and a row that
// reads as running again — before the run makes another LLM call. It reports whether the caller must
// return: the wait for the slot was cancelled and handleCancelledTask has already reported the stop.
func (te *TaskExecutor) reclaimRunning(setup *taskExecSetup, lc *loopContext) bool {
	if te.claimProviderSlot(setup, lc) {
		return true
	}
	setup.task.Status = types.StatusInProgress
	setup.task.ExecutionState = types.ExecStateRunning
	te.persistTaskClaiming(setup)
	return false
}

// intakeUserMessage folds in a user message that arrived while the previous turn's tools were running. The
// non-blocking select is what makes this cheap to call at the top of every iteration. It reports whether
// executeTask must stop: a provider switch can queue for a running-task slot and lose.
func (te *TaskExecutor) intakeUserMessage(setup *taskExecSetup, lc *loopContext) (stop bool) {
	select {
	case um := <-setup.userMsgChan:
		if um.ContextChanged {
			logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("conversation context changed, resetting loop detector")
			te.foldQueuedUserMessage(setup, lc, um)
			// The run never released its slot, so there is nothing here to re-claim.
			return false
		}
		logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("received message before LLM call (setup.regenerate=%v)", um.Regenerate)
		te.foldQueuedUserMessage(setup, lc, um)
		// A message aimed at an agent provider belongs to the agent executor, which is where
		// ForwardUserMessage sends it rather than this channel.
		if um.ModelName != "" && !te.configStore.IsAgentProvider(um.ServerURL) {
			te.adoptMessageModel(setup, lc, um)
		}
		return te.claimProviderSlot(setup, lc)
	default:
	}
	// Nothing was waiting, which is the common case: keep running.
	return false
}

// idleOutcome is what the post-turn idle wait decided.
type idleOutcome int

const (
	// idleOutcomeUnknown is what an unset idleOutcome reads as: the wait decided nothing, so the loop ends
	// rather than making a call from input nothing queued. waitForIdleInput never returns it.
	idleOutcomeUnknown idleOutcome = iota
	// idleResume: the user sent something, or a summarization found queued input, so the outer loop makes
	// the next LLM call.
	idleResume
	// idleStopped means setup.ctx was cancelled and handleCancelledTask has already run, so executeTask must
	// return.
	idleStopped
)

// A cancelled manual request is answered here rather than applied to the conversation.
func (te *TaskExecutor) acceptManualCompaction(setup *taskExecSetup, lc *loopContext, req *summarizeRequest) bool {
	if req.ctx.Err() != nil {
		if req.ctx.Err() == context.Canceled {
			logging.For(logging.Summarize).With(logging.TaskID, setup.task.ID).Infof("summarization cancelled")
		}
		if req.resultCh != nil {
			req.resultCh <- req.ctx.Err()
		}
		return false
	}
	logging.For(logging.Summarize).With(logging.TaskID, setup.task.ID).Infof("manual summarization requested")
	if old := lc.manualCompaction; old != nil && old != req {
		old.cancel()
		if old.resultCh != nil {
			old.resultCh <- context.Canceled
		}
	}
	lc.manualCompaction = req
	lc.compactionHintFailedLen = 0
	return true
}

// resumeForUserMessage folds a real message into the conversation and starts its turn. Context
// changes are handled by the idle wait because they do not start a model call.
func (te *TaskExecutor) resumeForUserMessage(setup *taskExecSetup, lc *loopContext, um stream.UserMessage) idleOutcome {
	te.foldQueuedUserMessage(setup, lc, um)
	if um.ModelName != "" && !te.configStore.IsAgentProvider(um.ServerURL) {
		te.adoptMessageModel(setup, lc, um)
	}
	if te.reclaimRunning(setup, lc) {
		return idleStopped
	}
	te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.TurnStatusEvent("running", "Processing new message"))
	return idleResume
}

func (te *TaskExecutor) resumeForCompactionHint(setup *taskExecSetup, lc *loopContext) idleOutcome {
	if te.reclaimRunning(setup, lc) {
		return idleStopped
	}
	te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.TurnStatusEvent("running", "Processing compaction"))
	return idleResume
}

// waitForIdleInput blocks after a turn ends until the user sends a message, asks for a summarization, or the
// run is cancelled. A deferred compaction keeps its request on lc while real user input gets its turn.
func (te *TaskExecutor) waitForIdleInput(setup *taskExecSetup, lc *loopContext, activeModel string) idleOutcome {
idleWait:
	for {
		// A manual request may already be queued behind an automatic hint. Take it before choosing
		// the next turn, or the hint would be compacted as automatic and the manual request would
		// emit a second hint afterwards.
		select {
		case req := <-setup.summarizeCh:
			if !te.acceptManualCompaction(setup, lc, req) {
				continue idleWait
			}
		default:
		}

		answered, pending := compactionHintStatus(lc.messages, setup.task.ID)
		req := lc.manualCompaction
		if req != nil && req.ctx.Err() != nil {
			if req.resultCh != nil {
				req.resultCh <- req.ctx.Err()
			}
			lc.manualCompaction = nil
			te.summarize.retireCompactionHint(setup, lc)
			continue idleWait
		}

		// Real input supersedes an unanswered hint. If a manual request is still outstanding, the
		// next idle pass issues a fresh hint after that input instead of compacting the interrupted turn.
		if req != nil || pending {
			select {
			case um := <-setup.userMsgChan:
				if um.ContextChanged {
					te.foldQueuedUserMessage(setup, lc, um)
					continue idleWait
				}
				logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("received message while idle, continuing (setup.regenerate=%v)", um.Regenerate)
				return te.resumeForUserMessage(setup, lc, um)
			default:
			}
		}

		switch {
		case req != nil && pending && answered:
			te.summarize.summarizeNow(setup, lc, activeModel, compactionOnly)
			// A message that arrived while the summary ran gets the next turn.
			select {
			case um := <-setup.userMsgChan:
				if um.ContextChanged {
					te.foldQueuedUserMessage(setup, lc, um)
					continue idleWait
				}
				return te.resumeForUserMessage(setup, lc, um)
			default:
			}
			continue idleWait
		case req != nil && !pending:
			if !te.summarize.queueCompactionHint(setup, lc, req) {
				lc.manualCompaction = nil
				continue idleWait
			}
			return te.resumeForCompactionHint(setup, lc)
		case req != nil:
			return te.resumeForCompactionHint(setup, lc)
		case pending && answered:
			if len(lc.messages) != lc.summarizedAtLen && lc.compactionHintFailedLen != len(lc.messages) {
				te.summarize.summarizeNow(setup, lc, activeModel, nextCallProceeds)
				if lc.compactionHintFailedLen != len(lc.messages) {
					return te.resumeForCompactionHint(setup, lc)
				}
			}
			te.finishIdleTask(setup)
		case pending && !answered:
			return te.resumeForCompactionHint(setup, lc)
		}

		select {
		case <-setup.ctx.Done():
			te.handleCancelledTask(setup.ctx, setup.task.ID)
			return idleStopped
		case req := <-setup.summarizeCh:
			if !te.acceptManualCompaction(setup, lc, req) {
				continue idleWait
			}
			continue idleWait
		case um := <-setup.userMsgChan:
			if um.ContextChanged {
				logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("conversation context changed while idle, re-syncing")
				te.foldQueuedUserMessage(setup, lc, um)
				continue idleWait
			}
			logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("received message while idle, continuing (setup.regenerate=%v)", um.Regenerate)
			return te.resumeForUserMessage(setup, lc, um)
		}
	}
}

// sendAndPersistError reports an error that ends the current run: the turn's streamed buffer is withdrawn
// with it.
func (te *TaskExecutor) sendAndPersistError(taskID, message, code string) {
	if projectID := te.persistAndSendError(taskID, message, code); projectID != "" {
		te.appStreamMgr.ClearTaskBuffer(projectID, taskID)
	}
}

// persistAndSendError stores the error and streams it with the stored row's id, answering the row's
// project — "" when there is no row to stream to.
func (te *TaskExecutor) persistAndSendError(taskID, message, code string) string {
	task, _ := te.store.TaskByID(taskID)
	errMsg := &types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, Role: "error",
		Content: fmt.Sprintf("[%s] %s", code, message), CreatedAt: time.Now(),
	}
	if task != nil {
		errMsg.ThreadID = task.CurrentThreadID
	}
	if err := te.store.CreateTaskMessage(errMsg); err != nil {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("failed to persist error: %v", err)
	}
	if task == nil {
		return ""
	}
	te.appStreamMgr.SendTaskEvent(task.ProjectID, taskID, types.StreamEvent{Type: types.WSTypeError, Data: map[string]string{
		"message": message, "code": code, "message_id": errMsg.ID,
		"created_at": frameInstant(errMsg.CreatedAt),
	}})
	return task.ProjectID
}

// conversationFromDB rebuilds the loop's conversation from the newest summarization row onward, which is all
// buildLLMContext keeps of a rebuilt conversation anyway. It reads the task as stored now — a fork cleanup can
// move the run to another thread mid-turn — and rebuilds rather than edits, because rows are added and deleted
// outside the run. The token count it returns is the provider's own last measurement of this conversation,
// which is the one number a resumed run cannot estimate for itself.
func (te *TaskExecutor) conversationFromDB(task *types.Task, worktreePath string, scope promptScope) ([]types.ChatMessage, *types.Task, int) {
	if updated, err := te.store.TaskByID(task.ID); err == nil && updated != nil {
		task = updated
	}
	rows, _ := te.store.TaskMessagesFromSummary(task.ID, task.CurrentThreadID)
	return buildMessagesFromDB(task, rows, worktreePath, scope), task, lastReportedPrompt(rows)
}

// lastReportedPrompt is the prompt count the provider answered the newest assistant row with.
func lastReportedPrompt(rows []types.TaskMessage) int {
	for _, row := range slices.Backward(rows) {
		if row.Role == "assistant" && row.PromptTokens > 0 {
			return row.PromptTokens
		}
	}
	return 0
}

// truncateForRegenerate drops the last user message and everything after it from the in-memory
// conversation. The DB was already trimmed by DeleteTaskMessagesAfter; this is the same cut applied to
// lc.messages before the re-sent user message is appended.
func truncateForRegenerate(messages []types.ChatMessage) []types.ChatMessage {
	for i := len(messages) - 1; i > 0; i-- {
		if messages[i].Role == "user" {
			return messages[:i]
		}
	}
	return messages
}

// removeDuplicateUserMessage removes the first of two consecutive user messages with identical content.
// During regeneration a race between the DELETE and POST handlers can leave the old user message in the DB
// alongside the new one. It compares Content and ContentParts, which is where an attached image lives.
func removeDuplicateUserMessage(messages []types.ChatMessage) []types.ChatMessage {
	for i := 1; i < len(messages); i++ {
		if messages[i].Role == "user" && messages[i-1].Role == "user" && userMessagesEqual(messages[i-1], messages[i]) {
			// Keep the newer one (at index i), remove the older one (at index i-1)
			messages = append(messages[:i-1], messages[i:]...)
			break
		}
	}
	return messages
}

// userMessagesEqual compares two user messages for content identity, over plain Content and over
// ContentParts, where a multi-modal message stores its text in ContentParts[0].Text.
func userMessagesEqual(a, b types.ChatMessage) bool {
	if len(a.ContentParts) > 0 && len(b.ContentParts) > 0 {
		// Both have multi-modal parts — compare text parts and attachment count
		if len(a.ContentParts) != len(b.ContentParts) {
			return false
		}
		for j := range a.ContentParts {
			if a.ContentParts[j].Text != b.ContentParts[j].Text {
				return false
			}
			// Compare image presence (not raw data — attachments may differ between stale/new)
			aHasImg := a.ContentParts[j].ImageSource != nil
			bHasImg := b.ContentParts[j].ImageSource != nil
			if aHasImg != bHasImg {
				return false
			}
		}
		return true
	}
	return a.Content == b.Content
}

// failTask sets the task to failed/review state, persists it, broadcasts the update, and sends a WebSocket
// error event.
func (te *TaskExecutor) failTask(task *types.Task, projectID, output, code string) {
	te.fail(task, projectID, output, output, code)
}

// fail ends a run in Review: the row keeps the output, the board sees the state, and the panel gets
// userMessage, which is the same sentence as the output except where an internal step is the cause and naming
// it would tell a person nothing. The row goes to Review, never Failed: the worktree stands, so the cause can
// be fixed and the task resumed.
func (te *TaskExecutor) fail(task *types.Task, projectID, output, userMessage, code string) {
	task.ExecutionState = types.ExecStateFailed
	task.Status = types.StatusReview
	task.Output = output
	te.storeTask(task, projectID)
	te.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	te.sendAndPersistError(task.ID, userMessage, code)
}

// turnStatsFrame builds the WSTypeComplete payload a turn ends with. The frame is a flat map of these keys
// (docs/api-contract.md); extra carries any sentence an outcome adds. It carries the named row's instant and
// no other timing: the row shows none, and the stored message keeps the call's own.
func turnStatsFrame(state any, row storedRow, promptTokens, predictedTokens, cacheTokens int, model string, extra map[string]any) map[string]any {
	frame := map[string]any{
		"state": state, "assistant_message_id": row.id,
		"prompt_tokens": promptTokens, "predicted_tokens": predictedTokens,
		"cache_tokens": cacheTokens, "model_name": model,
	}
	// A completion naming no row carries no key at all, so the client prints no time rather than a wrong one.
	if row.id != "" {
		frame["created_at"] = frameInstant(row.at)
	}
	maps.Copy(frame, extra)
	return frame
}

// storedRow is a message row this run wrote: its id and the instant it was stored at. The two travel
// together because every frame that names the row names it at that instant. Reading the clock again at
// the frame gives one message two timestamps, and a transcript drawn from both dates an answer before
// the question that asked for it.
type storedRow struct {
	id string
	at time.Time
}

// frameInstant renders a stored row's instant for the frame that names it — the text the client prints
// until the row itself is read back. A row that reads back undated answers "", because the client prints
// nothing where it has no instant.
func frameInstant(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func computeStats(usage *types.ChatUsage) (promptTokens, predictedTokens, cacheTokens, promptMs, predictedMs int) {
	if usage != nil {
		return usage.PromptTokens, usage.CompletionTokens, usage.PromptTokensDetails.CachedTokens, int(usage.PromptMs), int(usage.PredictedMs)
	}
	// A nil usage means ChatStream returned no SSE data at all: an empty or failed stream. Zero stats mean
	// unknown, which the caller reports as unknown rather than estimating.
	return 0, 0, 0, 0, 0
}

// logStatsSpeed logs prompt and generation speeds for a turn.
func logStatsSpeed(taskID, model string, processedTokens, predictedTokens, promptMs, predictedMs int) {
	var promptTps, genTps float64
	if promptMs > 0 {
		promptTps = float64(processedTokens) * 1000.0 / float64(promptMs)
	}
	if predictedMs > 0 {
		genTps = float64(predictedTokens) * 1000.0 / float64(predictedMs)
	}
	logging.For(logging.Exec).With(logging.TaskID, taskID).Infof("model=%s prompt=%.0f t/s, gen=%.0f t/s (prompt_tokens=%d, gen_tokens=%d, prompt_ms=%d, gen_ms=%d)", model, promptTps, genTps, processedTokens, predictedTokens, promptMs, predictedMs)
}

// toolResultFrame is what one finished tool call says about itself. Each field is the frame key it is
// written under; streamed and messageID are read only for the two tools whose output is previewed.
type toolResultFrame struct {
	toolID       string
	toolName     string
	result       string
	success      bool
	interrupted  bool
	duration     int64
	args         map[string]any
	rawArgs      string
	path         string
	sandbox      bool
	streamed     bool
	messageID    string
	bytesWritten *int64
}

// toolResultData is the persisted tool_result shape. bytesWritten is present only when a writer confirmed it.
func toolResultData(result string, success, interrupted bool, duration int64, bytesWritten *int64) map[string]any {
	data := map[string]any{
		"output":      result,
		"success":     success,
		"interrupted": interrupted,
		"duration":    duration,
	}
	if bytesWritten != nil {
		data["bytes_written"] = *bytesWritten
	}
	return data
}

// buildToolResultEvent builds the data payload of a WSTypeToolResult event. bash and read_file send a preview
// of about 1KB over 10 lines plus the full output's line and byte counts; every other tool sends its whole
// output.
func buildToolResultEvent(f toolResultFrame) map[string]any {
	data := map[string]any{
		"tool_id":     f.toolID,
		"success":     f.success,
		"interrupted": f.interrupted,
		"duration":    f.duration,
		"args":        f.args,
		"raw_args":    f.rawArgs,
		"path":        f.path,
		"sandbox":     f.sandbox,
	}

	if f.toolName == types.ToolBash || f.toolName == types.ToolReadFile {
		preview, originalLines, originalBytes, truncated := toolresult.Truncate(f.result)
		data["output"] = preview
		data["result_truncated"] = truncated
		data["original_lines"] = originalLines
		data["original_bytes"] = originalBytes
		data["streamed"] = f.streamed
		data["message_id"] = f.messageID
	} else {
		data["output"] = f.result
	}
	if f.bytesWritten != nil {
		data["bytes_written"] = *f.bytesWritten
	}

	return data
}
