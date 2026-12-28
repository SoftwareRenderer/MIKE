package store

import (
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestSandboxMemoryPeakSurvivesFullRowUpdate(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-peak", "peak", "/tmp/peak")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-peak", "proj-peak")); err != nil {
		t.Fatalf("create task: %v", err)
	}

	stale, err := s.TaskByID("task-peak")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if stale.SandboxMemoryPeakMB != 0 {
		t.Fatalf("a new task must start with no recorded peak, got %d", stale.SandboxMemoryPeakMB)
	}

	if err := s.RecordTaskSandboxMemory("task-peak", 742, 2); err != nil {
		t.Fatalf("record peak: %v", err)
	}

	// Read before the peak was recorded, written back after it.
	stale.Title = "renamed after the run"
	stale.Output = "written by a stale copy"
	if err := s.UpdateTask(stale); err != nil {
		t.Fatalf("full-row update from a stale copy: %v", err)
	}

	got, err := s.TaskByID("task-peak")
	if err != nil {
		t.Fatalf("get task after update: %v", err)
	}
	if got.SandboxMemoryPeakMB != 742 {
		t.Errorf("peak = %d after a full-row UpdateTask, want 742 — UpdateTask must not own this column", got.SandboxMemoryPeakMB)
	}
	if got.SandboxOOMKills != 2 {
		t.Errorf("OOM kills = %d after a full-row UpdateTask, want 2 — UpdateTask must not own this column either", got.SandboxOOMKills)
	}
	// The caller broadcasts the struct it wrote, so it must come back holding the peak the
	// sink recorded in the meantime.
	if stale.SandboxMemoryPeakMB != 742 {
		t.Errorf("the written-back copy carries peak %d, want 742", stale.SandboxMemoryPeakMB)
	}
	if stale.SandboxOOMKills != 2 {
		t.Errorf("the written-back copy carries %d OOM kills, want 2 — a broadcast of it would clear the alert", stale.SandboxOOMKills)
	}
	if got.Title != "renamed after the run" {
		t.Errorf("the peak column must not block the rest of UpdateTask, title = %q", got.Title)
	}
}

// The two columns no full-row write owns are also the two that outlive the process that measured them:
// a peak or a dismissal recorded before a restart is still there after it, or the card re-alerts a person
// who already dismissed it.
func TestSandboxMemoryColumnsPersistAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sandbox-memory.db")
	s, err := NewStore(dbPath)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	if err := s.CreateProject(newProject("proj-reopen", "reopen", "/tmp/reopen")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-reopen", "proj-reopen")); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := s.RecordTaskSandboxMemory("task-reopen", 900, 1); err != nil {
		t.Fatalf("record peak: %v", err)
	}
	if err := s.DismissTaskMemoryAlert("task-reopen", 700, 0, 700); err != nil {
		t.Fatalf("dismiss alert: %v", err)
	}
	s.Close()

	s2, err := NewStore(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()

	got, err := s2.Task("proj-reopen", "task-reopen")
	if err != nil {
		t.Fatalf("get task after reopen: %v", err)
	}
	if got.SandboxMemoryPeakMB != 900 || got.SandboxOOMKills != 1 {
		t.Errorf("peak = %d with %d OOM kills, want 900 and 1", got.SandboxMemoryPeakMB, got.SandboxOOMKills)
	}
	if got.MemoryAlertAck == nil || *got.MemoryAlertAck != (types.MemoryAlertAck{PeakMB: 700, OOMKills: 0, LimitMB: 700}) {
		t.Errorf("ack after reopen = %+v, want {700 0 700}", got.MemoryAlertAck)
	}
}

// Both columns have one writer outside UpdateTask, and both are called on a teardown path that also
// carries the project-level container's "proj:…" key and any task deleted mid-run. Neither is a
// teardown failure.
func TestSandboxMemoryWritesIgnoreAnUnknownTask(t *testing.T) {
	s := testStore(t)
	for _, tc := range []struct {
		name  string
		write func(*Store, string) error
	}{
		{"recording a peak", func(s *Store, id string) error { return s.RecordTaskSandboxMemory(id, 512, 4) }},
		{"dismissing an alert", func(s *Store, id string) error { return s.DismissTaskMemoryAlert(id, 512, 1, 1024) }},
	} {
		t.Run(tc.name+" for a task with no row", func(t *testing.T) {
			if err := tc.write(s, "proj:gone"); err != nil {
				t.Errorf("%v", err)
			}
		})
	}
}

// One dismissal must serve every device: it lands, it replaces, and a stale row write keeps it.
func TestDismissTaskMemoryAlertLandsOnTheRow(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-ack", "ack", "/tmp/ack")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-ack", "proj-ack")); err != nil {
		t.Fatalf("create task: %v", err)
	}

	untouched, err := s.TaskByID("task-ack")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if untouched.MemoryAlertAck != nil {
		t.Fatalf("a task nobody dismissed must read as no acknowledgement, got %+v", untouched.MemoryAlertAck)
	}
	encoded, err := json.Marshal(untouched)
	if err != nil {
		t.Fatalf("marshal task: %v", err)
	}
	if !strings.Contains(string(encoded), `"memory_alert_ack":null`) {
		t.Errorf("an undismissed alert serialises as null so the client sees one shape: %s", encoded)
	}

	before := untouched.UpdatedAt
	if err := s.DismissTaskMemoryAlert("task-ack", 1024, 2, 1024); err != nil {
		t.Fatalf("dismiss alert: %v", err)
	}
	got, err := s.TaskByID("task-ack")
	if err != nil {
		t.Fatalf("get task after dismiss: %v", err)
	}
	if got.MemoryAlertAck == nil || *got.MemoryAlertAck != (types.MemoryAlertAck{PeakMB: 1024, OOMKills: 2, LimitMB: 1024}) {
		t.Fatalf("ack = %+v, want {1024 2 1024}", got.MemoryAlertAck)
	}
	// The board sorts on updated_at; dismissing is no reason to move a card.
	if !got.UpdatedAt.Equal(before) {
		t.Errorf("updated_at moved from %s to %s", before, got.UpdatedAt)
	}

	// A worse run re-armed the alert, so this replaces the stored numbers.
	if err := s.DismissTaskMemoryAlert("task-ack", 2048, 5, 1024); err != nil {
		t.Fatalf("dismiss the re-armed alert: %v", err)
	}
	again, err := s.TaskByID("task-ack")
	if err != nil {
		t.Fatalf("get task after second dismiss: %v", err)
	}
	if again.MemoryAlertAck == nil || *again.MemoryAlertAck != (types.MemoryAlertAck{PeakMB: 2048, OOMKills: 5, LimitMB: 1024}) {
		t.Fatalf("ack = %+v, want the second dismissal to replace the first", again.MemoryAlertAck)
	}

	// A stale copy that never saw the click must not erase it.
	stale := untouched
	stale.Title = "renamed after the dismissal"
	if err := s.UpdateTask(stale); err != nil {
		t.Fatalf("full-row update from a stale copy: %v", err)
	}
	if stale.MemoryAlertAck == nil || stale.MemoryAlertAck.OOMKills != 5 {
		t.Errorf("the written-back copy carries ack %+v, want the stored one — its broadcast would clear an unseen alert", stale.MemoryAlertAck)
	}
	kept, err := s.TaskByID("task-ack")
	if err != nil {
		t.Fatalf("get task after the stale update: %v", err)
	}
	if kept.MemoryAlertAck == nil || *kept.MemoryAlertAck != (types.MemoryAlertAck{PeakMB: 2048, OOMKills: 5, LimitMB: 1024}) {
		t.Fatalf("ack after a stale full-row update = %+v", kept.MemoryAlertAck)
	}
}

// The flag says "someone dismissed", not the numbers: zeros can be a real dismissal.
func TestDismissTaskMemoryAlertRecordsADismissalOfNothingButKills(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-ack-zero", "ack zero", "/tmp/ack-zero")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-ack-zero", "proj-ack-zero")); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := s.DismissTaskMemoryAlert("task-ack-zero", 0, 2, 0); err != nil {
		t.Fatalf("dismiss alert: %v", err)
	}
	got, err := s.TaskByID("task-ack-zero")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.MemoryAlertAck == nil {
		t.Fatal("a dismissal at {peak 0, 2 kills, no limit} is a real one and must not read as never dismissed")
	}
	if *got.MemoryAlertAck != (types.MemoryAlertAck{PeakMB: 0, OOMKills: 2, LimitMB: 0}) {
		t.Errorf("ack = %+v, want {0 2 0}", got.MemoryAlertAck)
	}
}

func TestSetMemoryPressurePausedOutputGuard(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-out", "out", "/tmp/out")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	newTaskInState(t, s, "sup-paused", "proj-out", types.StatusInProgress, types.ExecStatePaused)
	newTaskInState(t, s, "user-paused", "proj-out", types.StatusInProgress, types.ExecStatePaused)
	newTaskInState(t, s, "still-running", "proj-out", types.StatusInProgress, types.ExecStateRunning)
	for _, id := range []string{"sup-paused", "still-running"} {
		if err := s.SetMemorySupervisorPaused(id, true); err != nil {
			t.Fatalf("set flag on %s: %v", id, err)
		}
	}

	for _, id := range []string{"user-paused", "still-running"} {
		changed, err := s.SetMemoryPressurePausedOutput(id, "memory pressure")
		if err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
		if changed {
			t.Errorf("%s: must refuse a row that is not paused-by-supervisor", id)
		}
	}

	changed, err := s.SetMemoryPressurePausedOutput("sup-paused", "memory pressure")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("a paused row carrying the flag must accept the text")
	}
	got, err := s.TaskByID("sup-paused")
	if err != nil {
		t.Fatal(err)
	}
	if got.Output != "memory pressure" {
		t.Errorf("output = %q, want the reason the supervisor gave", got.Output)
	}

	if err := s.SetMemorySupervisorPaused("sup-paused", false); err != nil {
		t.Fatal(err)
	}
	changed, err = s.SetMemoryPressurePausedOutput("sup-paused", "still mine")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("a row whose flag a start cleared is no longer the supervisor's to annotate")
	}
}

// TestSandboxNetTotalsSurviveFullRowUpdate is the same guarantee for the relayed totals: the sink
// owns those two columns, and a full-row write from a stale copy must not clobber or drop them.
func TestSandboxNetTotalsSurviveFullRowUpdate(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-net", "net", "/tmp/net")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-net", "proj-net")); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := s.RecordTaskSandboxNetTotals("task-net", 1<<40, 5678); err != nil {
		t.Fatalf("record totals: %v", err)
	}
	if err := s.RecordTaskSandboxNetTotals("task-nowhere", 1, 1); err != nil {
		t.Errorf("an unknown task ID must be a no-op, got %v", err)
	}

	stale, err := s.TaskByID("task-net")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	stale.Title = "renamed after the run"
	if err := s.UpdateTask(stale); err != nil {
		t.Fatalf("full-row update: %v", err)
	}
	got, err := s.TaskByID("task-net")
	if err != nil {
		t.Fatalf("get task after update: %v", err)
	}
	if got.SandboxNetRxTotal != 1<<40 || got.SandboxNetTxTotal != 5678 {
		t.Errorf("totals = %d/%d after UpdateTask, want 1TB/5678 — UpdateTask must not own these columns", got.SandboxNetRxTotal, got.SandboxNetTxTotal)
	}
	if stale.SandboxNetRxTotal != 1<<40 {
		t.Errorf("the written-back copy carries rx %d, want 1<<40 — a broadcast of it would blank the saved run", stale.SandboxNetRxTotal)
	}
	if got.Title != "renamed after the run" {
		t.Errorf("the totals columns must not block the rest of UpdateTask, title = %q", got.Title)
	}
}

func TestSandboxNetTotalsAccumulateAcrossRuns(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-net-accumulate", "net", "/tmp/net-accumulate")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateTask(newTask("task-net-accumulate", "proj-net-accumulate")); err != nil {
		t.Fatalf("create task: %v", err)
	}
	for _, totals := range [][2]uint64{{10, 3}, {20, 4}, {0, 0}} {
		if err := s.RecordTaskSandboxNetTotals("task-net-accumulate", totals[0], totals[1]); err != nil {
			t.Fatalf("record run totals %v: %v", totals, err)
		}
	}
	got, err := s.TaskByID("task-net-accumulate")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.SandboxNetRxTotal != 30 || got.SandboxNetTxTotal != 7 {
		t.Errorf("totals = %d/%d, want 30/7 after two runs and a quiet refresh", got.SandboxNetRxTotal, got.SandboxNetTxTotal)
	}
}
