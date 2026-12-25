package exec

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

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

func appendCompactionHintToolCycle(t *testing.T, te *TaskExecutor, setup *taskExecSetup, lc *loopContext, call types.ToolCallMsg, success bool) {
	t.Helper()
	assistantRow := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
	const assistantContent = "working"
	lc.messages = append(lc.messages, types.ChatMessage{
		Role: "assistant", Content: assistantContent, ToolCalls: []types.ToolCallMsg{call},
	})
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: assistantRow.id, TaskID: setup.task.ID, ThreadID: setup.task.CurrentThreadID,
		Role: "assistant", Content: assistantContent, CreatedAt: assistantRow.at,
	}); err != nil {
		t.Fatalf("persist hint assistant row: %v", err)
	}

	toolCallJSON, err := json.Marshal(map[string]any{
		"tool_id": call.ID, "tool_name": call.Function.Name, "raw_args": call.Function.Arguments,
	})
	if err != nil {
		t.Fatalf("encode hint tool call: %v", err)
	}
	toolResultJSON, err := json.Marshal(map[string]any{"output": "result", "success": success})
	if err != nil {
		t.Fatalf("encode hint tool result: %v", err)
	}
	toolRow := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
	lc.messages = append(lc.messages, compactionHintResult(call.ID, success))
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: toolRow.id, TaskID: setup.task.ID, ThreadID: setup.task.CurrentThreadID,
		Role: "tool_call", AssistantMsgID: assistantRow.id, ToolCalls: string(toolCallJSON),
		ToolResult: string(toolResultJSON), CreatedAt: toolRow.at,
	}); err != nil {
		t.Fatalf("persist hint tool row: %v", err)
	}
}

func TestCompactionHintReadThenWriteSurvivesRestart(t *testing.T) {
	chdirRepoRoot(t)
	te, setup, lc, proj := summarizeSetup(t, "SUMMARY-AFTER-READ")
	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	if got := summarizationRows(t, te, setup.task.ID, setup.task.CurrentThreadID); got != 0 {
		t.Fatalf("summarization rows before hint cycles = %d, want 0", got)
	}

	readCall := callMsg("read", types.ToolReadFile, `{"path":"README.md"}`)
	appendCompactionHintToolCycle(t, te, setup, lc, readCall, true)

	rows, err := te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		t.Fatalf("read hint rows: %v", err)
	}
	rebuilt := buildMessagesFromDB(setup.task, rows, setup.worktreePath, promptScopeOf(proj))
	if answered, pending := compactionHintStatus(rebuilt, setup.task.ID); answered || !pending {
		t.Fatalf("restart after read = (answered=%t, pending=%t), want (false, true)", answered, pending)
	}
	lc.messages = rebuilt

	writeCall := callMsg("write", types.ToolWriteFile, fmt.Sprintf(`{"path":%q,"content":"notes"}`, compactionNotesPath(setup.task.ID)))
	appendCompactionHintToolCycle(t, te, setup, lc, writeCall, true)
	if answered, pending := compactionHintStatus(lc.messages, setup.task.ID); !answered || !pending {
		t.Fatalf("restart after write = (answered=%t, pending=%t), want (true, true)", answered, pending)
	}

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	if got := summarizationRows(t, te, setup.task.ID, setup.task.CurrentThreadID); got != 1 {
		t.Fatalf("summarization rows after read then write = %d, want 1", got)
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
