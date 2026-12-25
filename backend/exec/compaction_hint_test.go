package exec

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestCompactionHintTextUsesTaskID(t *testing.T) {
	t.Parallel()

	hint := compactionHintText("frost-amber-quartz")
	if !strings.Contains(hint, "/tmp/notes_frost-amber-quartz.md") {
		t.Fatalf("hint does not name the task notes file: %q", hint)
	}
	if !strings.Contains(hint, "next turn") {
		t.Fatalf("hint does not explain the deferred compaction: %q", hint)
	}
}

func compactionHintResult(id string, success bool) types.ChatMessage {
	return types.ChatMessage{Role: "tool", ToolCallID: id, Content: "result", ToolResultSuccess: &success}
}

func TestCompactionHintStatus(t *testing.T) {
	t.Parallel()

	const taskID = "frost-amber-quartz"
	hint := compactionHintText(taskID)
	notesArgs := fmt.Sprintf(`{"path":%q}`, compactionNotesPath(taskID))
	write := callMsg("write", types.ToolWriteFile, notesArgs)
	edit := callMsg("edit", types.ToolEditFile, notesArgs)
	for _, tc := range []struct {
		name         string
		messages     []types.ChatMessage
		wantAnswered bool
		wantPending  bool
	}{
		{
			name:        "waiting for the notes turns",
			messages:    []types.ChatMessage{{Role: "user", Content: hint}},
			wantPending: true,
		},
		{
			name: "first text response uses the second turn",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", Content: "no notes yet"},
			},
			wantPending: true,
		},
		{
			name: "second text response completes the notes phase",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", Content: "still reading"},
				{Role: "assistant", Content: "no notes needed"},
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "successful first notes write completes early",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{write}},
				compactionHintResult("write", true),
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "successful first notes edit completes early",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{edit}},
				compactionHintResult("edit", true),
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "failed first notes write uses the second turn",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{write}},
				compactionHintResult("write", false),
			},
			wantPending: true,
		},
		{
			name: "write without a result uses the second turn",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{write}},
			},
			wantPending: true,
		},
		{
			name: "successful write to another path does not complete early",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{callMsg("other", types.ToolWriteFile, `{"path":"/tmp/other.md"}`)}},
				compactionHintResult("other", true),
			},
			wantPending: true,
		},
		{
			name: "failed first write followed by second response completes",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{write}},
				compactionHintResult("write", false),
				{Role: "assistant", Content: "no notes needed"},
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "real user input supersedes the hint",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "user", Content: "a new request"},
			},
		},
		{
			name: "a summary retires the hint",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", Content: "notes written"},
				{Role: "summarization", Content: "summary"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answered, pending := compactionHintStatus(tc.messages, taskID)
			if answered != tc.wantAnswered || pending != tc.wantPending {
				t.Fatalf("compactionHintStatus() = (%t, %t), want (%t, %t)", answered, pending, tc.wantAnswered, tc.wantPending)
			}
		})
	}
}

func TestCompactionHintWriteSuccessSurvivesRebuild(t *testing.T) {
	t.Parallel()

	const taskID = "frost-amber-quartz"
	for _, tc := range []struct {
		name         string
		success      bool
		wantAnswered bool
	}{
		{name: "successful write", success: true, wantAnswered: true},
		{name: "failed write", success: false, wantAnswered: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation, err := json.Marshal(map[string]any{
				"tool_id": "write", "tool_name": types.ToolWriteFile,
				"raw_args": fmt.Sprintf(`{"path":%q}`, compactionNotesPath(taskID)),
			})
			if err != nil {
				t.Fatalf("marshal invocation: %v", err)
			}
			result, err := json.Marshal(map[string]any{"output": "notes", "success": tc.success})
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			rebuilt := groupTaskMessages([]types.TaskMessage{
				{Role: "user", Content: compactionHintText(taskID)},
				{ID: "assistant", Role: "assistant"},
				{Role: "tool_call", AssistantMsgID: "assistant", ToolCalls: string(invocation), ToolResult: string(result)},
			})
			answered, pending := compactionHintStatus(rebuilt, taskID)
			if answered != tc.wantAnswered || !pending {
				t.Fatalf("compactionHintStatus() = (%t, %t), want (%t, true)", answered, pending, tc.wantAnswered)
			}
		})
	}
}

func TestQueuedManualRequestJoinsPendingHint(t *testing.T) {
	chdirRepoRoot(t)
	te, base, lc, proj := summarizeSetup(t)
	setup := newExecRun(t, te, base.task, proj, "", "test-model", base.worktreePath, nil)
	t.Cleanup(setup.cancel)
	lc.mc = &modelConfig{}
	lc.messages = []types.ChatMessage{{Role: "user", Content: compactionHintText(base.task.ID)}}

	reqCtx, reqCancel := context.WithCancel(t.Context())
	req := &summarizeRequest{ctx: reqCtx, resultCh: make(chan error, 1), cancel: reqCancel}
	setup.summarizeCh <- req

	if got := te.waitForIdleInput(setup, lc, "test-model"); got != idleResume {
		t.Fatalf("waitForIdleInput() = %v, want idleResume", got)
	}
	if lc.manualCompaction != req {
		t.Fatal("queued manual request was not attached to the pending hint")
	}
}

func TestCompactionHintPersistsAcrossRestart(t *testing.T) {
	chdirRepoRoot(t)
	te, setup, lc, proj := summarizeSetup(t, "SUMMARY-AFTER-HINT")

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	rows, err := te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		t.Fatalf("read hint rows: %v", err)
	}
	if len(rows) != 1 || rows[0].Role != "user" || rows[0].Kind != compactionHintKind || rows[0].Content != compactionHintText(setup.task.ID) {
		t.Fatalf("threshold did not persist exactly one user hint: %+v", rows)
	}

	reloaded, err := te.store.TaskByID(setup.task.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	rebuilt := buildMessagesFromDB(reloaded, rows, setup.worktreePath, promptScopeOf(proj))
	if answered, pending := compactionHintStatus(rebuilt, setup.task.ID); answered || !pending {
		t.Fatalf("restart hint state = (answered=%t, pending=%t), want (false, true)", answered, pending)
	}

	answerCompactionHint(t, te, setup, lc, "notes written")
	rows, err = te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		t.Fatalf("read answered hint rows: %v", err)
	}
	rebuilt = buildMessagesFromDB(reloaded, rows, setup.worktreePath, promptScopeOf(proj))
	if answered, pending := compactionHintStatus(rebuilt, setup.task.ID); !answered || !pending {
		t.Fatalf("answered restart hint state = (answered=%t, pending=%t), want (true, true)", answered, pending)
	}

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	if got := summarizationRows(t, te, setup.task.ID, setup.task.CurrentThreadID); got != 1 {
		t.Fatalf("summarization rows = %d, want 1 after the hint answer", got)
	}
}
