package exec

// Context-summarization tests for the LLM-facing contract: the summary reaches the model through the
// system prompt, never through the summarization marker (buildLLMContext drops the marker along with every
// message the summary replaced). A mid-run auto-summary therefore refreshes the live system prompt, and the
// persisted row produces the same context in a freshly started process.

import (
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"mike/backend/types"
)

// chdirRepoRoot makes prompts/summarize.tmpl and prompts/base.tmpl resolvable from the working directory,
// mirroring how the running server resolves them.
//
// This is the rule for every prompt test in the package — here, chdirToRepoRoot, setupAutoAnswerTasks
// and startTextStopRun: the calling test does not call t.Parallel(). The working directory is process-wide
// and template resolution reads it on every render (prompts.resolvePromptDir), so another test's restore
// moves it mid-turn and the failure reads "open prompts/summarize.tmpl: no such file or directory".
func chdirRepoRoot(t *testing.T) {
	t.Helper()
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	oldwd, _ := os.Getwd()
	if err := os.Chdir(repoRoot); err != nil {
		t.Fatalf("chdir to repo root: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })
}

// mockSummarySeqLLM answers each non-streaming call (context summarization) with the
// next summary in seq, so consecutive summarizations are distinguishable.
func mockSummarySeqLLM(seq ...string) *httptest.Server {
	var mu sync.Mutex
	n := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		mu.Lock()
		idx := n
		if n < len(seq) {
			n++
		}
		mu.Unlock()
		text := fmt.Sprintf("SUMMARY-UNUSED-%d", idx)
		if idx < len(seq) {
			text = seq[idx]
		}
		encoded, _ := json.Marshal(text)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, encoded)
	}))
}

// answerCompactionHint persists the assistant response that lets a deferred compaction proceed.
func answerCompactionHint(t *testing.T, te *TaskExecutor, setup *taskExecSetup, lc *loopContext, content string) {
	t.Helper()
	answered, pending := compactionHintStatus(lc.messages, setup.task.ID)
	if !pending || answered {
		t.Fatalf("compaction hint is not waiting for an answer (answered=%t pending=%t)", answered, pending)
	}
	lc.messages = append(lc.messages, types.ChatMessage{Role: "assistant", Content: content})
	row := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: row.id, TaskID: setup.task.ID, ThreadID: setup.task.CurrentThreadID,
		Role: "assistant", Content: content, CreatedAt: row.at,
	}); err != nil {
		t.Fatalf("persist compaction hint answer: %v", err)
	}
}

// summarizeSetup wires a task whose context sits above the auto-summarize threshold
// (92 % of a 10 000-token window against the default 90 % setting).
func summarizeSetup(t *testing.T, summaries ...string) (*TaskExecutor, *taskExecSetup, *loopContext, *types.Project) {
	t.Helper()
	te := newTestExecutor(t)
	te.gate = NewConcurrencyGate()
	s := te.store
	proj := createProject(t, s, "proj-sum-ctx-"+t.Name(), "Sum Ctx")
	server := mockSummarySeqLLM(summaries...)
	t.Cleanup(server.Close)

	now := time.Now().UTC()
	task := &types.Task{
		ID: "sum-ctx-" + t.Name(), ProjectID: proj.ID, Title: "Sum ctx",
		Status: types.StatusReview, ExecutionState: types.ExecStateIdle, OperatingMode: "act",
		LlamaServerURL: server.URL, ModelName: "test-model",
		CurrentThreadID: "thread-1", CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	cw := 10000
	lc := &loopContext{
		messages: []types.ChatMessage{
			{Role: "system", Content: "STALE PROMPT — NO SUMMARY"},
			{Role: "user", Content: "original request"},
			{Role: "assistant", Content: "did work"},
		},
		contextWindow: &cw,
		usage:         &types.ChatUsage{PromptTokens: 9200},
		detector:      newLoopDetector(),
		mc:            &modelConfig{serverURL: server.URL, modelName: "test-model"},
	}
	setup := &taskExecSetup{
		task: task, project: proj, projectID: proj.ID, ctx: t.Context(),
		serverURL: server.URL, modelName: "test-model", worktreePath: t.TempDir(),
	}
	return te, setup, lc, proj
}

// TestMaybeAutoSummarize_SummaryReachesLLMContext: after auto-summarization feeds the compressed
// context back to the LLM, the request must carry the summary (in the system prompt) next to the
// reproduction of the cut point and the injected "Proceed".
func TestMaybeAutoSummarize_SummaryReachesLLMContext(t *testing.T) {
	chdirRepoRoot(t)
	te, setup, lc, _ := summarizeSetup(t, "SUMMARY-ONE: build the widget")

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	if _, pending := compactionHintStatus(lc.messages, setup.task.ID); !pending {
		t.Fatal("the threshold did not persist a compaction hint")
	}
	answerCompactionHint(t, te, setup, lc, "notes written")
	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)

	if !strings.Contains(lc.messages[0].Content, "SUMMARY-ONE") {
		t.Fatalf("system message does not embed the new summary:\n%s", lc.messages[0].Content)
	}
	if strings.Contains(lc.messages[0].Content, "STALE PROMPT") {
		t.Fatal("system message still carries the pre-summary prompt")
	}

	sent := buildLLMContext(lc.messages)
	if len(sent) != 3 {
		t.Fatalf("expected [system, context_cut note, user \"Proceed\"], got %d messages: %+v", len(sent), sent)
	}
	if sent[0].Role != "system" || !strings.Contains(sent[0].Content, "SUMMARY-ONE") {
		t.Fatalf("system message sent to the LLM lacks the summary: %+v", sent[0])
	}
	if sent[1].Role != "advisory" || !strings.Contains(sent[1].Content, "context limit") {
		t.Fatalf("the cut point was not reproduced to the model: role=%q content=%.120q", sent[1].Role, sent[1].Content)
	}
	if !strings.Contains(sent[1].Content, "did work") {
		t.Error("the reproduction sent with the summary does not carry the turn it replaced")
	}
	if sent[2].Role != "user" || sent[2].Content != "Proceed" {
		t.Fatalf("expected the injected Proceed, got role=%q content=%q", sent[2].Role, sent[2].Content)
	}
	for _, m := range sent {
		if m.Role == "summarization" {
			t.Fatal("the summarization marker itself must not be sent (the summary lives in the system prompt)")
		}
	}
}

// TestMaybeAutoSummarize_RestartResumesWithSameSummary covers the operator-level
// requirement: the DB is written first, so a server restarted at any point rebuilds
// the same context — including the newest summary — from the persisted rows.
func TestMaybeAutoSummarize_RestartResumesWithSameSummary(t *testing.T) {
	chdirRepoRoot(t)
	te, setup, lc, proj := summarizeSetup(t, "SUMMARY-PERSISTED")

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	answerCompactionHint(t, te, setup, lc, "notes written")
	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)

	rows, err := te.store.TaskMessages(setup.task.ID, "thread-1")
	if err != nil {
		t.Fatalf("get task messages: %v", err)
	}
	summaryRow, proceedRow := -1, -1
	for i, m := range rows {
		switch {
		case m.Role == "summarization":
			summaryRow = i
		case m.Role == "user" && m.Content == "Proceed":
			proceedRow = i
		}
	}
	if summaryRow < 0 {
		t.Fatal("summarization row was not persisted")
	}
	if proceedRow >= 0 && proceedRow < summaryRow {
		t.Fatalf("Proceed row (index %d) precedes the summary row (index %d): a restart between them loses the summary", proceedRow, summaryRow)
	}

	// Fresh process: rebuild the conversation from the DB, exactly as a restart does.
	reloaded, err := te.store.TaskByID(setup.task.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	restarted := buildLLMContext(buildMessagesFromDB(reloaded, rows, setup.worktreePath, promptScope{projectName: proj.Name}))
	if len(restarted) == 0 || restarted[0].Role != "system" {
		t.Fatalf("rebuilt context has no system message: %+v", restarted)
	}
	if !strings.Contains(restarted[0].Content, "SUMMARY-PERSISTED") {
		t.Fatalf("rebuilt system message lacks the summary:\n%s", restarted[0].Content)
	}
	// The live prompt and the rebuilt one must carry the same summary.
	if !strings.Contains(lc.messages[0].Content, "SUMMARY-PERSISTED") {
		t.Fatal("live system message lacks the summary the restart would load")
	}
}

// TestComposeSystemPrompt_SandboxCwd guards the extraction of the prompt assembly:
// a sandboxed task sees the container mount as its working directory and the host
// worktree path appears nowhere in its prompt, while the host path survives in the
// non-sandboxed prompt.
func TestComposeSystemPrompt_SandboxCwd(t *testing.T) {
	chdirRepoRoot(t)
	task := &types.Task{OperatingMode: "act"}

	host := composeSystemPrompt(task, "/host/worktree", promptScope{projectName: "proj", sandboxEnabled: false}, "S")
	if !strings.Contains(host, "/host/worktree") {
		t.Fatalf("host prompt lost the worktree path:\n%s", host)
	}
	// The refusal is this project's mount, not the mount root: a skill listing writes the checkout's own
	// absolute path into the prompt, so on a host whose home *is* the mount root a bare-root refusal
	// rejects a true path rather than an advertised mount.
	if strings.Contains(host, "/home/sandbox/proj") {
		t.Fatalf("non-sandboxed prompt mentions the sandbox mount:\n%s", host)
	}

	sandboxed := composeSystemPrompt(task, "/host/worktree", promptScope{projectName: "proj", sandboxEnabled: true}, "S")
	if !strings.Contains(sandboxed, "/home/sandbox/proj") {
		t.Fatalf("sandboxed prompt lacks the container cwd:\n%s", sandboxed)
	}
	if strings.Contains(sandboxed, "/host/worktree") {
		t.Fatalf("sandboxed prompt carries the host worktree path:\n%s", sandboxed)
	}
}

// TestFormatChatHistory_ToolCallLines covers the history a summarizer is handed, which renders a tool
// call through the same wording but its own prefixes: the line names what the call produced, and a
// failure carries the provider's error rather than a bare "unsuccessful".
func TestFormatChatHistory_ToolCallLines(t *testing.T) {
	t.Parallel()
	const taskArgs = `{"task_id":"frost-amber-quartz","title":"New title"}`

	for _, tc := range []struct {
		name     string
		tool     string
		args     string
		result   string
		contains []string
		absent   []string
	}{
		{
			name: "a created task is named by id and title", tool: "create_task", args: `{"title":"New task"}`,
			result:   `{"task_id":"frost-amber-quartz","title":"New task"}`,
			contains: []string{"I used the create_task tool to create task ID: frost-amber-quartz, title: New task"},
			absent:   []string{"which was"},
		},
		{
			name: "a failed create quotes the error", tool: "create_task", args: `{"title":"Bad task"}`,
			result:   "error: invalid project",
			contains: []string{"but was unsuccessful. Error: error: invalid project"},
		},
		{
			name: "an edited task is named by id and title", tool: "edit_task", args: taskArgs,
			result:   `{"task_id":"frost-amber-quartz","title":"New title","status":"updated"}`,
			contains: []string{"I used the edit_task tool to edit task ID: frost-amber-quartz, title: New title"},
		},
		{
			name: "a failed edit quotes the error", tool: "edit_task", args: taskArgs,
			result: "tool edit_task failed: task frost-amber-quartz not found",
			contains: []string{
				"I used the edit_task tool to edit but was unsuccessful. Error:",
				"task frost-amber-quartz not found",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages := []types.ChatMessage{
				chatMsg("system", "system prompt"),
				chatMsg("user", "do the thing"),
				asstWithCall("call_1", tc.tool, tc.args),
				toolAnswer("call_1", tc.result),
			}
			history := formatChatHistory(messages, false)
			for _, want := range tc.contains {
				if !strings.Contains(history, want) {
					t.Errorf("chat history missing %q. Got:\n%s", want, history)
				}
			}
			for _, notWant := range tc.absent {
				if strings.Contains(history, notWant) {
					t.Errorf("chat history contains %q. Got:\n%s", notWant, history)
				}
			}
		})
	}
}

func TestExtractPrevSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		messages []types.ChatMessage
		want     string
	}{
		{
			name:     "no summary",
			messages: []types.ChatMessage{{Role: "system", Content: "you are a helper"}},
			want:     "",
		},
		{
			name: "assistant messages are not summaries",
			messages: []types.ChatMessage{
				{Role: "system", Content: "you are a helper"},
				{Role: "assistant", Content: "not a summary"},
			},
			want: "",
		},
		{
			name: "picks the summary",
			messages: []types.ChatMessage{
				{Role: "system", Content: "you are a helper"},
				{Role: "user", Content: "hello"},
				{Role: "assistant", Content: "hi there"},
				{Role: "summarization", Content: "The user asked about Go generics"},
				{Role: "user", Content: "tell me more"},
			},
			want: "The user asked about Go generics",
		},
		{
			name: "most recent summary wins",
			messages: []types.ChatMessage{
				{Role: "system", Content: "you are a helper"},
				{Role: "summarization", Content: "first summary"},
				{Role: "user", Content: "more stuff"},
				{Role: "summarization", Content: "second summary"},
			},
			want: "second summary",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractPrevSummary(tc.messages); got != tc.want {
				t.Errorf("extractPrevSummary() = %q, want %q", got, tc.want)
			}
		})
	}
}

// callMsg is the tool call an assistant row carries.
func callMsg(id, name, args string) types.ToolCallMsg {
	return types.ToolCallMsg{
		ID: id, Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: name, Arguments: args},
	}
}

// TestBuildLLMContext covers what a summarization request is priced from. The summary row is the cut:
// everything at or before it is dropped, because the summary replaces it in the system prompt, so a stale
// or an early boundary would either resend the history or drop the answer the model still needs. Nothing
// that never came from a summarization row counts as one, and a request_review turn stays whole — dropping
// it is what makes a run ask to be reviewed again.
func TestBuildLLMContext(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		messages  []types.ChatMessage
		want      []types.ChatMessage
		wantTools []string
	}{
		{
			name:     "no summary sends the conversation as it stands",
			messages: []types.ChatMessage{chatMsg("system", "system prompt"), chatMsg("user", "hello"), chatMsg("assistant", "hi")},
			want:     []types.ChatMessage{chatMsg("system", "system prompt"), chatMsg("user", "hello"), chatMsg("assistant", "hi")},
		},
		{
			name: "the summary and everything before it are dropped",
			messages: []types.ChatMessage{
				chatMsg("system", "system prompt"),
				chatMsg("user", "old message 1"), chatMsg("assistant", "old response 1"),
				chatMsg("user", "old message 2"), chatMsg("assistant", "old response 2"),
				chatMsg("summarization", "summary of conversation"),
				chatMsg("user", "new message"), chatMsg("assistant", "new response"),
			},
			want: []types.ChatMessage{chatMsg("system", "system prompt"), chatMsg("user", "new message"), chatMsg("assistant", "new response")},
		},
		{
			name: "only the newest summary cuts",
			messages: []types.ChatMessage{
				chatMsg("system", "system prompt"),
				chatMsg("user", "very old message"), chatMsg("assistant", "very old response"),
				chatMsg("summarization", "first summary"),
				chatMsg("user", "mid message"), chatMsg("assistant", "mid response"),
				chatMsg("summarization", "second summary (includes first)"),
				chatMsg("user", "latest message"),
			},
			want: []types.ChatMessage{chatMsg("system", "system prompt"), chatMsg("user", "latest message")},
		},
		{
			name: "a pre-summary tool call goes with the conversation the summary replaced",
			messages: []types.ChatMessage{
				chatMsg("system", "system prompt"),
				chatMsg("user", "do something"),
				{Role: "assistant", Content: "ok", ToolCalls: []types.ToolCallMsg{callMsg("call1", "bash", "{}")}},
				toolAnswer("call1", "output"),
				chatMsg("summarization", "summary"),
				chatMsg("user", "done"),
			},
			want: []types.ChatMessage{chatMsg("system", "system prompt"), chatMsg("user", "done")},
		},
		{
			name: "a request_review turn stays",
			messages: []types.ChatMessage{
				chatMsg("system", "system prompt"),
				chatMsg("user", "fix the bug"),
				{Role: "assistant", Content: "I'll fix it", ToolCalls: []types.ToolCallMsg{callMsg("call1", "read_file", `{"path":"foo.go"}`)}},
				toolAnswer("call1", "file contents"),
				{Role: "assistant", Content: "Task done!", ToolCalls: []types.ToolCallMsg{callMsg("call2", "request_review", `{"summary":"fixed"}`)}},
				chatMsg("user", "now do something else"),
				chatMsg("assistant", "working on it"),
			},
			want: []types.ChatMessage{
				chatMsg("system", "system prompt"), chatMsg("user", "fix the bug"),
				{Role: "assistant", Content: "I'll fix it"}, {Role: "tool", Content: "file contents"},
				{Role: "assistant", Content: "Task done!"}, chatMsg("user", "now do something else"),
				chatMsg("assistant", "working on it"),
			},
			wantTools: []string{"request_review"},
		},
		{
			name: "an assistant row mixing a command with request_review stays whole",
			messages: []types.ChatMessage{
				chatMsg("system", "system prompt"),
				chatMsg("user", "fix and complete"),
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{
					callMsg("call1", "bash", `{"command":"git status"}`),
					callMsg("call2", "request_review", `{"summary":"done"}`),
				}},
				toolAnswer("call1", "result"),
				toolAnswer("call2", "completed"),
				chatMsg("user", "next"),
			},
			want: []types.ChatMessage{
				chatMsg("system", "system prompt"), chatMsg("user", "fix and complete"),
				{Role: "assistant", Content: ""}, {Role: "tool", Content: "result"},
				{Role: "tool", Content: "completed"}, chatMsg("user", "next"),
			},
			wantTools: []string{"bash", "request_review"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := buildLLMContext(tc.messages)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d messages, want %d: %+v", len(got), len(tc.want), got)
			}
			for i, want := range tc.want {
				if got[i].Role != want.Role || got[i].Content != want.Content {
					t.Errorf("message[%d] = %s:%q, want %s:%q", i, got[i].Role, got[i].Content, want.Role, want.Content)
				}
			}
			present := map[string]bool{}
			for _, m := range got {
				if m.Role == "summarization" {
					t.Errorf("a summarization row reached the conversation: %q", m.Content)
				}
				for _, call := range m.ToolCalls {
					present[call.Function.Name] = true
				}
			}
			for _, name := range tc.wantTools {
				if !present[name] {
					t.Errorf("the %s tool call was dropped", name)
				}
			}
		})
	}
}

// TestShouldSummarize covers the auto-summarization trigger. The boundary rows are the
// point: the threshold is inclusive (>=), so exactly 90% triggers, and an unusable window
// or threshold never triggers and never disables itself — an out-of-range threshold falls
// back to the 90% default rather than being trusted.
func TestShouldSummarize(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		tokens    int
		window    int
		threshold int
		want      bool
	}{
		{name: "below threshold", tokens: 100, window: 32768, threshold: 90, want: false},
		{name: "exactly at threshold", tokens: 90, window: 100, threshold: 90, want: true},
		{name: "above threshold", tokens: 92, window: 100, threshold: 90, want: true},
		{name: "zero window never triggers", tokens: 100, window: 0, threshold: 90, want: false},
		{name: "custom threshold, above", tokens: 60, window: 100, threshold: 50, want: true},
		{name: "custom threshold, below", tokens: 40, window: 100, threshold: 50, want: false},
		// An unset (0) or out-of-range threshold falls back to the 90% default, so the 90%
		// sample must still trigger.
		{name: "unset threshold uses the default", tokens: 90, window: 100, threshold: 0, want: true},
		{name: "out-of-range threshold uses the default", tokens: 90, window: 100, threshold: 150, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldSummarize(tc.tokens, tc.window, tc.threshold); got != tc.want {
				t.Errorf("shouldSummarize(%d tokens, %d window, %d%%) = %v, want %v",
					tc.tokens, tc.window, tc.threshold, got, tc.want)
			}
		})
	}
}

func TestContextTokensUsed_RealUsagePreferred(t *testing.T) {
	t.Parallel()
	lc := &loopContext{
		usage: &types.ChatUsage{PromptTokens: 8000, CompletionTokens: 2000},
	}
	if got := contextTokensUsed(lc); got != 10000 {
		t.Errorf("contextTokensUsed should prefer real usage, got %d", got)
	}
}

func TestContextTokensUsed_HeuristicFallback(t *testing.T) {
	t.Parallel()
	// With no reported usage, the estimate falls back to a count of the messages.
	lc := &loopContext{
		messages: []types.ChatMessage{
			{Role: "system", Content: "system prompt"},
			{Role: "user", Content: "hello"},
		},
	}
	got := contextTokensUsed(lc)
	if got <= 0 {
		t.Errorf("contextTokensUsed fallback should estimate > 0 tokens, got %d", got)
	}
}

// mockSummarizeLLM returns an httptest server that answers a non-streaming chat
// completion (used by summarization) with a fixed summary.
func mockSummarizeLLM() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"summary text"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
}

// TestMaybeAutoSummarize covers the usage trigger end to end against a summarizing provider: a
// conversation past the threshold of its reported window is compacted, the "Proceed" that feeds the
// compressed context back to the model is appended and stored only when the loop is about to ask again,
// and a conversation under the threshold is left exactly as it was.
func TestMaybeAutoSummarize(t *testing.T) {
	// Summarization renders prompts/summarize.tmpl from the working directory, so the test runs from the
	// repo root.
	chdirToRepoRoot(t)

	for _, tc := range []struct {
		name         string
		promptTokens int
		proceed      proceedRow
		wantSummary  bool
		wantProceed  bool
	}{
		{"below the threshold nothing happens", 5000, compactionOnly, false, false},
		{"above the threshold, not fed back", 9200, compactionOnly, true, false},
		{"above the threshold, fed back to the loop", 9200, nextCallProceeds, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := newTestExecutor(t)
			te.gate = NewConcurrencyGate()
			s := te.store
			proj := createProject(t, s, "proj-sum-"+strings.ReplaceAll(tc.name, " ", "-"), "Sum")

			server := mockSummarizeLLM()
			defer server.Close()

			now := time.Now().UTC()
			taskID := "sum-" + fmt.Sprint(tc.promptTokens) + "-" + fmt.Sprint(tc.proceed)
			task := &types.Task{
				ID:              taskID,
				ProjectID:       proj.ID,
				Title:           "Sum task",
				Status:          types.StatusReview,
				ExecutionState:  types.ExecStateIdle,
				LlamaServerURL:  server.URL,
				ModelName:       "test-model",
				CurrentThreadID: "thread-1",
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			if err := s.CreateTask(task); err != nil {
				t.Fatalf("create task: %v", err)
			}

			// The provider's own count of the conversation, against a 10000-token window.
			cw := 10000
			lc := &loopContext{
				messages:      []types.ChatMessage{{Role: "user", Content: "hello"}},
				contextWindow: &cw,
				usage:         &types.ChatUsage{PromptTokens: tc.promptTokens, CompletionTokens: 0},
				detector:      newLoopDetector(),
				mc:            &modelConfig{serverURL: server.URL, modelName: "test-model"},
			}
			setup := &taskExecSetup{
				task:      task,
				projectID: proj.ID,
				ctx:       t.Context(),
				serverURL: server.URL,
				modelName: "test-model",
			}

			te.summarize.maybeAutoSummarize(setup, lc, "test-model", tc.proceed)

			hintStored, summaryBeforeHint := false, false
			for _, m := range lc.messages {
				if m.Role == "user" && m.Content == compactionHintText(task.ID) {
					hintStored = true
				}
				if m.Role == "summarization" {
					summaryBeforeHint = true
				}
			}
			if tc.wantSummary != hintStored {
				t.Fatalf("compaction hint = %t, want %t", hintStored, tc.wantSummary)
			}
			if summaryBeforeHint {
				t.Fatal("the threshold compacted before the hint had a turn")
			}
			if tc.wantSummary {
				answerCompactionHint(t, te, setup, lc, "notes written")
				te.summarize.maybeAutoSummarize(setup, lc, "test-model", tc.proceed)
			}

			summaryIdx, proceedIdx, proceedStored := -1, -1, false
			for i, m := range lc.messages {
				if m.Role == "summarization" {
					summaryIdx = i
				}
				if m.Role == "user" && m.Content == "Proceed" {
					proceedIdx = i
				}
			}
			msgs, err := s.TaskMessages(task.ID, "thread-1")
			if err != nil {
				t.Fatalf("get messages: %v", err)
			}
			for _, m := range msgs {
				if m.Role == "user" && m.Content == "Proceed" {
					proceedStored = true
				}
			}

			if tc.wantSummary != (summaryIdx >= 0) {
				t.Fatalf("summarization row = %t, want %t (prompt_tokens %d of %d)",
					summaryIdx >= 0, tc.wantSummary, tc.promptTokens, cw)
			}
			if !tc.wantSummary {
				return
			}
			// The Proceed, when there is one, is last: it follows the summary and the reproduction
			// of what the summary dropped.
			if tc.wantProceed != (proceedIdx >= 0) || tc.wantProceed != proceedStored {
				t.Errorf("the Proceed message: in memory = %t, stored = %t, want both = %t",
					proceedIdx >= 0, proceedStored, tc.wantProceed)
			}
			if tc.wantProceed && summaryIdx > len(lc.messages)-2 {
				t.Errorf("expected rows after the summary, got %d messages with summary at index %d",
					len(lc.messages), summaryIdx)
			}
			if task.Summarizing {
				t.Error("Summarizing flag should be cleared on the caller's task after summarization")
			}
		})
	}
}

// TestFormatChatHistory_ReasoningOnlyWithToolCalls renders an assistant row with no text content as the
// "I used the X tool to..." line its tool call carries.
func TestFormatChatHistory_ReasoningOnlyWithToolCalls(t *testing.T) {
	t.Parallel()
	messages := []types.ChatMessage{
		{Role: "system", Content: "system prompt"},
		{Role: "user", Content: "Read a file"},
		{Role: "assistant", Content: "", ReasoningContent: "Let me check the file", ToolCalls: []types.ToolCallMsg{
			{ID: "call_1", Type: "function"},
		}},
		{Role: "tool", Content: "file contents", ToolCallID: "call_1"},
	}
	messages[2].ToolCalls[0].Function.Name = "read_file"
	messages[2].ToolCalls[0].Function.Arguments = `{"path":"foo.txt"}`

	history := formatChatHistory(messages, false)

	if !strings.Contains(history, "I used the read_file tool") {
		t.Errorf("chat history missing tool use line. Got:\n%s", history)
	}
	if !strings.Contains(history, "Assistant:") {
		t.Errorf("chat history missing Assistant prefix. Got:\n%s", history)
	}
	if !strings.Contains(history, "User: Read a file") {
		t.Errorf("chat history missing user message. Got:\n%s", history)
	}
}
