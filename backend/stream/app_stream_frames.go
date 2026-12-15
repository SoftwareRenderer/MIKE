package stream

// The frame vocabulary of /api/stream. Inbound frames are typed (AppStreamMessage, whose Data is a
// jsontext.Value read by whoever needs it); outbound frames are flat maps built where they are broadcast,
// with no shared envelope in Go (docs/api-contract.md → Frames).

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"

	"mike/backend/git"
	"mike/backend/types"
)

func filterInternalPathsFromHashes(hashes map[string]string) map[string]string {
	if len(hashes) == 0 {
		return nil
	}
	filtered := make(map[string]string, len(hashes))
	for path, hash := range hashes {
		if !git.IsInternalFile(path) {
			filtered[path] = hash
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func filterInternalPathsFromList(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(paths))
	for _, p := range paths {
		if !git.IsInternalFile(p) {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

const maxFrameBufferSize = 256 * 1024 // 256KB

// UserMessage carries a user message and optional model override.
type UserMessage struct {
	Content         string
	ModelName       string
	ServerURL       string
	ReasoningEffort string
	Attachments     string
	Regenerate      bool
	ContextChanged  bool
}

// AppStreamMessage is the envelope for client-to-server messages.
type AppStreamMessage struct {
	Type string         `json:"type"`
	Data jsontext.Value `json:"data"`
}

// AppStreamSubscription is the data for subscribe/unsubscribe messages.
type AppStreamSubscription struct {
	ProjectID string `json:"project_id"`
	TaskID    string `json:"task_id,omitempty"`
	// KnownStats maps a done task ID to the updated_at timestamp the client holds. When task.UpdatedAt
	// matches it, the initial task_diff_stats frame is skipped, because the client's cache is current.
	KnownStats map[string]string `json:"known_stats,omitempty"`
	// NoRows says the client holds no stored conversation, so the task's replay buffer is kept whole
	// (DurableThrough()). The client drops the claim after its first successful read.
	NoRows bool `json:"no_rows,omitzero"`
}

type taskFrame struct {
	data   []byte
	toolID string
	// settlesToolID names the tool call this frame reports the result of. The replay fold matches frames
	// by toolID, and a result's ID is held apart from it.
	settlesToolID string
	bucket        string
}

// appFrame builds one app-stream frame. The "type" key and the event name are written here and nowhere else
// in this package: a name spelled inline is a second spelling of the types.WSType constant, and the parity
// rule that compares the vocabulary against what the browser reads sees only the constants. Map keys marshal
// sorted, so this changes no byte on the wire.
func appFrame(event types.WSMessageType, fields map[string]any) map[string]any {
	frame := make(map[string]any, len(fields)+1)
	frame["type"] = string(event)
	maps.Copy(frame, fields)
	return frame
}

// outboundFrameOf encodes one app-stream frame and names its bucket from the frame's own "type", so a
// builder states the event once.
func outboundFrameOf(frame map[string]any) (*outboundFrame, error) {
	msg, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	return &outboundFrame{data: msg, bucket: frameBucket(frame)}, nil
}

// TaskEventPayload builds the flat task_event envelope SendTaskEvent and the on-subscribe replay share, e.g.
// the latest sandbox stats.
func TaskEventPayload(taskID string, event types.StreamEvent) map[string]any {
	return appFrame(types.WSTypeTaskEvent, map[string]any{
		"task_id": taskID,
		"event":   string(event.Type),
		"data":    event.Data,
	})
}

var toolCallMarker = []byte(`"event":"tool_call"`)

// toolResultMarker identifies frames reporting tool call results.
var toolResultMarker = []byte(`"event":"tool_result"`)
