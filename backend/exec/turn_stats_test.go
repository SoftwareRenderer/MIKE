package exec

import (
	"encoding/json/v2"
	"slices"
	"testing"
	"time"
)

// TestTurnStatsFrameIsTheFlatCompletePayload pins the keys the panel reads off the complete frame, and no
// others: timing belongs to the stored row, and the frame carries that row's instant. TestGoldenWire covers
// HTTP bodies only, so no other gate would see a renamed or dropped frame key.
func TestTurnStatsFrameIsTheFlatCompletePayload(t *testing.T) {
	at := time.Date(2026, 9, 10, 10, 0, 0, 123456789, time.UTC)
	row := storedRow{id: "msg-1", at: at}
	frame := turnStatsFrame("review", row, 11, 22, 33, "llama-3", nil)

	want := []string{
		"assistant_message_id", "cache_tokens", "created_at", "model_name",
		"predicted_tokens", "prompt_tokens", "state",
	}
	got := make([]string, 0, len(frame))
	for k := range frame {
		got = append(got, k)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("frame keys = %v, want %v", got, want)
	}
	for k, want := range map[string]any{
		"state": "review", "assistant_message_id": "msg-1", "created_at": "2026-09-10T10:00:00Z",
		"prompt_tokens": 11, "predicted_tokens": 22, "cache_tokens": 33,
		"model_name": "llama-3",
	} {
		if frame[k] != want {
			t.Errorf("frame[%q] = %#v, want %#v", k, frame[k], want)
		}
	}

	withSummary := turnStatsFrame("idle", storedRow{id: "msg-2", at: at}, 1, 2, 3, "m", map[string]any{"summary": "Agent finished responding"})
	if withSummary["summary"] != "Agent finished responding" || len(withSummary) != len(want)+1 {
		t.Errorf("extra not merged into a 7-key frame: %#v", withSummary)
	}

	// A completion naming no row carries no instant.
	noRow := turnStatsFrame("idle", storedRow{}, 0, 0, 0, "m", nil)
	if _, ok := noRow["created_at"]; ok {
		t.Errorf("a frame naming no row carries created_at: %v", noRow["created_at"])
	}

	// A nested value would reach the panel as an object.
	b, err := json.Marshal(turnStatsFrame("idle", storedRow{id: "msg-3", at: at}, 0, 0, 0, "m", nil))
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	for k, v := range wire {
		if _, nested := v.(map[string]any); nested {
			t.Errorf("frame[%q] is a nested object: %s", k, b)
		}
	}
}
