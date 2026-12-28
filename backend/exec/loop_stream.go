package exec

import (
	"context"
	"strings"
	"sync"
	"time"

	"mike/backend/llama"
	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/logging"
)

// streamOutcome is how streamTurn tells executeTask what the LLM call left behind. A stop is already
// persisted and broadcast by the branch that decided it, so executeTask only returns; a continue is
// a turn a user message replaced, whose conversation the fold has already rebuilt.
type streamOutcome int

const (
	// streamOutcomeUnknown is what an unset streamOutcome reads as: the call left no verdict, so the loop
	// ends rather than settling a turn whose answer is not in lc. streamTurn never returns it.
	streamOutcomeUnknown streamOutcome = iota
	// streamSettled: the call is over and its answer is in lc; finalizeTurn owns the rest of the turn.
	streamSettled
	// streamContinue: a user message or a context change replaced the turn, so the loop makes the
	// next LLM call rather than settling this one.
	streamContinue
	// streamStopped: the run is over — cancelled, or failed with the cause on the task row.
	streamStopped
)

// streamTurn makes one LLM call: it holds a concurrency slot for the provider the run is on for the
// length of the call, streams the answer into lc while announcing it, and retries a transient
// failure. The wait ends when the call finishes, when the run is stopped, or when a user message
// replaces the turn; each of those returns the gate slot before it reports.
func (te *TaskExecutor) streamTurn(setup *taskExecSetup, lc *loopContext, gateURL, activeModel string) streamOutcome {
	concurrency := te.configStore.ProviderConcurrency(gateURL)
	maxRPS := te.configStore.ProviderMaxRequestsPerSecond(gateURL)

	// Queue status polling reports the call's own position while it waits for a gate slot; the queue
	// entry is handed to the poller by the onEnqueued callback as soon as it is enqueued.
	onEnqueued, queueDone := te.startGateQueuePoller(te.gate, gateURL, setup.projectID, setup.task.ID, setup.ctx)
	if _, err := te.gate.Acquire(setup.ctx, gateURL, concurrency, maxRPS, onEnqueued); err != nil {
		close(queueDone) // cleanup polling goroutine
		te.handleCancelledTask(setup.ctx, setup.task.ID)
		return streamStopped
	}
	close(queueDone)

	// The call's own context, cancelled on its own to abort the LLM stream.
	callCtx, callCancel := context.WithCancel(setup.ctx)

	streamDone := make(chan struct{})
	// releaseAfterStreamEnd waits for the streaming goroutine to stop writing, then returns the
	// provider slot. The two seconds bounds this wait, not the goroutine: a slow abort is logged
	// and the turn moves on.
	releaseAfterStreamEnd := func() {
		select {
		case <-streamDone:
		case <-time.After(2 * time.Second):
			logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("streamDone timeout, forcing continue")
		}
		te.gate.Release(gateURL)
	}
	var streamErr error
	var lastProgressSend time.Time // throttle progress updates to ~1/2s
	var lastPredictedN int         // track predicted tokens for real-time stats events

	// Assemble LLM context, made to fit the window this model accepts.
	llmMessages, err := te.fitRequestToWindowChecked(setup, lc, activeModel)
	if err != nil {
		callCancel()
		te.gate.Release(gateURL)
		logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("context request could not be bounded: %v", err)
		te.fail(setup.task, setup.projectID, err.Error(), "The conversation could not be bounded to the model's context window; no request was sent.", "context_window_exceeded")
		return streamStopped
	}

	callEstimator := te.loopRequestEstimator(setup, lc, true)
	recordCall := func(messages []types.ChatMessage, usage *types.ChatUsage, err error) {
		if err == nil {
			callEstimator.record(messages, usage)
		}
	}

	// Set status before the LLM call so the frontend picks up streaming tokens.
	te.markTaskRunning(setup)

	// The stream flusher batches streaming events, which keeps the WebSocket write count down.
	flusher := newStreamFlusher(setup.projectID, setup.task.ID,
		te.appStreamMgr.SendTaskEvent, lc.detector, lc.collapsedReasoning)
	flushDone := make(chan struct{})
	go func() {
		tick := time.NewTicker(streamThrottleInterval)
		defer tick.Stop()
		defer close(flushDone)
		for {
			select {
			case <-callCtx.Done():
				return
			case <-tick.C:
				flusher.flush()
			}
		}
	}()

	// Shared callbacks for ChatStream — used by both the initial call and retries.
	tokenCb := func(choice types.ChatChoice) {
		// A token is the end of the wait, whatever the provider was holding back.
		if (choice.Delta.Content != nil && *choice.Delta.Content != "") ||
			(choice.Delta.ReasoningContent != nil && *choice.Delta.ReasoningContent != "") ||
			len(choice.Delta.ToolCalls) > 0 {
			lc.silence.clear()
		}
		// Capture finish_reason for loop detection (last non-empty value wins).
		if choice.FinishReason != "" {
			lc.finishReason = choice.FinishReason
		}
		if choice.Delta.ReasoningContent != nil && *choice.Delta.ReasoningContent != "" {
			lc.reasoningContent.WriteString(*choice.Delta.ReasoningContent)
			flusher.appendReasoning(*choice.Delta.ReasoningContent)
		}
		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			lc.assistantContent.WriteString(*choice.Delta.Content)
			flusher.appendToken(*choice.Delta.Content)
			// Phrase repetition is detected in real time, not throttled: the check runs per token.
			if loopType := lc.detector.checkStreamingText(*choice.Delta.Content); loopType == LoopPhrase {
				logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("phrase repetition detected during streaming")
				te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.TurnStatusEvent("running", "Repetitive response detected"))
			}
		}
		if len(choice.Delta.ToolCalls) > 0 {
			priorLen := len(lc.pendingToolCalls)
			lc.foldToolCalls(choice.Delta.ToolCalls)
			for i := range len(lc.pendingToolCalls) {
				tc := lc.pendingToolCalls[i]
				if tc.ID == "" || tc.Function.Name == "" {
					continue
				}
				argLen := len(tc.Function.Arguments)
				prevLen := lc.prevArgLens[tc.ID]
				isNew := i >= priorLen
				isUpdated := !isNew && argLen != prevLen
				if !isNew && !isUpdated {
					continue
				}
				lc.prevArgLens[tc.ID] = argLen
				path := lc.toolPath(tc.ID, tc.Function.Arguments)
				actualPrevLen := prevLen
				if isNew {
					actualPrevLen = 0
				}
				flusher.appendToolCall(tc.ID, tc.Function.Name, te.toolDisplayName(tc.Function.Name), path, tc.Function.Arguments, argLen, actualPrevLen, (lc.sandboxEnabled && isSandboxableTool(tc.Function.Name)) || isLSPTool(tc.Function.Name))
			}
		}
	}
	// usageCb publishes live token stats. It reads the snapshot, never lc.usage: that field is set only
	// once ChatStream returns, so mid-stream it holds nil (first turn) or the previous turn's numbers.
	usageCb := func(u *types.ChatUsage) {
		if u == nil {
			return
		}
		if u.CompletionTokens != lastPredictedN {
			lastPredictedN = u.CompletionTokens
			te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{
				"model_name":       activeModel,
				"prompt_tokens":    u.PromptTokens,
				"predicted_tokens": u.CompletionTokens,
			}})
		}
	}
	progressCb := func(progress types.PromptProgressData) {
		// Prompt processing progress goes to the client, throttled to about two updates per second so
		// the socket is not flooded.
		if time.Since(lastProgressSend) > 500*time.Millisecond {
			te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.StreamEvent{Type: types.WSTypePromptProgress, Data: map[string]any{
				"total":     progress.Total,
				"cache":     progress.Cache,
				"processed": progress.Processed,
				"time_ms":   progress.TimeMs,
			}})
			lastProgressSend = time.Now()
		}
	}

	lc.callStartTime = time.Now()
	// The price covers this call's attempts only, so the sum starts empty.
	lc.attemptUsage = nil
	go func() {
		defer lc.silence.clear() // every exit ends the notice, including a cancellation

		lc.usage, streamErr = lc.client.ChatStream(callCtx, llmMessages, lc.tools, tokenCb, progressCb, usageCb)
		recordCall(llmMessages, lc.usage, streamErr)
		lc.addAttemptUsage(lc.usage)

		contextRecoveryAttempted := false
		recoverContextRefusal := func() {
			if contextRecoveryAttempted || callCtx.Err() != nil || !llmIsContextWindowExceeded(streamErr) {
				return
			}
			contextRecoveryAttempted = true
			smaller, err := te.smallerRequestAfterRefusal(setup, lc, llmMessages)
			if err != nil {
				logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("context refusal could not be recovered with a smaller request: %v", err)
				return
			}
			logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("context window refused the request; retrying once with a smaller conversation")
			flusher.flush()
			lc.resetTurnOutput()
			flusher.reset()
			llmMessages = smaller
			lc.callStartTime = time.Now()
			lc.usage, streamErr = lc.client.ChatStream(callCtx, llmMessages, lc.tools, tokenCb, progressCb, usageCb)
			recordCall(llmMessages, lc.usage, streamErr)
			lc.addAttemptUsage(lc.usage)
		}
		recoverContextRefusal()

		// Retry on transient errors, unless a user message cancelled the call or the provider refused
		// it: a refusal is deterministic, so the loop would only repeat it.
		if streamErr != nil && callCtx.Err() == nil && !llmIsRequestRejected(streamErr) {
			retryStarted := time.Now()
			backoff := time.NewTimer(0)
			defer backoff.Stop()
			for i := range llmRetryAttempts {
				backoff.Stop()
				backoff.Reset(te.llmBackoff(i, streamErr))
				select {
				case <-callCtx.Done():
					flusher.flush()
					close(streamDone)
					return
				case <-backoff.C:
				}
				if time.Since(retryStarted) > llmRetryWindow {
					break // the provider is ill and four requests in a row will not cure it
				}
				if i == 0 {
					te.sendRetryHint(setup.projectID, setup.task.ID, setup.task, streamErr)
				}
				logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("LLM call retry %d/%d after: %v", i+1, llmRetryAttempts, streamErr)
				// Buffered events go out before the retry.
				flusher.flush()
				lc.resetTurnOutput()
				flusher.reset()
				lc.callStartTime = time.Now()
				lc.usage, streamErr = lc.client.ChatStream(callCtx, llmMessages, lc.tools, tokenCb, progressCb, usageCb)
				recordCall(llmMessages, lc.usage, streamErr)
				lc.addAttemptUsage(lc.usage)
				if streamErr == nil {
					break
				}
				recoverContextRefusal()
				if streamErr == nil || llmIsRequestRejected(streamErr) {
					break
				}
			}
		}

		// An agent reports its own cost, so this prices LLM providers only. The frame carries the usage of
		// the attempt the caller answered from, not the sum the price was taken from.
		curURL, _ := lc.mc.get()
		if cost := te.priceCallCost(setup, lc, curURL, activeModel, lc.attemptUsage); cost > 0 && lc.usage != nil {
			te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{
				"model_name":       activeModel,
				"prompt_tokens":    lc.usage.PromptTokens,
				"predicted_tokens": lc.usage.CompletionTokens,
				"cost":             lc.cost.totalCost(),
			}})
		}

		// Buffered events go out before completion is signalled.
		flusher.flush()
		// An errored call's rows are never written, so its held reasoning is owed to no one.
		if streamErr == nil {
			flusher.sendHeldReasoning(lc.reasoningContent.String(), lc.assistantContent.String(), len(lc.pendingToolCalls) > 0)
		}
		close(streamDone)
	}()

	// The wait ends on stream completion, a new user message, or the task being stopped.
	select {
	case <-setup.ctx.Done():
		callCancel()
		te.gate.Release(gateURL) // Release gate immediately so other tasks can proceed
		<-streamDone             // Then wait for goroutine to finish
		te.handleCancelledTask(setup.ctx, setup.task.ID)
		return streamStopped
	case <-streamDone:
		// The stream finished, or every retry was used up.
	case um := <-setup.userMsgChan:
		if um.ContextChanged {
			logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("conversation context changed during streaming, cancelling")
			lc.detector.reset()
			lc.detector.clearHints()
			callCancel()
			releaseAfterStreamEnd()
			lc.resetTurnOutput()
			lc.messages, setup.task, _ = te.conversationFromDB(setup.task, setup.worktreePath, setup.promptScope())
			return streamContinue
		}
		// A new user message cancels the call in flight.
		logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("user message received during streaming, cancelling (setup.regenerate=%v)", um.Regenerate)
		lc.detector.reset() // user input breaks any loop pattern
		lc.detector.clearHints()
		callCancel()
		releaseAfterStreamEnd()

		// Every queued message is taken, without blocking.
		var queuedMsgs []stream.UserMessage
		queuedMsgs = append(queuedMsgs, um)
		for range 16 {
			select {
			case q := <-setup.userMsgChan:
				queuedMsgs = append(queuedMsgs, q)
			default:
				goto drainDone
			}
		}
	drainDone:

		lc.resetTurnOutput()

		// A queued regenerate truncates the stale assistant messages; anything else is rebuilt from the
		// DB.
		hadRegenerate := false
		for _, qm := range queuedMsgs {
			if qm.Regenerate {
				lc.messages = truncateForRegenerate(lc.messages)
				hadRegenerate = true
				break
			}
		}
		if !hadRegenerate {
			// Read the DB again for the user messages HandleSend already created, and for any deleted
			// ones. Nothing is appended: conversationFromDB already includes them.
			lc.messages, setup.task, _ = te.conversationFromDB(setup.task, setup.worktreePath, setup.promptScope())
		}

		// A queued message may name a different model.
		for _, qm := range queuedMsgs {
			if qm.Regenerate {
				lc.messages = append(lc.messages, userMessageToChatMessage(qm))
			}
			if qm.ModelName != "" {
				switched := te.applyModelSwitch(lc.mc, setup.task, setup.projectID, qm.ServerURL, qm.ModelName, switchFromMessage, lc.silence)
				lc.client = switched.client
				lc.providerName = switched.providerName
			}
		}
		// The queued messages may have moved the task to another provider, so the running-task slot
		// follows (a no-op when the URL is unchanged).
		if te.claimProviderSlot(setup, lc) {
			return streamStopped
		}

		// The client is told the response was cancelled.
		te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.TurnStatusEvent("cancelled", "Response cancelled, processing new message"))

		return streamContinue
	}
	callCancel()

	if streamErr != nil {
		// Release gate slot (was acquired before the LLM call above).
		te.gate.Release(gateURL)
		failure := classifyLLMFailure(streamErr)
		logging.For(logging.LLM).With(logging.TaskID, setup.task.ID).Errorf("LLM call failed (code=%s): %v", failure.code, streamErr)
		te.failTask(setup.task, setup.projectID, failure.sentence, failure.code)
		return streamStopped
	}

	// The gate slot goes back once the call is over, before tool execution.
	te.gate.Release(gateURL)
	return streamSettled
}

// streamSilenceDomain is the wait domain a quiet provider announces under; the frontend owns the
// sentence shown for it.
const streamSilenceDomain = "model"

// streamSilenceWatcher announces a quiet provider and withdraws the notice when the stream speaks
// or the call ends. Silence means a slow provider, not a broken link.
type streamSilenceWatcher struct {
	mu        sync.Mutex
	send      func(string, string, types.StreamEvent)
	projectID string
	taskID    string
	every     time.Duration
	last      time.Time
	phase     string
	reported  bool
}

func (te *TaskExecutor) newStreamSilenceWatcher(projectID, taskID string) *streamSilenceWatcher {
	return &streamSilenceWatcher{
		send:      te.appStreamMgr.SendTaskEvent,
		projectID: projectID,
		taskID:    taskID,
		every:     stream.LockWaitNoticeEvery,
	}
}

// notice sends a lock-wait event for the current silence phase.
func (w *streamSilenceWatcher) notice(waited time.Duration, acquired bool, phase string) {
	w.send(w.projectID, w.taskID, types.StreamEvent{Type: types.WSTypeLockWait, Data: map[string]any{
		"domain":         streamSilenceDomain,
		"waited_seconds": int(waited.Seconds()),
		"acquired":       acquired,
		"phase":          phase,
	}})
}

// onSilence is the callback the client calls once per second while a stream stays quiet.
func (w *streamSilenceWatcher) onSilence(silent time.Duration, phase string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.last.IsZero() && time.Since(w.last) < w.every {
		return
	}
	w.last = time.Now()
	w.phase = phase
	w.reported = true
	w.notice(silent, false, phase)
}

// clear withdraws the announcement. Calling it when nothing was announced costs nothing, so every exit
// from a call calls it.
func (w *streamSilenceWatcher) clear() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.reported {
		return
	}
	w.reported = false
	w.last = time.Time{}
	w.notice(0, true, w.phase)
}

// onWait gives the callback shape the LLM client wants, or nil when nobody watches this call.
func (w *streamSilenceWatcher) onWait() llama.SilenceCallback {
	if w == nil {
		return nil
	}
	return w.onSilence
}

// streamFlusher batches streaming events to cut WebSocket write overhead.
type streamFlusher struct {
	mu             sync.Mutex
	tokenBuf       strings.Builder
	reasoningBuf   strings.Builder
	toolCallDeltas map[string]toolCallDelta // tool_id -> delta info
	projectID      string
	taskID         string
	send           func(projectID, taskID string, event types.StreamEvent)
	loopDetector   *loopDetector // for phrase repetition detection on tokens
	// collapsedReasoning is this run's decision, handed in — see loopContext.collapsedReasoning.
	collapsedReasoning bool
	reasoningChars     int
	reasoningAnnounced int
}

// toolCallDelta holds the buffered delta state of one tool call.
type toolCallDelta struct {
	toolName      string
	displayName   string
	path          string
	sandbox       bool
	startArgLen   int    // arg length when first seen (0 = new, send full raw_args)
	currentArgLen int    // latest arg length
	args          string // full args string at currentArgLen
}

const streamThrottleInterval = 100 * time.Millisecond

func newStreamFlusher(projectID, taskID string, send func(projectID, taskID string, event types.StreamEvent), detector *loopDetector, collapsedReasoning bool) *streamFlusher {
	return &streamFlusher{
		toolCallDeltas:     make(map[string]toolCallDelta),
		projectID:          projectID,
		taskID:             taskID,
		send:               send,
		loopDetector:       detector,
		collapsedReasoning: collapsedReasoning,
	}
}

func (f *streamFlusher) appendToken(text string) {
	f.loopDetector.checkStreamingText(text)
	f.mu.Lock()
	f.tokenBuf.WriteString(text)
	f.mu.Unlock()
}

func (f *streamFlusher) appendReasoning(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.collapsedReasoning {
		f.reasoningChars += len(text)
		return
	}
	f.reasoningBuf.WriteString(text)
}

func (f *streamFlusher) appendToolCall(toolID, toolName, displayName, path, args string, argLen, prevLen int, sandbox bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	existing, ok := f.toolCallDeltas[toolID]
	if !ok {
		f.toolCallDeltas[toolID] = toolCallDelta{
			toolName:      toolName,
			displayName:   displayName,
			path:          path,
			sandbox:       sandbox,
			startArgLen:   prevLen,
			currentArgLen: argLen,
			args:          args,
		}
	} else if argLen > existing.currentArgLen {
		existing.currentArgLen = argLen
		existing.args = args
		existing.path = path
		f.toolCallDeltas[toolID] = existing
	}
}

// flush sends every buffered event; it takes f.mu itself.
func (f *streamFlusher) flush() {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.tokenBuf.Len() > 0 {
		text := f.tokenBuf.String()
		f.tokenBuf.Reset()
		f.send(f.projectID, f.taskID, types.StreamEvent{Type: types.WSTypeToken, Data: map[string]string{"text": text}})
	}

	if f.reasoningBuf.Len() > 0 {
		text := f.reasoningBuf.String()
		f.reasoningBuf.Reset()
		f.send(f.projectID, f.taskID, types.StreamEvent{Type: types.WSTypeReasoning, Data: map[string]string{"text": text}})
	}
	f.announceReasoningLocked()

	if len(f.toolCallDeltas) > 0 {
		for toolID, d := range f.toolCallDeltas {
			data := map[string]any{
				"tool_id":           toolID,
				"tool_name":         d.toolName,
				"tool_display_name": d.displayName,
				"args":              nil,
				"path":              d.path,
				"sandbox":           d.sandbox,
			}
			if d.startArgLen == 0 {
				data["raw_args"] = d.args
			} else if d.currentArgLen <= d.startArgLen || d.currentArgLen > len(d.args) {
				// The delta bounds do not describe this args string, so no slice of it means
				// anything; send the whole string.
				data["raw_args"] = d.args
			} else {
				data["raw_args_delta"] = d.args[d.startArgLen:d.currentArgLen]
			}
			// The edit line counts ride on the tool_call frame, so the card shows them before the
			// result arrives.
			if d.toolName == types.ToolEditFile {
				added, removed := countEditLines(d.args)
				data["lines_added"] = added
				data["lines_removed"] = removed
			}
			f.send(f.projectID, f.taskID, types.StreamEvent{Type: types.WSTypeToolCall, Data: data})
		}
		f.toolCallDeltas = make(map[string]toolCallDelta)
	}
}

// announceReasoningLocked reports how much the call has reasoned, and only when that number moved. The
// caller holds f.mu, which is what keeps a fast provider to one count frame per tick.
func (f *streamFlusher) announceReasoningLocked() {
	if !f.collapsedReasoning || f.reasoningChars == f.reasoningAnnounced {
		return
	}
	f.reasoningAnnounced = f.reasoningChars
	f.send(f.projectID, f.taskID, types.StreamEvent{Type: types.WSTypeReasoningProgress, Data: map[string]any{"chars": f.reasoningChars}})
}

// sendHeldReasoning sends the reasoning the collapse held back, once the call is over and only when it is
// that call's whole answer. It runs after the final flush, so the cards it carried are already on screen.
func (f *streamFlusher) sendHeldReasoning(reasoning, content string, hasToolCalls bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.collapsedReasoning || types.ShouldHideReasoning(reasoning, content, hasToolCalls) {
		return
	}
	f.send(f.projectID, f.taskID, types.StreamEvent{Type: types.WSTypeReasoning, Data: map[string]string{"text": reasoning}})
}

// reset drops every buffered value, which a retry does before issuing the call again.
func (f *streamFlusher) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenBuf.Reset()
	f.reasoningBuf.Reset()
	// A retry re-reasons from nothing, so the count the client follows restarts with it.
	f.reasoningChars = 0
	f.reasoningAnnounced = 0
	f.toolCallDeltas = make(map[string]toolCallDelta)
}
