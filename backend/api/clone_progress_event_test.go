package api

import (
	"testing"

	"mike/backend/git"
)

func TestCloneProgressEventCarriesOptionalTransferMeasurements(t *testing.T) {
	received, rate := int64(1572864), int64(2359296)
	event := cloneProgressEvent(git.CloneProgress{
		Percent:        42,
		ReceivedBytes:  &received,
		BytesPerSecond: &rate,
	})
	if got, ok := event["received_bytes"].(int64); !ok || got != received {
		t.Errorf("received_bytes = %v, want %d", event["received_bytes"], received)
	}
	if got, ok := event["bytes_per_second"].(int64); !ok || got != rate {
		t.Errorf("bytes_per_second = %v, want %d", event["bytes_per_second"], rate)
	}

	withoutMeasurements := cloneProgressEvent(git.CloneProgress{Percent: 10})
	if _, ok := withoutMeasurements["received_bytes"]; ok {
		t.Error("received_bytes was emitted without a Git measurement")
	}
	if _, ok := withoutMeasurements["bytes_per_second"]; ok {
		t.Error("bytes_per_second was emitted without a Git measurement")
	}
}
