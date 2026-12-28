package sandbox

import (
	"slices"
	"testing"

	"mike/backend/types"
	"mike/pkg/netrelay"
)

func TestNetworkStatsCombinesDurableRunsWithTheLiveRun(t *testing.T) {
	sm := &SandboxManager{
		active:   map[string]string{"task-history": "container"},
		netRunID: map[string]int64{"task-history": 2},
		netSnap: map[string]netrelay.Event{
			"task-history": {
				Flows:   []netrelay.FlowRow{{Proto: 6, State: "open", Remote: "198.51.100.2:443", Rx: 4, Tx: 1}},
				RxTotal: 4,
				TxTotal: 1,
			},
		},
	}
	sm.netRuns = func(taskID string) ([]types.SandboxNetworkStats, error) {
		return []types.SandboxNetworkStats{
			{
				RunID:      1,
				Flows:      []types.SandboxNetworkFlow{{Proto: 6, State: "open", Remote: "192.0.2.1:443", RxBytes: 10, TxBytes: 2}},
				Closed:     []types.SandboxNetworkFlow{{Proto: 17, State: "closed", Remote: "192.0.2.2:53", RxBytes: 20, TxBytes: 3}},
				Blocked:    []types.SandboxNetworkBlocked{{Proto: 6, Dest: "192.0.2.3:80", Time: 1, Count: 2}},
				DNSServers: []string{"192.0.2.53"},
				RxTotal:    30, TxTotal: 5,
			},
			{RunID: 2, RxTotal: 999, TxTotal: 999}, // the live run replaces this stored snapshot
		}, nil
	}

	stats := sm.NetworkStats("task-history")
	if !stats.Running || len(stats.Flows) != 1 || stats.Flows[0].Remote != "198.51.100.2:443" {
		t.Fatalf("live stats = %+v, want only the current run live", stats)
	}
	if len(stats.Closed) != 2 || stats.Closed[0].State != "closed" || stats.Closed[0].Remote != "192.0.2.1:443" {
		t.Fatalf("closed stats = %+v, want the earlier open row moved to closed history", stats.Closed)
	}
	if stats.RxTotal != 34 || stats.TxTotal != 6 {
		t.Errorf("totals = %d/%d, want 34/6 without counting the replaced run", stats.RxTotal, stats.TxTotal)
	}
	if len(stats.Blocked) != 1 || len(stats.DNSServers) != 1 {
		t.Errorf("metadata = blocked %+v DNS %v", stats.Blocked, stats.DNSServers)
	}
}

func TestNetworkStatsRestoresHistoryWithoutALiveContainer(t *testing.T) {
	sm := &SandboxManager{netRuns: func(string) ([]types.SandboxNetworkStats, error) {
		return []types.SandboxNetworkStats{
			{RunID: 1, Flows: []types.SandboxNetworkFlow{{State: "open", Remote: "192.0.2.1:443", RxBytes: 10}}, RxTotal: 10},
			{RunID: 2, Closed: []types.SandboxNetworkFlow{{State: "closed", Remote: "192.0.2.2:80", RxBytes: 5}}, RxTotal: 5},
		}, nil
	}}
	stats := sm.NetworkStats("task-history")
	if stats.Running || len(stats.Flows) != 0 || len(stats.Closed) != 2 || stats.RxTotal != 15 {
		t.Fatalf("restored stats = %+v, want two historical rows and 15 bytes", stats)
	}
}

func TestNetworkStatsKeepsDurableRowsBeforeTheFirstLiveSnapshot(t *testing.T) {
	sm := &SandboxManager{
		active:   map[string]string{"task-history": "container"},
		netRunID: map[string]int64{"task-history": 2},
		netRuns: func(string) ([]types.SandboxNetworkStats, error) {
			return []types.SandboxNetworkStats{{RunID: 2, Flows: []types.SandboxNetworkFlow{{State: "open", Remote: "192.0.2.1:443", RxBytes: 10}}, RxTotal: 10}}, nil
		},
	}
	stats := sm.NetworkStats("task-history")
	if !stats.Running || len(stats.Flows) != 1 || stats.RxTotal != 10 {
		t.Fatalf("stats before first push = %+v, want the durable current run", stats)
	}
}

func TestNetworkStatsKeepsEqualPeersFromDifferentRuns(t *testing.T) {
	sm := &SandboxManager{
		active:   map[string]string{"task-history": "container"},
		netRunID: map[string]int64{"task-history": 3},
		netSnap: map[string]netrelay.Event{
			"task-history": {
				Flows:   []netrelay.FlowRow{{Proto: 6, State: "open", Remote: "192.0.2.1:443", Rx: 30, Tx: 3}},
				RxTotal: 30, TxTotal: 3,
			},
		},
	}
	sm.netRuns = func(string) ([]types.SandboxNetworkStats, error) {
		return []types.SandboxNetworkStats{
			{RunID: 1, Flows: []types.SandboxNetworkFlow{{Proto: 6, State: "open", Remote: "192.0.2.1:443", RxBytes: 10, TxBytes: 1}}, Blocked: []types.SandboxNetworkBlocked{{Proto: 6, Dest: "192.0.2.9:80", Count: 1}}, RxTotal: 10, TxTotal: 1},
			{RunID: 2, Closed: []types.SandboxNetworkFlow{{Proto: 6, State: "closed", Remote: "192.0.2.1:443", RxBytes: 20, TxBytes: 2}}, Blocked: []types.SandboxNetworkBlocked{{Proto: 6, Dest: "192.0.2.9:80", Count: 1}}, RxTotal: 20, TxTotal: 2},
			{RunID: 3, RxTotal: 999, TxTotal: 999},
		}, nil
	}

	stats := sm.NetworkStats("task-history")
	if len(stats.Flows) != 1 || stats.Flows[0].RunID != 3 {
		t.Fatalf("live rows = %+v, want only run 3", stats.Flows)
	}
	if len(stats.Closed) != 2 || stats.Closed[0].RunID != 1 || stats.Closed[1].RunID != 2 {
		t.Fatalf("closed rows = %+v, want equal peers retained from runs 1 and 2", stats.Closed)
	}
	if stats.RxTotal != 60 || stats.TxTotal != 6 {
		t.Errorf("totals = %d/%d, want 60/6", stats.RxTotal, stats.TxTotal)
	}
	if len(stats.Blocked) != 2 || stats.Blocked[0].RunID != 1 || stats.Blocked[1].RunID != 2 {
		t.Errorf("blocked rows = %+v, want refusals retained separately for runs 1 and 2", stats.Blocked)
	}
}

func TestNetworkStatsCarriesDNSClassification(t *testing.T) {
	sm := &SandboxManager{
		active:   map[string]string{"task-dns": "container"},
		netRunID: map[string]int64{"task-dns": 7},
		netSnap: map[string]netrelay.Event{
			"task-dns": {
				DNSServers: []string{"169.254.1.1", "192.168.1.1"},
				Flows: []netrelay.FlowRow{
					{Proto: netrelay.ProtoUDP, State: "open", Remote: "8.8.8.8:53"},
				},
				Blocked: []netrelay.BlockRow{
					{Proto: netrelay.ProtoTCP, Dest: "192.0.2.1:53"},
				},
			},
		},
	}

	stats := sm.NetworkStats("task-dns")
	if want := []string{"169.254.1.1", "192.168.1.1"}; !slices.Equal(stats.DNSServers, want) {
		t.Fatalf("DNS servers = %v, want %v", stats.DNSServers, want)
	}
	if len(stats.Flows) != 1 || stats.Flows[0].Proto != netrelay.ProtoUDP {
		t.Fatalf("flows = %+v, want one UDP row", stats.Flows)
	}
	if len(stats.Blocked) != 1 || stats.Blocked[0].Proto != netrelay.ProtoTCP {
		t.Fatalf("blocked = %+v, want one TCP row", stats.Blocked)
	}
}
