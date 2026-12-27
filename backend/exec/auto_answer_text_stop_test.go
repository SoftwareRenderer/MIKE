package exec

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// textStopMock answers the executor's streaming calls and the parent-context answering call
// separately, so a test can tell "the run went back to the LLM" from "someone answered for the
// user". Streaming call 1 is a text-only answer; call 2 asks for review, which ends the run.
//
// Call 2 parks on release when reached is non-nil: the test then reads the task row while the run
// is provably past the automated answer and before the review turn has changed anything.
type textStopMock struct {
	srv           *httptest.Server
	streamCalls   atomic.Int32
	answerCalls   atomic.Int32
	reached       chan struct{}
	release       chan struct{}
	askQuestion   bool
	statementOnly bool
	// answerFails makes the parent-context answering call fail, the way a removed provider leaves an old
	// task row still dialling.
	answerFails bool
}

func newTextStopMock(park bool) *textStopMock {
	m := &textStopMock{}
	if park {
		m.reached = make(chan struct{})
		m.release = make(chan struct{})
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

const textStopAnswer = "Yes — the docs are in scope, finish them and call request_review."

// The parent row's own text, spelled once so the mock below routes on the same strings the fixture
// seeds. The answering call is the only non-streaming call that carries them: the checkpoint label and
// the summarizer speak only about the subtask's own work. Routing on a sentence of
// prompts/answer_question.tmpl instead would let an operator's rewording (or a translation pack) move
// answerCalls without any test noticing.
const (
	parentTitle  = "Ship the parser"
	parentPrompt = "The parser must accept both shapes, docs included."
)

func (m *textStopMock) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/models" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
		return
	}
	var body struct {
		Stream   bool `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.UnmarshalRead(r.Body, &body)

	if !body.Stream {
		// One endpoint serves every non-streaming call the turn makes. Only the answering call is
		// counted — the one that carries the parent's context, which this fixture seeds itself — and
		// the rest (the checkpoint label, say) get their own kind of answer.
		all := ""
		for _, msg := range body.Messages {
			all += msg.Content
		}
		content := "chore: accept both parser shapes"
		if strings.Contains(all, parentTitle) && strings.Contains(all, parentPrompt) {
			m.answerCalls.Add(1)
			if m.answerFails {
				http.Error(w, "no such provider", http.StatusInternalServerError)
				return
			}
			content = textStopAnswer
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 8, "total_tokens": 18},
		})
		return
	}

	switch m.streamCalls.Add(1) {
	case 1:
		if m.askQuestion {
			writeSSE(w, `{"choices":[{"delta":{"content":"I need clarification before I create the plan.","tool_calls":[{"index":0,"id":"call_ask","type":"function","function":{"name":"ask_question","arguments":"{\"question\":\"Should I proceed with the review?\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`)
		} else if m.statementOnly {
			writeSSE(w, `{"choices":[{"delta":{"content":"The parser handles both shapes and the documentation."},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`)
		} else {
			writeSSE(w, `{"choices":[{"delta":{"content":"The parser handles both shapes. Should I also update the docs?"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`)
		}
	default:
		if m.reached != nil {
			close(m.reached)
			<-m.release
		}
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_review","type":"function","function":{"name":"request_review","arguments":"{\"summary\":\"Both shapes handled.\"}"}}]},"finish_reason":"tool_calls"}]}`)
	}
	writeSSE(w, `[DONE]`)
}

func writeSSE(w http.ResponseWriter, payload string) {
	_, _ = w.Write([]byte("data: " + payload + "\n\n"))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// textStopRun is one executor run over a subtask with a parent, driven entirely by the mock:
// nothing is ever sent on the user-message channel.
type textStopRun struct {
	te           *TaskExecutor
	setup        *taskExecSetup
	worktreePath string
	parentBranch string
	baseSHA      string
	cancel       context.CancelFunc
	done         chan struct{}
}

// startTextStopRun builds the same hand-built setup as the turn-outcome tests (a real store and
// worktree, no prepareTaskExecution) and starts the run. mutate is the test's only say in the subtask's
// row, so provenance and merge flags stay visible.
func startTextStopRun(t *testing.T, m *textStopMock, mutate func(*types.Task)) *textStopRun {
	t.Helper()
	return startTextStopRunWithAncestry(t, m, mutate, false)
}

func startTextStopRunWithAncestry(t *testing.T, m *textStopMock, mutate func(*types.Task), withIntermediate bool) *textStopRun {
	t.Helper()

	// automatedAnswers renders prompts/answer_question.tmpl from the working directory; the callers are
	// serial for the reason at chdirRepoRoot.
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repoRoot); err != nil {
		t.Fatalf("chdir to repo root: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	te, repoDir, projectID, initialSHA := setupExecutorWithGit(t)
	srvURL := m.srv.URL
	const parentBranch = "refs/heads/task/parent-review-target"
	testgit.Git(t, repoDir, "branch", strings.TrimPrefix(parentBranch, "refs/heads/"), initialSHA)

	parent := &types.Task{
		ID:              "parent-text-stop",
		ProjectID:       projectID,
		Title:           parentTitle,
		Prompt:          parentPrompt,
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateIdle,
		LlamaServerURL:  srvURL,
		ModelName:       "parent-model",
		Branch:          strings.TrimPrefix(parentBranch, "refs/heads/"),
		CurrentThreadID: "thread-parent",
	}
	if err := te.store.CreateTask(parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	immediateParent := parent
	if withIntermediate {
		intermediateServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "intermediate parent cannot answer", http.StatusInternalServerError)
		}))
		t.Cleanup(intermediateServer.Close)
		intermediate := &types.Task{
			ID:              "intermediate-text-stop",
			ProjectID:       projectID,
			Title:           "Intermediate parent",
			Prompt:          "Intermediate context that must not answer",
			Status:          types.StatusInProgress,
			ExecutionState:  types.ExecStateIdle,
			ParentTaskID:    parent.ID,
			LlamaServerURL:  intermediateServer.URL,
			ModelName:       "intermediate-model",
			CurrentThreadID: "thread-intermediate",
		}
		if err := te.store.CreateTask(intermediate); err != nil {
			t.Fatalf("create intermediate parent: %v", err)
		}
		immediateParent = intermediate
	}

	const taskID = "subtask-text-stop"
	const branch = "task/" + taskID
	subtask := &types.Task{
		ID:              taskID,
		ProjectID:       projectID,
		Title:           "Accept both shapes",
		Prompt:          "Extend the parser.",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateRunning,
		ParentTaskID:    immediateParent.ID,
		Autostarted:     true,
		LlamaServerURL:  srvURL,
		ModelName:       "test-model",
		OperatingMode:   types.ModeAct,
		Branch:          branch,
		BaseCommit:      initialSHA,
		CurrentThreadID: "thread-1",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	if mutate != nil {
		mutate(subtask)
	}
	if err := te.store.CreateTask(subtask); err != nil {
		t.Fatalf("create subtask: %v", err)
	}
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, ThreadID: "thread-1",
		Role: "user", Content: "Extend the parser.", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create message: %v", err)
	}

	worktreePath, _, err := te.worktreeMgr.CreateWorktree(projectID, taskID, branch, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	setup := newExecRun(t, te, mustGetTask(t, te, taskID), mustGetProject(t, te, projectID),
		srvURL, "test-model", worktreePath, nil)

	go te.executeTask(setup)
	t.Cleanup(func() {
		if m.release != nil {
			select {
			case <-m.release:
			default:
				close(m.release)
			}
		}
		setup.cancel()
		select {
		case <-setup.done:
		case <-time.After(10 * time.Second):
			t.Error("executor did not exit after cancel")
		}
	})

	return &textStopRun{te: te, setup: setup, worktreePath: worktreePath, parentBranch: parent.Branch, baseSHA: initialSHA, cancel: setup.cancel, done: setup.done}
}

func (r *textStopRun) task(t *testing.T) *types.Task {
	t.Helper()
	row, err := r.te.store.TaskByID(r.setup.task.ID)
	if err != nil {
		t.Fatalf("read task row: %v", err)
	}
	return row
}

// autoAnswerRows returns the content of every advisory row the run recorded with the
// auto-answer kind.
func (r *textStopRun) autoAnswerRows(t *testing.T) []string {
	t.Helper()
	msgs, err := r.te.store.TaskMessages(r.setup.task.ID, "thread-1")
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	var out []string
	for _, m := range msgs {
		if m.Role == "advisory" && m.Kind == advisoryAutoAnswer {
			out = append(out, m.Content)
		}
	}
	return out
}

func gitRevParse(t *testing.T, dir, ref string) string {
	t.Helper()
	return testgit.GitOutput(t, dir, "rev-parse", ref)
}

// TestAutoAnswer_TextStopContinuesFromParentContext: a subtask run nobody started answers its own
// text-only stop and goes straight back to the LLM. Nothing is sent on the user-message channel, so the
// second streaming call can only come from the answer.
func TestAutoAnswer_TextStopContinuesFromParentContext(t *testing.T) {
	m := newTextStopMock(true)
	defer m.srv.Close()
	run := startTextStopRun(t, m, nil)

	select {
	case <-m.reached:
	case <-time.After(30 * time.Second):
		t.Fatalf("streaming calls = %d, answering calls = %d: the text-only stop must be answered from "+
			"the parent context and the run must return to the LLM without a user message", m.streamCalls.Load(), m.answerCalls.Load())
	}

	if got := m.answerCalls.Load(); got != 1 {
		t.Errorf("answering calls = %d, want 1 before the run returns to the LLM", got)
	}
	rows := run.autoAnswerRows(t)
	if len(rows) != 1 {
		t.Fatalf("advisory rows with kind %q = %d, want 1 (the answer must be its own row, not a user one)", advisoryAutoAnswer, len(rows))
	}
	if rows[0] != textStopAnswer {
		t.Errorf("advisory content = %q, want the answering model's text", rows[0])
	}
	// Past the answer and back to running: the run did not stay in review.
	if row := run.task(t); row.Status != types.StatusInProgress || row.ExecutionState != types.ExecStateRunning {
		t.Errorf("task after the answer = %s/%s, want in_progress/running", row.Status, row.ExecutionState)
	}

	close(m.release)
	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatal("executor did not finish after request_review")
	}

	if got := m.streamCalls.Load(); got != 2 {
		t.Errorf("streaming calls = %d, want 2", got)
	}
	select {
	case um := <-run.setup.userMsgChan:
		t.Fatalf("a user message reached the executor even though the test sent none: %+v", um)
	default:
	}
}

// TestAutoAnswer_TextStopIsNotAnsweredWhenNobodyIsWatching: both halves of the eligibility gate. A run
// begun by a click on this very task is a run somebody is watching, and in plan mode a text answer is the
// deliverable. Either way the stop settles in review unanswered and the run waits for the user.
func TestAutoAnswer_TextStopIsNotAnsweredWhenNobodyIsWatching(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*types.Task)
	}{
		{"a user-started subtask waits for the user", func(task *types.Task) { task.Autostarted = false }},
		{"a plan-mode answer is the deliverable", func(task *types.Task) { task.OperatingMode = types.ModePlan }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTextStopMock(false)
			defer m.srv.Close()
			run := startTextStopRun(t, m, tc.mutate)

			if row := waitForStatus(t, run, types.StatusReview); row == nil {
				t.Fatalf("task never reached review (streaming calls = %d)", m.streamCalls.Load())
			}
			time.Sleep(500 * time.Millisecond)
			if got := m.streamCalls.Load(); got != 1 {
				t.Errorf("streaming calls = %d, want 1: an unanswered run must wait for the user after a text answer", got)
			}
			if got := m.answerCalls.Load(); got != 0 {
				t.Errorf("answering calls = %d, want 0", got)
			}
			if rows := run.autoAnswerRows(t); len(rows) != 0 {
				t.Errorf("advisory rows with kind %q = %d, want 0", advisoryAutoAnswer, len(rows))
			}
		})
	}
}

func TestAutoAnswer_RealUserMessageSuppressesAnswer(t *testing.T) {
	te, parent, child := setupAutoAnswerTasks(t)
	m := newTextStopMock(false)
	defer m.srv.Close()
	parent.LlamaServerURL = m.srv.URL
	if err := te.store.UpdateTask(parent); err != nil {
		t.Fatalf("update parent: %v", err)
	}

	// HandleSend clears the stored flag. Keep the running copy stale to verify that the answer path
	// refreshes it instead of answering from the old Autostarted value.
	storedChild := *child
	storedChild.Autostarted = false
	if err := te.store.UpdateTask(&storedChild); err != nil {
		t.Fatalf("update child: %v", err)
	}
	setup := &taskExecSetup{task: child, projectID: child.ProjectID, ctx: t.Context()}
	lc := &loopContext{}
	if answered, _ := te.answerTextStop(setup, lc, "The parser handles both shapes and the documentation."); answered {
		t.Error("answerTextStop answered after a real user message cleared Autostarted")
	}
	if got := m.answerCalls.Load(); got != 0 {
		t.Errorf("answering calls = %d, want 0 after a real user message", got)
	}
	if len(lc.pendingAdvisories) != 0 {
		t.Errorf("pending advisories = %#v, want none", lc.pendingAdvisories)
	}
}

// TestAutoAnswer_AnsweredStopDoesNotMerge: the automated answer does not reach the merge path — with
// auto_commit on and auto_merge off, the run goes on to request_review, commits its own branch, and waits
// in review with the parent's branch untouched.
func TestAutoAnswer_AnsweredStopDoesNotMerge(t *testing.T) {
	m := newTextStopMock(false)
	defer m.srv.Close()
	run := startTextStopRun(t, m, func(task *types.Task) {
		task.AutoCommit = true
		task.AutoMerge = false
	})

	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatal("executor did not finish after request_review")
	}

	if got := m.answerCalls.Load(); got != 1 {
		t.Fatalf("answering calls = %d, want 1: the run must have been answered to reach request_review", got)
	}
	row := run.task(t)
	if row.Status != types.StatusReview {
		t.Errorf("task status = %s, want review: nothing merged means nothing is done", row.Status)
	}
	if len(run.autoAnswerRows(t)) != 1 {
		t.Errorf("advisory rows with kind %q != 1", advisoryAutoAnswer)
	}

	tip := gitRevParse(t, run.worktreePath, "HEAD")
	if tip == run.baseSHA {
		t.Error("the task branch has no commit: auto_commit is honored, so its own branch should carry the work")
	}
	parentTip := gitRevParse(t, run.setup.project.Path, run.parentBranch)
	if parentTip != run.baseSHA {
		t.Errorf("parent branch tip = %s, want %s: an automated answer authorizes no merge", parentTip, run.baseSHA)
	}
}

func waitForStatus(t *testing.T, run *textStopRun, want types.Status) *types.Task {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if row := run.task(t); row.Status == want {
			return row
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// TestStartTaskAutostartedAssistantLastAnswersFromParent: an assistant-last text stop on an
// autostarted child must reach the parent-context responder when the child is started again.
func TestStartTaskAutostartedAssistantLastAnswersFromParent(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repoRoot); err != nil {
		t.Fatalf("chdir to repo root: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	m := newTextStopMock(true)
	m.streamCalls.Store(1) // park the next streaming call
	t.Cleanup(m.srv.Close)
	te, _, projectID, _ := setupExecutorWithGit(t)

	parent := &types.Task{
		ID: "parent-start-text-stop", ProjectID: projectID, Title: parentTitle, Prompt: parentPrompt,
		Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle,
		LlamaServerURL: m.srv.URL, ModelName: "parent-model", CurrentThreadID: "thread-parent-start",
	}
	if err := te.store.CreateTask(parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	child := &types.Task{
		ID: "child-start-text-stop", ProjectID: projectID, Title: "Child", Prompt: "Extend the parser.",
		Status: types.StatusReview, ExecutionState: types.ExecStateIdle, ParentTaskID: parent.ID,
		LlamaServerURL: m.srv.URL, ModelName: "test-model", OperatingMode: types.ModeAct,
		CurrentThreadID: "thread-child-start", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := te.store.CreateTask(child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	now := time.Now().UTC()
	for _, msg := range []types.TaskMessage{
		{ID: uuid.New().String(), TaskID: child.ID, ThreadID: child.CurrentThreadID, Role: "user", Content: child.Prompt, CreatedAt: now},
		{ID: uuid.New().String(), TaskID: child.ID, ThreadID: child.CurrentThreadID, Role: "assistant", Content: "Should I update the docs?", CreatedAt: now.Add(time.Second)},
	} {
		if err := te.store.CreateTaskMessage(&msg); err != nil {
			t.Fatalf("create message: %v", err)
		}
	}

	if err := te.StartTask(projectID, child.ID, StartedByServer); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-m.release:
		default:
			close(m.release)
		}
		_ = te.StopTask(child.ID)
	})

	deadline := time.Now().Add(5 * time.Second)
	for m.answerCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := m.answerCalls.Load(); got != 1 {
		t.Fatalf("parent-context answering calls = %d, want 1; the assistant-last start path must not bypass auto-answering", got)
	}
	select {
	case <-m.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not continue to its next LLM call after the parent-context answer")
	}

	msgs, err := te.store.TaskMessages(child.ID, child.CurrentThreadID)
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	var answers []string
	for _, msg := range msgs {
		if msg.Role == "advisory" && msg.Kind == advisoryAutoAnswer {
			answers = append(answers, msg.Content)
		}
	}
	if len(answers) != 1 || answers[0] != textStopAnswer {
		t.Fatalf("auto-answer advisories = %#v, want [%q]", answers, textStopAnswer)
	}
	row, err := te.store.TaskByID(child.ID)
	if err != nil {
		t.Fatalf("read child: %v", err)
	}
	if row.Status != types.StatusInProgress || row.ExecutionState != types.ExecStateRunning {
		t.Errorf("task after the answer = %s/%s, want in_progress/running", row.Status, row.ExecutionState)
	}
	close(m.release)
}

func TestStartTaskAutostartedStatementAfterLoopHintAnswersFromRoot(t *testing.T) {
	chdirRepoRoot(t)
	m := newTextStopMock(true)
	m.streamCalls.Store(1) // park the next streaming call after the stored stop is answered
	t.Cleanup(m.srv.Close)
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parent := &types.Task{
		ID: "parent-restart-hint", ProjectID: projectID, Title: parentTitle, Prompt: parentPrompt,
		Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle,
		LlamaServerURL: m.srv.URL, ModelName: "parent-model", CurrentThreadID: "thread-parent-restart-hint",
	}
	if err := te.store.CreateTask(parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}
	intermediateServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "intermediate parent cannot answer", http.StatusInternalServerError)
	}))
	t.Cleanup(intermediateServer.Close)
	intermediate := &types.Task{
		ID: "intermediate-restart-hint", ProjectID: projectID, Title: "Intermediate", Prompt: "Intermediate context",
		Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: parent.ID,
		LlamaServerURL: intermediateServer.URL, ModelName: "intermediate-model", CurrentThreadID: "thread-intermediate-restart-hint",
	}
	if err := te.store.CreateTask(intermediate); err != nil {
		t.Fatalf("create intermediate: %v", err)
	}
	child := &types.Task{
		ID: "child-restart-hint", ProjectID: projectID, Title: "Child", Prompt: "Extend the parser.",
		Status: types.StatusReview, ExecutionState: types.ExecStateIdle, ParentTaskID: intermediate.ID,
		LlamaServerURL: m.srv.URL, ModelName: "test-model", OperatingMode: types.ModeAct,
		CurrentThreadID: "thread-child-restart-hint", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := te.store.CreateTask(child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	now := time.Now().UTC()
	for _, msg := range []types.TaskMessage{
		{ID: "user-restart-hint", TaskID: child.ID, ThreadID: child.CurrentThreadID, Role: "user", Content: child.Prompt, CreatedAt: now},
		{ID: "assistant-restart-hint", TaskID: child.ID, ThreadID: child.CurrentThreadID, Role: "assistant", Content: "The parser handles both shapes and the documentation.", CreatedAt: now.Add(time.Second)},
		{ID: "hint-restart-hint", TaskID: child.ID, ThreadID: child.CurrentThreadID, Role: "user", Content: buildHint(LoopStatement, ""), IsLoopHint: true, CreatedAt: now.Add(2 * time.Second)},
	} {
		if err := te.store.CreateTaskMessage(&msg); err != nil {
			t.Fatalf("create message: %v", err)
		}
	}

	if err := te.StartTask(projectID, child.ID, StartedByServer); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-m.release:
		default:
			close(m.release)
		}
		_ = te.StopTask(child.ID)
	})

	deadline := time.Now().Add(5 * time.Second)
	for m.answerCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := m.answerCalls.Load(); got != 1 {
		t.Fatalf("root-context answering calls = %d, want 1; a trailing loop hint must not hide the assistant stop", got)
	}
	select {
	case <-m.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not continue after answering the stored statement")
	}

	msgs, err := te.store.TaskMessages(child.ID, child.CurrentThreadID)
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	var answers []string
	for _, msg := range msgs {
		if msg.Role == "advisory" && msg.Kind == advisoryAutoAnswer {
			answers = append(answers, msg.Content)
		}
	}
	if len(answers) != 1 || answers[0] != textStopAnswer {
		t.Fatalf("auto-answer advisories = %#v, want [%q]", answers, textStopAnswer)
	}
	row, err := te.store.TaskByID(child.ID)
	if err != nil {
		t.Fatalf("read child: %v", err)
	}
	if row.Status != types.StatusInProgress || row.ExecutionState != types.ExecStateRunning {
		t.Errorf("task after the answer = %s/%s, want in_progress/running", row.Status, row.ExecutionState)
	}
	close(m.release)
}

func TestAutoAnswer_AncestorStatementStopUsesRootContext(t *testing.T) {
	m := newTextStopMock(true)
	m.statementOnly = true
	defer m.srv.Close()
	run := startTextStopRunWithAncestry(t, m, nil, true)

	select {
	case <-m.reached:
	case <-time.After(10 * time.Second):
		row := run.task(t)
		t.Fatalf("nested statement-only stop did not continue: task=%s/%s, streaming calls=%d, answering calls=%d",
			row.Status, row.ExecutionState, m.streamCalls.Load(), m.answerCalls.Load())
	}
	if got := m.answerCalls.Load(); got != 1 {
		t.Errorf("root-context answering calls = %d, want 1 for a statement without a question mark", got)
	}
	rows := run.autoAnswerRows(t)
	if len(rows) != 1 || rows[0] != textStopAnswer {
		t.Errorf("auto-answer advisories = %#v, want [%q]", rows, textStopAnswer)
	}

	close(m.release)
	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatal("executor did not finish after request_review")
	}
}

func TestAutoAnswer_AskQuestionUsesParentContext(t *testing.T) {
	m := newTextStopMock(true)
	m.askQuestion = true
	defer m.srv.Close()
	run := startTextStopRun(t, m, nil)

	select {
	case <-m.reached:
	case <-time.After(30 * time.Second):
		t.Fatalf("streaming calls = %d, answering calls = %d: ask_question must be answered from the parent context", m.streamCalls.Load(), m.answerCalls.Load())
	}
	if got := m.answerCalls.Load(); got != 1 {
		t.Fatalf("parent-context answering calls = %d, want 1", got)
	}

	msgs, err := run.te.store.TaskMessages(run.setup.task.ID, "thread-1")
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	found := false
	for _, msg := range msgs {
		if msg.Role != "tool_call" || !strings.Contains(msg.ToolCalls, `"ask_question"`) {
			continue
		}
		found = true
		var result struct {
			Output  string `json:"output"`
			Success bool   `json:"success"`
		}
		if err := json.UnmarshalRead(strings.NewReader(msg.ToolResult), &result); err != nil {
			t.Fatalf("decode ask_question result: %v", err)
		}
		if result.Output != textStopAnswer || !result.Success {
			t.Errorf("ask_question result = %+v, want the parent answer with success=true", result)
		}
	}
	if !found {
		t.Fatal("ask_question tool call was not persisted")
	}
	if row := run.task(t); row.Status != types.StatusInProgress || row.ExecutionState != types.ExecStateRunning {
		t.Errorf("task after the answer = %s/%s, want in_progress/running", row.Status, row.ExecutionState)
	}

	close(m.release)
	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatal("executor did not finish after request_review")
	}
}

// TestAutoAnswer_AncestorQuestionUsesRootContext: a nested descendant must not settle in Review
// when its immediate parent cannot answer; the root context supplies both the prompt and endpoint.
func TestAutoAnswer_AncestorQuestionUsesRootContext(t *testing.T) {
	m := newTextStopMock(true)
	m.askQuestion = true
	defer m.srv.Close()
	run := startTextStopRunWithAncestry(t, m, nil, true)

	select {
	case <-m.reached:
	case <-time.After(10 * time.Second):
		row := run.task(t)
		t.Fatalf("nested ask_question was not answered from the root context: task=%s/%s, streaming calls=%d, answering calls=%d",
			row.Status, row.ExecutionState, m.streamCalls.Load(), m.answerCalls.Load())
	}
	if got := m.answerCalls.Load(); got != 1 {
		t.Fatalf("root-context answering calls = %d, want 1", got)
	}

	msgs, err := run.te.store.TaskMessages(run.setup.task.ID, "thread-1")
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	found := false
	for _, msg := range msgs {
		if msg.Role != "tool_call" || !strings.Contains(msg.ToolCalls, `"ask_question"`) {
			continue
		}
		found = true
		var result struct {
			Output  string `json:"output"`
			Success bool   `json:"success"`
		}
		if err := json.UnmarshalRead(strings.NewReader(msg.ToolResult), &result); err != nil {
			t.Fatalf("decode ask_question result: %v", err)
		}
		if result.Output != textStopAnswer || !result.Success {
			t.Errorf("ask_question result = %+v, want the root answer with success=true", result)
		}
	}
	if !found {
		t.Fatal("ask_question tool call was not persisted")
	}
	if row := run.task(t); row.Status != types.StatusInProgress || row.ExecutionState != types.ExecStateRunning {
		t.Errorf("task after the root answer = %s/%s, want in_progress/running", row.Status, row.ExecutionState)
	}

	close(m.release)
	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatal("executor did not finish after request_review")
	}
}

// waitForOutputText reads the row until its Output carries want. The text-only stop settles the run as a
// finish before the answer is tried, so waiting for the status alone would race the explanation.
func waitForOutputText(t *testing.T, run *textStopRun, want string) *types.Task {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last *types.Task
	for time.Now().Before(deadline) {
		last = run.task(t)
		if strings.Contains(last.Output, want) {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task Output = %q, never carried %q", last.Output, want)
	return nil
}

// TestAutoAnswer_TextStopNothingCanAnswerNamesTheCause: a text-only stop whose answering endpoint cannot
// answer rests in Review, and the row says who was missing.
func TestAutoAnswer_TextStopNothingCanAnswerNamesTheCause(t *testing.T) {
	m := newTextStopMock(false)
	m.answerFails = true
	defer m.srv.Close()
	run := startTextStopRun(t, m, nil)

	row := waitForOutputText(t, run, "the parent's context could not answer")
	if !strings.HasPrefix(row.Output, "Waiting for your reply — ") {
		t.Errorf("Output = %q, want it to name who was asked and could not answer", row.Output)
	}
	if row.Status != types.StatusReview || row.ExecutionState != types.ExecStateIdle {
		t.Errorf("task = %s/%s, want review/idle", row.Status, row.ExecutionState)
	}
	if got := m.answerCalls.Load(); got == 0 {
		t.Error("the run parked without asking any endpoint")
	}
	if rows := run.autoAnswerRows(t); len(rows) != 0 {
		t.Errorf("advisory rows with kind %q = %d, want 0", advisoryAutoAnswer, len(rows))
	}
}

// TestAutoAnswer_AskQuestionNothingCanAnswerNamesTheCause: the same for the question stop, which otherwise
// reads as a question nobody was ever asked to answer.
func TestAutoAnswer_AskQuestionNothingCanAnswerNamesTheCause(t *testing.T) {
	m := newTextStopMock(false)
	m.askQuestion = true
	m.answerFails = true
	defer m.srv.Close()
	run := startTextStopRun(t, m, nil)

	row := waitForOutputText(t, run, "the parent's context could not answer")
	if !strings.HasPrefix(row.Output, "Waiting for your reply — ") {
		t.Errorf("Output = %q, want it to name who was asked and could not answer", row.Output)
	}
	if row.Status != types.StatusReview || row.ExecutionState != types.ExecStateIdle {
		t.Errorf("task = %s/%s, want review/idle", row.Status, row.ExecutionState)
	}
}

// TestAutoAnswer_PersonStartedStopKeepsItsOwnWording: the explanation is for a run nobody started. A run
// begun by a click has its person, and its row says only what it always said.
func TestAutoAnswer_PersonStartedStopKeepsItsOwnWording(t *testing.T) {
	m := newTextStopMock(false)
	m.askQuestion = true
	m.answerFails = true
	defer m.srv.Close()
	run := startTextStopRun(t, m, func(task *types.Task) { task.Autostarted = false })

	if row := waitForStatus(t, run, types.StatusReview); row == nil {
		t.Fatal("task never reached review")
	}
	time.Sleep(500 * time.Millisecond)
	if got := m.answerCalls.Load(); got != 0 {
		t.Errorf("answering calls = %d, want 0 for a person-started run", got)
	}
	if row := run.task(t); strings.Contains(row.Output, "Waiting for your reply") {
		t.Errorf("Output = %q, want the plain review wording", row.Output)
	}
}

// TestAnswerTextStopCause: the cause beside an unanswered text-only stop, by the reason it went unanswered.
func TestAnswerTextStopCause(t *testing.T) {
	const answerableProse = "The parser handles both shapes and the documentation."
	for _, tc := range []struct {
		name      string
		prose     string // answerableProse when empty
		mutate    func(*types.Task)
		wantCause string
	}{
		{
			name:      "an endpoint that cannot answer is named",
			wantCause: "the parent's context could not answer",
		},
		{
			name:      "a run with no ancestor has no context",
			mutate:    func(task *types.Task) { task.ParentTaskID = "" },
			wantCause: "this run has no parent context to answer from",
		},
		{name: "a person-started run has its person", mutate: func(task *types.Task) { task.Autostarted = false }},
		{name: "a plan ends for its approval", mutate: func(task *types.Task) { task.OperatingMode = types.ModePlan }},
		{name: "an exploration ends with its report", mutate: func(task *types.Task) { task.OperatingMode = types.ModeExplore }},
		{name: "a stop that said nothing has nothing to answer", prose: "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prose := tc.prose
			if prose == "" {
				prose = answerableProse
			}
			te, parent, child := setupAutoAnswerTasks(t)
			dead := newAnswerEndpoint(t, "", true)
			parent.LlamaServerURL, parent.ModelName = dead.URL(), "dead-parent-model"
			child.LlamaServerURL, child.ModelName = dead.URL(), "dead-subtask-model"
			if tc.mutate != nil {
				tc.mutate(child)
			}
			if err := te.store.UpdateTask(parent); err != nil {
				t.Fatalf("update parent: %v", err)
			}
			if err := te.store.UpdateTask(child); err != nil {
				t.Fatalf("update child: %v", err)
			}

			setup := &taskExecSetup{task: child, projectID: child.ProjectID, ctx: t.Context()}
			answered, cause := te.answerTextStop(setup, &loopContext{}, prose)
			if answered {
				t.Fatal("answerTextStop answered with no usable endpoint")
			}
			if tc.wantCause == "" {
				if cause != "" {
					t.Errorf("cause = %q, want none: a person answers this stop by design", cause)
				}
				return
			}
			if !strings.Contains(cause, tc.wantCause) {
				t.Errorf("cause = %q, want it to say %q", cause, tc.wantCause)
			}
		})
	}
}
