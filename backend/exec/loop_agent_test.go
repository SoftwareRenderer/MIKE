package exec

import (
	"strings"
	"testing"

	"mike/backend/types"
)

// TestBuildContextReplay covers the transcript a context-change notice replays to the model: every role
// has its own label, reasoning is quoted as the model's thinking rather than its answer, a tool call is
// shown with what it was asked to do and what came back, and a summarization is marked as one so the model
// knows the conversation it is reading was compressed.
func TestBuildContextReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		msgs     []types.TaskMessage
		contains []string
	}{
		{
			name:     "an empty thread still frames itself",
			msgs:     nil,
			contains: []string{"<conversation_history>", "</conversation_history>"},
		},
		{
			name: "user and assistant turns are labelled",
			msgs: []types.TaskMessage{
				{Role: "user", Content: "Build a todo app"},
				{Role: "assistant", Content: "Sure, let me create the files."},
				{Role: "user", Content: "Also add tests"},
			},
			contains: []string{"**User**: Build a todo app", "**Assistant**: Sure, let me create the files.", "**User**: Also add tests"},
		},
		{
			name:     "reasoning is replayed as thinking",
			msgs:     []types.TaskMessage{{Role: "assistant", ReasoningContent: "Let me think about this...", Content: "Here's the answer."}},
			contains: []string{"**Assistant (thinking)**: Let me think about this...", "**Assistant**: Here's the answer."},
		},
		{
			name: "a tool call is shown with its result",
			msgs: []types.TaskMessage{{
				Role:       "tool_call",
				ToolCalls:  `[{"id":"call_1","name":"write_file","display_name":"Write File","args":{"path":"test.js","content":"hello"}}]`,
				ToolResult: `[{"id":"call_1","output":"File written","success":true}]`,
			}},
			contains: []string{"**Tool calls**:", "Write File", "**Tool results**:", "File written"},
		},
		{
			name: "a summarization is marked as one",
			msgs: []types.TaskMessage{
				{Role: "user", Content: "First message"},
				{Role: "summarization", Content: "Summary of earlier conversation"},
				{Role: "user", Content: "After summary"},
			},
			contains: []string{"**[Context was summarized]**", "Summary of earlier conversation"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := buildContextReplay(tc.msgs)
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("replay missing %q, got:\n%s", want, got)
				}
			}
		})
	}
}
