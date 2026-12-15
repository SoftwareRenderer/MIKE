package sandbox

// What each running container is charged, what it peaked at, and the answer the memory screen
// reads.

import (
	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

// memory answers the tracker to call; the nil-tracker rule is sandboxruntime.MemoryOrDefault's.
func (sm *SandboxManager) memory() sandboxruntime.MemoryUsage {
	return sandboxruntime.MemoryOrDefault(sm.mem)
}

// SetMemoryPeakSink registers the receiver of a container's final memory record.
func (sm *SandboxManager) SetMemoryPeakSink(sink func(taskID string, peakMB int64, oomKills int64)) {
	sm.mu.Lock()
	sm.peakSink = sink
	sm.mu.Unlock()
}

// recordFinalPeak gives the sink the container's last memory numbers. Stop calls it before
// removal: memory.peak dies with the container.
func (sm *SandboxManager) recordFinalPeak(taskID, containerName string) {
	sm.mu.Lock()
	sink := sm.peakSink
	sm.mu.Unlock()
	mem := sm.memory()
	if sink != nil {
		// Reporting neither number records nothing, so a run cannot erase a previous one.
		if usage := mem.Usage(containerName); usage.Known && (usage.Peak > 0 || usage.OOMKills > 0) {
			sink(taskID, usage.Peak, int64(usage.OOMKills))
		}
	}
	mem.Forget(containerName)
}

// Charges returns what each live container costs the memory budget, in MB, keyed by the task ID it
// was created for. The cost of one container is sandboxruntime.ChargeMB.
func (sm *SandboxManager) Charges() map[string]int64 {
	charges, _ := sm.memoryCharges()
	return charges
}

// MemoryAccounting returns, in MB, what this manager's live containers hold and what they cost the
// memory budget.
func (sm *SandboxManager) MemoryAccounting() (heldMB, chargeMB int64) {
	charges, heldMB := sm.memoryCharges()
	for _, charge := range charges {
		chargeMB += charge
	}
	return heldMB, chargeMB
}

// memoryCharges returns what each live container costs the budget, keyed by task ID, and what they hold
// in total.
func (sm *SandboxManager) memoryCharges() (map[string]int64, int64) {
	sm.mu.Lock()
	containers := make(map[string]string, len(sm.active))
	caps := make(map[string]int64, len(sm.active))
	for id, name := range sm.active {
		containers[id] = name
		caps[id] = sm.capsMB[id]
	}
	sm.mu.Unlock()

	charges := make(map[string]int64, len(containers))
	var heldMB int64
	mem := sm.memory()
	for id, name := range containers {
		used, charge := sandboxruntime.ChargeMB(mem.Usage(name), caps[id])
		heldMB += used
		charges[id] = charge
	}
	return charges, heldMB
}

// GetMemoryStats answers the live memory usage of the task's sandbox container, read from the
// container's cgroup v2 memory controller.
func (sm *SandboxManager) GetMemoryStats(taskID string) *types.SandboxMemoryStats {
	sm.mu.Lock()
	name, tracked := sm.active[taskID]
	sm.mu.Unlock()

	if !tracked {
		return &types.SandboxMemoryStats{}
	}

	return types.NewSandboxMemoryStats(sm.memory().Usage(name))
}
