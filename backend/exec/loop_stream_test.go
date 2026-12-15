package exec

import (
	"fmt"
	"testing"

	"mike/backend/types"
)

// TestStreamFlusher_BatchesEachBufferIntoOneEvent: appended tokens and appended reasoning each reach the
// wire once per flush, joined in the order they arrived — batching per token would put a frame on the
// socket for every chunk the provider sent.
func TestStreamFlusher_BatchesEachBufferIntoOneEvent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		wantType types.WSMessageType
		append   func(*streamFlusher, string)
		chunks   []string
		want     string
	}{
		{"tokens", types.WSTypeToken, (*streamFlusher).appendToken, []string{"Hello", " ", "world"}, "Hello world"},
		{"reasoning", types.WSTypeReasoning, (*streamFlusher).appendReasoning, []string{"Thinking", " about", " the problem"}, "Thinking about the problem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []types.StreamEvent
			flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
				events = append(events, e)
			}, newLoopDetector(), false)

			for _, chunk := range tc.chunks {
				tc.append(flusher, chunk)
			}
			if len(events) != 0 {
				t.Fatalf("expected 0 events before flush, got %d", len(events))
			}

			flusher.flush()
			if len(events) != 1 {
				t.Fatalf("expected 1 event after flush, got %d", len(events))
			}
			if events[0].Type != tc.wantType {
				t.Fatalf("expected %v, got %v", tc.wantType, events[0].Type)
			}
			if text := events[0].Data.(map[string]string)["text"]; text != tc.want {
				t.Errorf("expected %q, got %q", tc.want, text)
			}
		})
	}
}

func TestStreamFlusher_ToolCallBatching(t *testing.T) {
	t.Parallel()
	var events []types.StreamEvent
	flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
		events = append(events, e)
	}, newLoopDetector(), false)

	// The first chunk carries a partial argument string.
	flusher.appendToolCall("call_1", "bash", "Run Command", "", `{"command":"ls`, 14, 0, false)
	// The second chunk extends it.
	flusher.appendToolCall("call_1", "bash", "Run Command", "", `{"command":"ls -la"}`, 20, 14, false)

	flusher.flush()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if events[0].Type != types.WSTypeToolCall {
		t.Fatalf("expected WSTypeToolCall, got %v", events[0].Type)
	}
	data := events[0].Data.(map[string]any)
	if data["raw_args"] != `{"command":"ls -la"}` {
		t.Errorf("expected full raw_args, got %v", data["raw_args"])
	}
	if _, ok := data["raw_args_delta"]; ok {
		t.Error("should NOT have raw_args_delta for new tool call")
	}
}

func TestStreamFlusher_ToolCallUpdateDelta(t *testing.T) {
	t.Parallel()
	var events []types.StreamEvent
	flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
		events = append(events, e)
	}, newLoopDetector(), false)

	// prevLen > 0 says the client already holds part of the argument string.
	flusher.appendToolCall("call_2", "bash", "Run Command", "", `{"command":"ls -la /home"}`, 26, 14, false)

	flusher.flush()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	data := events[0].Data.(map[string]any)
	if data["raw_args_delta"] != ` -la /home"}` {
		t.Errorf("expected delta ' -la /home\"}', got %v", data["raw_args_delta"])
	}
	if _, ok := data["raw_args"]; ok {
		t.Error("should NOT have raw_args for update")
	}
}

// TestStreamFlusher_ToolCallDeltaBoundsFallBackToFullArgs covers the third branch of the flush:
// delta bounds that would slice out of range. The client gets the whole argument string instead of a
// slice panic ending the turn.
func TestStreamFlusher_ToolCallDeltaBoundsFallBackToFullArgs(t *testing.T) {
	t.Parallel()
	const args = `{"command":"ls"}`
	cases := []struct {
		name           string
		argLen, prevLn int
	}{
		{"start past current", 14, 20},
		{"current past the recorded args", 99, 5},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var events []types.StreamEvent
			flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
				events = append(events, e)
			}, newLoopDetector(), false)

			flusher.appendToolCall(fmt.Sprintf("call_bounds_%d", i), "bash", "Run Command", "", args, tc.argLen, tc.prevLn, false)
			flusher.flush()

			if len(events) != 1 {
				t.Fatalf("expected 1 event, got %d", len(events))
			}
			data := events[0].Data.(map[string]any)
			if data["raw_args"] != args {
				t.Errorf("raw_args = %v, want the whole %q", data["raw_args"], args)
			}
			if _, ok := data["raw_args_delta"]; ok {
				t.Errorf("raw_args_delta = %v, want no delta when the bounds are unusable", data["raw_args_delta"])
			}
		})
	}
}

func TestStreamFlusher_MixedEvents(t *testing.T) {
	t.Parallel()
	var events []types.StreamEvent
	flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
		events = append(events, e)
	}, newLoopDetector(), false)

	flusher.appendToken("Hello")
	flusher.appendReasoning("thinking...")
	flusher.appendToolCall("call_1", "bash", "Run Command", "", `{"command":"ls"}`, 16, 0, false)

	flusher.flush()
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}

	eventTypes := make(map[types.WSMessageType]bool)
	for _, e := range events {
		eventTypes[e.Type] = true
	}
	if !eventTypes[types.WSTypeToken] || !eventTypes[types.WSTypeReasoning] || !eventTypes[types.WSTypeToolCall] {
		t.Errorf("expected all three event types, got %v", eventTypes)
	}
}

func TestStreamFlusher_Reset(t *testing.T) {
	t.Parallel()
	var events []types.StreamEvent
	flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
		events = append(events, e)
	}, newLoopDetector(), false)

	flusher.appendToken("Hello")
	flusher.appendReasoning("thinking")
	flusher.appendToolCall("call_1", "bash", "Run Command", "", `{"command":"ls"}`, 16, 0, false)

	flusher.reset()

	flusher.flush()
	if len(events) != 0 {
		t.Fatalf("expected 0 events after reset+flush, got %d", len(events))
	}
}

func TestStreamFlusher_MultipleToolCalls(t *testing.T) {
	t.Parallel()
	var events []types.StreamEvent
	flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
		events = append(events, e)
	}, newLoopDetector(), false)

	flusher.appendToolCall("call_1", "bash", "Run Command", "", `{"command":"ls"}`, 16, 0, false)
	flusher.appendToolCall("call_2", "read_file", "Read File", "./foo.txt", `{"path":"./foo.txt"}`, 19, 0, false)

	flusher.flush()
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}

	toolIDs := make(map[string]bool)
	for _, e := range events {
		data := e.Data.(map[string]any)
		toolIDs[data["tool_id"].(string)] = true
	}
	if !toolIDs["call_1"] || !toolIDs["call_2"] {
		t.Errorf("expected both tool IDs, got %v", toolIDs)
	}
}

func TestStreamFlusher_SecondFlush(t *testing.T) {
	t.Parallel()
	var events []types.StreamEvent
	flusher := newStreamFlusher("proj", "task", func(_, _ string, e types.StreamEvent) {
		events = append(events, e)
	}, newLoopDetector(), false)

	flusher.appendToken("Hello ")
	flusher.flush()

	flusher.appendToken("world")
	flusher.flush()

	if len(events) != 2 {
		t.Fatalf("expected 2 events (one per flush), got %d", len(events))
	}
	if events[0].Data.(map[string]string)["text"] != "Hello " {
		t.Errorf("expected first batch 'Hello ', got %q", events[0].Data.(map[string]string)["text"])
	}
	if events[1].Data.(map[string]string)["text"] != "world" {
		t.Errorf("expected second batch 'world', got %q", events[1].Data.(map[string]string)["text"])
	}
}
