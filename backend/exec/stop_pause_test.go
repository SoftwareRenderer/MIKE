package exec

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"mike/backend/store"
	"mike/backend/types"
)

// isPaused matches the paused state: in the In Progress column, not running.
var isPaused = func(st types.Status, es types.ExecutionState) bool { return st == "in_progress" && es == "paused" }

// --- applyStopTransition (pure helper) ---

func TestApplyStopTransition(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		status      types.Status
		execState   types.ExecutionState
		wantChanged bool
		wantExec    types.ExecutionState
		wantStatus  types.Status
	}{
		{"in_progress running -> paused", "in_progress", "running", true, "paused", "in_progress"},
		{"in_progress pulling -> paused", "in_progress", "pulling_image", true, "paused", "in_progress"},
		{"done running -> completed", "done", "running", true, "completed", "done"},
		{"review running -> idle", "review", "running", true, "idle", "review"},
		{"backlog pulling -> idle", "backlog", "pulling_image", true, "idle", "backlog"},
		{"in_progress idle untouched", "in_progress", "idle", false, "idle", "in_progress"},
		{"done completed untouched", "done", "completed", false, "completed", "done"},
		{"in_progress paused untouched (idempotent)", "in_progress", "paused", false, "paused", "in_progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := &types.Task{Status: tc.status, ExecutionState: tc.execState}
			changed := applyStopTransition(task, pausedByUserOutput)
			if changed != tc.wantChanged {
				t.Fatalf("changed = %v, want %v", changed, tc.wantChanged)
			}
			if tc.wantChanged {
				if task.ExecutionState != tc.wantExec || task.Status != tc.wantStatus {
					t.Fatalf("got %s/%s, want %s/%s", task.Status, task.ExecutionState, tc.wantStatus, tc.wantExec)
				}
			}
		})
	}
}

// --- StopTask with no live executor (stale state after restart/crash) ---

func createTaskRow(t *testing.T, s *store.Store, id, projectID string, status types.Status, execState types.ExecutionState) *types.Task {
	t.Helper()
	now := time.Now().UTC()
	task := &types.Task{
		ID:             id,
		ProjectID:      projectID,
		Title:          id,
		Prompt:         "prompt",
		Status:         status,
		ExecutionState: execState,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task
}

// TestRecoverTaskFromPanicSaysTheServerStoppedIt pins what the row says after executeTask's deferred
// recover: the run is over, the reason is a server fault, and the row is not left reading as someone's pause.
func TestRecoverTaskFromPanicSaysTheServerStoppedIt(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, "proj-crashed", "Crashed")
	task := createTaskRow(t, s, "crashed-task", proj.ID, "in_progress", "running")

	te.recoverTaskFromPanic(&taskExecSetup{task: task, projectID: proj.ID}, "runtime error: index out of range [0] with length 0")

	row := waitTaskState(t, s, "crashed-task", isPaused)
	if row.Output != crashedOutput {
		t.Errorf("output = %q, want %q: a server fault must not be recorded as a person's pause", row.Output, crashedOutput)
	}
	msgs, err := s.TaskMessages("crashed-task", row.CurrentThreadID)
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	var sawPanic bool
	for _, m := range msgs {
		if m.Role == "error" && strings.HasPrefix(m.Content, "[panic] ") {
			sawPanic = true
		}
	}
	if !sawPanic {
		t.Errorf("no [panic] error row stored; the fault never reached the transcript")
	}
}

// TestStopTaskWithoutALiveExecutor covers the row a crash or a restart left in flight: stopping it
// must succeed and clear the stale state, while a task that does not exist at all is still an error.
func TestStopTaskWithoutALiveExecutor(t *testing.T) {
	t.Parallel()

	t.Run("a stale running row is stopped", func(t *testing.T) {
		te := newSessionCostTestExecutor(t)
		s := te.store
		proj := createProject(t, s, "proj-stop-stale", "Stop Stale")

		createTaskRow(t, s, "stale-running", proj.ID, "in_progress", "running")

		// No executor in te.tasks for this task.
		if err := te.StopTask("stale-running"); err != nil {
			t.Fatalf("StopTask on stale running task must not error (was 'task not running'): %v", err)
		}
		task := waitTaskState(t, s, "stale-running", isPaused)
		if task.Status != types.StatusInProgress {
			t.Fatalf("status = %s, want in_progress", task.Status)
		}
	})

	t.Run("an unknown task is an error", func(t *testing.T) {
		te := newSessionCostTestExecutor(t)
		if err := te.StopTask("no-such-task"); err == nil {
			t.Fatal("StopTask on missing task must error")
		}
	})
}

// --- StopTask with a live executor ---

// TestStopRunningTaskMidStream stops a task while its LLM stream is held open (the common "click stop
// mid-stream" case): the row is paused, no "stopped" error entry is persisted, the executor exits, and the
// provider slot frees for the next task.
func TestStopRunningTaskMidStream(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, "proj-stop-live", "Stop Live")

	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())
	defer server.Close()

	setup := runExecTask(t, te, proj, "stop-live-1", server.URL, "task one")
	mock.waitForArrival(t, 1)
	waitTaskState(t, s, "stop-live-1", isRunning)

	if err := te.StopTask("stop-live-1"); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	waitTaskState(t, s, "stop-live-1", isPaused)

	// No "stopped" error entry may be persisted (paused is a normal state).
	msgs, _ := s.TaskMessages("stop-live-1", "")
	for _, m := range msgs {
		if m.Role == "error" && strings.Contains(m.Content, "stopped") {
			t.Fatalf("unexpected stopped error entry persisted: %q", m.Content)
		}
	}

	// The executor must have exited (its done channel is closed by the defer).
	select {
	case <-setup.done:
	case <-time.After(10 * time.Second):
		t.Fatal("executor did not exit after StopTask")
	}

	// The provider slot (concurrency 1 for unknown URLs) is released: a new
	// task on the same provider starts running immediately instead of queuing.
	runExecTask(t, te, proj, "stop-live-2", server.URL, "task two")
	mock.waitForArrival(t, 2)
	waitTaskState(t, s, "stop-live-2", isRunning)

	mock.Release()
	mock.Release()
	te.StopTask("stop-live-2")
}

// startExecTaskExisting starts a fresh executor for an existing task — the resume path (what /resume →
// RetryTask → StartTask does) — without the worktree and HTTP setup the lightweight test executor lacks.
func startExecTaskExisting(t *testing.T, te *TaskExecutor, proj *types.Project, taskID, serverURL string) *taskExecSetup {
	t.Helper()
	task, err := te.store.TaskByID(taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	setup := newExecRun(t, te, task, proj, serverURL, task.ModelName, t.TempDir(), make(chan struct{}))
	t.Cleanup(setup.cancel)

	go te.executeTask(setup)
	return setup
}

// TestStopDoesNotClobberMovedTask keeps a concurrent column move: a running task moved to Done stays
// done+completed after its delayed executor exit is cancelled.
func TestStopDoesNotClobberMovedTask(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, "proj-stop-clobber", "Stop Clobber")

	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())
	defer server.Close()

	runExecTask(t, te, proj, "stop-clobber-1", server.URL, "task one")
	mock.waitForArrival(t, 1)
	waitTaskState(t, s, "stop-clobber-1", isRunning)

	// A person moves the task to Done (HandleMove does this: status done +
	// execution_state completed, then stops the executor).
	fresh, _ := s.TaskByID("stop-clobber-1")
	fresh.Status = types.StatusDone
	fresh.ExecutionState = types.ExecStateCompleted
	if err := s.UpdateTask(fresh); err != nil {
		t.Fatalf("move to done: %v", err)
	}

	if err := te.StopTask("stop-clobber-1"); err != nil {
		t.Fatalf("StopTask: %v", err)
	}

	// The executor has exited: its deferred cancel handling ran handleCancelledTask, which
	// does not rewrite the row.
	waitTaskState(t, s, "stop-clobber-1", func(st types.Status, es types.ExecutionState) bool {
		return st == "done" && es == "completed"
	})
	time.Sleep(500 * time.Millisecond) // give a (buggy) late write a chance to clobber
	final, err := s.TaskByID("stop-clobber-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if final.Status != types.StatusDone || final.ExecutionState != types.ExecStateCompleted {
		t.Fatalf("task clobbered by executor exit: got %s/%s, want done/completed", final.Status, final.ExecutionState)
	}
}

func TestStopDoesNotPauseReplacementRun(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, "proj-stop-replacement", "Stop Replacement")
	task := createTaskRow(t, s, "stop-replacement", proj.ID, types.StatusInProgress, types.ExecStateRunning)

	oldFinished := make(chan struct{})
	oldRun := newExecRun(t, te, task, proj, "http://localhost:1", "test-model", t.TempDir(), oldFinished)
	stopDone := make(chan error, 1)
	go func() { stopDone <- te.StopTask(task.ID) }()

	// Hold the old stop at its final write while checking registry ownership.
	select {
	case <-oldRun.ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("old run was not cancelled")
	}
	te.taskMu.Lock()
	_, oldRegistered := te.tasks[task.ID]
	te.taskMu.Unlock()
	if oldRegistered {
		t.Fatal("old run is still registered after StopTask cancelled it")
	}

	// Claim a replacement while the old stop is waiting.
	replacementTask, err := s.TaskByID(task.ID)
	if err != nil {
		t.Fatalf("read replacement row: %v", err)
	}
	replacementTask.Status = types.StatusInProgress
	replacementTask.ExecutionState = types.ExecStateRunning
	if err := s.UpdateTaskClaimingExecution(replacementTask); err != nil {
		t.Fatalf("claim replacement row: %v", err)
	}
	replacementFinished := make(chan struct{})
	replacementRun := newExecRun(t, te, replacementTask, proj, "http://localhost:1", "test-model", t.TempDir(), replacementFinished)

	// The old cancellation path must not pause the replacement.
	te.handleCancelledTask(oldRun.ctx, task.ID)
	close(oldFinished)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("StopTask: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StopTask did not finish")
	}
	close(replacementFinished)

	row, err := s.TaskByID(task.ID)
	if err != nil {
		t.Fatalf("read final row: %v", err)
	}
	if row.Status != types.StatusInProgress || row.ExecutionState != types.ExecStateRunning {
		t.Fatalf("replacement run was paused: got %s/%s, want in_progress/running", row.Status, row.ExecutionState)
	}
	te.taskMu.Lock()
	current := te.tasks[task.ID]
	te.taskMu.Unlock()
	if current == nil || current.ctx != replacementRun.ctx {
		t.Fatal("old stop removed or replaced the replacement run's registry entry")
	}
}

// --- RecoverStaleTasks (startup recovery) ---

// TestRecoverStaleTasks: startup recovery transitions every in-flight
// row: in_progress -> paused (resumable), other columns -> idle; rows that
// are not in-flight are untouched.
func TestRecoverStaleTasks(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, "proj-recover", "Recover")

	createTaskRow(t, s, "rec-running", proj.ID, "in_progress", "running")
	createTaskRow(t, s, "rec-pulling", proj.ID, "in_progress", "pulling_image")
	createTaskRow(t, s, "rec-review", proj.ID, "review", "running")
	createTaskRow(t, s, "rec-backlog", proj.ID, "backlog", "pulling_image")
	createTaskRow(t, s, "rec-idle", proj.ID, "in_progress", "idle")

	if n := te.RecoverStaleTasks(); n != 4 {
		t.Fatalf("RecoverStaleTasks recovered %d, want 4", n)
	}

	waitTaskState(t, s, "rec-running", isPaused)
	waitTaskState(t, s, "rec-pulling", isPaused)
	waitTaskState(t, s, "rec-review", isIdle)
	waitTaskState(t, s, "rec-backlog", func(st types.Status, es types.ExecutionState) bool { return st == "backlog" && es == "idle" })
	if idle := waitTaskState(t, s, "rec-idle", isPending); idle.ExecutionState != types.ExecStateIdle {
		t.Fatalf("rec-idle modified: %s", idle.ExecutionState)
	}
}

// --- StartTask assistant-last early return ---

// TestStartTaskAssistantLastSettleIdle settles a task whose last message is already from the assistant
// into review/idle — no executor, no stale "running" row, and no "Pending" card for a conversation that is
// waiting on the user.
func TestStartTaskAssistantLastSettleIdle(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)
	s := te.store

	task := &types.Task{
		ID:             "start-assistant-last",
		ProjectID:      projectID,
		Title:          "assistant last",
		Prompt:         "prompt",
		Status:         types.StatusReview,
		ExecutionState: types.ExecStateIdle,
		LlamaServerURL: "http://localhost:1",
		ModelName:      "test-model",
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	now := time.Now().UTC()
	for _, m := range []types.TaskMessage{
		{ID: uuid.New().String(), TaskID: task.ID, Role: "user", Content: "hi", CreatedAt: now},
		{ID: uuid.New().String(), TaskID: task.ID, Role: "assistant", Content: "hello", CreatedAt: now.Add(time.Second)},
	} {
		if err := s.CreateTaskMessage(&m); err != nil {
			t.Fatalf("create message: %v", err)
		}
	}

	if err := te.StartTask(projectID, task.ID, StartedByPerson); err != nil {
		t.Fatalf("StartTask: %v", err)
	}

	task = waitTaskState(t, s, task.ID, func(st types.Status, es types.ExecutionState) bool { return es == "idle" })
	if task.Status != types.StatusReview {
		t.Fatalf("status = %s, want review (nothing to run — the agent waits for the user)", task.Status)
	}
	// No executor may remain registered.
	te.taskMu.Lock()
	_, active := te.tasks[task.ID]
	te.taskMu.Unlock()
	if active {
		t.Fatal("executor left registered for assistant-last task")
	}
}

// --- the stop must be the last write to the row ---

// TestStopWithAssignedPortsLeavesTaskPaused leaves a task that holds forwarded ports paused with the ports
// cleared, and keeps the stop the last write to the row.
func TestStopWithAssignedPortsLeavesTaskPaused(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, "proj-stop-ports", "Stop Ports")

	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())
	defer server.Close()

	setup := runExecTask(t, te, proj, "stop-ports-1", server.URL, "task one")
	mock.waitForArrival(t, 1)
	waitTaskState(t, s, "stop-ports-1", isRunning)

	// A terminal session forwarded a port. Terminals write the column directly, so the
	// executor's own copy of the task never learns about it and the exit path must catch it.
	ports := []types.AssignedPort{{HostPort: 32145, ContainerPort: 3000}}
	if err := s.SetTaskAssignedPorts("stop-ports-1", proj.ID, ports); err != nil {
		t.Fatalf("assign ports: %v", err)
	}

	if err := te.StopTask("stop-ports-1"); err != nil {
		t.Fatalf("StopTask: %v", err)
	}

	// The ordering itself: StopTask returns only after the executor's last write,
	// so its own transition is the final one.
	select {
	case <-setup.finished:
	default:
		t.Fatal("StopTask returned before the executor finished its exit writes")
	}

	// So the row is paused already, not "running" awaiting a stale write.
	got, err := s.TaskByID("stop-ports-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.ExecutionState != types.ExecStatePaused {
		t.Fatalf("row right after StopTask: exec=%s, want paused", got.ExecutionState)
	}

	select {
	case <-setup.done:
	case <-time.After(10 * time.Second):
		t.Fatal("executor did not exit after StopTask")
	}

	final := waitTaskState(t, s, "stop-ports-1", isPaused)
	if len(final.AssignedPorts) != 0 {
		t.Fatalf("assigned_ports must be cleared when the run ends: %+v", final.AssignedPorts)
	}

	// A late writer has had time to land, so the re-check is meaningful.
	time.Sleep(500 * time.Millisecond)
	after, err := s.TaskByID("stop-ports-1")
	if err != nil {
		t.Fatalf("get task after exit: %v", err)
	}
	if after.ExecutionState != types.ExecStatePaused {
		t.Fatalf("executor exit resurrected the run: exec=%s", after.ExecutionState)
	}
}

// TestStaleWriterCannotResurrectButRealClaimCan refuses a stale full-row write after a stop, and lets the
// resumed run's own claim through.
func TestStaleWriterCannotResurrectButRealClaimCan(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	s := te.store
	proj := createProject(t, s, "proj-claim", "Claim")

	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())
	defer server.Close()

	setup := runExecTask(t, te, proj, "claim-1", server.URL, "task one")
	mock.waitForArrival(t, 1)
	waitTaskState(t, s, "claim-1", isRunning)

	if err := te.StopTask("claim-1"); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	select {
	case <-setup.done:
	case <-time.After(10 * time.Second):
		t.Fatal("executor did not exit after StopTask")
	}
	waitTaskState(t, s, "claim-1", isPaused)

	// A stale full-row write, the shape of a dying executor's copy.
	stale, err := s.TaskByID("claim-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	stale.ExecutionState = types.ExecStateRunning
	stale.Output = "written by a stale copy"
	if err := s.UpdateTask(stale); err != nil {
		t.Fatalf("stale write: %v", err)
	}
	// The struct reads back what was stored.
	if stale.ExecutionState != types.ExecStatePaused {
		t.Fatalf("in-memory copy after guarded write: exec=%s, want paused", stale.ExecutionState)
	}
	after, err := s.TaskByID("claim-1")
	if err != nil {
		t.Fatalf("get task after stale write: %v", err)
	}
	if after.ExecutionState != types.ExecStatePaused {
		t.Fatalf("guarded UpdateTask resurrected the run: exec=%s", after.ExecutionState)
	}
	if after.Output != "written by a stale copy" {
		t.Fatalf("guard must protect execution_state only, output=%q", after.Output)
	}

	// The resumed run may claim the row again.
	startExecTaskExisting(t, te, proj, "claim-1", server.URL)
	mock.waitForArrival(t, 2)
	waitTaskState(t, s, "claim-1", isRunning)

	te.StopTask("claim-1")
}
