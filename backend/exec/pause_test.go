package exec

import (
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"mike/backend/store"
	"mike/backend/types"
)

func mustTask(t *testing.T, s *store.Store, id string) *types.Task {
	t.Helper()
	task, err := s.TaskByID(id)
	if err != nil {
		t.Fatalf("get task %s: %v", id, err)
	}
	return task
}

// makeTaskRow creates a task in the state the pause and the scheduler are judged on.
func makeTaskRow(t *testing.T, s *store.Store, projectID, id, parentID string, status types.Status, execState types.ExecutionState) {
	t.Helper()
	now := time.Now().UTC()
	if err := s.CreateTask(&types.Task{
		ID: id, ProjectID: projectID, Title: id, Prompt: id + " prompt",
		Status: status, ExecutionState: execState, ParentTaskID: parentID,
		CurrentThreadID: "thread-" + id, LlamaServerURL: "http://localhost:8080", ModelName: "test-model",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create task %s: %v", id, err)
	}
}

// TestPauseTaskAndDescendants_StopsEveryRowThatCouldRun: a pause on a parent writes paused to every row of
// its branch that could still run, and leaves Backlog, Review and Done rows where they are.
func TestPauseTaskAndDescendants_StopsEveryRowThatCouldRun(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	s := te.store

	makeTaskRow(t, s, projectID, "pd-parent", "", "in_progress", "idle")
	makeTaskRow(t, s, projectID, "pd-running", "pd-parent", "in_progress", "running")
	makeTaskRow(t, s, projectID, "pd-pending", "pd-parent", "in_progress", "idle")
	makeTaskRow(t, s, projectID, "pd-grand", "pd-pending", "in_progress", "idle")
	makeTaskRow(t, s, projectID, "pd-backlog", "pd-parent", "backlog", "idle")
	makeTaskRow(t, s, projectID, "pd-review", "pd-parent", "review", "idle")
	makeTaskRow(t, s, projectID, "pd-done", "pd-parent", "done", "completed")

	if err := te.PauseTaskAndDescendants("pd-parent"); err != nil {
		t.Fatalf("pause: %v", err)
	}

	for _, id := range []string{"pd-parent", "pd-running", "pd-pending", "pd-grand"} {
		if got := mustTask(t, s, id); got.ExecutionState != types.ExecStatePaused {
			t.Errorf("%s: execution_state = %s, want paused", id, got.ExecutionState)
		}
	}
	// The row that held the run keeps the output text a stopped run reports.
	if got := mustTask(t, s, "pd-running"); got.Output != "Paused by user" {
		t.Errorf("the stopped row's output = %q, want the pause sentence", got.Output)
	}

	backlog := mustTask(t, s, "pd-backlog")
	if backlog.Status != types.StatusBacklog || backlog.ExecutionState != types.ExecStateIdle {
		t.Errorf("a backlog row is not this pause's to stop: %s/%s", backlog.Status, backlog.ExecutionState)
	}
	review := mustTask(t, s, "pd-review")
	if review.Status != types.StatusReview || review.ExecutionState != types.ExecStateIdle {
		t.Errorf("a row waiting in Review must stay there: %s/%s", review.Status, review.ExecutionState)
	}
	done := mustTask(t, s, "pd-done")
	if done.Status != types.StatusDone || done.ExecutionState != types.ExecStateCompleted {
		t.Errorf("a done row must stay done: %s/%s", done.Status, done.ExecutionState)
	}
}

// TestPauseTaskAndDescendants_RevokesTheSupervisorsResume: pausing a branch leaves the memory supervisor no
// flag to resume by. `StopTask()` clears it for a row that held a run; the row already at rest is the one no
// stop reaches.
func TestPauseTaskAndDescendants_RevokesTheSupervisorsResume(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	s := te.store

	makeTaskRow(t, s, projectID, "ms-parent", "", "in_progress", "idle")
	makeTaskRow(t, s, projectID, "ms-child", "ms-parent", "in_progress", "paused")
	if err := s.SetMemorySupervisorPaused("ms-child", true); err != nil {
		t.Fatalf("flag the supervisor's pause: %v", err)
	}

	if err := te.PauseTaskAndDescendants("ms-parent"); err != nil {
		t.Fatalf("pause: %v", err)
	}

	if got := mustTask(t, s, "ms-child"); got.MemorySupervisorPaused {
		t.Error("the supervisor still holds a resume promise on a row whose branch a person paused")
	}
}

// TestAutoStartNextSibling_LeavesPausedSiblingPaused: another subtask finishing does not restart a paused
// sibling.
func TestAutoStartNextSibling_LeavesPausedSiblingPaused(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	s := te.store

	makeTaskRow(t, s, projectID, "ps-parent", "", "in_progress", "idle")
	makeTaskRow(t, s, projectID, "ps-finished", "ps-parent", "review", "idle")
	makeTaskRow(t, s, projectID, "ps-paused", "ps-parent", "in_progress", "paused")

	if err := te.AutoStartNextSibling(projectID, "ps-finished", "ps-parent"); err != nil {
		t.Fatalf("AutoStartNextSibling: %v", err)
	}

	if liveExecutor(te, "ps-paused") != nil {
		t.Error("a paused subtask must not be started by the scheduler")
	}
	if got := mustTask(t, s, "ps-paused"); got.ExecutionState != types.ExecStatePaused {
		t.Errorf("paused subtask left the pause without a person: %s", got.ExecutionState)
	}
}

// TestAutoStartNextSibling_PausedParentLetsAncestorsOtherBranchRun: pausing one branch stops that branch,
// not the board, so the chain bubbles past a paused parent to the ancestor's other branches.
func TestAutoStartNextSibling_PausedParentLetsAncestorsOtherBranchRun(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	s := te.store

	makeTaskRow(t, s, projectID, "pp-grand", "", "in_progress", "idle")
	makeTaskRow(t, s, projectID, "pp-paused", "pp-grand", "in_progress", "paused")
	makeTaskRow(t, s, projectID, "pp-child", "pp-paused", "in_progress", "paused")
	makeTaskRow(t, s, projectID, "pp-other", "pp-grand", "in_progress", "idle")
	t.Cleanup(func() { _ = te.StopTask("pp-other") })

	// pp-child reports its exit: nothing starts inside its paused branch.
	if err := te.AutoStartNextSibling(projectID, "pp-child", "pp-paused"); err != nil {
		t.Fatalf("AutoStartNextSibling: %v", err)
	}
	// and the ancestor's other branch is the one that goes on.
	if liveExecutor(te, "pp-other") == nil {
		t.Error("the ancestor's other branch should progress while a sibling branch is paused")
	}
	if liveExecutor(te, "pp-child") != nil {
		t.Error("nothing starts inside a paused branch")
	}
}

// TestPauseParent_StoppedSubtaskExitStartsNoSibling: pausing a parent must not start its pending subtasks.
// The stopped run hands its exit to the scheduler (loop.go, loop_agent.go), which reads this branch's rows.
func TestPauseParent_StoppedSubtaskExitStartsNoSibling(t *testing.T) {
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	s := te.store

	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())
	defer server.Close()

	makeTaskRowWithURL(t, s, projectID, "psp-parent", "", server.URL, "in_progress", "idle")
	makeTaskRowWithURL(t, s, projectID, "psp-pending2", "psp-parent", server.URL, "in_progress", "idle")
	makeTaskRowWithURL(t, s, projectID, "psp-pending3", "psp-parent", server.URL, "in_progress", "idle")
	runHeldSubtask(t, te, projectID, "psp-running", "psp-parent", server.URL)
	waitTaskState(t, s, "psp-running", isRunning)
	mock.waitForArrival(t, 1)

	if err := te.PauseTaskAndDescendants("psp-parent"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	for _, id := range []string{"psp-parent", "psp-running", "psp-pending2", "psp-pending3"} {
		if got := mustTask(t, s, id); got.ExecutionState != types.ExecStatePaused {
			t.Errorf("%s after the pause: execution_state = %s, want paused", id, got.ExecutionState)
		}
	}

	// What a run does as it ends: loop.go and loop_agent.go both hand this call to the scheduler with the
	// stopped task and its parent.
	if err := te.AutoStartNextSibling(projectID, "psp-running", "psp-parent"); err != nil {
		t.Fatalf("AutoStartNextSibling: %v", err)
	}
	for _, id := range []string{"psp-pending2", "psp-pending3"} {
		if liveExecutor(te, id) != nil {
			t.Errorf("%s was started in a branch a person paused", id)
		}
		if got := mustTask(t, s, id); got.ExecutionState != types.ExecStatePaused {
			t.Errorf("%s left the pause without a person: %s", id, got.ExecutionState)
		}
	}
}

// TestRetryTask_WithUnfinishedChildrenResumesTheBranch: resuming a parent resumes its children and leaves
// the order to the schedule, so the deepest ready row runs and the parent never runs its own turn.
func TestRetryTask_WithUnfinishedChildrenResumesTheBranch(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	s := te.store

	fx := pausedChainFixture(t, te, projectID)

	if err := te.PauseTaskAndDescendants(fx.parentID); err != nil {
		t.Fatalf("pause: %v", err)
	}
	// While it is paused, not even a sibling's finish starts anything under the parent.
	if err := te.AutoStartNextSibling(projectID, fx.finishedID, fx.parentID); err != nil {
		t.Fatalf("AutoStartNextSibling: %v", err)
	}
	for _, id := range []string{fx.leafID, fx.deepID} {
		if liveExecutor(te, id) != nil {
			t.Fatalf("%s started while the parent was paused", id)
		}
	}

	if err := te.RetryTask(projectID, fx.parentID); err != nil {
		t.Fatalf("resume: %v", err)
	}

	for _, id := range []string{fx.parentID, fx.leafID, fx.waitID, fx.deepID} {
		if got := mustTask(t, s, id); got.ExecutionState == types.ExecStatePaused {
			t.Errorf("%s is still paused after a person resumed the branch", id)
		}
	}
	// The parent waits on its children: a resume of a parent runs a subtask, never its own turn.
	if liveExecutor(te, fx.parentID) != nil {
		t.Error("a parent with unfinished children must not run its own turn")
	}
	// Sequentially, one branch goes: the deepest ready row, not the ready leaf beside it.
	if liveExecutor(te, fx.deepID) == nil {
		t.Error("the deepest ready subtask should have started")
	}
	if liveExecutor(te, fx.leafID) != nil {
		t.Error("sequentially, the ready leaf waits for the next finish")
	}
}

// TestStartReadySubtasks_ParallelResumeStartsEveryReadyBranch: the same resume with "run subtasks in
// parallel" starts every ready branch, and a parent whose own child is unfinished stays started-but-pending.
func TestStartReadySubtasks_ParallelResumeStartsEveryReadyBranch(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	s := te.store
	if err := te.store.SetConfigValue("run_siblings_parallel", "true"); err != nil {
		t.Fatal(err)
	}

	fx := pausedChainFixture(t, te, projectID)
	if err := te.PauseTaskAndDescendants(fx.parentID); err != nil {
		t.Fatalf("pause: %v", err)
	}

	if _, err := te.StartReadySubtasks(projectID, fx.parentID); err != nil {
		t.Fatalf("StartReadySubtasks: %v", err)
	}

	for _, id := range []string{fx.leafID, fx.deepID} {
		if liveExecutor(te, id) == nil {
			t.Errorf("%s should have started under the parallel preference", id)
		}
	}
	waiter := mustTask(t, s, fx.waitID)
	if waiter.ExecutionState == types.ExecStatePaused {
		t.Errorf("%s is still paused after a person resumed the branch", fx.waitID)
	}
	if liveExecutor(te, fx.waitID) != nil {
		t.Errorf("%s must stay unstarted while its own child is unfinished", fx.waitID)
	}
}

func TestRetryTaskLeafChildResumesInProgressParentAndInheritsConfig(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	parentID := "retry-parent"
	childID := "retry-child"
	makeTaskRow(t, te.store, projectID, parentID, "", types.StatusInProgress, types.ExecStatePaused)
	parent := mustTask(t, te.store, parentID)
	parent.LlamaServerURL = "http://localhost:8080"
	parent.ModelName = "test-model"
	if err := te.store.UpdateTask(parent); err != nil {
		t.Fatal(err)
	}
	makeTaskRow(t, te.store, projectID, childID, parentID, types.StatusInProgress, types.ExecStatePaused)
	child := mustTask(t, te.store, childID)
	child.LlamaServerURL = ""
	child.ModelName = ""
	if err := te.store.UpdateTask(child); err != nil {
		t.Fatal(err)
	}

	if err := te.RetryTask(projectID, childID); err != nil {
		t.Fatalf("resume child: %v", err)
	}
	defer te.StopTask(childID)
	if got := mustTask(t, te.store, parentID); got.ExecutionState != types.ExecStateIdle {
		t.Errorf("in-progress parent = %s, want idle after child resume", got.ExecutionState)
	}
	got := mustTask(t, te.store, childID)
	if got.LlamaServerURL != parent.LlamaServerURL || got.ModelName != parent.ModelName {
		t.Errorf("child config = %q/%q, want inherited %q/%q", got.LlamaServerURL, got.ModelName, parent.LlamaServerURL, parent.ModelName)
	}
	if liveExecutor(te, childID) == nil {
		t.Error("leaf child resume did not start through the subtask starter")
	}
}

func TestHandleLazyStartPausedLeafResumes(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())
	defer server.Close()
	makeTaskRowWithURL(t, te.store, projectID, "lazy-paused-leaf", "", server.URL, types.StatusInProgress, types.ExecStatePaused)
	task := mustTask(t, te.store, "lazy-paused-leaf")
	message := &types.TaskMessage{ID: uuid.New().String(), TaskID: task.ID, ThreadID: task.CurrentThreadID, Role: "user", Content: "resume with this", CreatedAt: time.Now().UTC()}
	if err := te.store.CreateTaskMessage(message); err != nil {
		t.Fatal(err)
	}

	if !te.startLazy(projectID, task.ID, message.Content, "", "", "", false) {
		t.Fatal("lazy start was refused")
	}
	mock.waitForArrival(t, 1)
	if got := mustTask(t, te.store, task.ID); got.ExecutionState != types.ExecStateRunning {
		t.Errorf("paused leaf state = %s, want running", got.ExecutionState)
	}
	messages, err := te.store.TaskMessages(task.ID, task.CurrentThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) == 0 || messages[len(messages)-1].Content != message.Content {
		t.Error("the sent message was not retained on the resumed leaf")
	}
	te.StopTask(task.ID)
	mock.Release()
}

func TestHandleLazyStartPausedChildInheritsParentConfig(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())

	parentID := "lazy-paused-child-parent"
	childID := "lazy-paused-child"
	makeTaskRowWithURL(t, te.store, projectID, parentID, "", server.URL, types.StatusInProgress, types.ExecStatePaused)
	parent := mustTask(t, te.store, parentID)
	parent.ModelName = "test-model"
	if err := te.store.UpdateTask(parent); err != nil {
		t.Fatal(err)
	}
	makeTaskRow(t, te.store, projectID, childID, parentID, types.StatusInProgress, types.ExecStatePaused)
	child := mustTask(t, te.store, childID)
	child.LlamaServerURL = ""
	child.ModelName = ""
	if err := te.store.UpdateTask(child); err != nil {
		t.Fatal(err)
	}
	message := &types.TaskMessage{ID: uuid.New().String(), TaskID: childID, ThreadID: child.CurrentThreadID, Role: "user", Content: "resume this child", CreatedAt: time.Now().UTC()}
	if err := te.store.CreateTaskMessage(message); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = te.StopTask(childID)
		mock.Release()
		server.Close()
	})

	if !te.startLazy(projectID, childID, message.Content, "", "", "", false) {
		t.Fatal("lazy start was refused")
	}
	mock.waitForArrival(t, 1)
	got := mustTask(t, te.store, childID)
	if got.LlamaServerURL != server.URL || got.ModelName != parent.ModelName {
		t.Errorf("child config = %q/%q, want inherited %q/%q", got.LlamaServerURL, got.ModelName, server.URL, parent.ModelName)
	}
	if got := mustTask(t, te.store, parentID); got.ExecutionState != types.ExecStateIdle {
		t.Errorf("in-progress parent = %s, want idle after child send", got.ExecutionState)
	}
}

func TestHandleLazyStartPausedParentLeavesMessagePending(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	mock := newHeldLLMMock()
	server := httptest.NewServer(mock.Handler())
	defer server.Close()
	makeTaskRowWithURL(t, te.store, projectID, "lazy-paused-parent", "", server.URL, types.StatusInProgress, types.ExecStatePaused)
	makeTaskRowWithURL(t, te.store, projectID, "lazy-paused-child", "lazy-paused-parent", server.URL, types.StatusInProgress, types.ExecStatePaused)
	parent := mustTask(t, te.store, "lazy-paused-parent")
	message := &types.TaskMessage{ID: uuid.New().String(), TaskID: parent.ID, ThreadID: parent.CurrentThreadID, Role: "user", Content: "wait for the child", CreatedAt: time.Now().UTC()}
	if err := te.store.CreateTaskMessage(message); err != nil {
		t.Fatal(err)
	}

	if !te.startLazy(projectID, parent.ID, message.Content, "", "", "", false) {
		t.Fatal("lazy start was refused")
	}
	mock.waitForArrival(t, 1)
	if liveExecutor(te, parent.ID) != nil {
		t.Error("a parent with an unfinished child was lazy-started over that child")
	}
	if got := mustTask(t, te.store, parent.ID); got.ExecutionState == types.ExecStateRunning {
		t.Error("the waiting parent is running instead of pending on its child")
	}
	if liveExecutor(te, "lazy-paused-child") == nil {
		t.Error("the ready child was not scheduled after the parent resume")
	}
	messages, err := te.store.TaskMessages(parent.ID, parent.CurrentThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) == 0 || messages[len(messages)-1].Content != message.Content {
		t.Error("the parent message was lost while it waited for its child")
	}
	te.StopTask("lazy-paused-child")
	mock.Release()
}

func TestResumePausedAncestorsLeavesOtherColumnsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status types.Status
		want   types.ExecutionState
	}{
		{"in progress", types.StatusInProgress, types.ExecStateIdle},
		{"backlog", types.StatusBacklog, types.ExecStatePaused},
		{"review", types.StatusReview, types.ExecStatePaused},
		{"done", types.StatusDone, types.ExecStatePaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := newSessionCostTestExecutor(t)
			proj := createProject(t, te.store, "proj-ancestor-"+string(tc.status), tc.name)
			makeTaskRow(t, te.store, proj.ID, "ancestor", "", tc.status, types.ExecStatePaused)
			makeTaskRow(t, te.store, proj.ID, "child", "ancestor", types.StatusInProgress, types.ExecStatePaused)
			if err := te.resumePausedAncestors("child"); err != nil {
				t.Fatalf("resume ancestors: %v", err)
			}
			if got := mustTask(t, te.store, "ancestor"); got.ExecutionState != tc.want {
				t.Errorf("ancestor state = %s, want %s", got.ExecutionState, tc.want)
			}
		})
	}
}

func TestPauseBranchReadFailureIsReturned(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	proj := createProject(t, te.store, "proj-pause-read-fault", "Pause Read Fault")
	makeTaskRow(t, te.store, proj.ID, "pause-read-fault", "", types.StatusInProgress, types.ExecStateIdle)
	if _, err := te.store.Exec(`DROP TABLE tasks`); err != nil {
		t.Fatalf("inject branch read fault: %v", err)
	}
	if err := te.PauseTaskAndDescendants("pause-read-fault"); err == nil {
		t.Fatal("pause succeeded with an unreadable branch")
	}
}

func TestPauseBranchTransitionFailureIsReturned(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	proj := createProject(t, te.store, "proj-pause-write-fault", "Pause Write Fault")
	makeTaskRow(t, te.store, proj.ID, "pause-write-parent", "", types.StatusInProgress, types.ExecStateIdle)
	makeTaskRow(t, te.store, proj.ID, "pause-write-child", "pause-write-parent", types.StatusInProgress, types.ExecStateIdle)
	if _, err := te.store.Exec(`CREATE TRIGGER fail_pause_child BEFORE UPDATE OF execution_state ON tasks
		WHEN OLD.id = 'pause-write-child' BEGIN SELECT RAISE(ABORT, 'injected pause failure'); END`); err != nil {
		t.Fatalf("inject pause write fault: %v", err)
	}
	if err := te.PauseTaskAndDescendants("pause-write-parent"); err == nil {
		t.Fatal("pause hid a descendant transition failure")
	}
	if got := mustTask(t, te.store, "pause-write-parent"); got.ExecutionState != types.ExecStatePaused {
		t.Errorf("parent state = %s, want the successful part of the pause to remain paused", got.ExecutionState)
	}
}

func TestResumeBranchTransitionFailureIsReturned(t *testing.T) {
	t.Parallel()
	te := newSessionCostTestExecutor(t)
	proj := createProject(t, te.store, "proj-resume-write-fault", "Resume Write Fault")
	makeTaskRow(t, te.store, proj.ID, "resume-write-parent", "", types.StatusInProgress, types.ExecStatePaused)
	makeTaskRow(t, te.store, proj.ID, "resume-write-child", "resume-write-parent", types.StatusInProgress, types.ExecStatePaused)
	if _, err := te.store.Exec(`CREATE TRIGGER fail_resume_child BEFORE UPDATE OF execution_state ON tasks
		WHEN OLD.id = 'resume-write-child' BEGIN SELECT RAISE(ABORT, 'injected resume failure'); END`); err != nil {
		t.Fatalf("inject resume write fault: %v", err)
	}
	if _, err := te.StartReadySubtasks(proj.ID, "resume-write-parent"); err == nil {
		t.Fatal("resume hid a descendant transition failure")
	}
}

// pausedChainFixture is newParallelChainFixture's tree with the waiting rows moved to In Progress, where a
// started parent keeps them: a finished child, a ready leaf, and a sibling waiting on its own ready child.
func pausedChainFixture(t *testing.T, te *TaskExecutor, projectID string) parallelChainFixture {
	t.Helper()
	fx := newParallelChainFixture(t, te, projectID)
	for _, id := range []string{fx.deepID} {
		deep := mustTask(t, te.store, id)
		deep.Status = types.StatusInProgress
		deep.ExecutionState = types.ExecStateIdle
		if err := te.store.UpdateTask(deep); err != nil {
			t.Fatal(err)
		}
	}
	return fx
}

// makeTaskRowWithURL is makeTaskRow pointed at a mock provider, so a started subtask reaches the mock
// rather than an address nobody serves.
func makeTaskRowWithURL(t *testing.T, s *store.Store, projectID, id, parentID, serverURL string, status types.Status, execState types.ExecutionState) {
	t.Helper()
	makeTaskRow(t, s, projectID, id, parentID, status, execState)
	task := mustTask(t, s, id)
	task.LlamaServerURL = serverURL
	if err := s.UpdateTask(task); err != nil {
		t.Fatal(err)
	}
}

// runHeldSubtask starts a real executeTask goroutine whose LLM stream stays open until the mock releases
// it, which is what a subtask mid-turn looks like to a pause.
func runHeldSubtask(t *testing.T, te *TaskExecutor, projectID, taskID, parentID, serverURL string) {
	t.Helper()
	s := te.store
	makeTaskRowWithURL(t, s, projectID, taskID, parentID, serverURL, "in_progress", "idle")
	task := mustTask(t, s, taskID)
	task.OperatingMode = "act"
	if err := s.UpdateTask(task); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTaskMessage(&types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, ThreadID: task.CurrentThreadID,
		Role: "user", Content: task.Prompt, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	setup := newExecRun(t, te, task, &types.Project{ID: projectID},
		serverURL, "test-model", t.TempDir(), make(chan struct{}))
	t.Cleanup(setup.cancel)
	go te.executeTask(setup)
}
