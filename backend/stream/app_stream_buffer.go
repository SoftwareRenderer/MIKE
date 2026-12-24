package stream

// The per-task replay buffer, and the durability rule that trims it. It holds what no conversation row
// answers yet, so a reconnect replays the turn it missed; once a row lands, DurableThrough lets the rows
// carry it instead (docs/reconnection.md → The Replay Buffer).

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"time"

	"mike/backend/types"
	"mike/pkg/logging"
)

// trimTaskBufferToUndurable keeps only undurable events and the latest state values.
func (asm *AppStreamManager) trimTaskBufferToUndurable(taskKey string) {
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	buf, held := asm.taskBuffers[taskKey]
	if !held {
		return
	}

	settled := make(map[string]bool)
	newestState := map[string]int{}
	for i, f := range buf {
		if f.settlesToolID != "" {
			settled[f.settlesToolID] = true
		}
		if !f.content {
			newestState[f.bucket] = i
		}
	}
	kept := make([]taskFrame, 0, len(buf))
	loaded := 0
	for i, f := range buf {
		running := f.toolID != "" && !settled[f.toolID]
		latestState := !f.content && newestState[f.bucket] == i
		if !running && !latestState {
			continue
		}
		kept = append(kept, f)
		loaded += len(f.data)
	}
	if len(kept) == 0 {
		// Nothing is owed but the rows, so this key gives up its buffer.
		asm.dropTaskBufferLocked(taskKey)
		return
	}
	asm.taskBuffers[taskKey] = kept
	asm.taskBufLoad[taskKey] = loaded
}

// holdsTaskWithoutRowsLocked reports whether any live connection holds this task while declaring it has no
// rows, which is what stops a trim. The caller holds at least asm.mu.
func (asm *AppStreamManager) holdsTaskWithoutRowsLocked(taskKey string) bool {
	for _, client := range asm.clients {
		if _, ok := client.noRowsTask[taskKey]; ok {
			return true
		}
	}
	return false
}

// conversationEpoch names this process. A revision restarts at zero with it, so the epoch is what turns "a
// process that forgot" into one re-read rather than a stale screen.
var conversationEpoch = strconv.FormatInt(time.Now().UnixNano(), 36)

// ConversationRevision counts the durable conversation writes this task has had in this process, which a client
// compares against the read it applied. It is a count, not a version: it restarts with the process and is
// dropped when the task is deleted, and a client that cannot match its cursor re-reads.
func (asm *AppStreamManager) ConversationRevision(projectID, taskID string) uint64 {
	key := projectID + ":" + taskID
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	return asm.convRev[key]
}

// ConversationEpoch is the value that tells a client whether the revisions it holds came from this process.
func (asm *AppStreamManager) ConversationEpoch() string { return conversationEpoch }

// DurableThrough tells the hub that everything the task has said up to now is a conversation row, so its
// buffer keeps only what no row answers. The executor calls it where a row lands, never at the frame that
// precedes the row: a `tool_result` frame arrives before its row is written. A path that removes rows calls it
// too.
func (asm *AppStreamManager) DurableThrough(projectID, taskID string) {
	key := projectID + ":" + taskID
	// The conversation moved whether or not the buffer is trimmed next.
	asm.taskBufMu.Lock()
	if asm.convRev == nil {
		asm.convRev = make(map[string]uint64)
	}
	asm.convRev[key]++
	asm.taskBufMu.Unlock()
	asm.mu.RLock()
	owed := asm.holdsTaskWithoutRowsLocked(key)
	asm.mu.RUnlock()
	if owed {
		return
	}
	asm.trimTaskBufferToUndurable(key)
}

func (asm *AppStreamManager) bufferTaskLocked(taskKey string, frame []byte, toolID, settlesToolID, bucket string, content bool) {
	if len(frame) > maxFrameBufferSize {
		return
	}

	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	if _, fresh := asm.taskBuffers[taskKey]; !fresh {
		asm.makeRoomForTaskBufferLocked()
		asm.taskBufOrder = append(asm.taskBufOrder, taskKey)
	}

	// The buffer owns its copy, because the send queue holds the same bytes for the sender.
	frameCopy := make([]byte, len(frame))
	copy(frameCopy, frame)
	buf := append(asm.taskBuffers[taskKey], taskFrame{data: frameCopy, toolID: toolID, settlesToolID: settlesToolID, bucket: bucket, content: content})

	loaded := asm.taskBufLoad[taskKey] + len(frameCopy)
	for len(buf) > asm.taskBufSize || (loaded > asm.taskBufBound && len(buf) > 1) {
		loaded -= len(buf[0].data)
		buf = buf[1:]
	}
	asm.taskBuffers[taskKey] = buf
	asm.taskBufLoad[taskKey] = loaded
}

// makeRoomForTaskBufferLocked evicts the oldest task buffer to make room for a new one.
func (asm *AppStreamManager) makeRoomForTaskBufferLocked() {
	if len(asm.taskBufOrder) == 0 || len(asm.taskBufOrder) < asm.taskBufKeys {
		return
	}
	oldest := asm.taskBufOrder[0]
	asm.taskBufOrder = asm.taskBufOrder[1:]
	logging.For(logging.Stream).Warnf("task replay buffers at their limit of %d, dropping the oldest (task=%s)", asm.taskBufKeys, oldest)
	delete(asm.taskBuffers, oldest)
	delete(asm.taskBufLoad, oldest)
}

func extractToolID(frame []byte) string {
	var parsed struct {
		Data jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal(frame, &parsed); err != nil {
		return ""
	}
	var data struct {
		ToolID string `json:"tool_id"`
	}
	if err := json.Unmarshal(parsed.Data, &data); err != nil {
		return ""
	}
	return data.ToolID
}

// foldToolCallFrames collapses the streaming deltas of one tool call into a single frame for a subscriber. A
// frame carrying the whole args supersedes what was collected, because args only grow, and a delta is
// appended to the whole held so far. A delta with no whole before it, which is what a trimmed buffer head
// leaves, stays a delta: there is nothing to join it to, and dropping it would hide the call.
func foldToolCallFrames(buf []taskFrame) []outboundFrame {
	out := make([]outboundFrame, 0, len(buf))
	heldAt := map[string]int{}
	for _, f := range buf {
		if f.toolID == "" {
			out = append(out, outboundFrame{data: f.data, bucket: f.bucket})
			continue
		}
		at, seen := heldAt[f.toolID]
		if !seen {
			heldAt[f.toolID] = len(out)
			out = append(out, outboundFrame{data: f.data, bucket: f.bucket})
			continue
		}
		out[at].data = foldToolCall(out[at].data, f.data)
	}
	return out
}

func foldToolCall(held, next []byte) []byte {
	var envelope map[string]any
	if err := json.Unmarshal(next, &envelope); err != nil {
		return next
	}
	data, _ := envelope["data"].(map[string]any)
	delta, isDelta := data["raw_args_delta"].(string)
	if !isDelta {
		return next
	}
	whole, ok := toolCallArgs(held)["raw_args"].(string)
	if !ok {
		return next
	}
	data["raw_args"] = whole + delta
	delete(data, "raw_args_delta")
	merged, err := json.Marshal(envelope)
	if err != nil {
		return next
	}
	return merged
}

// toolCallArgs reads the payload of a buffered task_event frame, or nil when it does not read as
// an object payload.
func toolCallArgs(frame []byte) map[string]any {
	var envelope struct {
		Data jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil || len(envelope.Data) == 0 {
		return nil
	}
	var data map[string]any
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return nil
	}
	return data
}

// taskBufferFrames returns a snapshot of the task's replay buffer.
func (asm *AppStreamManager) taskBufferFrames(taskKey string) []taskFrame {
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	buf := asm.taskBuffers[taskKey]
	frames := make([]taskFrame, len(buf))
	copy(frames, buf)
	return frames
}

// dropTaskBufferLocked retires one task's buffer and removes it from the eviction order, whose keys are
// always exactly the buffers held. The caller holds asm.taskBufMu.
func (asm *AppStreamManager) dropTaskBufferLocked(taskKey string) {
	delete(asm.taskBuffers, taskKey)
	delete(asm.taskBufLoad, taskKey)
	for i, key := range asm.taskBufOrder {
		if key == taskKey {
			asm.taskBufOrder = append(asm.taskBufOrder[:i], asm.taskBufOrder[i+1:]...)
			break
		}
	}
}

func (asm *AppStreamManager) clearTaskBuffer(taskKey string) {
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	asm.dropTaskBufferLocked(taskKey)
}

// forgetConversationRevision removes the conversation revision for a deleted task.
func (asm *AppStreamManager) forgetConversationRevision(projectID, taskID string) {
	key := projectID + ":" + taskID
	asm.taskBufMu.Lock()
	defer asm.taskBufMu.Unlock()
	delete(asm.convRev, key)
}

// ClearTaskBuffer removes the per-task ring buffer.
func (asm *AppStreamManager) ClearTaskBuffer(projectID, taskID string) {
	asm.clearTaskBuffer(projectID + ":" + taskID)
}

// contentFrame reports whether a stored row answers a buffered frame.
// Hints require both id and created_at; other hints remain state values.
func contentFrame(frame []byte, bucket string) bool {
	if bufferContentFrames[bucket] {
		return true
	}
	if bucket != string(types.WSTypeHint) {
		return false
	}
	var envelope struct {
		Data struct {
			ID        string `json:"id"`
			CreatedAt string `json:"created_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return false
	}
	return envelope.Data.ID != "" && envelope.Data.CreatedAt != ""
}

// bufferContentFrames lists frames that always form rows; hints require contentFrame().
var bufferContentFrames = map[string]bool{
	string(types.WSTypeToken):         true,
	string(types.WSTypeReasoning):     true,
	string(types.WSTypeToolCall):      true,
	string(types.WSTypeToolProgress):  true,
	string(types.WSTypeToolOutput):    true,
	string(types.WSTypeToolResult):    true,
	string(types.WSTypeUserMessage):   true,
	string(types.WSTypeSummarization): true,
	string(types.WSTypeAdvisory):      true,
	string(types.WSTypeError):         true,
}
