package sandbox

import (
	"testing"

	"mike/pkg/sandboxruntime"
)

// fakeNet answers one container's usage and records the reads, so the manager seam is testable without
// a container or sock_diag.
type fakeNet struct {
	usage sandboxruntime.ContainerNetUsage
	reads []string
}

func (f *fakeNet) Usage(name string) sandboxruntime.ContainerNetUsage {
	f.reads = append(f.reads, name)
	return f.usage
}

func TestNetworkStatsAnswersTheTrackedContainer(t *testing.T) {
	sm := &SandboxManager{
		active:   map[string]string{"t1": "kanban-t1"},
		netRunID: map[string]int64{"t1": 42},
		net: &fakeNet{usage: sandboxruntime.ContainerNetUsage{
			Running: true,
			Flows: []sandboxruntime.NetFlow{
				{State: 1, LocalIP: "10.0.2.100", LocalPort: 5000, RemoteIP: "93.184.216.34", RemotePort: 443, RxBytes: 11, TxBytes: 22},
			},
			RxTotal: 11,
			TxTotal: 22,
		}},
	}

	stats := sm.NetworkStats("t1")
	if !stats.Running || stats.RunID != 42 || len(stats.Flows) != 1 {
		t.Fatalf("stats = %+v, want the tracked container's run", stats)
	}
	f := stats.Flows[0]
	if f.State != "established" || f.Local != "10.0.2.100:5000" || f.Remote != "93.184.216.34:443" || f.RxBytes != 11 || f.TxBytes != 22 {
		t.Fatalf("flow = %+v, want the tracker's flow in client form", f)
	}

	untracked := sm.NetworkStats("nope")
	if untracked.Running || untracked.RunID != 0 || len(untracked.Flows) != 0 {
		t.Fatalf("untracked task = %+v, want zero", untracked)
	}
}
