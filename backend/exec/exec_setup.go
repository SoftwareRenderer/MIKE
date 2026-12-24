package exec

import (
	"context"
	"fmt"
	"sync"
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

// releasePrepared gives back a task prepared for execution that will never run: the context is
// cancelled, the executor entry goes, and the exit channel closes. Cancelling alone leaves the row
// reading as running, because an entry is what a run is, and leaves anyone already waiting on finished
// to sleep the whole exit grace for a write that will never arrive.
func (te *TaskExecutor) releasePrepared(setup *taskExecSetup) {
	if setup == nil {
		return
	}
	setup.cancel()
	te.taskMu.Lock()
	if state, ok := te.tasks[setup.task.ID]; ok && state.ctx == setup.ctx {
		delete(te.tasks, setup.task.ID)
	}
	te.taskMu.Unlock()
	setup.finish()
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
	// ctx and cancel are the run's pair, shared with the executionState of the same ID: ctx bounds every
	// wait the loop takes, and cancel is what StopTask, a takeover and releasePrepared end the run with.
	ctx                     context.Context
	cancel                  context.CancelFunc
	userMsgChan             chan stream.UserMessage
	msgWake                 chan struct{}          // hints that userMsgChan grew; see executionState.msgWake
	summarizeCh             chan *summarizeRequest // channel for manual summarization requests
	initialSummarizeRequest *summarizeRequest      // request carried into a run started by the idle DB path
	initialContent          string                 // user message content for lazy-start (empty for normal start)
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

// prepareClaimedExecution sets up the shared infrastructure for one task execution — worktree creation,
// branch watching, sandbox configuration — and claims the row as running. StartTask and handleLazyStart
// both use it. It returns nil when the task is already actively running, which the caller checks as
// execSetup == nil.
func (te *TaskExecutor) prepareClaimedExecution(projectID, taskID, overrideServerURL, overrideModelName string) (*taskExecSetup, error) {
	return te.prepareTaskExecution(projectID, taskID, overrideServerURL, overrideModelName, true)
}

// Lazy child starts use the same parent config inheritance as StartSubtask().
func (te *TaskExecutor) prepareLazyClaimedExecution(projectID, taskID, overrideServerURL, overrideModelName string) (*taskExecSetup, error) {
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
	return te.prepareClaimedExecution(projectID, taskID, overrideServerURL, overrideModelName)
}

// prepareUnclaimedExecution is the same setup for a run that has no status to move: the caller leaves the
// row as the board last saw it.
func (te *TaskExecutor) prepareUnclaimedExecution(projectID, taskID string) (*taskExecSetup, error) {
	return te.prepareTaskExecution(projectID, taskID, "", "", false)
}

// prepareTaskExecution is the shared setup. claim moves the row to in_progress/running and takes it from any
// earlier executor of this task; only the two entry points above choose it, so no caller picks it
// positionally.
func (te *TaskExecutor) prepareTaskExecution(projectID, taskID, overrideServerURL, overrideModelName string, claim bool) (*taskExecSetup, error) {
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
		_, activelyRunning := te.tasks[taskID]
		te.taskMu.Unlock()
		if activelyRunning {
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

	task.Branch = branch
	// BaseRef is the merge target and the diff baseline, so it is set on first start and kept after:
	// CreateWorktree returns the same value either way.
	if task.BaseRef == "" {
		task.BaseRef = baseRef
	}
	te.pinBaselineAndWatch(projectID, task)

	if task.CurrentThreadID != "" {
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
	waitForExecutorExit(taskID, te.cancelExistingExecutor(taskID), executorExitGrace)

	// Claim and register the run under taskMu so an older stop cannot win the transition.
	te.taskMu.Lock()
	if claim {
		// A user-initiated start always clears the flag, so the supervisor will not resume a task the
		// user restarted.
		task.MemorySupervisorPaused = false
		_ = te.store.SetMemorySupervisorPaused(taskID, false)
		task.ExecutionState = types.ExecStateRunning
		task.Status = types.StatusInProgress
		if err := te.storeTaskClaiming(task, projectID); err != nil {
			te.taskMu.Unlock()
			return nil, err
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	userMsgChan := make(chan stream.UserMessage, 16)
	msgWake := make(chan struct{}, 1)
	summarizeCh := make(chan *summarizeRequest, 16)

	project, err := te.store.Project(projectID)
	if err != nil {
		cancel()
		delete(te.tasks, taskID)
		te.taskMu.Unlock()
		return nil, fmt.Errorf("get project for sandbox check: %w", err)
	}

	// An agent provider cannot reach its service through network isolation. Keep the worktree and the
	// branch — the task is being prepared for work, not deleted — so the person can enable the network
	// and restart.
	if project.SandboxNetworkIsolation && te.configStore.IsAgentProvider(serverURL) {
		cancel()
		delete(te.tasks, taskID)
		task.ExecutionState = types.ExecStateIdle
		task.Status = types.StatusBacklog
		task.UpdatedAt = time.Now().UTC()
		_ = te.storeTask(task, projectID)
		te.taskMu.Unlock()
		return nil, errAgentNeedsNetwork
	}

	execType := "llm"
	if te.configStore.IsAgentProvider(serverURL) {
		execType = "agent"
	}
	doneCh := make(chan struct{})
	finishedCh := make(chan struct{})
	// One closure beside the channel, handed to every owner of it: the loop that ran and a caller that
	// gives the preparation back both end the wait, and neither may close it twice.
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finishedCh) }) }
	te.tasks[taskID] = &executionState{ctx: ctx, cancel: cancel, userMsgChan: userMsgChan, msgWake: msgWake, summarizeCh: summarizeCh, projectName: project.Name, sandboxEnabled: project.SandboxEnabled, executorType: execType, done: doneCh, finished: finishedCh}
	te.taskMu.Unlock()

	setup := &taskExecSetup{
		task:           task,
		project:        project,
		projectID:      projectID,
		worktreePath:   worktreePath,
		serverURL:      serverURL,
		modelName:      modelName,
		ctx:            ctx,
		cancel:         cancel,
		userMsgChan:    userMsgChan,
		msgWake:        msgWake,
		summarizeCh:    summarizeCh,
		sandboxEnabled: project.SandboxEnabled,
		sandboxOpts:    sandbox.ProjectOpts(project),
		done:           doneCh,
		finished:       finishedCh,
		finish:         finish,
	}
	if te.summarize != nil {
		setup.initialSummarizeRequest = te.summarize.takeManualRequest(taskID)
	}
	return setup, nil
}
