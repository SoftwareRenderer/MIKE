package exec

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

func TestCompactionHintStatus(t *testing.T) {
	t.Parallel()

	const taskID = "frost-amber-quartz"
	hint := compactionHintText(taskID)
	for _, tc := range []struct {
		name         string
		messages     []types.ChatMessage
		wantAnswered bool
		wantPending  bool
	}{
		{
			name:        "waiting for the notes turn",
			messages:    []types.ChatMessage{{Role: "user", Content: hint}},
			wantPending: true,
		},
		{
			name: "answered and ready to compact",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", Content: "notes written"},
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

func TestCompactionHintLifecycle(t *testing.T) {
	t.Parallel()

	const taskID = "frost-amber-quartz"
	hint := compactionHintText(taskID)
	notesPath := compactionNotesPath(taskID)
	call := func(id, name, args string) types.ToolCallMsg {
		var result types.ToolCallMsg
		result.ID = id
		result.Function.Name = name
		result.Function.Arguments = args
		return result
	}
	result := func(id string) types.ChatMessage {
		return types.ChatMessage{Role: "tool", ToolCallID: id}
	}
	read := call("read", types.ToolReadFile, `{"path":"README.md"}`)
	write := call("write", types.ToolWriteFile, fmt.Sprintf(`{"path":%q,"content":"notes"}`, notesPath))
	edit := call("edit", types.ToolEditFile, fmt.Sprintf(`{"path":%q,"edits":[]}`, notesPath))

	for _, tc := range []struct {
		name         string
		messages     []types.ChatMessage
		wantAnswered bool
		wantPending  bool
	}{
		{
			name:        "read only cycle one continues",
			messages:    []types.ChatMessage{{Role: "user", Content: hint}, {Role: "assistant", ToolCalls: []types.ToolCallMsg{read}}, result("read")},
			wantPending: true,
		},
		{
			name: "write on cycle one completes without another cycle",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{write}},
				result("write"),
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "edit on cycle one completes without another cycle",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{edit}},
				result("edit"),
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "read then write completes on cycle two",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{read}},
				result("read"),
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{write}},
				result("write"),
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "two non writing cycles reach the cap",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{read}},
				result("read"),
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{read}},
				result("read"),
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "text only response completes cycle one",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", Content: "notes written"},
			},
			wantAnswered: true,
			wantPending:  true,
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

func appendCompactionHintToolCycle(t *testing.T, te *TaskExecutor, setup *taskExecSetup, lc *loopContext, call types.ToolCallMsg) {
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
	toolResultJSON := []byte(`{"output":"tool result"}`)
	toolRow := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
	lc.messages = append(lc.messages, types.ChatMessage{
		Role: "tool", Content: "tool result", ToolCallID: call.ID,
	})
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

	readCall := types.ToolCallMsg{ID: "read", Type: "function"}
	readCall.Function.Name = types.ToolReadFile
	readCall.Function.Arguments = `{"path":"README.md"}`
	appendCompactionHintToolCycle(t, te, setup, lc, readCall)

	rows, err := te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		t.Fatalf("read hint rows: %v", err)
	}
	rebuilt := buildMessagesFromDB(setup.task, rows, setup.worktreePath, promptScopeOf(proj))
	if answered, pending := compactionHintStatus(rebuilt, setup.task.ID); answered || !pending {
		t.Fatalf("restart after read = (answered=%t, pending=%t), want (false, true)", answered, pending)
	}
	lc.messages = rebuilt

	writeCall := types.ToolCallMsg{ID: "write", Type: "function"}
	writeCall.Function.Name = types.ToolWriteFile
	writeCall.Function.Arguments = fmt.Sprintf(`{"path":%q,"content":"notes"}`, compactionNotesPath(setup.task.ID))
	appendCompactionHintToolCycle(t, te, setup, lc, writeCall)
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
