package exec

// Every TaskExecutor in this package's tests is assembled by NewTaskExecutor. The wiring the server
// depends on — the configured worktree lock, the merge and summarize orchestrators, the lazy-start
// handler — is therefore the wiring under test, and a field can move without rewriting literals.

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"mike/backend/config"
	"mike/backend/git"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/testutil/testgit"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
)

// newTestExecutorWith builds an executor through the production constructor. A dependency a test has
// no use for stays nil: the nil is what the code path under test expects, so a test of a host-side
// tool gets no store and no sandbox manager.
//
// A collaborator the constructor takes concretely (the LSP manager, a sandbox manager's binary probe)
// is replaced by assigning the field afterwards, which is also how a test states which single
// collaborator it is faking.
func newTestExecutorWith(t testing.TB, deps Deps) *TaskExecutor {
	t.Helper()
	if deps.Detached == nil {
		deps.Detached = func() (context.Context, context.CancelFunc) {
			return context.WithCancel(t.Context())
		}
	}
	if deps.AppStreamMgr == nil {
		deps.AppStreamMgr = newTestStreamMgr(t, deps.Store, deps.WorktreeMgr)
	}
	return NewTaskExecutor(deps)
}

// newBareTestExecutor is an executor with no dependency beyond the stream manager the constructor
// requires, for a tool or helper that receives everything it acts on as an argument.
func newBareTestExecutor(t testing.TB) *TaskExecutor {
	t.Helper()
	return newTestExecutorWith(t, Deps{})
}

// newTestStreamMgr builds a manager over s, released when the test ends: each one holds filesystem
// watches. worktreeMgr is what a fixture that wants its worktrees actually scanned passes.
func newTestStreamMgr(t testing.TB, s *store.Store, worktreeMgr *git.WorktreeManager) *stream.AppStreamManager {
	t.Helper()
	asm := stream.NewAppStreamManager(s, worktreeMgr)
	t.Cleanup(asm.Close)
	return asm
}

// newTestConfigStore is a config store over s with a workspace of its own and no providers, so a
// provider lookup resolves nowhere unless the test seeds one.
func newTestConfigStore(t testing.TB, s *store.Store) *config.ConfigStore {
	t.Helper()
	cs := teststore.ConfigStore(t, s, "")
	cs.SetWorkspaceDirOverride(t.TempDir())
	if err := s.SetConfigValue("providers", "[]"); err != nil {
		t.Fatalf("set config providers: %v", err)
	}
	for _, k := range []string{"worker_provider", "worker_model", "utility_provider", "utility_model"} {
		if err := s.SetConfigValue(k, ""); err != nil {
			t.Fatalf("set config %s: %v", k, err)
		}
	}
	return cs
}

// testStore creates a new Store with a temporary database for testing.
func testStore(t testing.TB) *store.Store {
	t.Helper()
	return teststore.Store(t)
}

// newTestExecutor is the common fixture: a real store, a config store with no providers, and a
// workspace directory of its own.
func newTestExecutor(t testing.TB) *TaskExecutor {
	t.Helper()
	te, _ := newTestExecutorWithStore(t)
	return te
}

// newTestExecutorWithStore also returns the store, for tests that seed rows themselves.
func newTestExecutorWithStore(t testing.TB) (*TaskExecutor, *store.Store) {
	t.Helper()
	s := testStore(t)
	return newTestExecutorWith(t, Deps{Store: s, ConfigStore: newTestConfigStore(t, s)}), s
}

// newTestExecutorWithConfig creates a TaskExecutor with config defaults set.
func newTestExecutorWithConfig(t testing.TB, autoMerge, subtasksAutoMerge bool) *TaskExecutor {
	t.Helper()
	s := testStore(t)
	cs := newTestConfigStore(t, s)
	for k, v := range map[string]string{
		"default_auto_merge":          fmt.Sprintf("%t", autoMerge),
		"default_subtasks_auto_merge": fmt.Sprintf("%t", subtasksAutoMerge),
	} {
		if err := s.SetConfigValue(k, v); err != nil {
			t.Fatalf("set config %s: %v", k, err)
		}
	}
	return newTestExecutorWith(t, Deps{Store: s, ConfigStore: cs})
}

// executeTool dispatches one tool call and drops the question an MCP server asked instead of running
// it. The turn keeps that third value (executeToolAsking); a test of one tool has no turn to give it to.
func (te *TaskExecutor) executeTool(ctx context.Context, name string, args map[string]any, worktreePath string, task *types.Task, state *executionState, outputCallback func(toolID string, text string)) (string, bool) {
	result, ok, _ := te.executeToolAsking(ctx, name, args, worktreePath, task, state, outputCallback)
	return result, ok
}

// taskStreamFrame is one task_event frame as a subscriber receives it on the
// wire (the flat envelope built by stream.TaskEventPayload).
type taskStreamFrame struct {
	Type   string         `json:"type"`
	Event  string         `json:"event"`
	TaskID string         `json:"task_id"`
	Data   map[string]any `json:"data"`
}

// taskStreamFrames captures what a task subscriber receives, using the real
// stream WebSocket: subscribe_task makes the server replay the task's frame
// buffer through the same path a reconnecting browser takes. A flush event is
// sent after subscribing so the read has a definite end — its arrival proves the
// subscription was applied — plus a short drain for the replayed frames.
func taskStreamFrames(t *testing.T, asm *stream.AppStreamManager, projectID, taskID string) []taskStreamFrame {
	t.Helper()
	return taskStreamFramesDuring(t, asm, projectID, taskID, nil)
}

// taskStreamFramesDuring captures what a task subscriber receives while act runs.
// act starts only once the subscription is known to be live, and frames replayed
// before it are dropped, so the result is exactly what the task emitted during
// act. A nil act captures only the buffer replay.
func taskStreamFramesDuring(t *testing.T, asm *stream.AppStreamManager, projectID, taskID string, act func()) []taskStreamFrame {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(asm.HandleStream))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial stream: %v", err)
	}
	defer conn.CloseNow()

	sub, _ := json.Marshal(map[string]any{
		"type": "subscribe_task",
		"data": map[string]string{"project_id": projectID, "task_id": taskID},
	})
	if err := conn.Write(ctx, websocket.MessageText, sub); err != nil {
		t.Fatalf("subscribe_task: %v", err)
	}

	const flushText = "__stream_capture_flush__"
	sendFlush := func() {
		asm.SendTaskEvent(projectID, taskID, types.StreamEvent{
			Type: types.WSTypeToken,
			Data: map[string]string{"text": flushText},
		})
	}

	// readOne classifies the next frame. A read whose context expired closes the
	// connection (coder/websocket semantics), so it ends the capture.
	type readOutcome int
	const (
		readClosed readOutcome = iota
		readSkip
		readFrame
		readFlush
	)
	readOne := func(rctx context.Context) (taskStreamFrame, readOutcome) {
		_, raw, err := conn.Read(rctx)
		if err != nil {
			return taskStreamFrame{}, readClosed
		}
		var frame taskStreamFrame
		if json.Unmarshal(raw, &frame) != nil || frame.Type != "task_event" {
			return taskStreamFrame{}, readSkip // project_counts and friends
		}
		if frame.Event == string(types.WSTypeToken) && frame.Data["text"] == flushText {
			return taskStreamFrame{}, readFlush
		}
		return frame, readFrame
	}

	capture := func(drain bool) []taskStreamFrame {
		var frames []taskStreamFrame
		for {
			frame, outcome := readOne(ctx)
			switch outcome {
			case readFrame:
				frames = append(frames, frame)
			case readSkip:
				continue
			case readClosed:
				return frames
			case readFlush:
				if !drain {
					return frames
				}
				// A turn's frames outlive the flush that ends the capture, so keep
				// reading until the connection goes quiet. The drain read runs on a
				// short deadline, which closes the connection, so it is the last read.
				for {
					drainCtx, cancelDrain := context.WithTimeout(ctx, 500*time.Millisecond)
					late, lateOutcome := readOne(drainCtx)
					cancelDrain()
					if lateOutcome != readFrame {
						return frames
					}
					frames = append(frames, late)
				}
			}
		}
	}

	sendFlush()
	if act == nil {
		return capture(true)
	}
	capture(false) // the flush arriving proves the subscription is live
	act()
	sendFlush()
	return capture(true)
}

// findTaskStreamEvent returns the first captured frame for the named event.
func findTaskStreamEvent(frames []taskStreamFrame, event string) (taskStreamFrame, bool) {
	for _, f := range frames {
		if f.Event == event {
			return f, true
		}
	}
	return taskStreamFrame{}, false
}

// createTaskInProject creates a task directly in the store for testing.
func createTaskInProject(t *testing.T, s *store.Store, projectID, taskID string) *types.Task {
	t.Helper()
	now := time.Now().UTC()
	task := &types.Task{
		ID:             taskID,
		ProjectID:      projectID,
		Title:          "Test Task",
		Prompt:         "Test prompt",
		Status:         types.StatusBacklog,
		ExecutionState: types.ExecStateIdle,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	threadID := types.GenerateThreadID()
	if err := s.CreateThread(&types.TaskThread{
		ID:        threadID,
		TaskID:    taskID,
		Name:      "Main",
		IsActive:  true,
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	task.CurrentThreadID = threadID
	_ = s.UpdateTask(task)
	return task
}

// setupExecutorWithGitForSubtask creates a TaskExecutor with a real git repo and the store's default
// config.
func setupExecutorWithGitForSubtask(t *testing.T) (*TaskExecutor, string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo")
	worktreesDir := filepath.Join(tmpDir, "worktrees")
	os.MkdirAll(repoDir, 0o755)
	os.MkdirAll(worktreesDir, 0o755)

	testgit.Git(t, repoDir, "init")
	testgit.Git(t, repoDir, "config", "user.email", "test@test.com")
	testgit.Git(t, repoDir, "config", "user.name", "Test")
	os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Test\n"), 0o644)
	testgit.Git(t, repoDir, "add", "README.md")
	testgit.Git(t, repoDir, "commit", "-m", "Initial")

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
	})

	return te, repoDir, projectID
}

// liveExecutor returns the in-flight registry entry for a task, nil when it has none.
func liveExecutor(te *TaskExecutor, taskID string) *executionState {
	te.taskMu.Lock()
	defer te.taskMu.Unlock()
	return te.tasks[taskID]
}

type parallelChainFixture struct {
	parentID, finishedID, leafID, waitID, deepID string
}

// newParallelChainFixture makes the tree the sibling scheduler is judged on: a parent with a finished
// child, a ready leaf sibling, and a sibling waiting on its own ready child.
func newParallelChainFixture(t *testing.T, te *TaskExecutor, projectID string) parallelChainFixture {
	t.Helper()
	fx := parallelChainFixture{
		parentID:   "pc-parent",
		finishedID: "pc-finished",
		leafID:     "pc-leaf",
		waitID:     "pc-waiting",
		deepID:     "pc-deep",
	}
	tasks := []*types.Task{
		{ID: fx.parentID, ProjectID: projectID, Title: "P", Prompt: "p", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, CurrentThreadID: "thread-pc-parent", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: fx.finishedID, ProjectID: projectID, Title: "finished", Prompt: "f", Status: types.StatusReview, ExecutionState: types.ExecStateIdle, ParentTaskID: fx.parentID, CurrentThreadID: "thread-pc-finished", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: fx.leafID, ProjectID: projectID, Title: "leaf", Prompt: "l", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: fx.parentID, CurrentThreadID: "thread-pc-leaf", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: fx.waitID, ProjectID: projectID, Title: "waiting", Prompt: "w", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: fx.parentID, CurrentThreadID: "thread-pc-waiting", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: fx.deepID, ProjectID: projectID, Title: "deep", Prompt: "d", Status: types.StatusBacklog, ParentTaskID: fx.waitID, CurrentThreadID: "thread-pc-deep", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
	}
	for _, tk := range tasks {
		if err := te.store.CreateTask(tk); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, id := range []string{fx.leafID, fx.deepID, fx.waitID, fx.parentID} {
			_ = te.StopTask(id)
		}
	})
	return fx
}

// newExecRun builds the prepared run a loop test drives, and registers it as the task's live executor.
// The setup and the registry entry carry one context and one pair of channels, which is what lets a stop
// reach the running loop the way a stop from the browser does.
//
// The caller keeps the lifetime of the context: setup.cancel is what its own cleanup should call. A test
// that waits for the loop's last write passes the finished channel it will read; the rest pass nil, and a
// nil finished is what a run that never reaches it looks like to waitForExecutorExit.
func newExecRun(t *testing.T, te *TaskExecutor, task *types.Task, project *types.Project, serverURL, modelName, worktreePath string, finished chan struct{}) *taskExecSetup {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	setup := &taskExecSetup{
		task:         task,
		project:      project,
		projectID:    project.ID,
		worktreePath: worktreePath,
		serverURL:    serverURL,
		modelName:    modelName,
		ctx:          ctx,
		cancel:       cancel,
		userMsgChan:  make(chan stream.UserMessage, 16),
		summarizeCh:  make(chan *summarizeRequest, 16),
		done:         make(chan struct{}),
		finished:     finished,
	}
	te.taskMu.Lock()
	te.tasks[task.ID] = &executionState{
		ctx:          ctx,
		cancel:       cancel,
		userMsgChan:  setup.userMsgChan,
		summarizeCh:  setup.summarizeCh,
		executorType: "llm",
		done:         setup.done,
		finished:     finished,
	}
	te.taskMu.Unlock()
	return setup
}
