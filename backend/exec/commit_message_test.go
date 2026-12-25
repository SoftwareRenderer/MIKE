package exec

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"mike/backend/httputil"
	"mike/backend/prompts"
	"mike/backend/types"
)

// stubAgentLister implements config.AgentProviderLister with a fixed set of
// registry-discovered agent providers.
type stubAgentLister struct{ providers []types.Provider }

func (s stubAgentLister) ToProviders() []types.Provider { return s.providers }

// TestUtilityTarget is where a utility call (the commit-message route in backend/api, an
// automated answer here) gets its provider: the configured utility pair when one is named, the
// task's own endpoint when nobody is, and the agent registry when the name belongs to an extension.
func TestUtilityTarget(t *testing.T) {
	t.Parallel()
	const taskURL, taskModel = "http://task-url:8010/v1", "task-model"
	tests := []struct {
		name   string
		config *types.Config
		agents []types.Provider
		url    string
		model  string
		wantOK bool
	}{
		{
			name: "the configured utility pair answers",
			config: &types.Config{
				Providers: []types.Provider{
					{Name: "worker", URL: "http://worker:8010/v1", Models: []types.ModelConfig{{Name: "chat-model"}}},
					{Name: "utility", URL: "http://utility:8010/v1", Models: []types.ModelConfig{{Name: "cheap-model"}}},
				},
				WorkerProvider:  "worker",
				WorkerModel:     "chat-model",
				UtilityProvider: "utility",
				UtilityModel:    "cheap-model",
			},
			url:    "http://utility:8010/v1",
			model:  "cheap-model",
			wantOK: true,
		},
		{
			name: "with no utility named the task's own endpoint answers",
			config: &types.Config{
				Providers: []types.Provider{{Name: "worker", URL: "http://worker:8010/v1"}},
			},
			url:   taskURL,
			model: taskModel,
		},
		{
			name: "an agent provider comes from the registry, not the provider list",
			config: &types.Config{
				UtilityProvider: "pi",
				UtilityModel:    "pi",
			},
			agents: []types.Provider{{Name: "pi", Kind: "agent", URL: "agent://pi"}},
			url:    "agent://pi",
			model:  "pi",
			wantOK: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestExecutor(t)
			if tc.agents != nil {
				e.configStore.SetAgentRegistry(stubAgentLister{providers: tc.agents})
			}
			if err := e.configStore.UpdateConfig(tc.config); err != nil {
				t.Fatalf("update config: %v", err)
			}

			url, model, ok := e.utilityTarget(&types.Task{ID: "task-1", LlamaServerURL: taskURL, ModelName: taskModel})
			if ok != tc.wantOK {
				t.Errorf("ok = %v, want %v", ok, tc.wantOK)
			}
			if url != tc.url {
				t.Errorf("url = %q, want %q", url, tc.url)
			}
			if model != tc.model {
				t.Errorf("model = %q, want %q", model, tc.model)
			}
		})
	}
}

// ResolveUtilityTarget is utilityTarget with the `ok` dropped, so the cases above are its behaviour.
// Its callers are the commit-message route in backend/api and automatedAnswers here.

// TestCollectUniqueModels names the models a thread ran with: one line each, in first-seen order,
// and a row that reported no model contributes nothing.
func TestCollectUniqueModels(t *testing.T) {
	t.Parallel()
	assistant := func(models ...string) []types.TaskMessage {
		var msgs []types.TaskMessage
		for _, m := range models {
			msgs = append(msgs, types.TaskMessage{Role: "assistant", ModelName: m})
		}
		return msgs
	}
	tests := []struct {
		name string
		msgs []types.TaskMessage
		want []string
	}{
		{"no rows", nil, nil},
		{"duplicates collapse to their first appearance", assistant("gpt-4o", "gpt-4o", "claude-3.5", "gpt-4o", "llama-3"), []string{"gpt-4o", "claude-3.5", "llama-3"}},
		{"a row that reported no model is skipped", assistant("", "gpt-4o", "", "claude-3.5"), []string{"gpt-4o", "claude-3.5"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectUniqueModels(tc.msgs)
			if !slices.Equal(got, tc.want) {
				t.Errorf("models = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBuildAssistedBy writes one trailer per contributing model. A namespaced model id is one
// name: the prefix tells apart two models the provider would otherwise report identically.
func TestBuildAssistedBy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		line   string
		models []string
		want   string
	}{
		{
			name:   "a namespaced model id keeps its prefix",
			models: []string{"org/model"},
			want:   "\n\nAssisted-by: MIKE:org/model",
		},
		{
			name:   "a prefixed and a bare name are two models",
			models: []string{"org/model", "model"},
			want:   "\n\nAssisted-by: MIKE:org/model\nAssisted-by: MIKE:model",
		},
		{
			name:   "every contributing model gets its own line",
			models: []string{"gpt-4o", "claude-3.5", "llama-3"},
			want:   "\n\nAssisted-by: MIKE:gpt-4o\nAssisted-by: MIKE:claude-3.5\nAssisted-by: MIKE:llama-3",
		},
		{
			name:   "the project's own line stands in place of every model line",
			line:   "Co-authored-by: Jane <jane@example.com>",
			models: []string{"gpt-4o", "claude-3.5"},
			want:   "\n\nCo-authored-by: Jane <jane@example.com>",
		},
		{
			name: "the project's own line needs no model to be written",
			line: "Assisted-by: MyTool:v2",
			want: "\n\nAssisted-by: MyTool:v2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildAssistedBy(tc.line, tc.models); got != tc.want {
				t.Errorf("buildAssistedBy(%q, %q) = %q, want %q", tc.line, tc.models, got, tc.want)
			}
		})
	}
}

// TestBuildCommitMessageWithAssistedBy keeps the generated body byte-for-byte and appends one
// trailer per model; with no model and no line the message is returned untouched.
func TestBuildCommitMessageWithAssistedBy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		body   string
		line   string
		models []string
		want   string
	}{
		{"one model", "Fix bug", "", []string{"gpt-4o"}, "Fix bug\n\nAssisted-by: MIKE:gpt-4o"},
		{"two models", "Add feature", "", []string{"gpt-4o", "claude-3.5"},
			"Add feature\n\nAssisted-by: MIKE:gpt-4o\nAssisted-by: MIKE:claude-3.5"},
		{"no model leaves the message alone", "Fix bug", "", nil, "Fix bug"},
		{"a multi-paragraph body is preserved", "Fix bug\n\nDetailed explanation of the fix",
			"", []string{"gpt-4o"}, "Fix bug\n\nDetailed explanation of the fix\n\nAssisted-by: MIKE:gpt-4o"},
		{"the project's own line is appended verbatim", "Fix bug", "Assisted-by: MyTool:v2",
			[]string{"gpt-4o"}, "Fix bug\n\nAssisted-by: MyTool:v2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildCommitMessageWithAssistedBy(tc.body, tc.line, tc.models); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// commitTrailerExecutor builds an executor whose utility model answers with the given label (or fails),
// over a project with the given answer to the Assisted-by line and the line it wrote for itself. It chdirs
// for the reason at chdirRepoRoot: the generator renders prompts/commit_message.tmpl.
func commitTrailerExecutor(t *testing.T, commitAssistedBy *bool, assistedByLine string, label string, callErr error) (*TaskExecutor, *types.Task) {
	t.Helper()
	chdirRepoRoot(t)
	te, s := newTestExecutorWithStore(t)
	now := time.Now().UTC()
	project := &types.Project{ID: "proj-trailer", Name: "trailer", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now, CommitAssistedBy: commitAssistedBy, CommitAssistedByLine: assistedByLine}
	if err := s.CreateProject(project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &types.Task{ID: "task-trailer", ProjectID: project.ID, Title: "Fix the parser", ModelName: "worker-model", Status: types.StatusInProgress}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	te.merge.utilityTarget = func(*types.Task) (string, string, bool) { return "http://utility.test/v1", "utility-model", true }
	te.merge.chatCompletion = func(context.Context, string, string, []types.ChatMessage, *ChatCompletionOpts) (*types.ChatUsage, string, error) {
		return nil, label, callErr
	}
	return te, task
}

// TestGenerateCommitMessage_AssistedByFollowsTheProject: the line appears only where the project said
// yes — an unset row and an explicit off both drop it — and it rides the title-only fallback the same
// way the generated label does.
func TestGenerateCommitMessage_AssistedByFollowsTheProject(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name        string
		assistedBy  *bool
		label       string
		callErr     error
		wantTrailer bool
		wantPrefix  string
	}{
		{"generated, unset drops the line", nil, "Fix the parser flush", nil, false, "Fix the parser flush"},
		{"generated, on keeps the line", &on, "Fix the parser flush", nil, true, "Fix the parser flush"},
		{"generated, off drops the line", &off, "Fix the parser flush", nil, false, "Fix the parser flush"},
		{"fallback, unset is the bare title", nil, "", errors.New("provider down"), false, "Fix the parser"},
		{"fallback, off is the bare title", &off, "", errors.New("provider down"), false, "Fix the parser"},
		{"fallback, on names the utility model", &on, "", errors.New("provider down"), true, "Fix the parser"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, task := commitTrailerExecutor(t, tc.assistedBy, "", tc.label, tc.callErr)
			got := te.merge.GenerateCommitMessage(t.Context(), task)
			if !strings.HasPrefix(got, tc.wantPrefix) {
				t.Fatalf("commit message %q, want it to start with %q", got, tc.wantPrefix)
			}
			if strings.Contains(got, "Assisted-by") != tc.wantTrailer {
				t.Fatalf("commit message %q, want trailer: %t", got, tc.wantTrailer)
			}
			if tc.wantTrailer && tc.callErr != nil && !strings.Contains(got, "Assisted-by: MIKE:utility-model") {
				t.Errorf("commit message %q, want the utility model named", got)
			}
		})
	}
}

// TestGenerateCommitMessage_ProjectLineReplacesTheModelLines: the project's own line lands alone on the
// generated message and on the title-only fallback, and a project that owes no trailer is not handed the
// line it left behind.
func TestGenerateCommitMessage_ProjectLineReplacesTheModelLines(t *testing.T) {
	on, off := true, false
	const line = "Co-authored-by: Jane <jane@example.com>"
	for _, tc := range []struct {
		name       string
		assistedBy *bool
		callErr    error
		want       string
	}{
		{"the generated message ends with the project's line alone", &on, nil, "Fix the parser flush\n\n" + line},
		{"the title-only fallback carries it too", &on, errors.New("provider down"), "Fix the parser\n\n" + line},
		{"a project that owes no trailer keeps the line to itself", &off, nil, "Fix the parser flush"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, task := commitTrailerExecutor(t, tc.assistedBy, line, "Fix the parser flush", tc.callErr)
			if got := te.merge.GenerateCommitMessage(t.Context(), task); got != tc.want {
				t.Errorf("commit message = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestStreamCommitMessage_ProjectLineEndsThePreview: the preview stream ends with the project's own line
// and no model line, so the preview is what the click commits.
func TestStreamCommitMessage_ProjectLineEndsThePreview(t *testing.T) {
	on := true
	const line = "Assisted-by: MyTool:v2"
	te, task := commitTrailerExecutor(t, &on, line, "a label from a provider that should not run", nil)
	seedReviewedTurn(t, te, task.ID, time.Now().UTC().Add(-time.Hour), "Add the retry loop", "Added bounded retry with backoff")
	if err := te.store.SetTaskCommittedAt(task.ID, task.ProjectID, time.Now().UTC()); err != nil {
		t.Fatalf("stamp the commit: %v", err)
	}

	rr := httptest.NewRecorder()
	sse, ok := httputil.NewSSE(rr)
	if !ok {
		t.Fatal("the recorder cannot carry an SSE stream")
	}
	te.merge.StreamCommitMessage(t.Context(), sse, task.ID, task)

	body := rr.Body.String()
	if !strings.Contains(body, "Fix the parser") || !strings.Contains(body, "Assisted-by: MyTool:v2") {
		t.Errorf("the preview stream ended without the project's line: %s", body)
	}
	if strings.Contains(body, "MIKE:") {
		t.Errorf("the preview stream named a model beside the project's own line: %s", body)
	}
}

func TestStreamCommitMessageUsesRequestContext(t *testing.T) {
	te, task := commitTrailerExecutor(t, nil, "", "a label", nil)
	seedReviewedTurn(t, te, task.ID, time.Now().UTC().Add(-time.Hour), "Add the retry loop", "Added bounded retry with backoff")

	started := make(chan struct{}, 1)
	te.merge.streamCompletion = func(ctx context.Context, _, _ string, _ []types.ChatMessage, _ types.StreamCallback, _ types.PromptProgressCallback) (*types.ChatUsage, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}

	rr := httptest.NewRecorder()
	sse, ok := httputil.NewSSE(rr)
	if !ok {
		t.Fatal("the recorder cannot carry an SSE stream")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		te.merge.StreamCommitMessage(ctx, sse, task.ID, task)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("commit-message stream did not reach the provider")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("request cancellation did not stop the commit-message stream")
	}
}

// TestGenerateCommitMessage_SendsTheRenderedTemplate: the instructions come from
// prompts/commit_message.tmpl and the transcript from its user half. The system half is compared with the
// renderer's own output — the template reads no field of CommitMessageData, so its whole render is the
// system prompt whatever the transcript holds — so a prompt rebuilt in Go fails here. Pinning one sentence
// of it would not: the only Go-built prompt sharing that wording, checkpointLabelPrompt in
// backend/exec/context.go, differs from it by its noun alone.
func TestGenerateCommitMessage_SendsTheRenderedTemplate(t *testing.T) {
	te, task := commitTrailerExecutor(t, nil, "", "Fix the parser flush", nil)
	for _, seed := range []struct{ id, role, content string }{
		{"msg-user", "user", "Fix the parser flush bug"},
		{"msg-assistant", "assistant", "Pinned the flush window in the writer."},
	} {
		if err := te.store.CreateTaskMessage(&types.TaskMessage{
			ID: seed.id, TaskID: task.ID, Role: seed.role, Content: seed.content, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create message: %v", err)
		}
	}

	var sent []types.ChatMessage
	te.merge.chatCompletion = func(_ context.Context, _, _ string, msgs []types.ChatMessage, _ *ChatCompletionOpts) (*types.ChatUsage, string, error) {
		sent = msgs
		return nil, "Fix the parser flush", nil
	}

	if got := te.merge.GenerateCommitMessage(t.Context(), task); got != "Fix the parser flush" {
		t.Fatalf("commit message %q", got)
	}
	if len(sent) != 2 || sent[0].Role != "system" || sent[1].Role != "user" {
		t.Fatalf("the generator was sent %d messages: %+v", len(sent), sent)
	}
	wantSystem, _, err := prompts.RenderCommitMessagePrompt(prompts.CommitMessageData{})
	if err != nil {
		t.Fatalf("render the commit-message template: %v", err)
	}
	if sent[0].Content != wantSystem {
		t.Errorf("system prompt is not the template's whole render:\ngot:\n%s\nwant:\n%s", sent[0].Content, wantSystem)
	}
	if !strings.Contains(sent[1].Content, "Pinned the flush window in the writer.") {
		t.Errorf("user message lost the transcript: %.120q", sent[1].Content)
	}
}

// seedReviewedTurn writes a reviewed turn with a successful edit at the given instant.
func seedReviewedTurn(t *testing.T, te *TaskExecutor, taskID string, at time.Time, instruction, summary string) {
	t.Helper()
	assistantID := "a-" + instruction
	rows := []types.TaskMessage{
		{ID: "u-" + instruction, TaskID: taskID, Role: "user", Content: instruction, CreatedAt: at},
		{ID: assistantID, TaskID: taskID, Role: "assistant", Content: "worked on it", CreatedAt: at.Add(time.Second)},
		{
			ID:             "e-" + instruction,
			TaskID:         taskID,
			Role:           "tool_call",
			AssistantMsgID: assistantID,
			ToolCalls:      fmt.Sprintf(`{"tool_id":%q,"tool_name":%q,"raw_args":%q}`, "e-"+instruction, types.ToolEditFile, `{"path":"src/worktree.go"}`),
			ToolResult:     `{"output":"edited","success":true}`,
			CreatedAt:      at.Add(time.Second),
		},
		{
			ID:             "c-" + instruction,
			TaskID:         taskID,
			Role:           "tool_call",
			AssistantMsgID: assistantID,
			ToolCalls:      fmt.Sprintf(`{"tool_id":%q,"tool_name":"request_review","raw_args":%q}`, "c-"+instruction, fmt.Sprintf(`{"summary":%q}`, summary)),
			ToolResult:     `{"output":"review requested","success":true}`,
			CreatedAt:      at.Add(time.Second),
		},
	}
	for _, row := range rows {
		if err := te.store.CreateTaskMessage(&row); err != nil {
			t.Fatalf("seed %s row: %v", row.Role, err)
		}
	}
}

// TestGenerateCommitMessage_ReadsTheWorkAfterTheLastCommit: a reopened task's message comes from the turns
// after its commit. The opening instruction and the committed work's review summary are both out: repeating
// them would describe work the branch already holds.
func TestGenerateCommitMessage_ReadsTheWorkAfterTheLastCommit(t *testing.T) {
	te, task := commitTrailerExecutor(t, nil, "", "Make the ceiling per-provider", nil)
	before := time.Now().UTC().Add(-time.Hour)
	after := time.Now().UTC().Add(-time.Minute)
	seedReviewedTurn(t, te, task.ID, before, "Add the retry loop", "Added bounded retry with backoff")
	seedReviewedTurn(t, te, task.ID, after, "Now make the ceiling per-provider", "Made the ceiling per-provider")
	committed := before.Add(30 * time.Minute)
	if err := te.store.SetTaskCommittedAt(task.ID, task.ProjectID, committed); err != nil {
		t.Fatalf("stamp the commit: %v", err)
	}

	var sent []types.ChatMessage
	te.merge.chatCompletion = func(_ context.Context, _, _ string, msgs []types.ChatMessage, _ *ChatCompletionOpts) (*types.ChatUsage, string, error) {
		sent = msgs
		return nil, "Make the ceiling per-provider", nil
	}

	if got := te.merge.GenerateCommitMessage(t.Context(), task); got != "Make the ceiling per-provider" {
		t.Fatalf("commit message %q", got)
	}
	if len(sent) != 2 {
		t.Fatalf("the generator was sent %d messages, want 2", len(sent))
	}
	transcript := sent[1].Content
	for _, want := range []string{"Now make the ceiling per-provider", "Made the ceiling per-provider"} {
		if !strings.Contains(transcript, want) {
			t.Errorf("the transcript lost the post-commit %q:\n%s", want, transcript)
		}
	}
	for _, gone := range []string{"Add the retry loop", "Added bounded retry with backoff"} {
		if strings.Contains(transcript, gone) {
			t.Errorf("the transcript still carries %q, which the previous commit already named:\n%s", gone, transcript)
		}
	}
}

// TestGenerateCommitMessage_BlankWindowAfterTheCommitIsTheTitle: a reopened task asks for a message with no
// turn after its commit. The title answers, no provider is called, and the project's Assisted-by line still
// applies.
func TestGenerateCommitMessage_BlankWindowAfterTheCommitIsTheTitle(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name        string
		assistedBy  *bool
		wantTrailer bool
	}{
		{"without the trailer it is the bare title", &off, false},
		{"with the trailer the contributing model is named", &on, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, task := commitTrailerExecutor(t, tc.assistedBy, "", "a label from a provider that should not run", nil)
			seedReviewedTurn(t, te, task.ID, time.Now().UTC().Add(-time.Hour), "Add the retry loop", "Added bounded retry with backoff")
			if err := te.store.SetTaskCommittedAt(task.ID, task.ProjectID, time.Now().UTC()); err != nil {
				t.Fatalf("stamp the commit: %v", err)
			}

			asked := false
			te.merge.chatCompletion = func(context.Context, string, string, []types.ChatMessage, *ChatCompletionOpts) (*types.ChatUsage, string, error) {
				asked = true
				return nil, "a label from a provider that should not run", nil
			}

			got := te.merge.GenerateCommitMessage(t.Context(), task)
			if asked {
				t.Error("a window with nothing after the commit still asked the provider")
			}
			if !strings.HasPrefix(got, "Fix the parser") {
				t.Errorf("commit message %q, want the task's title", got)
			}
			if strings.Contains(got, "Assisted-by") != tc.wantTrailer {
				t.Errorf("commit message %q, want the trailer: %t", got, tc.wantTrailer)
			}
		})
	}
}

// TestStreamCommitMessage_BlankWindowAfterTheCommitIsTheTitle: the preview stream reads the same window as
// the commit itself, so a row that predates the commit never reaches the provider.
func TestStreamCommitMessage_BlankWindowAfterTheCommitIsTheTitle(t *testing.T) {
	te, task := commitTrailerExecutor(t, nil, "", "a label from a provider that should not run", nil)
	seedReviewedTurn(t, te, task.ID, time.Now().UTC().Add(-time.Hour), "Add the retry loop", "Added bounded retry with backoff")
	if err := te.store.SetTaskCommittedAt(task.ID, task.ProjectID, time.Now().UTC()); err != nil {
		t.Fatalf("stamp the commit: %v", err)
	}

	asked := false
	te.merge.streamCompletion = func(context.Context, string, string, []types.ChatMessage, types.StreamCallback, types.PromptProgressCallback) (*types.ChatUsage, error) {
		asked = true
		return nil, nil
	}

	rr := httptest.NewRecorder()
	sse, ok := httputil.NewSSE(rr)
	if !ok {
		t.Fatal("the recorder cannot carry an SSE stream")
	}
	te.merge.StreamCommitMessage(t.Context(), sse, task.ID, task)

	if asked {
		t.Error("the preview stream asked the provider about a window with nothing after the commit")
	}
	if !strings.Contains(rr.Body.String(), "Fix the parser") {
		t.Errorf("the stream ended without the task's title: %s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "Added bounded retry") {
		t.Errorf("the stream carried the pre-commit transcript: %s", rr.Body.String())
	}
}
