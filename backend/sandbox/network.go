package sandbox

// The network counterpart of memory.go: which flows the container currently holds on the host. The
// run's lifetime totals are not here — the stream's sampler accumulates them, because it also sees
// flows after they close. docs/sandbox-runtime.md.

import (
	"net"

	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

// network answers the tracker to call; the nil-tracker rule is sandboxruntime.NetOrDefault's.
func (sm *SandboxManager) network() sandboxruntime.NetUsage {
	return sandboxruntime.NetOrDefault(sm.net)
}

// NetworkStats answers the task's container's live flows, read from the host's own socket table and
// attributed to the container's network processes. Closed flows and run totals are the sampler's.
func (sm *SandboxManager) NetworkStats(taskID string) *types.SandboxNetworkStats {
	sm.mu.Lock()
	name, tracked := sm.active[taskID]
	runID := sm.netRunID[taskID]
	sm.mu.Unlock()

	if !tracked {
		return &types.SandboxNetworkStats{}
	}
	stats := types.NewSandboxNetworkStats(sm.network().Usage(name))
	stats.RunID = runID
	stats.Blocked = sm.BlockedAttempts(taskID)
	// Names come from the guard's capture of the container's own DNS answers — the only accurate
	// label there is. An address that never went through the resolver keeps its address; nothing
	// here guesses (docs/sandbox-runtime.md → The Network Allow-list).
	if labels := sm.DNSLabels(taskID); len(labels) > 0 {
		for i := range stats.Flows {
			if host, _, err := net.SplitHostPort(stats.Flows[i].Remote); err == nil {
				stats.Flows[i].Host = labels[host]
			}
		}
		for i := range stats.Blocked {
			if host, _, err := net.SplitHostPort(stats.Blocked[i].Dest); err == nil {
				stats.Blocked[i].Host = labels[host]
			}
		}
	}
	return stats
}
