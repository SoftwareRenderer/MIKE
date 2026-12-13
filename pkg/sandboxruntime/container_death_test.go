package sandboxruntime

import (
	"strings"
	"testing"
	"time"
)

// Recorded `podman inspect -f '{{json .State}}'` output for the language server's sandbox that the memory
// controller killed at its 2 GiB limit, trimmed to the fields this reading asks for.
const recordedOOMKill = `{
  "Status": "exited",
  "Running": false,
  "Paused": false,
  "Restarting": false,
  "OOMKilled": true,
  "Dead": false,
  "Pid": 0,
  "ExitCode": 137,
  "Error": "",
  "StartedAt": "2026-12-13T07:43:19.679277814-05:00",
  "FinishedAt": "2026-12-13T07:43:29.379588923-05:00"
}`

// And the same container while it was healthy.
const recordedRunning = `{
  "Status": "running",
  "Running": true,
  "OOMKilled": false,
  "Pid": 612683,
  "ExitCode": 0,
  "StartedAt": "2026-12-13T07:43:19.679277814-05:00",
  "FinishedAt": "0001-01-01T00:00:00Z"
}`

// A container podman created but never started.
const recordedCreated = `{
  "Status": "created",
  "Running": false,
  "OOMKilled": false,
  "Pid": 0,
  "ExitCode": 0,
  "StartedAt": "0001-01-01T00:00:00Z",
  "FinishedAt": "0001-01-01T00:00:00Z"
}`

func TestParseContainerDeathReadsAnOOMKill(t *testing.T) {
	d, err := parseContainerDeath(recordedOOMKill)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !d.OOMKilled {
		t.Error("OOMKilled = false, want true")
	}
	if d.ExitCode != 137 {
		t.Errorf("ExitCode = %d, want 137", d.ExitCode)
	}
	if !d.Exited() {
		t.Error("Exited() = false for an exited container")
	}
	want := time.Date(2026, 12, 13, 12, 43, 29, 379588923, time.UTC)
	if !d.FinishedAt.Equal(want) {
		t.Errorf("FinishedAt = %v, want %v", d.FinishedAt, want)
	}
	if d.Status != "exited" {
		t.Errorf("Status = %q, want exited", d.Status)
	}
}

func TestParseContainerDeathDistinguishesStates(t *testing.T) {
	running, err := parseContainerDeath(recordedRunning)
	if err != nil {
		t.Fatalf("parse running: %v", err)
	}
	if running.Exited() || running.OOMKilled {
		t.Errorf("a live container read as exited=%v oom=%v", running.Exited(), running.OOMKilled)
	}
	if !running.FinishedAt.IsZero() {
		t.Errorf("FinishedAt = %v, want zero for a container that has not stopped", running.FinishedAt)
	}

	// A container podman never started is not an exit: no language server ever ran inside it.
	created, err := parseContainerDeath(recordedCreated)
	if err != nil {
		t.Fatalf("parse created: %v", err)
	}
	if created.Exited() {
		t.Error("Exited() = true for a container still in created")
	}

	// A stop MIKE asked for is an exit that was not the memory controller's doing.
	stopped, err := parseContainerDeath(`{"Status":"exited","OOMKilled":false,"ExitCode":143,"FinishedAt":"2026-12-13T08:00:00Z"}`)
	if err != nil {
		t.Fatalf("parse stopped: %v", err)
	}
	if !stopped.Exited() || stopped.OOMKilled {
		t.Errorf("stopped read as exited=%v oom=%v, want true/false", stopped.Exited(), stopped.OOMKilled)
	}
}

func TestParseContainerDeathRefusesGarbage(t *testing.T) {
	for _, in := range []string{"", "   ", "exited|true|137", "<html>podman is unhappy</html>", `{"ExitCode":"seven"}`} {
		_, err := parseContainerDeath(in)
		if err == nil {
			t.Errorf("parse(%q) succeeded, want an error", in)
			continue
		}
		if !strings.Contains(err.Error(), "container") {
			t.Errorf("parse(%q) error %q does not name what it read", in, err)
		}
	}
}
