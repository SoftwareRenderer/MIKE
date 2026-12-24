package exec

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/errs"
	"mike/backend/git"
	"mike/backend/stream"
	"mike/backend/testutil/testgit"
	"mike/backend/testutil/teststore"
	"mike/backend/types"

	pkgagent "mike/pkg/agent"
)

// setupExecutorWithGit creates a TaskExecutor with a real git repo.
func setupExecutorWithGit(t *testing.T) (*TaskExecutor, string, string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo")
	worktreesDir := filepath.Join(tmpDir, "worktrees")
	os.MkdirAll(worktreesDir, 0o755)

	testgit.RepoAtMessage(t, repoDir, "Initial")
	initialSHA := testgit.GitOutput(t, repoDir, "rev-parse", "HEAD")

	dbPath := filepath.Join(tmpDir, "test.db")
	s := teststore.StoreIn(t, dbPath)

	cfgStore := teststore.ConfigStore(t, s, dbPath)
	cfgStore.SetWorkspaceDirOverride(worktreesDir)

	projectID := "test-project"
	proj := &types.Project{ID: projectID, Name: "test", Path: repoDir}
	s.CreateProject(proj)

	worktreeMgr := git.NewWorktreeManager(s, cfgStore)
	appStreamMgr := newTestStreamMgr(t, s, worktreeMgr)

	te := newTestExecutorWith(t, Deps{
		Store:        s,
		ConfigStore:  cfgStore,
		AppStreamMgr: appStreamMgr,
		WorktreeMgr:  worktreeMgr,
		CommitQueue:  NewCommitQueue(),
	})

	return te, repoDir, projectID, initialSHA
}

type blockingErrContext struct {
	context.Context
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	calls   int
	blockAt int
}

func (c *blockingErrContext) Err() error {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.mu.Unlock()
	if call == c.blockAt {
		close(c.entered)
		<-c.release
	}
	return c.Context.Err()
}

func TestPrepareTaskExecutionFollowsDetachedParent(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	parent, cancelParent := context.WithCancel(t.Context())
	defer cancelParent()
	te.detached = func() (context.Context, context.CancelFunc) {
		return context.WithCancel(parent)
	}

	const taskID = "task-detached-parent"
	if err := te.store.CreateTask(&types.Task{
		ID: taskID, ProjectID: projectID, Title: "Test task", Prompt: "Test prompt",
		Status: types.StatusInProgress, LlamaServerURL: "http://localhost:8080", ModelName: "test-model",
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	setup, err := te.prepareClaimedExecution(projectID, taskID, "", "")
	if err != nil {
		t.Fatalf("prepare task execution: %v", err)
	}
	defer te.releasePrepared(setup)

	blocked := make(chan struct{})
	go func() {
		<-setup.ctx.Done()
		close(blocked)
	}()
	cancelParent()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelling the detached parent did not stop the prepared run")
	}
}

func TestStopTaskCancelsLazyStartBeforePreparationWrites(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	const taskID = "task-stop-lazy-preparation"
	if err := te.store.CreateTask(&types.Task{
		ID: taskID, ProjectID: projectID, Title: "Test task", Prompt: "Test prompt",
		Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
		LlamaServerURL: "http://localhost:8080", ModelName: "test-model",
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}

	base, cancel := context.WithCancel(t.Context())
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		cancel()
		_ = te.StopTask(taskID)
	})
	ctx := &blockingErrContext{
		Context: base, entered: entered, release: release, blockAt: 3,
	}
	state := newExecutionState(ctx, cancel, true)
	te.taskMu.Lock()
	te.tasks[taskID] = state
	te.taskMu.Unlock()
	go te.handleLazyStart(state, projectID, taskID, "hello", "", "", "", false)

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("lazy start did not reach preparation")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- te.StopTask(taskID) }()
	select {
	case <-base.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("StopTask did not cancel the preparing start")
	}
	unblock()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("StopTask: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StopTask did not join the cancelled lazy start")
	}

	row, err := te.store.TaskByID(taskID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if row.ExecutionState != types.ExecStatePaused {
		t.Errorf("execution state = %q, want paused", row.ExecutionState)
	}
	worktreePath, err := te.worktreeMgr.WorktreePath(taskID)
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Errorf("worktree exists after cancelled preparation: %v", err)
	}
	te.taskMu.Lock()
	_, active := te.tasks[taskID]
	te.taskMu.Unlock()
	if active {
		t.Error("lazy start left registration behind")
	}
}

func TestLazyStartSetupFailureReleasesPreparingState(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	const taskID = "task-lazy-setup-failure"
	if err := te.store.CreateTask(&types.Task{
		ID: taskID, ProjectID: projectID, Title: "Test task", Prompt: "Test prompt",
		Status: types.StatusReview, ExecutionState: types.ExecStateIdle, ModelName: "test-model",
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		_ = te.StopTask(taskID)
	})
	state := newExecutionState(ctx, cancel, true)
	te.taskMu.Lock()
	te.tasks[taskID] = state
	te.taskMu.Unlock()
	go te.handleLazyStart(state, projectID, taskID, "hello", "", "", "", false)

	select {
	case <-state.finished:
	case <-time.After(2 * time.Second):
		t.Fatal("failed lazy preparation did not close its exit channel")
	}
	te.taskMu.Lock()
	_, active := te.tasks[taskID]
	te.taskMu.Unlock()
	if active {
		t.Error("failed lazy preparation left its state registered")
	}
	row, err := te.store.TaskByID(taskID)
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if row.ExecutionState != types.ExecStateFailed {
		t.Errorf("execution state = %q, want failed", row.ExecutionState)
	}
}

// TestPrepareTaskExecution_BaseRefIsWrittenOnce checks both halves of one decision: the base ref is
// recorded from the branch on the first run and never rewritten afterwards — a restart that replaced the
// stored commit with the branch name loses the point the task diverged from.
func TestPrepareTaskExecution_BaseRefIsWrittenOnce(t *testing.T) {
	t.Parallel()
	te, _, projectID, initialSHA := setupExecutorWithGit(t)

	t.Run("first run records the base", func(t *testing.T) {
		taskID := "test-baseref-first-run"
		if err := te.store.CreateTask(&types.Task{
			ID: taskID, ProjectID: projectID, Title: "Test task", Prompt: "Test prompt",
			Status: types.StatusInProgress, Branch: "task/" + taskID,
			LlamaServerURL: "http://localhost:8080", ModelName: "test-model",
		}); err != nil {
			t.Fatalf("create task: %v", err)
		}

		setup, err := te.prepareClaimedExecution(projectID, taskID, "", "")
		if err != nil {
			t.Fatalf("prepare task execution: %v", err)
		}
		if setup == nil {
			t.Fatal("prepare task execution returned nil")
		}
		defer te.releasePrepared(setup)

		if setup.task.BaseRef == "" {
			t.Error("BaseRef should be set on first run")
		}
		if len(setup.task.BaseRef) == 40 {
			t.Errorf("BaseRef should be a branch name, not a 40-char SHA, got %q", setup.task.BaseRef)
		}
	})

	t.Run("restart keeps the stored commit", func(t *testing.T) {
		taskID := "test-baseref-task"
		branchName := "task/" + taskID
		if err := te.store.CreateTask(&types.Task{
			ID: taskID, ProjectID: projectID, Title: "Test task", Prompt: "Test prompt",
			Status: types.StatusInProgress, BaseRef: initialSHA, Branch: branchName,
			LlamaServerURL: "http://localhost:8080", ModelName: "test-model",
		}); err != nil {
			t.Fatalf("create task: %v", err)
		}
		// The worktree exists: this is the second start of a task that already ran.
		if _, _, err := te.worktreeMgr.CreateWorktree(projectID, taskID, branchName, ""); err != nil {
			t.Fatalf("create worktree: %v", err)
		}

		setup, err := te.prepareClaimedExecution(projectID, taskID, "", "")
		if err != nil {
			t.Fatalf("prepare task execution: %v", err)
		}
		if setup == nil {
			t.Fatal("prepare task execution returned nil")
		}
		defer te.releasePrepared(setup)

		if setup.task.BaseRef != initialSHA {
			t.Errorf("BaseRef was overwritten on restart: expected %q (SHA), got %q", initialSHA, setup.task.BaseRef)
		}
		if len(setup.task.BaseRef) != 40 {
			t.Errorf("BaseRef should be a 40-char SHA, got %q (len=%d)", setup.task.BaseRef, len(setup.task.BaseRef))
		}
	})
}

// TestInitTask_CreatesWorktree creates the worktree and sets Branch, BaseRef and BaseCommit without
// starting LLM execution.
func TestInitTask_CreatesWorktree(t *testing.T) {
	t.Parallel()
	te, _, projectID, initialSHA := setupExecutorWithGit(t)
	taskID := "test-init-task"

	task := &types.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Test task",
		Prompt:    "Test prompt",
		Status:    types.StatusBacklog,
	}
	te.store.CreateTask(task)

	result, err := te.InitTask(projectID, taskID)
	if err != nil {
		t.Fatalf("InitTask failed: %v", err)
	}

	if result.Branch == "" {
		t.Error("Branch should be set after init")
	}

	if result.BaseRef == "" {
		t.Error("BaseRef should be set after init")
	}

	if result.BaseCommit != initialSHA {
		t.Errorf("BaseCommit should be set to initial SHA: expected %q, got %q", initialSHA, result.BaseCommit)
	}

	wtPath, _ := te.worktreeMgr.WorktreePath(taskID)
	if _, err := os.Stat(wtPath); err != nil {
		t.Errorf("worktree directory should exist at %s: %v", wtPath, err)
	}

	// Init leaves the status alone: it does not move the task to in_progress.
	reloaded, _ := te.store.TaskByID(taskID)
	if reloaded.Status != types.StatusBacklog {
		t.Errorf("Status should remain backlog after init, got %q", reloaded.Status)
	}
	if reloaded.ExecutionState == types.ExecStateRunning {
		t.Errorf("ExecutionState should not be running after init, got %q", reloaded.ExecutionState)
	}
}

// TestInitTask_Idempotent leaves the row unchanged when InitTask runs twice.
func TestInitTask_Idempotent(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)
	taskID := "test-init-idempotent-task"

	task := &types.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Test task",
		Prompt:    "Test prompt",
		Status:    types.StatusBacklog,
	}
	te.store.CreateTask(task)

	result1, err := te.InitTask(projectID, taskID)
	if err != nil {
		t.Fatalf("first InitTask failed: %v", err)
	}

	result2, err := te.InitTask(projectID, taskID)
	if err != nil {
		t.Fatalf("second InitTask failed: %v", err)
	}

	if result1.Branch != result2.Branch {
		t.Errorf("Branch should be the same on second init: %q vs %q", result1.Branch, result2.Branch)
	}

	if result2.Status != types.StatusBacklog {
		t.Errorf("Status should remain backlog after second init, got %q", result2.Status)
	}
}

// TestInitTask_ThenPrepareTaskExecution prepares a task whose worktree InitTask already created.
func TestInitTask_ThenPrepareTaskExecution(t *testing.T) {
	t.Parallel()
	te, _, projectID, initialSHA := setupExecutorWithGit(t)
	taskID := "test-init-then-start-task"

	task := &types.Task{
		ID:             taskID,
		ProjectID:      projectID,
		Title:          "Test task",
		Prompt:         "Test prompt",
		Status:         types.StatusBacklog,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(task)

	initResult, err := te.InitTask(projectID, taskID)
	if err != nil {
		t.Fatalf("InitTask failed: %v", err)
	}
	initBranch := initResult.Branch

	setup, err := te.prepareClaimedExecution(projectID, taskID, "", "")
	if err != nil {
		t.Fatalf("prepareTaskExecution after init failed: %v", err)
	}
	if setup == nil {
		t.Fatal("prepareTaskExecution returned nil")
	}

	// The branch InitTask chose survives the prepare.
	if setup.task.Branch != initBranch {
		t.Errorf("Branch should be preserved from init: expected %q, got %q", initBranch, setup.task.Branch)
	}

	if setup.task.BaseRef == "" {
		t.Error("BaseRef should be set")
	}

	if setup.task.BaseCommit != initialSHA {
		t.Errorf("BaseCommit should be preserved: expected %q, got %q", initialSHA, setup.task.BaseCommit)
	}

	te.releasePrepared(setup)
}

// TestHasRunningTasks holds the one conjunction behind "is this project busy": a task counts only when
// its stored status is in_progress AND this process holds an executor for it. Either half alone is not a
// running task, and asking never cleans up — removing a stale entry is StopTask's job.
func TestHasRunningTasks(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)
	now := time.Now().UTC()
	if err := te.store.CreateProject(&types.Project{ID: "hr-empty", Name: "empty", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("create empty project: %v", err)
	}
	for _, spec := range []struct {
		id     string
		status types.Status
	}{
		{"hr-in-progress", types.StatusInProgress},
		{"hr-backlog", types.StatusBacklog},
		{"hr-review", types.StatusReview},
	} {
		if err := te.store.CreateTask(&types.Task{
			ID: spec.id, ProjectID: projectID, Title: spec.id, Status: spec.status,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create %s: %v", spec.id, err)
		}
	}

	// hold puts exactly these tasks into the executor map, which is the half the store cannot answer.
	hold := func(ids ...string) {
		te.taskMu.Lock()
		defer te.taskMu.Unlock()
		te.tasks = map[string]*executionState{}
		for _, id := range ids {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			te.tasks[id] = &executionState{ctx: ctx, cancel: cancel, executorType: "llm"}
		}
	}

	for _, tc := range []struct {
		name    string
		project string
		held    []string
		want    bool
	}{
		{"an in_progress task held by an executor", projectID, []string{"hr-in-progress"}, true},
		{"an in_progress task with no executor", projectID, nil, false},
		{"a backlog entry in the map is not a run", projectID, []string{"hr-backlog"}, false},
		{"a review entry in the map is not a run", projectID, []string{"hr-review"}, false},
		{"one run among idle tasks", projectID, []string{"hr-backlog", "hr-in-progress", "hr-review"}, true},
		{"a project with no tasks", "hr-empty", nil, false},
		{"a project that does not exist", "hr-nonexistent", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hold(tc.held...)
			if got := te.HasRunningTasks(tc.project); got != tc.want {
				t.Errorf("HasRunningTasks(%q) = %v, want %v", tc.project, got, tc.want)
			}
			te.taskMu.Lock()
			defer te.taskMu.Unlock()
			if len(te.tasks) != len(tc.held) {
				t.Errorf("the answer mutated the executor map: %d entries, want %d", len(te.tasks), len(tc.held))
			}
		})
	}
}

func TestCommitAndMerge_SerializesPerProject(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	// CommitAndMerge needs a worktree holding something to commit.
	taskID := "test-serialize-task"
	branchName := "task/" + taskID
	task := &types.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Test serialize",
		Branch:    branchName,
		BaseRef:   "master",
	}
	te.store.CreateTask(task)

	_, _, err := te.worktreeMgr.CreateWorktree(projectID, taskID, branchName, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	wtPath, _ := te.worktreeMgr.WorktreePath(taskID)
	os.WriteFile(filepath.Join(wtPath, "initial.txt"), []byte("initial\n"), 0o644)
	testgit.Git(t, wtPath, "add", "initial.txt")
	testgit.Git(t, wtPath, "commit", "-m", "initial")

	var order []string
	var mu sync.Mutex

	// The two calls write separate files, so the recorded order of their completions is the evidence that the
	// commit queue serialized them. Nothing stages them here: a run's commit stages the worktree itself.
	startFirst := make(chan struct{})
	startSecond := make(chan struct{})
	firstDone := make(chan struct{})

	var wg sync.WaitGroup

	wg.Go(func() {
		os.WriteFile(filepath.Join(wtPath, "file-a"), []byte("content-a\n"), 0o644)
		close(startFirst)
		if err := te.merge.CommitAndMerge(projectID, taskID, wtPath, "commit-a", false); err != nil {
			t.Errorf("the first commit did not land: %v", err)
		}
		mu.Lock()
		order = append(order, "first")
		mu.Unlock()
		close(firstDone)
	})

	<-startFirst
	time.Sleep(50 * time.Millisecond)

	// The second call blocks until the first releases the queue.
	wg.Go(func() {
		os.WriteFile(filepath.Join(wtPath, "file-b"), []byte("content-b\n"), 0o644)
		close(startSecond)
		if err := te.merge.CommitAndMerge(projectID, taskID, wtPath, "commit-b", false); err != nil {
			t.Errorf("the second commit did not land: %v", err)
		}
		mu.Lock()
		order = append(order, "second")
		mu.Unlock()
	})

	<-startSecond
	select {
	case <-firstDone:
		// A fast machine lets the first commit finish here.
	default:
		// Expected: first is still running
	}

	wg.Wait()

	if len(order) != 2 || order[0] != "first" || order[1] != "second" {
		t.Fatalf("expected order [first, second], got %v", order)
	}

	logOutput := testgit.GitOutput(t, repoDir, "log", branchName, "--oneline")
	if !strings.Contains(logOutput, "commit-a") {
		t.Errorf("expected commit-a in branch log, got:\n%s", logOutput)
	}
	if !strings.Contains(logOutput, "commit-b") {
		t.Errorf("expected commit-b in branch log, got:\n%s", logOutput)
	}
}

// TestGenerateBranchName pins the name a task's branch is asked for: the words the model chose when it gave
// any, and otherwise the task's own three-word ID. Never a random tail — that belongs to
// WorktreeManager.CreateTaskWorktree, the one place that can tell a free name from a taken one, so a name
// nobody else holds reads in git log as the words it was given. A title is not a name: only the column a
// model's answer reached through SetTaskBranchName can name a branch.
func TestGenerateBranchName(t *testing.T) {
	t.Parallel()
	const taskID = "frost-amber-quartz"

	for _, tc := range []struct {
		name       string
		branchName string
		title      string
		titleLLM   bool
		autoMerge  bool
		want       string
	}{
		{name: "the model's words name it", branchName: "fix-login-bug", want: "task/fix-login-bug"},
		{name: "no answer from the model keeps the id", want: "task/" + taskID},
		{name: "a title a person typed is not a name", title: "Fix login", want: "task/" + taskID},
		{name: "a model-written title is not a name either", title: "Fix login", titleLLM: true, want: "task/" + taskID},
		{name: "an auto-merge task is named like every other", branchName: "fix-login-bug", titleLLM: true, autoMerge: true, want: "task/fix-login-bug"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &mergeOrchestrator{}
			task := &types.Task{
				ID: taskID, ProjectID: "proj-1", Title: tc.title,
				TitleLLM: tc.titleLLM, AutoMerge: tc.autoMerge, BranchName: tc.branchName,
			}
			if got := m.generateBranchName(task); got != tc.want {
				t.Errorf("generateBranchName = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPersistAgentTurnEntries_SandboxField stores the sandbox flag inside the ToolCallsJSON of a tool_call
// row, so the browser can draw the sandbox icon after a page refresh.
func TestPersistAgentTurnEntries_SandboxField(t *testing.T) {
	t.Parallel()
	e, _, projectID, _ := setupExecutorWithGit(t)
	taskID := "test-sandbox-persist"
	threadID := "test-thread"

	task := &types.Task{ID: taskID, ProjectID: projectID, CurrentThreadID: threadID, Branch: "main"}
	if err := e.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	testPayload := pkgagentPersistEntry(
		"read_file",
		`{"path":"README.md"}`,
	)

	// The stored payload is what the sandbox icon reads later, so one run
	// stores sandbox=true and the next stores false.
	e.persistAgentTurnEntries(projectID, taskID, threadID, []pkgagent.PersistEntry{
		{Role: "tool_call", ToolCallsJSON: testPayload},
	}, time.Now(), true, false)

	msgs, err := e.store.TaskMessages(taskID, threadID)
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	var toolCallMsg *types.TaskMessage
	for i := range msgs {
		if msgs[i].Role == "tool_call" {
			toolCallMsg = &msgs[i]
			break
		}
	}
	if toolCallMsg == nil {
		t.Fatal("expected a tool_call message")
	}

	var tcData map[string]any
	if err := json.Unmarshal([]byte(toolCallMsg.ToolCalls), &tcData); err != nil {
		t.Fatalf("unmarshal tool calls: %v", err)
	}
	if sandbox, ok := tcData["sandbox"].(bool); !ok || !sandbox {
		t.Errorf("expected sandbox=true in stored ToolCallsJSON, got: %v", tcData["sandbox"])
	}
	if tcData["tool_name"] != "read_file" {
		t.Errorf("expected tool_name=read_file, got: %v", tcData["tool_name"])
	}

	e.persistAgentTurnEntries(projectID, taskID, threadID, []pkgagent.PersistEntry{
		{Role: "tool_call", ToolCallsJSON: pkgagentPersistEntry("bash", `{"command":"ls"}`)},
	}, time.Now(), false, false)

	msgs2, err := e.store.TaskMessages(taskID, threadID)
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	var bashMsg *types.TaskMessage
	for i := range msgs2 {
		if msgs2[i].Role == "tool_call" && msgs2[i].ToolCalls != "" {
			var d map[string]any
			if json.Unmarshal([]byte(msgs2[i].ToolCalls), &d) == nil && d["tool_name"] == "bash" {
				bashMsg = &msgs2[i]
				break
			}
		}
	}
	if bashMsg == nil {
		t.Fatal("expected a bash tool_call message")
	}
	var bashData map[string]any
	if err := json.Unmarshal([]byte(bashMsg.ToolCalls), &bashData); err != nil {
		t.Fatalf("unmarshal bash tool calls: %v", err)
	}
	if sandbox, ok := bashData["sandbox"].(bool); !ok || sandbox {
		t.Errorf("expected sandbox=false in stored ToolCallsJSON, got: %v", bashData["sandbox"])
	}
}

// pkgagentPersistEntry builds a ToolCallsJSON string for a stored tool_call row.
func pkgagentPersistEntry(toolName, argsJSON string) string {
	data := map[string]any{
		"tool_id":           "call-test",
		"tool_name":         toolName,
		"tool_display_name": toolName,
		"args":              nil,
		"raw_args":          argsJSON,
	}
	b, _ := json.Marshal(data)
	return string(b)
}

func TestForwardUserMessage_BlocksLazyStartDuringSummarize(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)
	te.gate = NewConcurrencyGate()
	te.summarize.blockedMessages.tasks = make(map[string]struct{})
	taskID := "test-task"

	task := &types.Task{
		ID:             taskID,
		ProjectID:      projectID,
		Prompt:         "Test task",
		Status:         types.StatusBacklog,
		ExecutionState: types.ExecStateIdle,
		LlamaServerURL: "http://localhost:8080/v1",
		ModelName:      "test-model",
		Summarizing:    true,
	}
	te.store.CreateTask(task)

	// Forwarding a user message to a task that is summarizing starts no lazy turn.
	te.ForwardUserMessage(projectID, taskID, stream.UserMessage{
		Content:   "Hello",
		ModelName: "test-model",
		ServerURL: "http://localhost:8080/v1",
	})

	// A goroutine that starts has had time to start.
	time.Sleep(50 * time.Millisecond)

	te.taskMu.Lock()
	_, exists := te.tasks[taskID]
	te.taskMu.Unlock()
	if exists {
		t.Fatal("executor should not be created during active summarization")
	}

	te.summarize.blockedMessages.mu.Lock()
	_, hasBlocked := te.summarize.blockedMessages.tasks[taskID]
	te.summarize.blockedMessages.mu.Unlock()
	if !hasBlocked {
		t.Fatal("blocked message should be tracked")
	}
}

func TestForwardUserMessageDeliversWhenRunningStateWinsPreparationRace(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	const taskID = "task-forward-running-wins"
	const content = "hello"

	preparingCtx, cancelPreparing := context.WithCancel(t.Context())
	preparing := newExecutionState(preparingCtx, cancelPreparing, true)
	te.taskMu.Lock()
	te.tasks[taskID] = preparing
	te.taskMu.Unlock()

	runningCtx, cancelRunning := context.WithCancel(t.Context())
	running := newExecutionState(runningCtx, cancelRunning, false)
	running.executorType = "llm"

	detachedEntered := make(chan struct{})
	releaseDetached := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseDetached) }) }
	var detachedMu sync.Mutex
	detachedCalls := 0
	te.detached = func() (context.Context, context.CancelFunc) {
		detachedMu.Lock()
		detachedCalls++
		call := detachedCalls
		detachedMu.Unlock()
		if call == 1 {
			close(detachedEntered)
			<-releaseDetached
		}
		return context.WithCancel(t.Context())
	}

	forwarded := make(chan struct{})
	go func() {
		te.ForwardUserMessage(projectID, taskID, stream.UserMessage{
			Content:   content,
			ServerURL: "http://localhost:8080/v1",
		})
		close(forwarded)
	}()
	t.Cleanup(func() {
		unblock()
		te.taskMu.Lock()
		if te.tasks[taskID] == preparing {
			te.tasks[taskID] = running
		}
		te.taskMu.Unlock()
		select {
		case <-forwarded:
		case <-time.After(2 * time.Second):
			t.Error("forwarding did not finish during cleanup")
		}
		cancelPreparing()
		cancelRunning()
	})

	select {
	case <-detachedEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("forwarding did not reach lazy-start registration")
	}
	te.taskMu.Lock()
	te.tasks[taskID] = running
	te.taskMu.Unlock()
	unblock()

	select {
	case um := <-running.userMsgChan:
		if um.Content != content {
			t.Errorf("forwarded content = %q, want %q", um.Content, content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("user message was dropped when the running state won the registration race")
	}
	select {
	case <-forwarded:
	case <-time.After(2 * time.Second):
		t.Fatal("forwarding did not return")
	}
}

// TestInitTask_ClearsOrphanedBranchOnWorktreeFailure clears the branch name from the DB when
// CreateWorktree fails after SetTaskBranchIfEmpty, so the ref is not left orphaned.
func TestInitTask_ClearsOrphanedBranchOnWorktreeFailure(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)
	taskID := "test-orphaned-branch-task"

	task := &types.Task{
		ID:        taskID,
		ProjectID: projectID,
		Title:     "Test task",
		Prompt:    "Test prompt",
		Status:    types.StatusBacklog,
	}
	te.store.CreateTask(task)

	// Removing the git directory makes CreateWorktree fail; SetTaskBranchIfEmpty runs
	// first, because it only touches the DB.
	os.RemoveAll(filepath.Join(repoDir, ".git"))

	_, err := te.InitTask(projectID, taskID)
	if err == nil {
		t.Fatal("InitTask should fail when git repo is corrupted")
	}

	reloaded, _ := te.store.TaskByID(taskID)
	if reloaded.Branch != "" {
		t.Fatalf("branch should be cleared after worktree failure, got %q", reloaded.Branch)
	}
}

// TestRunToolProtected_PanicBecomesFailedResult gives a panicking tool a result and never strands the
// worktree lock: a tool_call without a result renders as "Running" forever, and the stranded lock
// deadlocks every later write for the task.
func TestRunToolProtected_PanicBecomesFailedResult(t *testing.T) {
	t.Parallel()
	te := newBareTestExecutor(t)

	result, ok := te.runToolProtected("task-panic", "bash", func() (string, bool) {
		panic("boom")
	})

	if ok {
		t.Errorf("success = true after a panic, want false")
	}
	if !strings.Contains(result, "internal error while running bash") || !strings.Contains(result, "boom") {
		t.Errorf("result = %q, want an internal-error message naming the tool", result)
	}

	// The reason the panic guard exists alongside the lock: a stranded worktree lock deadlocks every
	// later write for the task, in this process, until restart.
	if taskLockIsHeld(te, "task-panic") {
		t.Fatal("worktree lock still held after a panicking tool — later tools would deadlock")
	}
}

func TestRunToolProtected_PassesResultThroughUnderLock(t *testing.T) {
	t.Parallel()
	te := newBareTestExecutor(t)

	var heldInside bool
	result, ok := te.runToolProtected("task-ok", "read_file", func() (string, bool) {
		// Same goroutine, and the lock is a semaphore rather than an owner-checked mutex, so this
		// reports "held" by failing to take it a second time — which is exactly the property: one tool
		// call at a time per worktree.
		heldInside = taskLockIsHeld(te, "task-ok")
		return "file contents", true
	})

	if !ok || result != "file contents" {
		t.Errorf("runToolProtected() = (%q, %v), want (\"file contents\", true)", result, ok)
	}
	if !heldInside {
		t.Error("the worktree lock was not held while the tool ran")
	}
	if taskLockIsHeld(te, "task-ok") {
		t.Fatal("worktree lock still held after a successful tool")
	}
}

// TestPrepareTaskExecutionRefusesARunningTaskWithTheSentinel refuses a second start of a task this process
// already runs with the sentinel the transport maps to 409: the refusal is the caller's doing, not a server
// fault.
func TestPrepareTaskExecutionRefusesARunningTaskWithTheSentinel(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)
	taskID := "task-already-running"
	if err := te.store.CreateTask(&types.Task{
		ID:             taskID,
		ProjectID:      projectID,
		Title:          "Already running",
		Status:         types.StatusInProgress,
		ExecutionState: types.ExecStateRunning,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	te.tasks[taskID] = &executionState{ctx: ctx, cancel: cancel, executorType: "llm"}
	t.Cleanup(func() { cancel() })

	setup, err := te.prepareClaimedExecution(projectID, taskID, "", "")
	if setup != nil {
		t.Error("a task that is actively running was prepared anyway")
	}
	if !errors.Is(err, ErrTaskAlreadyRunning) {
		t.Errorf("err = %v, want it to wrap ErrTaskAlreadyRunning (the API maps that to 409)", err)
	}
}

// TestErrTaskAlreadyRunningClassifiesAsConflict answers 409 because the error declares a conflict, not
// because a handler recognised its text.
func TestErrTaskAlreadyRunningClassifiesAsConflict(t *testing.T) {
	t.Parallel()
	if !errs.IsConflict(ErrTaskAlreadyRunning) {
		t.Error("ErrTaskAlreadyRunning does not classify as errs.ErrConflict, so the API answers 500")
	}
	if got := ErrTaskAlreadyRunning.Error(); got != "task already running" {
		t.Errorf("message = %q, want %q — it is the browser's text", got, "task already running")
	}
}

func TestStopProjectTasks(t *testing.T) {
	t.Parallel()
	te := newTestExecutor(t)
	now := time.Now().UTC()

	proj := &types.Project{ID: "proj-test", Name: "Test Project", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	if err := te.store.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	task1 := createTaskInProject(t, te.store, proj.ID, "task-1")
	task2 := createTaskInProject(t, te.store, proj.ID, "task-2")
	// The second project is the control: its task must survive.
	otherProj := &types.Project{ID: "proj-other", Name: "Other Project", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	if err := te.store.CreateProject(otherProj); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	_ = createTaskInProject(t, te.store, otherProj.ID, "task-other")

	ctx1, cancel1 := context.WithCancel(t.Context())
	ctx2, cancel2 := context.WithCancel(t.Context())
	te.taskMu.Lock()
	te.tasks[task1.ID] = &executionState{ctx: ctx1, cancel: cancel1, userMsgChan: make(chan stream.UserMessage, 16)}
	te.tasks[task2.ID] = &executionState{ctx: ctx2, cancel: cancel2, userMsgChan: make(chan stream.UserMessage, 16)}
	// An entry whose task belongs to no project is left alone.
	te.tasks["orphan-task"] = &executionState{
		ctx:         t.Context(),
		cancel:      func() {},
		userMsgChan: make(chan stream.UserMessage, 16),
	}
	te.taskMu.Unlock()

	stopped := te.StopProjectTasks(proj.ID)
	if stopped != 2 {
		t.Fatalf("expected 2 tasks stopped, got %d", stopped)
	}

	te.taskMu.Lock()
	_, hasTask1 := te.tasks[task1.ID]
	_, hasTask2 := te.tasks[task2.ID]
	_, hasOrphan := te.tasks["orphan-task"]
	te.taskMu.Unlock()
	if hasTask1 {
		t.Error("expected task1 executor to be stopped")
	}
	if hasTask2 {
		t.Error("expected task2 executor to be stopped")
	}
	if !hasOrphan {
		t.Error("expected orphan task executor to still exist (different project)")
	}

	t1, _ := te.store.TaskByID(task1.ID)
	if t1.ExecutionState != types.ExecStateIdle {
		t.Errorf("expected task1 execution_state='idle', got %q", t1.ExecutionState)
	}
	t2, _ := te.store.TaskByID(task2.ID)
	if t2.ExecutionState != types.ExecStateIdle {
		t.Errorf("expected task2 execution_state='idle', got %q", t2.ExecutionState)
	}
}

func TestStopProjectTasks_DoesNotAffectNonRunningTasks(t *testing.T) {
	t.Parallel()
	te := newTestExecutor(t)
	now := time.Now().UTC()
	proj := &types.Project{ID: "proj-mixed", Name: "Mixed Project", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	if err := te.store.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	runningTask := createTaskInProject(t, te.store, proj.ID, "running-task")
	reviewTask := createTaskInProject(t, te.store, proj.ID, "review-task")
	reviewTask.Status = types.StatusReview
	reviewTask.ExecutionState = types.ExecStateIdle
	_ = te.store.UpdateTask(reviewTask)

	// Only runningTask holds an active executor.
	ctx, cancel := context.WithCancel(t.Context())
	te.taskMu.Lock()
	te.tasks[runningTask.ID] = &executionState{ctx: ctx, cancel: cancel, userMsgChan: make(chan stream.UserMessage, 16)}
	te.taskMu.Unlock()

	stopped := te.StopProjectTasks(proj.ID)
	if stopped != 1 {
		t.Fatalf("expected 1 task stopped, got %d", stopped)
	}

	runningTaskAfter, _ := te.store.TaskByID(runningTask.ID)
	if runningTaskAfter.ExecutionState != types.ExecStateIdle {
		t.Errorf("expected running task execution_state='idle', got %q", runningTaskAfter.ExecutionState)
	}

	reviewTaskAfter, _ := te.store.TaskByID(reviewTask.ID)
	if reviewTaskAfter.Status != types.StatusReview {
		t.Errorf("expected review task status='review', got %q", reviewTaskAfter.Status)
	}
	if reviewTaskAfter.ExecutionState != types.ExecStateIdle {
		t.Errorf("expected review task execution_state='idle', got %q", reviewTaskAfter.ExecutionState)
	}
}

// TestNotifyContextChanged_SendsToChannel sends a UserMessage with ContextChanged=true to the executor
// channel.
func TestNotifyContextChanged_SendsToChannel(t *testing.T) {
	t.Parallel()
	te := newTestExecutor(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	userMsgChan := make(chan stream.UserMessage, 16)

	te.taskMu.Lock()
	te.tasks["test-task"] = &executionState{
		ctx:         ctx,
		cancel:      cancel,
		userMsgChan: userMsgChan,
		summarizeCh: make(chan *summarizeRequest, 16),
	}
	te.taskMu.Unlock()

	te.NotifyContextChanged("test-task")

	select {
	case um := <-userMsgChan:
		if !um.ContextChanged {
			t.Error("expected ContextChanged=true")
		}
		if um.Content != "" {
			t.Errorf("expected empty content, got %q", um.Content)
		}
	default:
		t.Fatal("no message sent to channel")
	}
}

// TestNotifyContextChanged_NoOpWhenNoTask sends nothing when no executor runs for the task.
func TestNotifyContextChanged_NoOpWhenNoTask(t *testing.T) {
	t.Parallel()
	te := newTestExecutor(t)

	// No panic is the expectation when no task is running.
	te.NotifyContextChanged("nonexistent-task")

	te.taskMu.Lock()
	_, exists := te.tasks["nonexistent-task"]
	te.taskMu.Unlock()
	if exists {
		t.Error("a notification for an unstarted task created execution state for it")
	}
}
