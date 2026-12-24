package stream

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

// TestTaskBufferClearedOnTaskDeleted: deleting a task drops its replay buffer, so a late subscriber is never
// replayed the deleted task's frames. Deletion bypasses the terminal status and complete events that normally
// clear the buffer.
func TestTaskBufferClearedOnTaskDeleted(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)

	for range 3 {
		asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeToken, Data: map[string]string{"text": "x"}})
	}
	if got := len(replayedFrames(asm, "proj-1:task-1")); got != 3 {
		t.Fatalf("buffer before delete = %d frames, want 3", got)
	}

	asm.BroadcastTaskDeleted("proj-1", "task-1")
	if got := len(replayedFrames(asm, "proj-1:task-1")); got != 0 {
		t.Fatalf("buffer after delete = %d frames, want 0", got)
	}

	asm.SendTaskEvent("proj-1", "task-2", types.StreamEvent{Type: types.WSTypeToken, Data: map[string]string{"text": "y"}})
	if got := len(replayedFrames(asm, "proj-1:task-2")); got != 1 {
		t.Fatalf("other task buffer = %d frames, want 1", got)
	}
}

// TestTaskBufferClearedOnTerminalStatus: the buffer survives only while the turn can still
// write — a frame left behind by an ended turn is replayed to the next subscriber.
func TestTaskBufferClearedOnTerminalStatus(t *testing.T) {
	for _, state := range []string{"paused", "idle", "completed", "failed", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			asm := NewAppStreamManager(nil, nil)
			asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeToolCall, Data: map[string]string{"tool_id": "call-1", "tool_name": "bash"}})
			if got := len(replayedFrames(asm, "proj-1:task-1")); got != 1 {
				t.Fatalf("buffer before the status frame = %d frames, want 1", got)
			}

			asm.SendTaskEvent("proj-1", "task-1", types.TurnStatusEvent(state, "still going"))

			if got := len(replayedFrames(asm, "proj-1:task-1")); got != 0 {
				t.Fatalf("buffer after state %q = %d frames, want 0", state, got)
			}
		})
	}

	for _, state := range []string{"running", "pulling_image", "building_image", "starting_container"} {
		t.Run(state+"_keeps", func(t *testing.T) {
			asm := NewAppStreamManager(nil, nil)
			asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeToken, Data: map[string]string{"text": "x"}})
			asm.SendTaskEvent("proj-1", "task-1", types.TurnStatusEvent(state, "still going"))
			if got := len(replayedFrames(asm, "proj-1:task-1")); got != 2 {
				t.Fatalf("buffer after state %q = %d frames, want 2", state, got)
			}
		})
	}
}

// TestToolCallReplayedToALateSubscriberCarriesWholeArgs: the live path sends a tool call's whole
// args and then only its growth, and the replay owes each call one frame — so that frame has to
// say everything the frames it joins said. A replay handing over only the last delta renders a
// tool call whose input starts mid-JSON.
func TestToolCallReplayedToALateSubscriberCarriesWholeArgs(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	whole := `{"path":"a.txt"`
	first := `,"content":"hi"`
	second := `}`

	asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": "call_1", "tool_name": "write_file", "raw_args": whole}))
	asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": "call_1", "tool_name": "write_file", "raw_args_delta": first}))
	asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": "call_1", "tool_name": "write_file", "raw_args_delta": second}))

	buf := replayedFrames(asm, "proj-1:task-1")
	if len(buf) != 1 {
		t.Fatalf("replay holds %d frames for one tool call, want 1", len(buf))
	}
	data := toolCallArgs(buf[0])
	if got := data["raw_args"]; got != whole+first+second {
		t.Fatalf("replayed tool call carries raw_args %v, want the whole input %q", got, whole+first+second)
	}
	if _, still := data["raw_args_delta"]; still {
		t.Fatalf("replayed tool call still carries a delta its subscriber has nothing to append to: %v", data["raw_args_delta"])
	}
	// The envelope is re-marshalled with it: a payload without its task_id routes nowhere.
	var envelope struct {
		Type   string `json:"type"`
		TaskID string `json:"task_id"`
		Event  string `json:"event"`
	}
	if err := json.Unmarshal(buf[0], &envelope); err != nil {
		t.Fatalf("replayed frame does not read as JSON: %v", err)
	}
	if envelope.Type != string(types.WSTypeTaskEvent) || envelope.TaskID != "task-1" || envelope.Event != string(types.WSTypeToolCall) {
		t.Fatalf("replayed envelope became %+v", envelope)
	}
}

// TestToolCallDeltaSurvivesAReplayWithNothingToJoinItTo: when the frame holding a call's start has
// already been trimmed from the buffer, the delta is what there is. Dropping it would hide the
// call entirely, and rewriting it would invent input the model never sent.
func TestToolCallDeltaSurvivesAReplayWithNothingToJoinItTo(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": "call_9", "tool_name": "write_file", "raw_args_delta": `"tail"`}))

	buf := replayedFrames(asm, "proj-1:task-1")
	if len(buf) != 1 {
		t.Fatalf("a lone delta left the replay with %d frames, want 1", len(buf))
	}
	data := toolCallArgs(buf[0])
	if data["raw_args_delta"] != `"tail"` {
		t.Fatalf("a lone delta was rewritten: %v", data)
	}
	if _, invented := data["raw_args"]; invented {
		t.Fatalf("a delta with no start became a whole input: %v", data["raw_args"])
	}
}

func toolResult(data map[string]any) types.StreamEvent {
	return types.StreamEvent{Type: types.WSTypeToolResult, Data: data}
}

// replayEvents names what a subscriber of the task is owed, one entry per frame: the event, plus the call
// a tool frame belongs to.
func replayEvents(t *testing.T, asm *AppStreamManager, taskKey string) []string {
	t.Helper()
	var names []string
	for _, frame := range replayedFrames(asm, taskKey) {
		var envelope struct {
			Event string `json:"event"`
			Data  struct {
				ToolID string `json:"tool_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(frame, &envelope); err != nil {
			t.Fatalf("replayed frame does not read as JSON: %v", err)
		}
		name := envelope.Event
		if envelope.Data.ToolID != "" {
			name += "/" + envelope.Data.ToolID
		}
		names = append(names, name)
	}
	return names
}

// TestDurabilityTrimKeepsWhatNoRowAnswers: once the executor marks the conversation durable, the buffer
// keeps only what no row answers — the call still running, and the newest value of each state event.
func TestDurabilityTrimKeepsWhatNoRowAnswers(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	send := func(events ...types.StreamEvent) {
		for _, e := range events {
			asm.SendTaskEvent("proj-1", "task-1", e)
		}
	}

	send(tokenEvent("thinking out loud"))
	send(toolCall(map[string]any{"tool_id": "call_1", "tool_name": "bash", "raw_args": `{"command":"ls"}`}))
	send(toolResult(map[string]any{"tool_id": "call_1", "output": "a  b  c"}))
	send(tokenEvent("and then"))
	send(toolCall(map[string]any{"tool_id": "call_2", "tool_name": "bash", "raw_args": `{"command":"pwd"}`}))
	send(toolResult(map[string]any{"tool_id": "call_2", "output": "/tmp"}))
	// A call whose result has not arrived: no row answers for it yet.
	send(toolCall(map[string]any{"tool_id": "call_3", "tool_name": "bash", "raw_args": `{"command":"date"}`}))
	send(
		types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{"prompt_tokens": 1}},
		types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{"prompt_tokens": 2}},
		types.StreamEvent{Type: types.WSTypeQueue, Data: map[string]any{"position": 1}},
		types.TurnStatusEvent("running", "generating"),
	)

	asm.DurableThrough("proj-1", "task-1")

	want := []string{
		"tool_call/call_3",
		"stats",
		"queue",
		"status",
	}
	got := replayEvents(t, asm, "proj-1:task-1")
	if len(got) != len(want) {
		t.Fatalf("trim left %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("trim left %v, want %v", got, want)
		}
	}
	// The state value it kept is the newest one, not the first.
	last := replayedFrames(asm, "proj-1:task-1")[1]
	if data := toolCallArgs(last); data["prompt_tokens"] != float64(2) {
		t.Fatalf("stats kept %v, want the newest value", data["prompt_tokens"])
	}
}

// The trim drops an advisory's frame once its row lands; held as a state value instead, the note replays to
// every chat that opens the task, below the newest row that chat has already read.
func TestDurabilityTrimDropsAnAdvisoryTheRowsAnswer(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeSummarization, Data: map[string]any{"id": "sum-1", "summary": "the summary"}})
	asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeAdvisory, Data: map[string]any{"id": "adv-1", "kind": "context_cut", "text": "the cut point"}})
	asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{"prompt_tokens": 7}})

	// Before any row lands, a subscriber is owed the whole compaction.
	if got := strings.Join(replayEvents(t, asm, "proj-1:task-1"), ","); got != "summarization,advisory,stats" {
		t.Fatalf("a replay before the rows landed handed %q, want the compaction, its note and the state value", got)
	}

	asm.DurableThrough("proj-1", "task-1")

	if got := strings.Join(replayEvents(t, asm, "proj-1:task-1"), ","); got != "stats" {
		t.Fatalf("the trim left %q, want the state value alone: the rows answer for the compaction and its note", got)
	}
}

func TestDurabilityTrimDistinguishesRowBackedHints(t *testing.T) {
	t.Run("row-backed hint is answered by its row", func(t *testing.T) {
		asm := NewAppStreamManager(nil, nil)
		asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeHint, Data: map[string]any{
			"id": "hint-1", "role": "user", "kind": "compaction_hint", "content": "context hint",
			"created_at": "2026-09-10T10:01:00Z",
		}})
		asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{"prompt_tokens": 7}})

		if got := strings.Join(replayEvents(t, asm, "proj-1:task-1"), ","); got != "hint,stats" {
			t.Fatalf("before the row landed the replay left %q, want the hint and state value", got)
		}

		asm.DurableThrough("proj-1", "task-1")

		if got := strings.Join(replayEvents(t, asm, "proj-1:task-1"), ","); got != "stats" {
			t.Fatalf("trim left %q, want the state value alone: the row answers for the hint", got)
		}
	})

	t.Run("hint without a row remains replayable", func(t *testing.T) {
		asm := NewAppStreamManager(nil, nil)
		asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeHint, Data: map[string]any{
			"role": "system", "content": "live-only note",
		}})

		if got := strings.Join(replayEvents(t, asm, "proj-1:task-1"), ","); got != "hint" {
			t.Fatalf("before the row landed the replay left %q, want the live-only hint", got)
		}

		asm.DurableThrough("proj-1", "task-1")

		if got := strings.Join(replayEvents(t, asm, "proj-1:task-1"), ","); got != "hint" {
			t.Fatalf("trim left %q, want the live-only hint", got)
		}
	})
}

// A buffer the trim empties gives up its slot, so an idle task holds none of the 64 buffers forever.
func TestDurabilityTrimRetiresABufferWithNothingLeft(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	asm.SendTaskEvent("proj-1", "task-1", tokenEvent("x"))
	asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": "call_1", "tool_name": "bash"}))
	asm.SendTaskEvent("proj-1", "task-1", toolResult(map[string]any{"tool_id": "call_1", "output": "done"}))

	asm.DurableThrough("proj-1", "task-1")

	if got := len(replayedFrames(asm, "proj-1:task-1")); got != 0 {
		t.Fatalf("trim left %d frames, want none: every one of them is a row now", got)
	}
	if held := len(asm.taskBuffers); held != 0 {
		t.Fatalf("%d task buffers held after the trim, want the key retired", held)
	}
}

// TestAClientWithoutRowsIsOwedWhatATrimWouldDrop: the trim trades replay content for rows the client can
// read, so it cannot run for a client whose read failed.
func TestAClientWithoutRowsIsOwedWhatATrimWouldDrop(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	fs := dialStream(t, asm)
	fs.subscribeTaskWithoutRows(t, "proj-1", "task-1")
	awaitNoRowsClaim(t, asm, "proj-1:task-1", true)

	asm.SendTaskEvent("proj-1", "task-1", tokenEvent("all of it"))
	asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": "call_1", "tool_name": "bash"}))
	asm.SendTaskEvent("proj-1", "task-1", toolResult(map[string]any{"tool_id": "call_1", "output": "done"}))
	asm.DurableThrough("proj-1", "task-1")

	if got := len(replayedFrames(asm, "proj-1:task-1")); got != 3 {
		t.Fatalf("a client with no rows was trimmed to %d frames, want the whole buffer", got)
	}

	// Releasing the key releases the claim, so a later trim of that task runs as it does for everyone else.
	fs.sendSubscription(t, "unsubscribe_task", "proj-1", "task-1")
	awaitNoRowsClaim(t, asm, "proj-1:task-1", false)
	asm.DurableThrough("proj-1", "task-1")
	if got := len(replayedFrames(asm, "proj-1:task-1")); got != 0 {
		t.Fatalf("after the release the trim left %d frames, want none", got)
	}
}

// TestDurabilityTrimLeavesTheUndurableTail keeps the trim's size claim: `go test ./backend/stream -run
// DurabilityTrimLeaves -v` prints what a 60-iteration turn owed a mid-turn subscriber before and after.
func TestDurabilityTrimLeavesTheUndurableTail(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	body := strings.Repeat("func example() int { return 1 }\n", (6<<10)/29)
	for i := range 60 {
		call := fmt.Sprintf("call_%02d", i)
		asm.SendTaskEvent("proj-1", "task-1", tokenEvent("thinking about the tree"))
		asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": call, "tool_name": "edit_file", "raw_args": body}))
		asm.SendTaskEvent("proj-1", "task-1", toolResult(map[string]any{"tool_id": call, "output": body, "success": true}))
		asm.SendTaskEvent("proj-1", "task-1", types.StreamEvent{Type: types.WSTypeStats, Data: map[string]any{"prompt_tokens": i}})
	}
	before := measureReplay(asm, "proj-1:task-1")

	// The call the next subscriber is owed: announced, no result row yet.
	asm.SendTaskEvent("proj-1", "task-1", toolCall(map[string]any{"tool_id": "call_running", "tool_name": "bash", "raw_args": `{"command":"make"}`}))
	asm.DurableThrough("proj-1", "task-1")
	after := measureReplay(asm, "proj-1:task-1")

	t.Logf("a mid-turn subscriber was owed %d frames / %d KiB before the trim, %d frames / %d KiB after",
		before.frames, before.bytes>>10, after.frames, after.bytes>>10)
	if after.bytes*20 > before.bytes {
		t.Errorf("the trim left %d of the buffer's %d bytes: the rows already answer the rest", after.bytes, before.bytes)
	}
	if got := replayEvents(t, asm, "proj-1:task-1"); len(got) != 2 || got[0] != "stats" || got[1] != "tool_call/call_running" {
		t.Errorf("after the trim a subscriber is owed %v, want the newest stats and the running call", got)
	}
}

// TestConversationRevisionCountsDurableWrites: the revision moves once per durable write and for nothing that
// is not a row.
func TestConversationRevisionCountsDurableWrites(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	if got := asm.ConversationRevision("proj-1", "task-1"); got != 0 {
		t.Fatalf("a task with no writes is at revision %d, want 0", got)
	}
	// A token is stream content, not a row.
	asm.SendTaskEvent("proj-1", "task-1", tokenEvent("streaming is not a row"))
	if got := asm.ConversationRevision("proj-1", "task-1"); got != 0 {
		t.Fatalf("a token frame moved the revision to %d, want it to wait for the row", got)
	}
	asm.DurableThrough("proj-1", "task-1")
	asm.DurableThrough("proj-1", "task-1")
	if got := asm.ConversationRevision("proj-1", "task-1"); got != 2 {
		t.Fatalf("revision is %d after two durable writes, want 2", got)
	}
	if other := asm.ConversationRevision("proj-1", "task-2"); other != 0 {
		t.Fatalf("another task of the same project reads %d, want its own count", other)
	}
	if asm.ConversationEpoch() == "" {
		t.Fatal("no epoch: a client cannot tell a fresh process from an idle one")
	}
}

// TestConversationRevisionMovesWhenTheTrimIsDeclined: the count is not a statistic about the buffer.
func TestConversationRevisionMovesWhenTheTrimIsDeclined(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	fs := dialStream(t, asm)
	fs.subscribeTaskWithoutRows(t, "proj-1", "task-1")
	awaitNoRowsClaim(t, asm, "proj-1:task-1", true)

	asm.DurableThrough("proj-1", "task-1")

	if got := asm.ConversationRevision("proj-1", "task-1"); got != 1 {
		t.Fatalf("revision is %d with the trim declined, want 1", got)
	}
}

// TestConversationRevisionIsRetiredWithTheTask: a deleted task leaves no count behind, and a reused key starts
// at zero, which a client reads as a cursor it cannot match.
func TestConversationRevisionIsRetiredWithTheTask(t *testing.T) {
	asm := NewAppStreamManager(nil, nil)
	asm.DurableThrough("proj-1", "task-1")
	asm.BroadcastTaskDeleted("proj-1", "task-1")
	if got := asm.ConversationRevision("proj-1", "task-1"); got != 0 {
		t.Fatalf("a deleted task still counts %d, want its entry retired", got)
	}
}

func measureReplay(asm *AppStreamManager, taskKey string) replayFootprint {
	var size replayFootprint
	for _, frame := range replayedFrames(asm, taskKey) {
		size.frames++
		size.bytes += len(frame)
	}
	return size
}

// awaitNoRowsClaim waits for the hub to record (or, with want=false, drop) a connection's NoRows claim. A
// subscribe frame is answered with a replay rather than an ack, so nothing read proves the claim landed.
func awaitNoRowsClaim(t *testing.T, asm *AppStreamManager, taskKey string, want bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		asm.mu.RLock()
		held := asm.holdsTaskWithoutRowsLocked(taskKey)
		asm.mu.RUnlock()
		if held == want {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("claim on %s = %v, want %v", taskKey, held, want)
		case <-time.After(time.Millisecond):
		}
	}
}

func toolCall(data map[string]any) types.StreamEvent {
	return types.StreamEvent{Type: types.WSTypeToolCall, Data: data}
}

// replayedFrames is what a subscriber of the task is owed: the buffer with one frame per streaming
// tool call. It is the two steps subscribeTask takes, so a test reading the buffer reads the replay.
func replayedFrames(asm *AppStreamManager, taskKey string) [][]byte {
	queued := foldToolCallFrames(asm.taskBufferFrames(taskKey))
	frames := make([][]byte, 0, len(queued))
	for _, frame := range queued {
		frames = append(frames, frame.data)
	}
	return frames
}
