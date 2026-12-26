package exec

import (
	"context"
	"fmt"
	"time"

	"mike/backend/errs"
	"mike/backend/sandbox"
	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/logging"
)

// taskBranchAndWorktree settles the branch a task runs on and makes its worktree. A child branches from
// its parent, which also gives the parent a branch and a worktree when it has none, so the parent's is
// part of what starting a child can fail on. It reports the branch git made, which is the name the row has
// to hold.
func (te *TaskExecutor) taskBranchAndWorktree(projectID string, task *types.Task, branchName string) (worktreePath, baseRef, branch string, err error) {
	// One home for the note: the parent's worktree can be what git refused, and the row that waits on it
	// is the one passed in.
	defer func() { te.noteWorktreeRefusal(task.ID, err) }()
	sourceBranch, err := te.merge.branchChildFrom(projectID, task)
	if err != nil {
		return "", "", "", err
	}
	worktreePath, baseRef, branch, err = te.worktreeMgr.CreateTaskWorktree(projectID, task.ID, branchName, sourceBranch)
	if err != nil {
		return "", "", "", fmt.Errorf("create worktree: %w", err)
	}
	return worktreePath, baseRef, branch, nil
}

// releaseExecution cancels a refused preparation and removes only its own map entry.
// Its exit channels close once.
func (te *TaskExecutor) releaseExecution(taskID string, state *executionState) {
	if state == nil {
		return
	}
	if state.cancel != nil {
		state.cancel()
	}
	te.taskMu.Lock()
	if te.tasks[taskID] == state {
		delete(te.tasks, taskID)
	}
	te.taskMu.Unlock()
	state.closePreparation()
	state.closeDone()
	state.closeFinished()
}

// releasePrepared cancels a refused setup and closes its exit channels. Cancellation alone leaves
// the row running and waiters blocked.
func (te *TaskExecutor) releasePrepared(setup *taskExecSetup) {
	if setup == nil {
		return
	}
	if setup.state != nil {
		te.releaseExecution(setup.task.ID, setup.state)
		return
	}
	if setup.cancel != nil {
		setup.cancel()
	}
	te.taskMu.Lock()
	if state, ok := te.tasks[setup.task.ID]; ok && state.ctx == setup.ctx {
		delete(te.tasks, setup.task.ID)
	}
	te.taskMu.Unlock()
	if setup.finish != nil {
		setup.finish()
	} else if setup.finished != nil {
		close(setup.finished)
	}
}

func contextExited(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

func newExecutionState(ctx context.Context, cancel context.CancelFunc, preparing bool) *executionState {
	state := &executionState{
		ctx:             ctx,
		cancel:          cancel,
		userMsgChan:     make(chan stream.UserMessage, 16),
		msgWake:         make(chan struct{}, 1),
		summarizeCh:     make(chan *summarizeRequest, 16),
		preparing:       preparing,
		preparationDone: make(chan struct{}),
		done:            make(chan struct{}),
		finished:        make(chan struct{}),
	}
	if !preparing {
		state.closePreparation()
	}
	return state
}

// taskExecSetup holds the shared state prepared for task execution.
type taskExecSetup struct {
	task      *types.Task
	project   *types.Project
	projectID string
	// cost is the run's price ledger, set by newLoopContext(). syncCost() writes this copy from it before a
	// whole-row write.
	cost         *sessionCostLedger
	worktreePath string
	serverURL    string
	modelName    string
	state        *executionState
	// ctx and cancel are the run's pair, shared with the executionState of the same ID: ctx bounds every
	// wait the loop takes, and cancel is what StopTask, a takeover and releasePrepared end the run with.
	ctx                     context.Context
	cancel                  context.CancelFunc
	userMsgChan             chan stream.UserMessage
	msgWake                 chan struct{}          // hints that userMsgChan grew; see executionState.msgWake
	summarizeCh             chan *summarizeRequest // channel for manual summarization requests
	initialSummarizeRequest *summarizeRequest      // request carried into a run started by the idle DB path
	initialContent          string                 // user message content for lazy-start (empty for normal start)
	initialTextStop         string                 // assistant prose to answer before the first LLM call
	initialAskQuestion      *storedQuestion        // persisted question to settle before the first LLM call
	regenerate              bool
	provider                *modelConfig
	sandboxEnabled          bool
	sandboxOpts             sandbox.SandboxOpts
	done                    chan struct{} // closed by executor defer; see executionState.done
	finished                chan struct{} // closed after the executor's last DB write
	finish                  func()        // closes finished once, from whichever owner ends the ownership
	// taskSlotURL is the provider URL whose running-task slot this execution holds ("" = none).
	// LLM providers only; agent providers manage their own concurrency.
	taskSlotURL string
	// memAcquiredMB is the amount held in the MemoryGate by this execution (0 = not held).
	// executeTask releases exactly this amount, so an estimate change mid-run cannot over-release.
	memAcquiredMB int64
}

// projectName gives the project name used for prompt assembly. A nil project answers with the empty
// string, which the unit-test setups rely on; only the sandboxed container cwd uses it.
func (s *taskExecSetup) projectName() string {
	if s.project == nil {
		return ""
	}
	return s.project.Name
}

func (s *taskExecSetup) providerURL() string {
	if s.provider != nil {
		if url, _ := s.provider.get(); url != "" {
			return url
		}
	}
	return s.serverURL
}

// ErrTaskAlreadyRunning means another executor holds this task right now. It classifies as
// errs.ErrConflict, which the transport maps to 409.
var ErrTaskAlreadyRunning = errs.Conflict("task already running")

// errAgentNeedsNetwork names a configuration the person using MIKE can change — enable network for the
// sandboxed project — so it declares a conflict and its sentence reaches the browser.
var errAgentNeedsNetwork = errs.Conflict("agent requires network to be enabled")

// prepareClaimedExecution prepares the worktree and claims the row as running.
// It returns an error if another executor is active.
func (te *TaskExecutor) prepareClaimedExecution(projectID, taskID, overrideServerURL, overrideModelName string) (*taskExecSetup, error) {
	te.cancelPreparingExecution(taskID)
	ctx, cancel := detachedContext(te.detached)
	return te.prepareTaskExecution(ctx, cancel, projectID, taskID, overrideServerURL, overrideModelName, true, nil)
}

// Lazy child starts inherit the parent config without replacing the registered preparation state.
func (te *TaskExecutor) prepareLazyClaimedExecution(projectID, taskID, overrideServerURL, overrideModelName string, state *executionState) (*taskExecSetup, error) {
	task, err := te.store.TaskByID(taskID)
	if err != nil {
		return nil, err
	}
	if task.ParentTaskID != "" {
		parent, err := te.store.TaskByID(task.ParentTaskID)
		if err != nil {
			return nil, fmt.Errorf("get parent: %w", err)
		}
		if err := te.inheritParentModelConfig(projectID, task, parent); err != nil {
			return nil, err
		}
	}
	return te.prepareTaskExecution(state.ctx, state.cancel, projectID, taskID, overrideServerURL, overrideModelName, true, state)
}

// prepareUnclaimedExecution is the same setup for a run that has no status to move: the caller leaves the
// row as the board last saw it.
func (te *TaskExecutor) prepareUnclaimedExecution(projectID, taskID string) (*taskExecSetup, error) {
	te.cancelPreparingExecution(taskID)
	ctx, cancel := detachedContext(te.detached)
	return te.prepareTaskExecution(ctx, cancel, projectID, taskID, "", "", false, nil)
}

// prepareTaskExecution shares setup between normal and lazy starts. claim moves the row to in_progress/running.
// A lazy caller retains cleanup until setup succeeds or launches the run.
func (te *TaskExecutor) prepareTaskExecution(ctx context.Context, cancel context.CancelFunc, projectID, taskID, overrideServerURL, overrideModelName string, claim bool, state *executionState) (setup *taskExecSetup, retErr error) {
	if state != nil {
		ctx = state.ctx
		cancel = state.cancel
	} else if ctx == nil {
		ctx, cancel = detachedContext(te.detached)
	} else if cancel == nil {
		ctx, cancel = context.WithCancel(ctx)
	}
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, err
	}
	defer func() {
		if err := ctx.Err(); err != nil {
			retErr = err
		}
		if retErr == nil {
			return
		}
		if state == nil {
			if setup != nil {
				te.releasePrepared(setup)
			} else {
				cancel()
			}
		}
		setup = nil
	}()

	task, err := te.store.TaskByID(taskID)
	if err != nil {
		return nil, err
	}

	if task.Summarizing {
		te.summarize.dbSummarizeCancel.mu.Lock()
		_, inFlight := te.summarize.dbSummarizeCancel.tasks[taskID]
		te.summarize.dbSummarizeCancel.mu.Unlock()
		if !inFlight {
			task.Summarizing = false
		}
	}

	// A row left as running by a crashed executor or a restarted server is not a live run.
	if task.ExecutionState == types.ExecStateRunning {
		te.taskMu.Lock()
		current, activelyRunning := te.tasks[taskID]
		ownPreparation := state != nil && current == state && state.preparing
		te.taskMu.Unlock()
		if activelyRunning && !ownPreparation {
			return nil, ErrTaskAlreadyRunning
		}
		logging.For(logging.Startup).With(logging.TaskID, taskID).Infof("stale running state detected, resetting")
		task.ExecutionState = types.ExecStateIdle
	}

	serverURL := overrideServerURL
	if serverURL == "" {
		serverURL = task.LlamaServerURL
	}
	if serverURL == "" {
		return nil, fmt.Errorf("llama server URL not configured")
	}
	// A row naming an endpoint the operator's provider file does not list — one written before the file
	// arrived, or a subtask that inherited such a parent — is refused here rather than silently re-pointed at
	// the worker default. Every LLM client sits behind this check: both switch paths run after a start that
	// passed it.
	if err := te.configStore.ProviderAllowed(serverURL); err != nil {
		return nil, err
	}

	modelName := overrideModelName
	if modelName == "" {
		modelName = task.ModelName
	}

	branchName := task.Branch
	if branchName == "" {
		branchName = te.merge.generateBranchName(task)
	}
	worktreePath, baseRef, branch, err := te.taskBranchAndWorktree(projectID, task, branchName)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	task.Branch = branch
	// BaseRef is the merge target and the diff baseline, so it is set on first start and kept after:
	// CreateWorktree returns the same value either way.
	if task.BaseRef == "" {
		task.BaseRef = baseRef
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	te.pinBaselineAndWatch(projectID, task)

	if task.CurrentThreadID != "" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		thread, terr := te.store.Thread(task.CurrentThreadID)
		if terr == nil && thread.GitBranch != "" && thread.GitBranch != branch {
			_ = te.worktreeMgr.GitRunInWorktree(taskID, "checkout", "-B", thread.GitBranch)
			task.Branch = thread.GitBranch
		}
	}

	// Record the model and provider on the row before persisting, so the DB holds them even when the
	// frontend's updateTask call has not arrived — the race during an executor switch.
	if serverURL != "" {
		task.LlamaServerURL = serverURL
	}
	if modelName != "" {
		task.ModelName = modelName
	}
	// Cancel any earlier executor for this task and let it finish writing before claiming the row, so
	// its stale copy cannot land after the "running" this start writes.
	previous := te.cancelExistingExecutorExcept(taskID, state)
	te.waitForExecutionExit(taskID, previous)

	// Claim and register the run under taskMu so an older stop cannot win the transition.
	te.taskMu.Lock()
	clearPrevious := func() {
		if previous == nil {
			return
		}
		if current, ok := te.tasks[taskID]; ok && current == previous {
			delete(te.tasks, taskID)
		}
	}
	if claim {
		if contextExited(ctx) {
			clearPrevious()
			te.taskMu.Unlock()
			return nil, ctx.Err()
		}
		// A user-initiated start always clears the flag, so the supervisor will not resume a task the
		// user restarted.
		task.MemorySupervisorPaused = false
		_ = te.store.SetMemorySupervisorPaused(taskID, false)
		task.ExecutionState = types.ExecStateRunning
		task.Status = types.StatusInProgress
		err := te.storeTaskBranchClaiming(task, projectID)
		if err != nil {
			clearPrevious()
			te.taskMu.Unlock()
			return nil, err
		}
	}

	project, err := te.store.Project(projectID)
	if err != nil {
		clearPrevious()
		te.taskMu.Unlock()
		return nil, fmt.Errorf("get project for sandbox check: %w", err)
	}

	// An agent provider cannot reach its service through network isolation. Keep the worktree and the
	// branch — the task is being prepared for work, not deleted — so the person can enable the network
	// and restart.
	if project.SandboxNetworkIsolation && te.configStore.IsAgentProvider(serverURL) {
		if err := ctx.Err(); err != nil {
			clearPrevious()
			te.taskMu.Unlock()
			return nil, err
		}
		clearPrevious()
		task.ExecutionState = types.ExecStateIdle
		task.Status = types.StatusBacklog
		task.UpdatedAt = time.Now().UTC()
		_ = te.storeTaskBranch(task, projectID)
		te.taskMu.Unlock()
		return nil, errAgentNeedsNetwork
	}

	if state == nil {
		state = newExecutionState(ctx, cancel, false)
	}
	setup = &taskExecSetup{
		state:          state,
		task:           task,
		project:        project,
		projectID:      projectID,
		worktreePath:   worktreePath,
		serverURL:      serverURL,
		modelName:      modelName,
		ctx:            ctx,
		cancel:         cancel,
		userMsgChan:    state.userMsgChan,
		msgWake:        state.msgWake,
		summarizeCh:    state.summarizeCh,
		sandboxEnabled: project.SandboxEnabled,
		sandboxOpts:    sandbox.ProjectOpts(project),
		done:           state.done,
		finished:       state.finished,
		finish:         state.closeFinished,
	}

	if contextExited(ctx) {
		clearPrevious()
		te.taskMu.Unlock()
		return setup, ctx.Err()
	}
	if current, exists := te.tasks[taskID]; exists && current != state && (current.ctx == nil || !contextExited(current.ctx)) {
		te.taskMu.Unlock()
		return setup, ErrTaskAlreadyRunning
	}
	execType := "llm"
	if te.configStore.IsAgentProvider(serverURL) {
		execType = "agent"
	}
	state.projectName = project.Name
	state.sandboxEnabled = project.SandboxEnabled
	state.executorType = execType
	te.tasks[taskID] = state
	te.taskMu.Unlock()
	if !state.preparing {
		state.closePreparation()
	}

	if te.summarize != nil {
		setup.initialSummarizeRequest = te.summarize.takeManualRequest(taskID)
	}
	return setup, nil
}
