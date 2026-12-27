package exec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"mike/backend/git"
	"mike/backend/llama"
	"mike/backend/prompts"
	"mike/backend/sandbox"
	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/bridge"
	"mike/pkg/logging"
)

// sandboxRecreate describes a mid-turn rebuild of a running task's container.
type sandboxRecreate struct {
	reason string // reason for rebuild (e.g. "mode change")
	// connErrCode is the error code reported if the new bridge does not answer.
	connErrCode string
	opts        sandbox.SandboxOpts
	// underLock applies state changes in the same write as the new callbacks.
	underLock func(*sandboxState)
}

// recreateTaskSandbox rebuilds the task container and updates the sandbox tool callbacks.
// Failures are reported to the user and end the turn. Changed assigned ports are persisted.
func (te *TaskExecutor) recreateTaskSandbox(setup *taskExecSetup, state *executionState, r sandboxRecreate) error {
	lg := logging.For(logging.Sandbox).With(logging.TaskID, setup.task.ID)

	if err := te.sandboxMgr.Stop(setup.task.ID); err != nil {
		lg.Infof("%s: failed to stop old sandbox: %v", r.reason, err)
	}

	assignedPorts, createErr := te.sandboxMgr.Create(setup.task.ID, setup.worktreePath, setup.project, r.opts)
	if createErr != nil {
		lg.Infof("%s: failed to recreate sandbox: %v", r.reason, createErr)
		te.failSandboxRecreate(setup,
			fmt.Sprintf("Failed to recreate sandbox for %s: %v", r.reason, createErr),
			fmt.Sprintf("Sandbox recreation failed: %v", createErr),
			"sandbox_recreate_failed")
		return createErr
	}

	newAgentClient, clientErr := te.sandboxMgr.Client(setup.task.ID)
	if clientErr != nil {
		lg.Infof("%s: failed to connect to new sandbox bridge: %v", r.reason, clientErr)
		te.failSandboxRecreate(setup,
			fmt.Sprintf("Failed to connect to sandbox bridge after %s: %v", r.reason, clientErr),
			fmt.Sprintf("Agent connection failed after %s: %v", r.reason, clientErr),
			r.connErrCode)
		return clientErr
	}

	// Callbacks and the caller's change go in one write: new callbacks beside a stale operating mode
	// would mean writing through a container mounted for the old mode.
	state.setSandbox(func(sb *sandboxState) {
		sb.exec, sb.execStream, sb.read, sb.write, sb.edit = makeSandboxCallbacks(setup.task.ID, newAgentClient)
		if r.underLock != nil {
			r.underLock(sb)
		}
	})

	te.recordAssignedPorts(setup, assignedPorts)
	return nil
}

// failSandboxRecreate puts a task in review after a failed container rebuild.
// The worktree is preserved so the configuration can be fixed and the task resumed.
func (te *TaskExecutor) failSandboxRecreate(setup *taskExecSetup, output, userMessage, code string) {
	te.fail(setup.task, setup.projectID, output, userMessage, code)
}

// storeTask writes an executor copy without overwriting newer title or branch fields.
func (te *TaskExecutor) storeTask(task *types.Task, projectID string) error {
	return te.storeTaskWith(task, projectID, false, true)
}

// storeTaskBranch writes intentional branch changes.
func (te *TaskExecutor) storeTaskBranch(task *types.Task, projectID string) error {
	return te.storeTaskWith(task, projectID, false, false)
}

// storeTaskClaiming is storeTask for the caller that owns the run; may set the execution state.
func (te *TaskExecutor) storeTaskClaiming(task *types.Task, projectID string) error {
	return te.storeTaskWith(task, projectID, true, true)
}

func (te *TaskExecutor) storeTaskBranchClaiming(task *types.Task, projectID string) error {
	return te.storeTaskWith(task, projectID, true, false)
}

func (te *TaskExecutor) storeTaskWith(task *types.Task, projectID string, claim, preserveBranch bool) error {
	if cur, err := te.store.Task(projectID, task.ID); err == nil {
		task.Title = cur.Title
		task.TitleLLM = cur.TitleLLM
		task.TitleGenerating = cur.TitleGenerating
	}
	if preserveBranch {
		if claim {
			return te.store.UpdateTaskClaimingExecutionPreservingBranch(task)
		}
		return te.store.UpdateTaskPreservingBranch(task)
	}
	if claim {
		return te.store.UpdateTaskClaimingExecution(task)
	}
	return te.store.UpdateTask(task)
}

// persistTask is storeTask for the executor's task copy.
func (te *TaskExecutor) persistTask(setup *taskExecSetup) {
	setup.syncCost()
	te.storeTask(setup.task, setup.projectID)
}

// recordAssignedPorts writes the task's assigned_ports column and broadcasts the row. A full-row write
// here would undo a status change that landed while the container was being created.
func (te *TaskExecutor) recordAssignedPorts(setup *taskExecSetup, ports []types.AssignedPort) {
	if len(ports) == 0 {
		return
	}
	setup.task.AssignedPorts = ports
	if err := te.store.SetTaskAssignedPorts(setup.task.ID, setup.projectID, ports); err != nil {
		logging.For(logging.Sandbox).With(logging.TaskID, setup.task.ID).Warnf("failed to store port assignment: %v", err)
		return
	}
	te.appStreamMgr.BroadcastTaskUpdated(setup.projectID, setup.task)
}

// persistTaskClaiming is persistTask for when the loop starts or resumes a run.
func (te *TaskExecutor) persistTaskClaiming(setup *taskExecSetup) {
	setup.syncCost()
	te.storeTaskClaiming(setup.task, setup.projectID)
}

// markTaskRunning says the row is running and tells the board, for the moment just before the loop talks
// to a provider: a stale idle row makes the browser hold the tokens it is about to receive.
func (te *TaskExecutor) markTaskRunning(setup *taskExecSetup) {
	setup.task.Status = types.StatusInProgress
	setup.task.ExecutionState = types.ExecStateRunning
	te.persistTaskClaiming(setup)
	te.appStreamMgr.BroadcastTaskUpdated(setup.projectID, setup.task)
}

// finishIdleTask applies the transition of a turn that ended with nothing left to run: the running-task
// slot goes back, so an idle task stops blocking other tasks, and the row goes to Review/idle for every
// viewer. It is the mirror of handleCancelledTask, which applies the transition of a run someone stopped.
func (te *TaskExecutor) finishIdleTask(setup *taskExecSetup) {
	te.releaseTaskSlot(setup)
	setup.task.Status = types.StatusReview
	setup.task.ExecutionState = types.ExecStateIdle
	te.persistTask(setup)
	te.appStreamMgr.BroadcastTaskUpdated(setup.projectID, setup.task)
	// The turn that just ended is the safe point a branch name was waiting for. The run's copy takes the new
	// name too, or its next whole-row write would put the old one back.
	if renamed, ok := te.merge.tryApplyBranchName(setup.projectID, setup.task.ID); ok {
		setup.task.Branch = renamed
	}
}

// startGateQueuePoller reports queue position and wait estimate once a second.
// The returned onEnqueued callback must be passed to gate.Acquire. The poller goroutine it starts ends when
// the caller closes done, or when ctx ends first — an unclosed done outlives the call it was reporting.
func (te *TaskExecutor) startGateQueuePoller(gate *ConcurrencyGate, providerURL, projectID, taskID string, ctx context.Context) (onEnqueued func(*queueEntry), done chan struct{}) {
	entries := make(chan *queueEntry, 1)
	done = make(chan struct{})
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		var entry *queueEntry
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case e := <-entries:
				entry = e
				continue
			case <-tick.C:
			}
			pos := gate.Position(providerURL, entry)
			est := gate.EstimateWait(providerURL, entry)
			te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeQueue, Data: map[string]any{
				"position":               pos,
				"estimated_wait_seconds": est,
			}})
		}
	}()
	return func(e *queueEntry) {
		select {
		case entries <- e:
		default:
		}
	}, done
}

// The output an in-flight row is stopped with. A person's stop and a server fault are different facts about
// the same transition, and the row is where that distinction survives: the task is the same paused,
// resumable row either way, and `output` is what says who stopped it.
const (
	pausedByUserOutput = "Paused by user"
	crashedOutput      = "Stopped by an internal error"
)

// applyStopTransition transitions an in-flight task row out of its running state.
func applyStopTransition(task *types.Task, output string) bool {
	if !task.ExecutionState.InFlight() {
		return false
	}
	switch task.Status {
	case types.StatusInProgress:
		task.ExecutionState = types.ExecStatePaused
		task.Output = output
	case types.StatusDone:
		task.ExecutionState = types.ExecStateCompleted
	default:
		task.ExecutionState = types.ExecStateIdle
	}
	task.UpdatedAt = time.Now().UTC()
	return true
}

// executorExitGrace is the timeout for waiting for an executor to finish writing.
const executorExitGrace = 3 * time.Second

func (te *TaskExecutor) cancelExistingExecutorExcept(taskID string, keep *executionState) *executionState {
	te.taskMu.Lock()
	defer te.taskMu.Unlock()
	state, exists := te.tasks[taskID]
	if !exists || state == keep {
		return nil
	}
	if state.agentRunner != nil && !state.runnerClosed {
		state.agentRunner.Close()
		state.runnerClosed = true
	}
	if state.cancel != nil {
		state.cancel()
	}
	return state
}

// waitForExecutionExit joins cancelled work. Preparation must finish before handoff so stop
// transitions follow all writes.
func (te *TaskExecutor) waitForExecutionExit(taskID string, state *executionState) {
	if state == nil {
		return
	}
	te.taskMu.Lock()
	preparing := state.preparing
	te.taskMu.Unlock()
	if preparing && state.preparationDone != nil {
		waitForPreparationExit(taskID, state, executorExitGrace)
	}
	waitForExecutorExit(taskID, state, executorExitGrace)
}

func waitForPreparationExit(taskID string, state *executionState, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-state.preparationDone:
	case <-timer.C:
		logging.For(logging.Exec).With(logging.TaskID, taskID).Infof("preparation still running after %s; waiting for cancellation", timeout)
		<-state.preparationDone
	}
}

// waitForExecutorExit blocks until the executor finishes writing or the timeout expires.
func waitForExecutorExit(taskID string, state *executionState, timeout time.Duration) {
	if state == nil || state.finished == nil {
		return
	}
	select {
	case <-state.finished:
	case <-time.After(timeout):
		logging.For(logging.Exec).With(logging.TaskID, taskID).Infof("executor still writing after %s; applying the transition anyway", timeout)
	}
}

// sendStopStatusEvent broadcasts a WS status event when the executor exits.
func (te *TaskExecutor) sendStopStatusEvent(projectID, taskID string, state types.ExecutionState) {
	activity := "Task stopped"
	if state == types.ExecStatePaused {
		activity = "Task paused by user"
	}
	// The WebSocket frame carries a plain string; the conversion is written out so the
	// boundary between the typed state and the wire form stays visible.
	te.appStreamMgr.SendTaskEvent(projectID, taskID, types.TurnStatusEvent(string(state), activity))
}

// storeStopTransition persists without broadcasting; taskMu makes the write atomic with a new run's claim.
func (te *TaskExecutor) storeStopTransition(task *types.Task) bool {
	// Only the paused transition carries user-visible output text; idle and
	// completed keep the row's previous output.
	var output *string
	if task.ExecutionState == types.ExecStatePaused {
		o := task.Output
		output = &o
	}
	changed, err := te.store.TransitionInFlightTask(task.ID, task.ProjectID, task.ExecutionState, output)
	if err != nil {
		logging.For(logging.Exec).With(logging.TaskID, task.ID).Warnf("in-flight transition failed: %v", err)
		return false
	}
	return changed
}

// stopRunIdentity identifies the ending run; its zero value means no live run.
type stopRunIdentity struct {
	ctx context.Context
}

// transitionStoppedTask stops a row only if no newer run owns it. taskMu makes the ownership check and
// store transition atomic; a zero run identity yields to any registered run.
func (te *TaskExecutor) transitionStoppedTask(run stopRunIdentity, taskID, output string, notify bool) (bool, error) {
	te.taskMu.Lock()
	if state, ok := te.tasks[taskID]; ok && (run.ctx == nil || state.ctx != run.ctx) {
		te.taskMu.Unlock()
		return false, nil
	}
	fresh, err := te.store.TaskByID(taskID)
	if err != nil {
		te.taskMu.Unlock()
		return false, err
	}
	changed := false
	if applyStopTransition(fresh, output) {
		changed = te.storeStopTransition(fresh)
	}
	te.taskMu.Unlock()

	if changed {
		te.appStreamMgr.BroadcastTaskUpdated(fresh.ProjectID, fresh)
	}
	if notify {
		te.sendStopStatusEvent(fresh.ProjectID, taskID, fresh.ExecutionState)
	}
	return changed, nil
}

func (te *TaskExecutor) handleCancelledTask(ctx context.Context, taskID string) {
	_, _ = te.transitionStoppedTask(stopRunIdentity{ctx: ctx}, taskID, pausedByUserOutput, true)
}

// handleCrashedTask leaves the row paused and resumable.
func (te *TaskExecutor) handleCrashedTask(ctx context.Context, taskID string) {
	_, _ = te.transitionStoppedTask(stopRunIdentity{ctx: ctx}, taskID, crashedOutput, true)
}

// modelSwitchResult holds the outputs of applyModelSwitch.
type modelSwitchResult struct {
	client        *llama.LlamaClient
	providerName  string
	contextWindow *int
}

// modelSwitchKind is whose choice a model switch is, which decides what the row keeps and whether the
// new model's context window is looked up.
type modelSwitchKind int

const (
	// switchFromMessage names the pair a person's queued message chose: the row keeps it, and the run
	// keeps the window it already has.
	switchFromMessage modelSwitchKind = iota
	// switchWithinRun names the pair the run moved to itself: the row keeps what the person chose, and
	// the window is looked up, because nothing asked for this model by name.
	switchWithinRun
)

// applyModelSwitch creates a new LlamaClient and updates the model configuration.
func (te *TaskExecutor) applyModelSwitch(mc *modelConfig, task *types.Task, projectID, serverURL, modelName string, kind modelSwitchKind, silence *streamSilenceWatcher) modelSwitchResult {
	// A switch to an endpoint the operator's provider file does not list keeps the client the run already has:
	// the pair falls back to what the run holds, so the caller swaps in an identical client. The row and the
	// start refuse such a pair too; this is what makes the dial unreachable from a switch.
	if err := te.configStore.ProviderAllowed(serverURL); err != nil {
		logging.For(logging.Exec).With(logging.TaskID, task.ID).Warnf("declined a switch to %s: %v", serverURL, err)
		serverURL, modelName = mc.get()
	}
	reasoningEffort := task.ReasoningEffort
	if reasoningEffort == "" {
		reasoningEffort = te.configStore.ModelReasoningEffort(modelName)
	}
	apiKey := te.configStore.ProviderAPIKey(serverURL)
	client := te.newLlamaClient(serverURL, modelName, reasoningEffort, apiKey, silence)
	providerName := te.configStore.ProviderIDByURL(serverURL)

	var contextWindow *int
	if kind == switchWithinRun {
		contextWindow = te.configStore.ModelContextWindow(modelName, serverURL)
		if contextWindow == nil {
			if discovered := te.configStore.DiscoverContextWindow(modelName, serverURL); discovered != nil {
				contextWindow = discovered
				te.configStore.SaveModelContextWindow(modelName, serverURL, *discovered)
				logging.For(logging.Exec).Infof("discovered context window for %s: %d", modelName, *discovered)
			}
		}
	}

	mc.set(serverURL, modelName)
	if kind == switchFromMessage {
		task.LlamaServerURL = serverURL
		task.ModelName = modelName
		task.ReasoningEffort = reasoningEffort
		te.storeTask(task, projectID)
	}

	return modelSwitchResult{
		client:        client,
		providerName:  providerName,
		contextWindow: contextWindow,
	}
}

// broadcastDiffIfGitCmd broadcasts a diff if a git command changed the working tree.
func (te *TaskExecutor) broadcastDiffIfGitCmd(projectID, taskID string, task *types.Task) {
	te.taskMu.Lock()
	state := te.tasks[taskID]
	preparing := state != nil && state.preparing
	te.taskMu.Unlock()
	if state != nil && !preparing {
		te.checkAndBroadcastDiff(projectID, taskID, task, state)
	}
}

// checkAndBroadcastDiff computes and broadcasts the task diff if the hash changed.
// This avoids redundant broadcasts from fsnotify.
func (te *TaskExecutor) checkAndBroadcastDiff(projectID, taskID string, task *types.Task, state *executionState) {
	diffResult, err := te.worktreeMgr.Diff(taskID, te.worktreeMgr.TaskDiffBaseline(task), "")
	if err != nil || (diffResult.Diff == "" && len(diffResult.Untracked) == 0) {
		return
	}
	event := stream.BuildDiffStatsEvent(projectID, taskID, diffResult)
	// Skip if hash unchanged — fsnotify already broadcast this state
	if event.DiffHash == state.lastDiffHash {
		return
	}
	state.lastDiffHash = event.DiffHash
	if targetBranch, ok := stream.CheckAlreadyMerged(*task); ok {
		if project, err := te.store.Project(projectID); err == nil && project.Path != "" {
			event.AlreadyMerged = te.worktreeMgr.IsMergedInto(project.Path, task.Branch, targetBranch)
		}
	}
	te.appStreamMgr.BroadcastDiffStats(event)
}

// computeTaskDiffStats computes the current diff stats broadcast payload.
func (te *TaskExecutor) computeTaskDiffStats(projectID, taskID string) *stream.DiffStatsEvent {
	task, err := te.store.TaskByID(taskID)
	if err != nil {
		return nil
	}
	project, err := te.store.Project(projectID)
	if err != nil || project == nil || project.Path == "" {
		return nil
	}
	baseRef := te.worktreeMgr.TaskDiffBaseline(task)
	headRef := ""
	if task.Status == types.StatusDone {
		headRef = task.BranchTip
		if headRef == "" {
			headRef = task.Branch
		}
	}
	diffResult, err := te.worktreeMgr.Diff(taskID, baseRef, headRef)
	if err != nil {
		return nil
	}
	if !diffResult.HasChanges() {
		return nil
	}
	event := stream.BuildDiffStatsEvent(projectID, taskID, diffResult)
	if targetBranch, ok := stream.CheckAlreadyMerged(*task); ok {
		event.AlreadyMerged = te.worktreeMgr.IsMergedInto(project.Path, task.Branch, targetBranch)
	}
	return &event
}

// broadcastParentDiffStats recomputes and broadcasts the parent task's diff stats
// after a subtask merge.
func (te *TaskExecutor) broadcastParentDiffStats(projectID, parentID string) {
	if te.appStreamMgr == nil || parentID == "" {
		return
	}
	if event := te.computeTaskDiffStats(projectID, parentID); event != nil {
		te.appStreamMgr.BroadcastDiffStats(*event)
	}
}

// Advisory kinds. The kind is what the UI titles the note with; it never changes what
// the model receives.
const (
	advisoryDiagnostics   = "diagnostics"
	advisoryMergeConflict = "merge_conflict"
	advisoryAutoAnswer    = "auto_answer"
	// advisoryContextCut reproduces the turns a summarization dropped when the run ran out of context.
	advisoryContextCut = "context_cut"
)

// advisory is a note the model must see and the person never sent, about the workspace or about the run.
// Buffered during tool execution and delivered at the turn boundary, or at a summarization.
type advisory struct {
	kind     string    // advisoryDiagnostics | advisoryMergeConflict | advisoryAutoAnswer | advisoryContextCut — how the UI titles the note
	severity string    // mirrors TaskMessage.Severity: "" (default), "info", "error" — drives emphasis
	text     string    // what the model reads and the UI shows
	at       time.Time // The row is stamped with this instant, or with the current time when it is zero.
}

// queueAdvisory buffers a note for delivery at the turn boundary, and declines one with nothing to say.
func queueAdvisory(lc *loopContext, a advisory) {
	if strings.TrimSpace(a.text) == "" {
		return
	}
	lc.pendingAdvisories = append(lc.pendingAdvisories, a)
}

// flushAdvisories delivers buffered notes, persisting them as advisory rows. Called at a turn
// boundary, and after a summarization has installed its marker.
func (te *TaskExecutor) flushAdvisories(setup *taskExecSetup, lc *loopContext) {
	if len(lc.pendingAdvisories) == 0 {
		return
	}
	for _, a := range lc.pendingAdvisories {
		msgID := uuid.New().String()
		at := a.at
		if at.IsZero() {
			at = time.Now().UTC()
		}
		if err := te.store.CreateTaskMessage(&types.TaskMessage{
			ID: msgID, TaskID: setup.task.ID, ThreadID: setup.task.CurrentThreadID,
			Role: "advisory", Severity: a.severity, Content: a.text, Kind: a.kind, CreatedAt: at,
		}); err != nil {
			logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("advisory not stored (kind=%q): %v", a.kind, err)
		} else {
			te.rowsDurable(setup.projectID, setup.task.ID)
		}
		lc.messages = append(lc.messages, types.ChatMessage{Role: "advisory", Content: a.text})
		te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.StreamEvent{
			Type: types.WSTypeAdvisory,
			Data: map[string]any{
				"id":         msgID,
				"kind":       a.kind,
				"severity":   a.severity,
				"text":       a.text,
				"created_at": frameInstant(at),
			},
		})
	}
	lc.pendingAdvisories = nil
}

func textStopAutoAnswerEligible(task *types.Task, assistantText string) bool {
	return task.Autostarted && task.ParentTaskID != "" && !task.IsPlanMode() && !task.IsExploreMode() && strings.TrimSpace(assistantText) != ""
}

// refreshAutoAnswerProvenance picks up a real send that cleared the stored flag while this run was
// already using its own task copy.
func (te *TaskExecutor) refreshAutoAnswerProvenance(task *types.Task) {
	if !task.Autostarted {
		return
	}
	if fresh, err := te.store.TaskByID(task.ID); err == nil {
		task.Autostarted = fresh.Autostarted
	}
}

// noParentContextCause is what both shapes say when there is no ancestor whose prompt could answer the run.
const noParentContextCause = "this run has no parent context to answer from"

// waitingForReplyOutput is the Output a Review row carries when a run waits there for a person's reply.
// The cause belongs in it: without one the board reports a turn that finished.
func waitingForReplyOutput(cause string) string {
	return "Waiting for your reply — " + cause
}

// answerFailureNote is the row's sentence for an automated answer that did not happen. A run with no
// ancestor has no context to answer from; a run whose endpoint failed has one it could not reach.
func answerFailureNote(err error) string {
	if errors.Is(err, errNoParentContext) {
		return noParentContextCause
	}
	return "the parent's context could not answer: " + err.Error()
}

// textStopWaitCause is the row's sentence for a text-only stop auto-answer never attempted. A plan, an
// exploration and a person-started run each have a person waiting, so only a run started without one and
// with no ancestor needs it.
func textStopWaitCause(task *types.Task, assistantText string) string {
	if task.Autostarted && task.ParentTaskID == "" && !task.IsPlanMode() && !task.IsExploreMode() &&
		strings.TrimSpace(assistantText) != "" {
		return noParentContextCause
	}
	return ""
}

// explainAutostartedWait puts the reason nobody answered on the row a run rests in. The turn settled as a
// finish before the answer was attempted.
func (te *TaskExecutor) explainAutostartedWait(setup *taskExecSetup, cause string) {
	if cause == "" {
		return
	}
	setup.task.Output = waitingForReplyOutput(cause)
	te.persistTask(setup)
	te.appStreamMgr.BroadcastTaskUpdated(setup.projectID, setup.task)
}

// answerTextStop shares the parent-context answer and advisory write between live turns and starts. It
// reports whether the answer landed and, when it did not, the cause for the Review row — empty when the
// person is the answerer by design.
func (te *TaskExecutor) answerTextStop(setup *taskExecSetup, lc *loopContext, assistantText string) (bool, string) {
	te.refreshAutoAnswerProvenance(setup.task)
	if len(setup.userMsgChan) != 0 || setup.ctx.Err() != nil {
		return false, ""
	}
	if !textStopAutoAnswerEligible(setup.task, assistantText) {
		return false, textStopWaitCause(setup.task, assistantText)
	}

	answers, err := te.automatedAnswers(setup.ctx, setup.task, []string{assistantText})
	if err == nil && len(answers) != 1 {
		err = fmt.Errorf("got %d answers for 1 question", len(answers))
	}
	if err != nil {
		logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf("automated answer to a text-only stop failed: %v, leaving the task for the user", err)
		return false, answerFailureNote(err)
	}

	// The answer is what the user would have typed, and the user never typed it: an
	// advisory row is the one representation that says so in both directions.
	queueAdvisory(lc, advisory{kind: advisoryAutoAnswer, text: answers[0]})
	te.flushAdvisories(setup, lc)
	return true, ""
}

// Returns turnNextLLMCall if the answer landed, turnStop if cancelled, and turnWaitIdle with the reason
// nobody answered.
func (te *TaskExecutor) autoAnswerTextStop(setup *taskExecSetup, lc *loopContext, assistantText string) (turnOutcome, string) {
	answered, cause := te.answerTextStop(setup, lc, assistantText)
	if !answered {
		return turnWaitIdle, cause
	}

	// The turn released the running-task slot on its way to idle; reclaim it before
	// claiming the run again.
	if te.reclaimRunning(setup, lc) {
		return turnStop, ""
	}
	te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.TurnStatusEvent("running", "Automated answer from parent context"))
	logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Infof("automated answer to a text-only stop from parent context, continuing")
	return turnNextLLMCall, ""
}

// ReviewContextFor reads the task's thread for the merge-conflict prompt.
func (te *TaskExecutor) ReviewContextFor(task *types.Task) string {
	rows, err := te.store.TaskMessages(task.ID, task.CurrentThreadID)
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, task.ID).Warnf("could not read the thread for the conflict prompt: %v", err)
		return ""
	}
	return reviewSummaries(rows)
}

// prepareMergeConflictTurn prepares the model to resolve a conflict and resets turn state.
// The note is flushed immediately so the model sees it before the next call.
func (te *TaskExecutor) prepareMergeConflictTurn(setup *taskExecSetup, lc *loopContext, conflictedFiles []string) {
	prompt, err := prompts.RenderMergeConflictPrompt(te.mergeConflictData(setup.task, setup.projectID, conflictedFiles))
	if err != nil {
		// No instructions, but still continue: the conflict is in the worktree either way,
		// and the model can read `git status` for itself.
		logging.For(logging.Merge).With(logging.TaskID, setup.task.ID).Warnf("failed to render merge conflict prompt: %v", err)
	} else {
		queueAdvisory(lc, advisory{kind: advisoryMergeConflict, severity: "error", text: prompt})
	}
	lc.detector.reset()
	lc.detector.clearHints()
	te.flushAdvisories(setup, lc)
	te.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.TurnStatusEvent("running", "Resolving merge conflicts"))
	lc.clearToolCalls()
	lc.assistantContent.Reset()
	lc.reasoningContent.Reset()
	lc.finishReason = ""
}

// userMessageToChatMessage converts a UserMessage to a ChatMessage, handling attachments.
func userMessageToChatMessage(um stream.UserMessage) types.ChatMessage {
	if parts, ok := types.ContentParts(um.Content, um.Attachments); ok {
		return types.ChatMessage{Role: "user", ContentParts: parts}
	}
	return types.ChatMessage{Role: "user", Content: um.Content}
}

// proceedInstruction is what the app sends when the run should carry on with no new information:
// auto-summarization sends it after a summary, the loop breaker after a cut. It is a plain user row, so it
// survives a restart.
const proceedInstruction = "Proceed"

// sendProceed writes the instruction as the task's next user message on threadID and shows it. A failed
// write is returned rather than echoed, because the row is what a restarted run reads back.
func (te *TaskExecutor) sendProceed(projectID, taskID, threadID string) error {
	row := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID:        row.id,
		TaskID:    taskID,
		ThreadID:  threadID,
		Role:      "user",
		Content:   proceedInstruction,
		CreatedAt: row.at,
	}); err != nil {
		return err
	}
	te.rowsDurable(projectID, taskID)
	data := map[string]any{"id": row.id, "role": "user", "content": proceedInstruction, "created_at": frameInstant(row.at)}
	if threadID != "" {
		data["thread_id"] = threadID
	}
	te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeUserMessage, Data: data})
	return nil
}

// handleLoopDetected counts a detected loop, returns true when the consecutive maximum is
// reached and the task should terminate, otherwise injects a hint and notifies the frontend.
// A non-empty target is named in the hint (tool loops).
// Explore mode suppresses hints entirely; plan mode does too - reading files and making
// statements is normal planning behaviour. A valid turn resets the streak (recordTurn).
func handleLoopDetected(te *TaskExecutor, task *types.Task, projectID, taskID string, detector *loopDetector, loopType LoopType, target string, messages *[]types.ChatMessage, exploreMode bool) bool {
	// In exploration/plan mode, suppress all loop hints — let the LLM freely explore / plan
	if exploreMode || task.IsPlanMode() {
		detector.reset()
		return false // continue without intervention
	}

	detector.loopStreak++
	if detector.loopStreak >= maxLoopHints {
		task.ExecutionState = types.ExecStateFailed
		task.Status = types.StatusReview
		task.Output = "Model stuck in loop (max hints exhausted)"
		te.storeTask(task, projectID)
		te.appStreamMgr.BroadcastTaskUpdated(projectID, task)
		te.sendAndPersistError(taskID, "Model stuck in loop (max hints exhausted)", "loop_detected")
		return true // terminate
	}

	hint := buildHint(loopType, target)
	logging.For(logging.Exec).With(logging.TaskID, taskID).Infof("detected loop type=%d (streak %d/%d), target=%s", loopType, detector.loopStreak, maxLoopHints, target)
	hintIdx := len(*messages)
	*messages = append(*messages, types.ChatMessage{Role: "user", Content: hint})
	detector.recordHintIndex(hintIdx)

	hintMsgID := uuid.New().String()
	hintAt := time.Now().UTC()
	te.store.CreateTaskMessage(&types.TaskMessage{
		ID: hintMsgID, TaskID: taskID, ThreadID: task.CurrentThreadID, Role: "user",
		Content: hint, IsLoopHint: true, CreatedAt: hintAt,
	})
	// Preserve loopStreak across hint cycles so consecutive loops accumulate.
	// A valid turn (via recordTurn) resets it to 0.
	streak := detector.loopStreak
	detector.reset()
	detector.loopStreak = streak
	// Broadcast hint with its DB message ID so the client can dedupe on history
	// reload. Loop hints are user-role messages; send the role explicitly.
	te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeHint, Data: map[string]any{
		"id":         hintMsgID,
		"role":       "user",
		"content":    hint,
		"created_at": frameInstant(hintAt),
	}})
	te.appStreamMgr.SendTaskEvent(projectID, taskID, types.TurnStatusEvent("running", "Loop detected, steering agent"))
	return false // continue
}

// sandboxCreateOpts returns the sandbox configuration for a task container.
//
// The submodule set is read from the worktree rather than passed in, so a rebuilt container carries the pins
// the first create had; a caller that gets an error keeps the running container, because a rebuild that could
// not read the set would carry none.
func (te *TaskExecutor) sandboxCreateOpts(setup *taskExecSetup, image string, readOnly bool) (sandbox.SandboxOpts, error) {
	// The host folders this container may see are the ones the project configured, plus the ones the
	// user approved for the agent this task runs. No other installed extension contributes a folder.
	opts := setup.sandboxOpts
	opts.BaseImage = image
	opts.AgentSandbox = te.agentRegistry.AgentSandboxForURL(setup.providerURL())
	opts.WorktreeReadOnly = readOnly
	submodules, err := git.SubmodulePaths(setup.worktreePath, setup.project.Path)
	if err != nil {
		return opts, err
	}
	opts.Submodules = submodules
	return opts, nil
}

// setupSandbox ensures the sandbox image exists, starts the container, and connects the agent.
func (te *TaskExecutor) setupSandbox(setup *taskExecSetup) (string, *bridge.Client, error) {
	task := setup.task
	projectID := setup.projectID
	worktreePath := setup.worktreePath

	if te.sandboxMgr == nil || !te.sandboxMgr.IsAvailable() {
		return "", nil, fmt.Errorf("gVisor not available")
	}

	// Make the project's sandbox image exist, building it from its Dockerfile or pulling it. This
	// is the one place a task's image is decided; the terminal shares the same build.
	imageToUse, imgErr := te.sandboxMgr.EnsureImageForProject(setup.project, func(status types.SandboxImageStatus) {
		switch status.Phase {
		case types.SandboxImagePhaseBuilding, types.SandboxImagePhasePulling:
			if status.Line != "" {
				te.appStreamMgr.SendTaskEvent(projectID, task.ID, types.StreamEvent{
					Type: types.WSTypeBuildProgress, Data: map[string]string{"line": status.Line}})
				return
			}
			activity := "Pulling " + status.Image
			if status.Phase == types.SandboxImagePhaseBuilding {
				activity = "Building sandbox image from Dockerfile"
			}
			// The phase doubles as the task state, which is what the card badge shows.
			te.appStreamMgr.SendTaskEvent(projectID, task.ID, types.TurnStatusEvent(status.Phase, activity))
		}
	})
	if imgErr != nil {
		return "", nil, fmt.Errorf("failed to prepare sandbox image: %w", imgErr)
	}

	// Reuse existing container (lazy-start). Create only if none exists or if stopped/crashed.
	var assignedPorts []types.AssignedPort
	if !te.sandboxMgr.ContainerIsRunning(task.ID) {
		// The worktree is given its submodules before the container is built around it, because the mounts
		// that pin each submodule's git pointer are decided once, at create.
		if err := te.prepareSubmodules(setup); err != nil {
			return "", nil, err
		}
		submodules, err := git.PopulateSubmodules(setup.ctx, worktreePath, setup.project.Path, git.PopulateOpts{
			AllowStoreFetch: allowStoreFetch(setup.project),
			Fetch:           te.submoduleFetch,
		})
		if err != nil {
			return "", nil, fmt.Errorf("failed to prepare submodules: %w", err)
		}
		if len(submodules) > 0 {
			logging.For(logging.Sandbox).With(logging.TaskID, task.ID).Infof("gave the task worktree %d submodule(s): %s", len(submodules), strings.Join(submodules, ", "))
		}
		opts, optsErr := te.sandboxCreateOpts(setup, imageToUse, task.IsPlanMode())
		if optsErr != nil {
			return "", nil, fmt.Errorf("failed to read the task's submodules: %w", optsErr)
		}
		var createErr error
		assignedPorts, createErr = te.sandboxMgr.Create(task.ID, worktreePath, setup.project, opts)
		if createErr != nil {
			return "", nil, fmt.Errorf("failed to create sandbox: %w", createErr)
		}
		logging.For(logging.Sandbox).With(logging.TaskID, task.ID).Infof("sandbox created with image %s", imageToUse)
		te.recordAssignedPorts(setup, assignedPorts)
		te.appStreamMgr.SendTaskEvent(projectID, task.ID, types.TurnStatusEvent("running", "Sandbox container started"))
	} else {
		logging.For(logging.Sandbox).With(logging.TaskID, task.ID).Infof("reusing existing sandbox container")
	}

	// Get agent client for tool calls (required — sandbox creation ensures agent is running)
	agentClient, err := te.sandboxMgr.Client(task.ID)
	if err != nil {
		return "", nil, fmt.Errorf("failed to connect to sandbox bridge: %w", err)
	}

	return imageToUse, agentClient, nil
}
