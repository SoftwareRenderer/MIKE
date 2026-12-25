package exec

import (
	"errors"
	"reflect"
	"testing"

	"mike/backend/types"
)

func TestBoundRequestLeavesFittingRequestAlone(t *testing.T) {
	t.Parallel()
	messages := []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "answer"},
	}
	before := append([]types.ChatMessage(nil), messages...)

	got, err := boundRequest(messages, estimatePromptTokens(messages), "task", estimateRequestMeasure)
	if err != nil {
		t.Fatalf("boundRequest() error = %v", err)
	}
	if !reflect.DeepEqual(got, messages) {
		t.Errorf("a fitting request was rewritten: %+v", got)
	}
	if !reflect.DeepEqual(messages, before) {
		t.Error("bounding modified the source conversation")
	}
}

func TestBoundRequestDropsOldestTurnFirst(t *testing.T) {
	t.Parallel()
	messages := []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: filler(300, "old-user")},
		{Role: "assistant", Content: filler(300, "old-assistant")},
		{Role: "user", Content: filler(300, "new-user")},
		{Role: "assistant", Content: filler(300, "new-assistant")},
		{Role: "user", Content: compactionHintText("task")},
	}
	keep := []types.ChatMessage{messages[0], messages[3], messages[4], messages[5]}

	got, err := boundRequest(messages, estimatePromptTokens(keep), "task", estimateRequestMeasure)
	if err != nil {
		t.Fatalf("boundRequest() error = %v", err)
	}
	if !reflect.DeepEqual(got, keep) {
		t.Errorf("bounded request = %+v, want oldest turn removed and %+v", got, keep)
	}
}

func TestBoundRequestKeepsToolCallsWithResults(t *testing.T) {
	t.Parallel()
	call := types.ToolCallMsg{ID: "old-call", Type: "function"}
	call.Function.Name = types.ToolReadFile
	call.Function.Arguments = `{"path":"old.go"}`
	messages := []types.ChatMessage{
		{Role: "system", Content: "system"},
		{Role: "user", Content: filler(100, "old-user")},
		{Role: "assistant", ToolCalls: []types.ToolCallMsg{call}},
		{Role: "tool", ToolCallID: "old-call", Content: filler(500, "old-result")},
		{Role: "user", Content: filler(300, "new-user")},
		{Role: "assistant", Content: filler(300, "new-assistant")},
		{Role: "user", Content: compactionHintText("task")},
	}
	keep := []types.ChatMessage{messages[0], messages[4], messages[5], messages[6]}

	got, err := boundRequest(messages, estimatePromptTokens(keep), "task", estimateRequestMeasure)
	if err != nil {
		t.Fatalf("boundRequest() error = %v", err)
	}
	if !reflect.DeepEqual(got, keep) {
		t.Errorf("bounded request = %+v, want the complete old tool turn removed", got)
	}
	if !toolPairsPreserved(messages, got) {
		t.Error("bounding left a tool result without its call or a call without its result")
	}
}

func TestBoundRequestReportsUnfittedRequest(t *testing.T) {
	t.Parallel()
	messages := []types.ChatMessage{
		{Role: "system", Content: filler(100, "system")},
		{Role: "user", Content: compactionHintText("task")},
	}

	got, err := boundRequest(messages, 1, "task", estimateRequestMeasure)
	if !errors.Is(err, errRequestDoesNotFit) {
		t.Fatalf("boundRequest() error = %v, want errRequestDoesNotFit", err)
	}
	if got != nil {
		t.Errorf("an unfitted request was returned: %+v", got)
	}
}
