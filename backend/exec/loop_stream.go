package exec

import (
	"context"
	"time"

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
	concurrency := te.configStore.GetProviderConcurrency(gateURL)
	maxRPS := te.configStore.GetProviderMaxRequestsPerSecond(gateURL)

	// Queue status polling reports the call's own position while it waits for a gate slot; the queue
	// entry is handed to the poller by the onEnqueued callback as soon as it is enqueued.
	onEnqueued, queueDone := te.startGateQueuePoller(te.gate, gateURL, setup.projectID, setup.task.ID, setup.ctx)
	if _, err := te.gate.Acquire(setup.ctx, gateURL, concurrency, maxRPS, onEnqueued); err != nil {
		close(queueDone) // cleanup polling goroutine
		te.handleCancelledTask(setup.task.ID, setup.projectID)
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
	llmMessages := te.fitRequestToWindow(setup, lc, activeModel)

	// Set status before the LLM call so the frontend picks up streaming tokens.
	setup.task.Status = types.StatusInProgress
	setup.task.ExecutionState = types.ExecStateRunning
	te.persistTaskClaiming(setup)
	te.appStreamMgr.BroadcastTaskUpdated(setup.projectID, setup.task)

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
		// Throttled progress updates for write_file (1 per 2 seconds)
		if time.Since(lastProgressSend) > 2*time.Second {
			for _, tc := range lc.pendingToolCalls {
				if tc.Function.Name == types.ToolWriteFile && tc.Function.Arguments != "" {
					te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.StreamEvent{Type: types.WSTypeToolProgress, Data: map[string]any{"tool_id": tc.ID, "bytes_written": len(tc.Function.Arguments), "path": lc.toolPath(tc.ID, tc.Function.Arguments)}})
					lastProgressSend = time.Now()
				}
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
		lc.addAttemptUsage(lc.usage)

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
				// The builders are emptied, so the retry does not concatenate onto partial content.
				lc.assistantContent.Reset()
				lc.reasoningContent.Reset()
				lc.clearToolCalls()
				lc.finishReason = ""
				flusher.reset()
				lc.callStartTime = time.Now()
				lc.usage, streamErr = lc.client.ChatStream(callCtx, llmMessages, lc.tools, tokenCb, progressCb, usageCb)
				lc.addAttemptUsage(lc.usage)
				if streamErr == nil {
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
		te.handleCancelledTask(setup.task.ID, setup.projectID)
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
			lc.assistantContent.Reset()
			lc.reasoningContent.Reset()
			lc.clearToolCalls()
			lc.finishReason = ""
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

		// Clear partial assistant state.
		lc.assistantContent.Reset()
		lc.reasoningContent.Reset()
		lc.clearToolCalls()
		lc.finishReason = ""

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
				switched := te.applyModelSwitch(lc.mc, setup.task, setup.projectID, qm.ServerURL, qm.ModelName, true, false, lc.silence)
				lc.client = switched.client
				lc.providerName = switched.providerName
			}
		}
		// The queued messages may have moved the task to another provider, so the running-task slot
		// follows (a no-op when the URL is unchanged).
		if curURL, _ := lc.mc.get(); curURL != "" && !te.syncTaskSlot(setup, curURL) {
			te.handleCancelledTask(setup.task.ID, setup.projectID)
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
