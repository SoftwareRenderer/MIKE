package exec

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"mike/backend/agent"
	"mike/backend/extensions"
	"mike/backend/git"
	"mike/backend/prompts"
	"mike/backend/types"

	pkgagent "mike/pkg/agent"
	"mike/pkg/logging"
)

// agentInitialPrompt chooses the prompt an agent run starts from, by session state and history.
func agentInitialPrompt(task *types.Task, taskMsgs []types.TaskMessage, initialContent string, useSessionResumption bool) (initialPrompt string) {
	if initialContent != "" {
		if useSessionResumption {
			initialPrompt = initialContent
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("lazy-start via session resume: sending user message")
		} else {
			replayMsgs := taskMsgs
			if len(taskMsgs) > 0 && taskMsgs[len(taskMsgs)-1].Content == initialContent {
				replayMsgs = taskMsgs[:len(taskMsgs)-1]
			}
			if len(replayMsgs) > 0 {
				initialPrompt = buildContextReplay(replayMsgs) + "\n\n--- New message ---\n\n" + initialContent
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("lazy-start: replaying %d messages + new message", len(replayMsgs))
			} else {
				initialPrompt = initialContent
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("lazy-start: sending user message as initial prompt")
			}
		}
	} else if len(taskMsgs) > 1 {
		if useSessionResumption {
			// The agent holds the session, so the task prompt alone continues it.
			initialPrompt = task.Prompt
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("restart via session resume: sending task prompt")
		} else {
			initialPrompt = buildContextReplay(taskMsgs)
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("restart: replaying %d messages", len(taskMsgs))
		}
	} else {
		initialPrompt = task.Prompt
		logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("fresh-start: sending task prompt")
	}
	return initialPrompt
}

// sessionSwitchSettle is how long a run waits after switch_session before its first prompt. The command is
// fire-and-forget — SwitchSession only writes it to the agent's stdin — so no answer says the session loaded.
const sessionSwitchSettle = 500 * time.Millisecond

// executeTaskWithAgent runs one task's agent turn instead of one LLM call, on executeTask's goroutine, and
// returns to that loop when the agent stops producing: the idle wait, the follow-up prompt and the run's exit
// stay with executeTask, as does the runner a follow-up prompt reuses.
func (te *TaskExecutor) executeTaskWithAgent(setup *taskExecSetup) {
	// The loop reads these once, so its reads stay consistent while the setup is shared with its caller.
	ctx, task, projectID, worktreePath := setup.ctx, setup.task, setup.projectID, setup.worktreePath
	serverURL, requestedModel := setup.serverURL, setup.modelName
	userMsgChan, sandboxEnabled, initialContent := setup.userMsgChan, setup.sandboxEnabled, setup.initialContent

	defer func() {
		if r := recover(); r != nil {
			logging.For(logging.Recovery).With(logging.TaskID, task.ID).Errorf("recovered from panic: %v", r)
			te.sendAndPersistError(task.ID, fmt.Sprintf("Internal error: %v", r), "panic")
			// This recover catches the panic before executeTask's cleanup does, so that cleanup sees
			// nothing to recover and only a transition from here takes the row out of flight.
			te.handleCrashedTask(task.ID, projectID)
		}
	}()

	sessionName := fmt.Sprintf("kanban-%s", task.ID)

	agentName, ok := types.ParseAgentURL(serverURL)
	if !ok {
		te.failTask(task, projectID, "Invalid agent URL: "+serverURL, "invalid_agent_url")
		return
	}

	ext := te.agentRegistry.LookupByName(agentName)
	if ext == nil {
		te.failTask(task, projectID, fmt.Sprintf("Agent %q not found in extensions", agentName), "agent_not_found")
		return
	}

	// The adapter is the only place the agent's binary name exists.
	prepared, err := te.prepareAgent(ctx, ext, task.ID, worktreePath, sessionName, sandboxEnabled)
	if err != nil {
		te.failTask(task, projectID, err.Error(), agentStartErrorCode(err))
		return
	}
	logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("creating runner (agent=%s, binary=%s, sandbox=%v, cwd=%s)", agentName, prepared.Binary(), sandboxEnabled, worktreePath)
	runner, err := prepared.Start(te.sandboxMgr, task.ID)
	if err != nil {
		te.failTask(task, projectID, fmt.Sprintf("Failed to start agent: %v", err), "agent_start_failed")
		return
	}

	// The runner is stored for operations after the loop, compaction among them.
	te.taskMu.Lock()
	if state, exists := te.tasks[task.ID]; exists && state.ctx == ctx {
		state.agentRunner = runner
	}
	te.taskMu.Unlock()

	logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("runner started (pid=%d)", runner.PID())

	if requestedModel != "" {
		logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("setting model=%s", requestedModel)
		setModelCtx, setModelCancel := context.WithTimeout(ctx, 5*time.Second)
		runner.SetModel(setModelCtx, requestedModel)
		setModelCancel()
	}

	modelCtx, modelCancel := context.WithTimeout(ctx, 5*time.Second)
	activeModel := runner.QueryModel(modelCtx)
	modelCancel()
	logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("model=%s", activeModel)

	// The session file is reported, nothing else reads it here.
	sessionFile := runner.SessionFile()
	if sessionFile != "" {
		logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("sessionFile=%s", sessionFile)
	}

	taskMsgs, _ := te.store.TaskMessages(task.ID, task.CurrentThreadID)

	if len(taskMsgs) == 0 {
		te.store.CreateTaskMessage(&types.TaskMessage{
			ID:        uuid.New().String(),
			TaskID:    task.ID,
			ThreadID:  task.CurrentThreadID,
			Role:      "user",
			Content:   task.Prompt,
			CreatedAt: time.Now().UTC(),
		})
	}

	te.appStreamMgr.SendTaskEvent(projectID, task.ID, types.TurnStatusEvent("running", "Agent started"))

	// The runner closes before the row leaves flight, so its reader stops first.
	stopCancelled := func() {
		logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("context cancelled")
		runner.Close()
		te.handleCancelledTask(task.ID, projectID)
	}

	// A saved session is switched into; otherwise the history is replayed as a transcript.
	useSessionResumption := false
	if len(taskMsgs) > 1 && task.SessionID != "" {
		switchCtx, switchCancel := context.WithTimeout(ctx, 5*time.Second)
		switched := runner.SwitchSession(switchCtx, task.SessionID)
		switchCancel()
		if switched {
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("switching to session %s", task.SessionID)
			select {
			case <-ctx.Done():
				stopCancelled()
				return
			case <-time.After(sessionSwitchSettle):
			}
			useSessionResumption = true
		} else {
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Warnf("switch_session failed, falling back to context replay")
		}
	}
	if sessionFile != "" && task.SessionID == "" {
		task.SessionID = sessionFile
		te.storeTask(task, projectID)
		logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("saved sessionFile=%s", sessionFile)
	}

	initialPrompt := agentInitialPrompt(task, taskMsgs, initialContent, useSessionResumption)

	err = runner.Prompt(ctx, initialPrompt)
	if err != nil {
		te.failTask(task, projectID, fmt.Sprintf("Failed to send prompt to agent: %v", err), "agent_prompt_failed")
		return
	}

	if !te.validateAgentStart(ctx, runner, task, projectID, sandboxEnabled) {
		return
	}

	startTime := time.Now()
	turnStartTime := startTime
	var firstTokenTime time.Time // tracks when first token arrives (prompt processing ends)
	agentEnded := false
	var stopReason string
	var totalPromptTokens, totalPredictedTokens int

	// The collapsed-reasoning decision is read once for the run, so a run never changes its own wire.
	collapsedReasoning := te.configStore.CollapseReasoning()
	reasoningFeed := newAgentReasoningFeed(func(event types.StreamEvent) {
		te.sendAgentStreamEvent(projectID, task.ID, event)
	}, collapsedReasoning)

	// Session stats are broadcast as they arrive. Cost falls back to per-message accumulation when the
	// stats report 0.
	sendAgentStats := func(stats pkgagent.SessionStatsData) {
		if stats.ContextWindow <= 0 {
			return
		}
		cost := stats.Cost
		if cost <= 0 {
			cost = runner.SessionCost()
		}
		te.appStreamMgr.SendTaskEvent(projectID, task.ID, types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{
			"model_name":       runner.ModelName(),
			"prompt_tokens":    stats.TotalInput,
			"predicted_tokens": stats.TotalOutput,
			"context_used":     stats.ContextTokens,
			"context_limit":    stats.ContextWindow,
			"context_percent":  stats.ContextPercent,
			"cost":             cost,
		}})
	}

	// turnRow is the assistant row the agent's newest turn was stored as; the completion frame names it.
	var turnRow storedRow

	// The turn's completion goes to the client; the token figures are per-turn sums.
	sendAgentComplete := func(state types.ExecutionState, promptTokens, predictedTokens int) {
		te.appStreamMgr.SendTaskEvent(projectID, task.ID, types.StreamEvent{Type: types.WSTypeComplete, Data: turnStatsFrame(
			state, turnRow, promptTokens, predictedTokens, 0, runner.ModelName(),
			map[string]any{"summary": "Agent finished"})})
	}

	statsCtx, statsCancel := context.WithCancel(ctx)
	defer statsCancel()
	statsCtxInner, cancel := context.WithTimeout(statsCtx, 3*time.Second)
	sendAgentStats(runner.QueryStats(statsCtxInner))
	cancel()

	statsTicker := time.NewTicker(5 * time.Second)
	defer statsTicker.Stop()
	go func() {
		for {
			select {
			case <-statsCtx.Done():
				return
			case <-statsTicker.C:
				statsCtxInner, cancel := context.WithTimeout(statsCtx, 3*time.Second)
				sendAgentStats(runner.QueryStats(statsCtxInner))
				cancel()
			}
		}
	}()

	for !agentEnded {
		select {
		case <-ctx.Done():
			stopCancelled()
			return

		case event, ok := <-runner.EventChan():
			if !ok {
				agentEnded = true
				stopReason = "process_exited"
				break
			}

			// The first token's arrival separates prompt processing from generation.
			if event.Type == pkgagent.EventTypeToken && firstTokenTime.IsZero() {
				firstTokenTime = time.Now()
			}

			if streamEvent := toStreamEvent(event, sandboxEnabled); streamEvent.Type != "" {
				reasoningFeed.forward(streamEvent, event.Thinking)
			}

			switch event.Type {
			case pkgagent.EventTypePersist:
				turnEnd := time.Now()
				promptMs := int64(0)
				predictedMs := int64(0)
				if !firstTokenTime.IsZero() {
					promptMs = firstTokenTime.Sub(turnStartTime).Milliseconds()
					predictedMs = turnEnd.Sub(firstTokenTime).Milliseconds()
				} else {
					// No token arrived, for example on an error turn, so the whole duration counts as
					// generation time.
					predictedMs = turnEnd.Sub(turnStartTime).Milliseconds()
				}
				// add timing for speed metrics.
				for i := range event.PersistEntries {
					if event.PersistEntries[i].Role == "assistant" {
						event.PersistEntries[i].PromptMs = promptMs
						event.PersistEntries[i].PredictedMs = predictedMs
					}
				}
				pt, ptok, agentRow := te.persistAgentTurnEntries(projectID, task.ID, task.CurrentThreadID, event.PersistEntries, turnStartTime, sandboxEnabled, collapsedReasoning)
				totalPromptTokens += pt
				totalPredictedTokens += ptok
				turnRow = agentRow
				firstTokenTime = time.Time{} // reset for next turn

				// The rows are written: say what the rules still owe this turn's reader, then count the next
				// turn from nothing.
				reasoningFeed.held(event.PersistEntries)
				reasoningFeed.reset()

				checkpointMsgID := uuid.New().String()
				te.createCheckpoint(ctx, projectID, task.ID, checkpointMsgID)

				if event.Status.State == "idle" {
					stopReason = "stop"
				} else if event.Status.State == "running" {
					stopReason = "toolUse"
				}

				logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("persist complete, stopReason=%s", stopReason)

				select {
				case um := <-userMsgChan:
					if um.ContextChanged {
						logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("context changed notification, skipping")
					} else {
						if um.ModelName != "" {
							logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("model switch requested: %s", um.ModelName)
							setModelCtx, setModelCancel := context.WithTimeout(ctx, 5*time.Second)
							runner.SetModel(setModelCtx, um.ModelName)
							setModelCancel()
						}
						logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("persist: forwarding queued user message for next turn")
						turnStartTime = time.Now()
						firstTokenTime = time.Time{}
						err := runner.Prompt(ctx, um.Content, "steer")
						if err != nil {
							logging.For(logging.Agent).With(logging.TaskID, task.ID).Warnf("failed to forward queued message: %v", err)
						}
					}
				default:
					te.handleAgentTurnComplete(task, projectID, worktreePath, runner, stopReason, &agentEnded)
					// The loop stays open for follow-ups.
					if !agentEnded {
						sendAgentComplete(task.ExecutionState, totalPromptTokens, totalPredictedTokens)
					}
				}

			case pkgagent.EventTypeError:
				if event.RawData != nil {
					msg, _ := event.RawData["message"].(string)
					logging.For(logging.Agent).With(logging.TaskID, task.ID).Warnf("error: %s", msg)
				}

			case pkgagent.EventTypeStatus:
				if event.Status.State == "idle" && event.Status.Activity != "" {
					stopReason = "stop"
				}
			}

		case um := <-userMsgChan:
			if um.ContextChanged {
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("context changed notification, skipping")
				continue
			}
			if um.ModelName != "" {
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("model switch requested: %s", um.ModelName)
				setModelCtx, setModelCancel := context.WithTimeout(ctx, 5*time.Second)
				runner.SetModel(setModelCtx, um.ModelName)
				setModelCancel()
			}
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("forwarding user message (len=%d)", len(um.Content))
			turnStartTime = time.Now()
			firstTokenTime = time.Time{}
			err := runner.Prompt(ctx, um.Content, "steer")
			if err != nil {
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Warnf("failed to forward user message: %v", err)
			}
		}
	}

	duration := time.Since(startTime)
	logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("completed stopReason=%s duration=%s", stopReason, duration)

	task, _ = te.store.TaskByID(task.ID)
	if task.ExecutionState == types.ExecStateRunning {
		task.ExecutionState = types.ExecStateFailed
		task.Status = types.StatusReview
		task.Output = fmt.Sprintf("Agent process exited unexpectedly (stopReason=%s)", stopReason)
		te.storeTask(task, projectID)
	}

	// SessionCost() is the accumulator; get_session_stats reports cost as NaN.
	te.accumulateAgentSessionCost(projectID, task, runner.SessionCost(), runner.ModelName(), runner.ProviderName())

	sendAgentComplete(task.ExecutionState, totalPromptTokens, totalPredictedTokens)

	te.appStreamMgr.BroadcastTaskUpdated(projectID, task)

	if task.ParentTaskID != "" {
		_ = te.AutoStartNextSibling(projectID, task.ID, task.ParentTaskID)
	}
}

// agentBinaries answers whether the task's sandbox container holds a given binary.
type agentBinaries interface {
	BinaryAvailable(taskID, binary string) bool
}

// errAgentBinaryNotAvailable answers a sandbox container that lacks the agent binary.
var errAgentBinaryNotAvailable = errors.New("agent binary not available in the sandbox container")

// agentStartErrorCode maps start errors to codes.
func agentStartErrorCode(err error) string {
	if errors.Is(err, errAgentBinaryNotAvailable) {
		return "agent_not_available"
	}
	return "agent_start_failed"
}

// binaryProber is the binary availability check the pre-flight runs.
func (te *TaskExecutor) binaryProber() agentBinaries {
	if te.agentBinaries != nil {
		return te.agentBinaries
	}
	if te.sandboxMgr != nil {
		return te.sandboxMgr
	}
	return nil
}

// prepareAgent initializes the agent and verifies its binary in the sandbox. The adapter is the only place
// the binary name exists.
func (te *TaskExecutor) prepareAgent(ctx context.Context, ext *extensions.Extension, taskID, worktreePath, sessionName string, sandboxEnabled bool) (*agent.Prepared, error) {
	prepared, err := agent.PrepareAgent(ctx, agent.RunnerDeps{
		Ext:            ext,
		WorktreePath:   worktreePath,
		SessionName:    sessionName,
		SandboxEnabled: sandboxEnabled,
	})
	if err != nil {
		return nil, err
	}
	if !sandboxEnabled {
		return prepared, nil
	}

	prober := te.binaryProber()
	if prober == nil {
		prepared.Close()
		return nil, fmt.Errorf("agent %q runs in a sandbox container and this server has none", ext.Name)
	}
	if !prober.BinaryAvailable(taskID, prepared.Binary()) {
		prepared.Close()
		return nil, fmt.Errorf("agent %q runs %q, which is not available in the sandbox container: %w",
			ext.Name, prepared.Binary(), errAgentBinaryNotAvailable)
	}
	return prepared, nil
}

// accumulateAgentSessionCost adds this run's cost to the task total, which accumulates across runs.
func (te *TaskExecutor) accumulateAgentSessionCost(projectID string, task *types.Task, finalCost float64, modelName, providerName string) {
	if finalCost > 0 {
		if providerName == "" {
			providerName = "Pi Coding Agent"
		}
		te.store.AccumulateProjectStats(projectID, modelName, providerName, finalCost)
		logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("accumulated session cost=%f for model=%s provider=%s", finalCost, modelName, providerName)
	}
	task.SessionCost += finalCost
	te.storeTask(task, projectID)
}

func (te *TaskExecutor) handleAgentTurnComplete(task *types.Task, projectID, worktreePath string, runner *agent.AgentRunner, stopReason string, agentEnded *bool) {
	if task.AutoCommit {
		// handle commit-and-done.
		commitDone := task.HasMergeConflict && te.merge.CommitAndDonePending(task.ID)
		if task.HasMergeConflict {
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("agent finished resolving conflicts, committing resolution")
			// resolve conflicts and commit.
			commitOK := te.merge.stageResolvedConflicts(task.ID, worktreePath)
			if commitOK {
				commitOK = te.merge.commitMergeConflictResolution(projectID, task.ID, worktreePath)
			}
			if commitOK {
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("conflict resolution committed")
				// restore sync-merge stash.
				unlockStash := te.worktreeMgr.LockProjectStash(projectID)
				if _, err := te.worktreeMgr.RestoreStashForTask(worktreePath, git.StashMessageForSyncMerge(task.ID)); err != nil {
					logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("restoring the sync-merge stash: %v", err)
				}
				unlockStash()
			}
			_ = te.store.SetTaskMergeConflict(task.ID, projectID, false)
			task.ExecutionState = types.ExecStateIdle
			_ = te.store.UpdateTaskExecutionState(task.ID, projectID, "idle")
		}
		commitMsg := te.merge.GenerateCommitMessage(context.Background(), task)
		mergeErr := te.merge.CommitAndMerge(projectID, task.ID, worktreePath, commitMsg, task.AutoMerge || commitDone)
		task, _ = te.store.TaskByID(task.ID)
		if task.HasMergeConflict {
			conflictedFiles := GetConflictedFiles(worktreePath)
			prompt, promptErr := prompts.RenderMergeConflictPrompt(te.mergeConflictData(task, projectID, conflictedFiles))
			if promptErr != nil {
				// The agent is still told about the conflict, just without the files: a run that never
				// hears of the conflict at all is the worse answer.
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Warnf("merge conflict prompt did not render: %v", promptErr)
			}
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("merge conflict, prompting agent to resolve")
			err := runner.Prompt(context.Background(), prompt)
			if err != nil {
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Warnf("failed to send merge conflict prompt: %v", err)
				*agentEnded = true
			}
			return
		}
		// consume the commit-and-done request.
		commitDone = te.merge.takeCommitAndDone(task.ID, MergedDelivered(mergeErr))
		if !MergedDelivered(mergeErr) {
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Warnf("merge failed, moving to review: %v", mergeErr)
			task.ExecutionState = types.ExecStateIdle
			task.Status = types.StatusReview
			task.Output = mergeFailureNote(mergeErr)
			if te.sandboxMgr != nil {
				_ = te.sandboxMgr.Stop(task.ID)
			}
			te.storeTask(task, projectID)
			*agentEnded = true
			return
		}
		if !task.AutoMerge && !commitDone {
			// Nothing asked for this merge (auto_merge=false, no click) - do not mark done
			task.ExecutionState = types.ExecStateIdle
			task.Status = types.StatusReview
			if te.sandboxMgr != nil {
				_ = te.sandboxMgr.Stop(task.ID)
			}
			te.storeTask(task, projectID)
			*agentEnded = true
			return
		}
		task.ExecutionState = types.ExecStateCompleted
		task.Status = types.StatusDone
		if te.sandboxMgr != nil {
			_ = te.sandboxMgr.Stop(task.ID)
		}
		task.Output = fmt.Sprintf("Agent finished (%s)", stopReason)
		te.storeTask(task, projectID)
		*agentEnded = true
		return
	}

	if task.HasMergeConflict {
		res := te.merge.commitConflictResolution(projectID, task.ID, worktreePath, task)
		task = res.task
		if task.HasMergeConflict {
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("merge still conflicted after agent ended")
			task.ExecutionState = types.ExecStateFailed
			task.Status = types.StatusReview
			if te.sandboxMgr != nil {
				_ = te.sandboxMgr.Stop(task.ID)
			}
			task.Output = fmt.Sprintf("Agent finished but merge still conflicted (%s)", stopReason)
		} else if res.finishesTask() {
			task.ExecutionState = types.ExecStateCompleted
			task.Status = types.StatusDone
			if te.sandboxMgr != nil {
				_ = te.sandboxMgr.Stop(task.ID)
			}
			task.Output = fmt.Sprintf("Agent finished (%s)", stopReason)
		} else {
			// No merge, or a failed one: the work is not in the target branch.
			task.ExecutionState = types.ExecStateIdle
			task.Status = types.StatusReview
			if te.sandboxMgr != nil {
				_ = te.sandboxMgr.Stop(task.ID)
			}
			if res.mergeErr != nil {
				task.Output = mergeFailureNote(res.mergeErr)
			} else {
				task.Output = fmt.Sprintf("Agent finished (%s)", stopReason)
			}
		}
		te.storeTask(task, projectID)
		*agentEnded = true
		return
	}

	if stopReason == "error" {
		task.ExecutionState = types.ExecStateFailed
		task.Status = types.StatusReview
		task.Output = fmt.Sprintf("Agent ended with error (stopReason=%s)", stopReason)
		te.storeTask(task, projectID)
		*agentEnded = true
		return
	}

	if stopReason == "aborted" {
		task.ExecutionState = types.ExecStateIdle
		task.Status = types.StatusReview
		task.Output = "Agent was aborted"
		te.storeTask(task, projectID)
		*agentEnded = true
		return
	}

	task.ExecutionState = types.ExecStateIdle
	task.Status = types.StatusReview
	task.Output = fmt.Sprintf("Agent finished (%s)", stopReason)
	te.storeTask(task, projectID)
	// agentEnded stays false: the subprocess keeps its context, so the loop waits for a
	// follow-up, a stop, or the process exiting.
	te.appStreamMgr.BroadcastTaskUpdated(projectID, task)
}

// persistAgentTurnEntries saves agent turns to the database. The sandbox flag goes into ToolCallsJSON so the
// browser can show which side ran the call. The storedRow it returns is the newest assistant row of the
// turn, which the turn's completion frame names; the zero value when the turn wrote none.
func (te *TaskExecutor) persistAgentTurnEntries(projectID, taskID, threadID string, entries []pkgagent.PersistEntry, startTime time.Time, sandbox, collapsed bool) (totalPromptTokens, totalPredictedTokens int, lastAssistant storedRow) {
	if len(entries) == 0 {
		return 0, 0, storedRow{}
	}

	for _, entry := range entries {
		switch entry.Role {
		case "assistant":
			row := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
			te.store.CreateTaskMessage(&types.TaskMessage{
				ID:               row.id,
				TaskID:           taskID,
				ThreadID:         threadID,
				Role:             "assistant",
				Content:          entry.Content,
				ReasoningContent: entry.ReasoningContent,
				ModelName:        entry.ModelName,
				ProviderName:     entry.ProviderName,
				PromptTokens:     entry.PromptTokens,
				PredictedTokens:  entry.PredictedTokens,
				PromptMs:         int(entry.PromptMs),
				PredictedMs:      int(entry.PredictedMs),
				Duration:         time.Since(startTime).Milliseconds(),
				CreatedAt:        row.at,
			})
			te.announceClosingReasoning(projectID, taskID, row, entry.ReasoningContent, collapsed)
			lastAssistant = row
			totalPromptTokens += entry.PromptTokens
			totalPredictedTokens += entry.PredictedTokens

		case "tool_call":
			// add sandbox flag for frontend.
			toolCallsJSON := entry.ToolCallsJSON
			var toolCallData map[string]any

			if toolCallsJSON != "" {
				if err := json.Unmarshal([]byte(toolCallsJSON), &toolCallData); err == nil {
					toolCallData["sandbox"] = sandbox
					if modified, err := json.Marshal(toolCallData); err == nil {
						toolCallsJSON = string(modified)
					}
				}
			}

			te.store.CreateTaskMessage(&types.TaskMessage{
				ID:         uuid.New().String(),
				TaskID:     taskID,
				ThreadID:   threadID,
				Role:       "tool_call",
				Content:    "",
				ToolCalls:  toolCallsJSON,
				ToolResult: entry.ToolResultJSON,
				CreatedAt:  time.Now().UTC(),
			})

			if toolCallData != nil {
				te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeToolCall, Data: toolCallData})
			}
			if entry.ToolResultJSON != "" {
				var resultData map[string]any
				if err := json.Unmarshal([]byte(entry.ToolResultJSON), &resultData); err == nil {
					te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeToolResult, Data: resultData})
				}
			}
		}
	}

	return totalPromptTokens, totalPredictedTokens, lastAssistant
}

// buildContextReplay creates a text transcript of the history as a fallback.
func buildContextReplay(messages []types.TaskMessage) string {
	var sb strings.Builder
	sb.WriteString("<conversation_history>\n")
	sb.WriteString("The following is the conversation history. Continue from where it left off.\n\n")

	for _, msg := range messages {
		switch msg.Role {
		case "advisory":
			sb.WriteString("**Environment note**: ")
			sb.WriteString(msg.Content)
			sb.WriteString("\n\n")

		case "user":
			sb.WriteString("**User**: ")
			sb.WriteString(msg.Content)
			sb.WriteString("\n\n")

		case "assistant":
			if msg.ReasoningContent != "" {
				sb.WriteString("**Assistant (thinking)**: ")
				sb.WriteString(msg.ReasoningContent)
				sb.WriteString("\n\n")
			}
			if msg.Content != "" {
				sb.WriteString("**Assistant**: ")
				sb.WriteString(msg.Content)
				sb.WriteString("\n\n")
			}

		case "tool_call":
			if msg.ToolCalls != "" {
				sb.WriteString("**Tool calls**:\n")
				var toolCalls []struct {
					ID          string         `json:"id"`
					Name        string         `json:"name"`
					DisplayName string         `json:"display_name"`
					Args        map[string]any `json:"args"`
				}
				if err := json.Unmarshal([]byte(msg.ToolCalls), &toolCalls); err == nil {
					for _, tc := range toolCalls {
						name := tc.DisplayName
						if name == "" {
							name = tc.Name
						}
						sb.WriteString(fmt.Sprintf("- %s(%s)\n", name, tc.ID))
						argsStr, _ := json.Marshal(tc.Args)
						sb.WriteString(fmt.Sprintf("  args: %s\n", string(argsStr)))
					}
				}
				sb.WriteString("\n")
			}
			if msg.ToolResult != "" {
				sb.WriteString("**Tool results**:\n")
				var results []struct {
					ID      string `json:"id"`
					Output  string `json:"output"`
					Success bool   `json:"success"`
				}
				if err := json.Unmarshal([]byte(msg.ToolResult), &results); err == nil {
					for _, r := range results {
						sb.WriteString(fmt.Sprintf("- %s: ", r.ID))
						if !r.Success {
							sb.WriteString("[ERROR] ")
						}
						output := r.Output
						if len(output) > 2000 {
							output = output[:2000] + "... (truncated)"
						}
						sb.WriteString(output)
						sb.WriteString("\n")
					}
				}
				sb.WriteString("\n")
			}

		case "summarization":
			sb.WriteString("**[Context was summarized]**\n")
			if msg.Content != "" {
				sb.WriteString(msg.Content)
				sb.WriteString("\n\n")
			}
		}
	}

	sb.WriteString("</conversation_history>")
	return sb.String()
}

// sendAgentStreamEvent forwards an agent event to the client.
func (te *TaskExecutor) sendAgentStreamEvent(projectID, taskID string, event types.StreamEvent) {
	if data, ok := event.Data.(map[string]string); ok && event.Type == types.WSTypeError {
		te.persistAndSendError(taskID, data["message"], data["code"])
		return
	}
	te.appStreamMgr.SendTaskEvent(projectID, taskID, event)
}

// agentReasoningProgressInterval floors how often a collapsed agent turn announces its reasoning size.
const agentReasoningProgressInterval = 250 * time.Millisecond

// agentReasoningFeed is a collapsed agent turn's reasoning stream: the text stays in the process and the
// wire carries how big it is. An uncollapsed feed forwards reasoning frames as it always did.
type agentReasoningFeed struct {
	send      func(event types.StreamEvent)
	collapsed bool
	interval  time.Duration
	chars     int
	announced int
	at        time.Time
}

func newAgentReasoningFeed(send func(event types.StreamEvent), collapsed bool) *agentReasoningFeed {
	return &agentReasoningFeed{send: send, collapsed: collapsed, interval: agentReasoningProgressInterval}
}

// forward writes one agent frame. A collapsed turn's reasoning frame is answered with a count instead,
// at most once per interval.
func (r *agentReasoningFeed) forward(event types.StreamEvent, thinking string) {
	if !r.collapsed || event.Type != types.WSTypeReasoning {
		r.send(event)
		return
	}
	r.chars += len(thinking)
	if r.chars == r.announced || (!r.at.IsZero() && time.Since(r.at) < r.interval) {
		return
	}
	r.announced = r.chars
	r.at = time.Now()
	r.send(types.StreamEvent{Type: types.WSTypeReasoningProgress, Data: map[string]any{"chars": r.chars}})
}

// reset starts the count over for the next turn, whose reasoning the client has not seen any of.
func (r *agentReasoningFeed) reset() {
	r.chars, r.announced, r.at = 0, 0, time.Time{}
}

// batchHasToolCall reports whether the adapter is storing a call alongside these rows.
func batchHasToolCall(entries []pkgagent.PersistEntry) bool {
	for _, e := range entries {
		if e.Role == "tool_call" {
			return true
		}
	}
	return false
}

// held sends the reasoning a collapsed turn kept to itself, for the rows the rules say a reader must see:
// the ones whose reasoning is that row's whole answer.
func (r *agentReasoningFeed) held(entries []pkgagent.PersistEntry) {
	if !r.collapsed {
		return
	}
	hasToolCall := batchHasToolCall(entries)
	for _, e := range entries {
		if e.Role != "assistant" || types.ShouldHideReasoning(e.ReasoningContent, e.Content, hasToolCall) {
			continue
		}
		r.send(types.StreamEvent{Type: types.WSTypeReasoning, Data: map[string]string{"text": e.ReasoningContent}})
	}
}

// toStreamEvent converts a generic agent event to a Kanban StreamEvent for WebSocket broadcasting.
func toStreamEvent(event pkgagent.Event, sandbox bool) types.StreamEvent {
	switch event.Type {
	case pkgagent.EventTypeToken:
		return types.StreamEvent{Type: types.WSTypeToken, Data: map[string]string{"text": event.Text}}

	case pkgagent.EventTypeReasoning:
		return types.StreamEvent{Type: types.WSTypeReasoning, Data: map[string]string{"text": event.Thinking}}

	case pkgagent.EventTypeToolCall:
		return types.StreamEvent{Type: types.WSTypeToolCall, Data: map[string]any{
			"tool_id":           event.ToolCall.ID,
			"tool_name":         event.ToolCall.Name,
			"tool_display_name": event.ToolCall.DisplayName,
			"args":              event.ToolCall.Args,
			"raw_args":          event.ToolCall.RawArgs,
			"sandbox":           sandbox,
		}}

	case pkgagent.EventTypeToolResult:
		return types.StreamEvent{Type: types.WSTypeToolResult, Data: map[string]any{
			"tool_id": event.ToolResult.ID,
			"success": event.ToolResult.Success,
			"output":  event.ToolResult.Output,
			"sandbox": sandbox,
		}}

	case pkgagent.EventTypeStatus:
		state := "running"
		activity := "Agent running"
		if event.Status.State != "" {
			state = event.Status.State
		}
		if event.Status.Activity != "" {
			activity = event.Status.Activity
		}
		return types.TurnStatusEvent(state, activity)

	case pkgagent.EventTypeError:
		msg := ""
		code := "agent_error"
		if event.RawData != nil {
			if m, ok := event.RawData["message"].(string); ok {
				msg = m
			}
			if c, ok := event.RawData["code"].(string); ok {
				code = c
			}
		}
		return types.StreamEvent{Type: types.WSTypeError, Data: map[string]string{"message": msg, "code": code}}

	default:
		// An unknown event passes through as a status.
		return types.TurnStatusEvent("running", fmt.Sprintf("Agent: %s", event.Type))
	}
}

// validateAgentStart waits for the agent's first status. It reports false when the agent does not report one
// within the timeout.
func (te *TaskExecutor) validateAgentStart(ctx context.Context, runner *agent.AgentRunner, task *types.Task, projectID string, sandboxEnabled bool) bool {
	// An agent that reports no status within this timeout is a failed start.
	startupCtx, startupCancel := context.WithTimeout(ctx, 30*time.Second)
	defer startupCancel()

	startupValidated := false
	startupReasoning := newAgentReasoningFeed(func(event types.StreamEvent) {
		te.sendAgentStreamEvent(projectID, task.ID, event)
	}, te.configStore.CollapseReasoning())
	for !startupValidated {
		select {
		case event, ok := <-runner.EventChan():
			if !ok {
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("event channel closed during startup")
				runner.Close()
				te.failTask(task, projectID, "Agent process exited unexpectedly", "agent_process_exited")
				return false
			}
			logging.For(logging.Agent).With(logging.TaskID, task.ID).Infof("startup event: %s", event.Type)
			if streamEvent := toStreamEvent(event, sandboxEnabled); streamEvent.Type != "" {
				startupReasoning.forward(streamEvent, event.Thinking)
			}
			switch event.Type {
			case pkgagent.EventTypeStatus:
				if event.Status.State == "running" {
					startupValidated = true
				}
			case pkgagent.EventTypePersist:
				// agent_end produced persist entries, so the start is validated
				startupValidated = true
			case pkgagent.EventTypeError:
				te.failTask(task, projectID, fmt.Sprintf("Agent error: %v", event.RawData), "agent_error")
				return false
			}
		case <-startupCtx.Done():
			if startupCtx.Err() == context.DeadlineExceeded {
				logging.For(logging.Agent).With(logging.TaskID, task.ID).Errorf("startup timeout (no status within 30s)")
				runner.Close()
				te.failTask(task, projectID, "Agent failed to start (timeout)", "agent_startup_timeout")
			} else {
				// The person stopped the task during agent startup
				te.handleCancelledTask(task.ID, projectID)
				return false
			}
		}
	}
	return true
}
