package sandbox

// The network counterpart of memory.go: what the task's relay last reported. The ledger arrives
// from the child that owns the container's network — flows, closed history, refusals, and the
// run's totals — because that child saw every packet at the instant it moved; no host table is
// read anywhere in this file's path (docs/sandbox-runtime.md).

import (
	"mike/backend/types"
	"mike/pkg/netrelay"
)

// NetworkStats answers the task's container's flow ledger as its relay last pushed it. An
// untracked (or not yet ready) container answers empty-and-not-running, which is also the truth:
// without its relay it has no network.
func (sm *SandboxManager) NetworkStats(taskID string) *types.SandboxNetworkStats {
	sm.mu.Lock()
	_, tracked := sm.active[taskID]
	runID := sm.netRunID[taskID]
	// A running container with no ledger yet is a relay three seconds old: empty rows, real totals below.
	ev := sm.netSnap[taskID]
	sm.mu.Unlock()

	stats := &types.SandboxNetworkStats{Running: tracked}
	if !tracked {
		return stats
	}
	stats.RunID = runID
	stats.DNSServers = ev.DNSServers
	for _, f := range ev.Flows {
		stats.Flows = append(stats.Flows, flowToType(f))
	}
	for _, f := range ev.Closed {
		stats.Closed = append(stats.Closed, flowToType(f))
	}
	stats.Blocked = sm.BlockedAttempts(taskID)
	stats.RxTotal = ev.RxTotal
	stats.TxTotal = ev.TxTotal
	return stats
}

func flowToType(f netrelay.FlowRow) types.SandboxNetworkFlow {
	return types.SandboxNetworkFlow{
		Proto:   f.Proto,
		State:   f.State,
		Local:   f.Local,
		Remote:  f.Remote,
		Host:    f.Host,
		RxBytes: f.Rx,
		TxBytes: f.Tx,
	}
}
