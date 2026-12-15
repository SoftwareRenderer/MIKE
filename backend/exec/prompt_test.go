package exec

import (
	"testing"

	"mike/backend/types"
)

func TestBuildMessagesFromDB_KeepsReasoningSeparate(t *testing.T) {
	t.Parallel()
	taskMsgs := []types.TaskMessage{
		{Role: "user", Content: "Build a feature"},
		{Role: "assistant", Content: "I'll implement it", ReasoningContent: "Let me think about the approach..."},
		{Role: "assistant", Content: "Done!", ReasoningContent: ""},
		{Role: "assistant", Content: "", ReasoningContent: "I need to reason before acting"},
	}

	task := &types.Task{OperatingMode: "act"}
	messages := buildMessagesFromDB(task, taskMsgs, "/worktree", promptScope{projectName: "proj"})

	// The system prompt at index 0 is not one of the built messages.
	if len(messages) != 5 {
		t.Fatalf("expected 5 messages (system + 4), got %d", len(messages))
	}

	if messages[1].Role != "user" || messages[1].Content != "Build a feature" {
		t.Errorf("user message wrong: role=%s, content=%s", messages[1].Role, messages[1].Content)
	}

	// ReasoningContent stays its own field and is never concatenated into Content.
	if messages[2].Role != "assistant" {
		t.Errorf("expected assistant, got %s", messages[2].Role)
	}
	if messages[2].Content != "I'll implement it" {
		t.Errorf("expected Content='I'll implement it', got %q", messages[2].Content)
	}
	if messages[2].ReasoningContent != "Let me think about the approach..." {
		t.Errorf("expected ReasoningContent='Let me think about the approach...', got %q", messages[2].ReasoningContent)
	}

	if messages[3].Content != "Done!" || messages[3].ReasoningContent != "" {
		t.Errorf("assistant without reasoning wrong: Content=%q, ReasoningContent=%q", messages[3].Content, messages[3].ReasoningContent)
	}

	if messages[4].Content != "" {
		t.Errorf("reasoning-only: expected empty Content, got %q", messages[4].Content)
	}
	if messages[4].ReasoningContent != "I need to reason before acting" {
		t.Errorf("reasoning-only: expected ReasoningContent='I need to reason before acting', got %q", messages[4].ReasoningContent)
	}
}

func TestBuildMessagesFromDB_ExcludesLoopHints(t *testing.T) {
	t.Parallel()
	taskMsgs := []types.TaskMessage{
		{Role: "user", Content: "Build a feature"},
		{Role: "user", Content: "You repeated yourself in your last response.", IsLoopHint: true},
		{Role: "assistant", Content: "I'll implement it"},
	}

	task := &types.Task{OperatingMode: "act"}
	messages := buildMessagesFromDB(task, taskMsgs, "/worktree", promptScope{projectName: "proj"})

	if len(messages) != 3 {
		t.Fatalf("expected 3 messages (loop hint excluded), got %d", len(messages))
	}
	if messages[1].Role != "user" || messages[1].Content != "Build a feature" {
		t.Errorf("expected original user message first, got role=%s content=%q", messages[1].Role, messages[1].Content)
	}
	if messages[2].Content != "I'll implement it" {
		t.Errorf("expected assistant message, got %q", messages[2].Content)
	}
}

func TestBuildMessagesFromDB_ToolCallWithReasoning(t *testing.T) {
	t.Parallel()
	taskMsgs := []types.TaskMessage{
		{Role: "user", Content: "Read a file"},
		{Role: "assistant", Content: "I'll read it", ReasoningContent: "Need to check the file first"},
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_1","tool_name":"read_file","args":{"path":"foo.txt"}}`, ToolResult: `{"output":"file contents","success":true,"duration":10}`},
	}

	task := &types.Task{OperatingMode: "act"}
	messages := buildMessagesFromDB(task, taskMsgs, "/worktree", promptScope{projectName: "proj"})

	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(messages))
	}

	if messages[2].ReasoningContent != "Need to check the file first" {
		t.Errorf("expected ReasoningContent='Need to check the file first', got %q", messages[2].ReasoningContent)
	}
	if messages[2].Content != "I'll read it" {
		t.Errorf("expected Content='I'll read it', got %q", messages[2].Content)
	}
	if len(messages[2].ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call on assistant message, got %d", len(messages[2].ToolCalls))
	}
	if messages[2].ToolCalls[0].ID != "call_1" {
		t.Errorf("expected tool call ID 'call_1', got %q", messages[2].ToolCalls[0].ID)
	}
	if messages[2].ToolCalls[0].Function.Name != "read_file" {
		t.Errorf("expected tool name 'read_file', got %q", messages[2].ToolCalls[0].Function.Name)
	}

	if messages[3].Role != "tool" {
		t.Errorf("expected tool role, got %s", messages[3].Role)
	}
	if messages[3].ToolCallID != "call_1" {
		t.Errorf("expected ToolCallID='call_1', got %q", messages[3].ToolCallID)
	}
	if messages[3].Content != "file contents" {
		t.Errorf("expected Content='file contents', got %q", messages[3].Content)
	}
}

func TestBuildMessagesFromDB_ReasoningOnlyWithToolCalls(t *testing.T) {
	t.Parallel()
	taskMsgs := []types.TaskMessage{
		{Role: "user", Content: "Read config and fix it"},
		{Role: "assistant", Content: "", ReasoningContent: "I need to read the config first to understand the issue"},
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_1","tool_name":"read_file","raw_args":"{\"path\":\"config.yaml\"}"}`, ToolResult: `{"output":"key: value","success":true,"duration":5}`},
		{Role: "assistant", Content: "", ReasoningContent: "Now I'll fix the config"},
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_2","tool_name":"edit_file","raw_args":"{\"path\":\"config.yaml\"}"}`, ToolResult: `{"output":"edited","success":true,"duration":8}`},
	}

	task := &types.Task{OperatingMode: "act"}
	messages := buildMessagesFromDB(task, taskMsgs, "/worktree", promptScope{projectName: "proj"})

	if len(messages) != 6 {
		t.Fatalf("expected 6 messages, got %d", len(messages))
		for i, m := range messages {
			t.Logf("  [%d] role=%s content=%q reasoning=%q toolCalls=%d", i, m.Role, m.Content, m.ReasoningContent, len(m.ToolCalls))
		}
	}

	if len(messages[2].ToolCalls) != 1 {
		t.Errorf("expected 1 tool call on first reasoning-only assistant, got %d", len(messages[2].ToolCalls))
	}
	if messages[2].ToolCalls[0].Function.Name != "read_file" {
		t.Errorf("expected tool 'read_file', got %q", messages[2].ToolCalls[0].Function.Name)
	}
	if messages[2].Content != "" {
		t.Errorf("expected empty content, got %q", messages[2].Content)
	}
	if messages[2].ReasoningContent != "I need to read the config first to understand the issue" {
		t.Errorf("unexpected reasoning: %q", messages[2].ReasoningContent)
	}

	if len(messages[4].ToolCalls) != 1 {
		t.Errorf("expected 1 tool call on second reasoning-only assistant, got %d", len(messages[4].ToolCalls))
	}
	if messages[4].ToolCalls[0].Function.Name != "edit_file" {
		t.Errorf("expected tool 'edit_file', got %q", messages[4].ToolCalls[0].Function.Name)
	}
}
