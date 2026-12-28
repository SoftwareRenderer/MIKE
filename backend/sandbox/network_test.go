package sandbox

import (
	"slices"
	"testing"

	"mike/pkg/netrelay"
)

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
