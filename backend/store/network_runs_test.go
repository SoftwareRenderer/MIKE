package store

import (
	"path/filepath"
	"reflect"
	"testing"

	"mike/backend/types"
)

func TestNetworkRunsSurviveReopenAndKeepRunsDistinct(t *testing.T) {
	path := filepath.Join(t.TempDir(), "network.db")
	s, err := NewStore(path)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	seedTask(t, s, "network-project", "network-task")

	first := types.SandboxNetworkStats{
		RunID:      11,
		Running:    true,
		Flows:      []types.SandboxNetworkFlow{{Proto: 6, State: "open", Remote: "192.0.2.1:443", RxBytes: 10, TxBytes: 2}},
		Closed:     []types.SandboxNetworkFlow{{Proto: 17, State: "closed", Remote: "192.0.2.2:53", RxBytes: 20, TxBytes: 3}},
		Blocked:    []types.SandboxNetworkBlocked{{Proto: 6, Dest: "192.0.2.3:80", Count: 2}},
		DNSServers: []string{"192.0.2.53"},
		RxTotal:    30,
		TxTotal:    5,
	}
	second := types.SandboxNetworkStats{
		RunID:   12,
		Flows:   []types.SandboxNetworkFlow{{Proto: 6, State: "open", Remote: "198.51.100.1:443", RxBytes: 40, TxBytes: 4}},
		RxTotal: 40,
		TxTotal: 4,
	}
	if err := s.RecordNetworkRun("network-task", first); err != nil {
		t.Fatalf("record first run: %v", err)
	}
	if err := s.RecordNetworkRun("network-task", second); err != nil {
		t.Fatalf("record second run: %v", err)
	}
	first.RxTotal = 31
	if err := s.RecordNetworkRun("network-task", first); err != nil {
		t.Fatalf("replace first run snapshot: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	s, err = NewStore(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer s.Close()
	got, err := s.NetworkRuns("network-task")
	if err != nil {
		t.Fatalf("read network runs: %v", err)
	}
	if len(got) != 2 || got[0].RunID != 11 || got[1].RunID != 12 {
		t.Fatalf("runs = %+v, want run IDs 11 and 12", got)
	}
	if got[0].Running || got[1].Running {
		t.Error("durable runs must be historical, not live")
	}
	if got[0].RxTotal != 31 || got[1].RxTotal != 40 {
		t.Errorf("totals = %d/%d, want first run replaced to 31 and second left at 40", got[0].RxTotal, got[1].RxTotal)
	}
	if !reflect.DeepEqual(got[0].Flows, first.Flows) || !reflect.DeepEqual(got[0].Closed, first.Closed) ||
		!reflect.DeepEqual(got[0].Blocked, first.Blocked) || !reflect.DeepEqual(got[0].DNSServers, first.DNSServers) {
		t.Errorf("first snapshot did not round trip: %+v", got[0])
	}
}

func TestNetworkRunsTableIsAddedToOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "older-network.db")
	db := openRaw(t, path)
	if _, err := db.Exec(foundingTasksDDL); err != nil {
		t.Fatalf("create older tasks table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO tasks (id, project_id, title, prompt, created_at, updated_at)
		VALUES ('old-network-task', 'old-network-project', 'old', 'prompt', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed older task: %v", err)
	}
	closeRaw(t, db)

	s := openStore(t, path)
	if err := s.RecordNetworkRun("old-network-task", types.SandboxNetworkStats{RunID: 1, RxTotal: 7}); err != nil {
		t.Fatalf("record on upgraded database: %v", err)
	}
	got, err := s.NetworkRuns("old-network-task")
	if err != nil {
		t.Fatalf("read upgraded database: %v", err)
	}
	if len(got) != 1 || got[0].RxTotal != 7 {
		t.Fatalf("upgraded network runs = %+v, want one run with 7 received bytes", got)
	}
}

func TestDeleteTaskRemovesNetworkRuns(t *testing.T) {
	s := testStoreWithTask(t, "network-delete-project", "network-delete-task")
	if err := s.RecordNetworkRun("network-delete-task", types.SandboxNetworkStats{
		RunID:   1,
		RxTotal: 10,
		TxTotal: 5,
	}); err != nil {
		t.Fatalf("record network run: %v", err)
	}
	if err := s.DeleteTask("network-delete-project", "network-delete-task"); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	got, err := s.NetworkRuns("network-delete-task")
	if err != nil {
		t.Fatalf("read deleted task runs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("deleted task retains network runs: %+v", got)
	}
}
