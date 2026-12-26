package exec

import (
	"testing"

	"mike/backend/types"
)

func TestFitRequestKeepsReserveDuringCompactionHint(t *testing.T) {
	t.Parallel()
	const window = 1000
	te, setup, lc := gateSetup(t, window)

	// Price only the rows before the latest assistant turn.
	lc.messages = convWith(trimRow{id: "old", name: types.ToolReadFile, output: filler(700, "ou!")})
	call := types.ToolCallMsg{ID: "new-call", Type: "function"}
	call.Function.Name = types.ToolReadFile
	call.Function.Arguments = `{"path":"new.go"}`
	lc.messages = append(lc.messages,
		types.ChatMessage{Role: "assistant", ReasoningContent: filler(20, "re!"), ToolCalls: []types.ToolCallMsg{call}},
		types.ChatMessage{Role: "tool", ToolCallID: call.ID, Content: filler(150, "nr!")},
		types.ChatMessage{Role: "user", Content: compactionHintText(setup.task.ID)},
	)
	last := lastAssistantIndex(lc.messages)
	lc.usage = &types.ChatUsage{PromptTokens: estimatePromptTokens(lc.messages[:last])}

	budget := outboundPromptBudget(window, defaultSummarizeThreshold)
	if got := estimatePromptTokens(lc.messages); got <= budget || got > window {
		t.Fatalf("fixture request = %d tokens, want between the %d-token outbound ceiling and the %d-token window", got, budget, window)
	}

	sent, err := te.fitRequestToWindowChecked(setup, lc, "test-model")
	if err != nil {
		t.Fatalf("fitRequestToWindowChecked() error = %v", err)
	}
	if got := estimatePromptTokens(sent); got > budget {
		t.Errorf("outbound request = %d tokens, want at most the %d-token outbound ceiling", got, budget)
	}
}

func TestFitRequestBoundsAfterFailedCompaction(t *testing.T) {
	t.Parallel()
	const window = 1000
	te, setup, lc := gateSetup(t, window)
	lc.messages = []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: filler(430, "ou!")},
		{Role: "assistant", Content: filler(430, "oa!")},
		{Role: "user", Content: compactionHintText(setup.task.ID)},
		{Role: "assistant", Content: "notes unavailable"},
		{Role: "assistant", Content: "still unavailable"},
	}
	lc.compactionHintFailedLen = len(lc.messages)

	budget := outboundPromptBudget(window, defaultSummarizeThreshold)
	if got := estimatePromptTokens(lc.messages); got <= budget || got > window {
		t.Fatalf("fixture request = %d tokens, want between the %d-token outbound ceiling and the %d-token window", got, budget, window)
	}

	sent, err := te.fitRequestToWindowChecked(setup, lc, "test-model")
	if err != nil {
		t.Fatalf("fitRequestToWindowChecked() error = %v", err)
	}
	if got := estimatePromptTokens(sent); got > budget {
		t.Errorf("outbound request after failed compaction = %d tokens, want at most %d", got, budget)
	}
	if got := summarizationRows(t, te, setup.task.ID, setup.task.CurrentThreadID); got != 0 {
		t.Errorf("summarization rows = %d, want 0 after the failed attempt", got)
	}
}
