package sandbox

// Network history comes from the relay and the durable run store. Store access stays outside sm.mu
// because SQLite calls must not hold the manager lock.

import (
	"slices"

	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/netrelay"
)

// SetNetworkRunsLoader registers the durable run reader. The loader runs outside sm.mu.
func (sm *SandboxManager) SetNetworkRunsLoader(loader func(taskID string) ([]types.SandboxNetworkStats, error)) {
	sm.mu.Lock()
	sm.netRuns = loader
	sm.mu.Unlock()
}

// SetNetworkSnapshotSink registers the durable run writer. The sink runs outside sm.mu.
func (sm *SandboxManager) SetNetworkSnapshotSink(sink func(taskID string, stats types.SandboxNetworkStats)) {
	sm.mu.Lock()
	sm.netSnapshotSink = sink
	sm.mu.Unlock()
}

// NetworkStats combines the current relay snapshot with durable runs. Historical runs are returned
// as closed rows even when no container is active.
func (sm *SandboxManager) NetworkStats(taskID string) *types.SandboxNetworkStats {
	sm.mu.Lock()
	_, tracked := sm.active[taskID]
	runID := sm.netRunID[taskID]
	ev, hasSnapshot := sm.netSnap[taskID]
	loader := sm.netRuns
	sm.mu.Unlock()

	var live *types.SandboxNetworkStats
	if tracked {
		live = &types.SandboxNetworkStats{Running: true, RunID: runID}
		if hasSnapshot {
			stats := networkStatsFromEvent(runID, ev)
			stats.Running = true
			live = &stats
		}
	}

	var runs []types.SandboxNetworkStats
	if loader != nil {
		var err error
		runs, err = loader(taskID)
		if err != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("reading durable network runs: %v", err)
		}
	}
	return mergeNetworkRuns(runs, live)
}

func networkStatsFromEvent(runID int64, ev netrelay.Event) types.SandboxNetworkStats {
	stats := types.SandboxNetworkStats{
		RunID:      runID,
		DNSServers: append([]string(nil), ev.DNSServers...),
		RxTotal:    ev.RxTotal,
		TxTotal:    ev.TxTotal,
	}
	for _, f := range ev.Flows {
		flow := flowToType(f)
		flow.RunID = runID
		stats.Flows = append(stats.Flows, flow)
	}
	for _, f := range ev.Closed {
		flow := flowToType(f)
		flow.RunID = runID
		stats.Closed = append(stats.Closed, flow)
	}
	stats.Blocked = blockedAttempts(ev, runID)
	return stats
}

func blockedAttempts(ev netrelay.Event, runID int64) []types.SandboxNetworkBlocked {
	var out []types.SandboxNetworkBlocked
	for _, b := range ev.Blocked {
		out = append(out, types.SandboxNetworkBlocked{
			Proto: b.Proto, Dest: b.Dest, Host: b.Host, Time: b.TS, Count: int(b.Count), RunID: runID,
		})
	}
	return out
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

// mergeNetworkRuns combines durable runs with the live snapshot. A matching run ID replaces its
// stored snapshot; earlier runs become closed history.
func mergeNetworkRuns(runs []types.SandboxNetworkStats, live *types.SandboxNetworkStats) *types.SandboxNetworkStats {
	out := &types.SandboxNetworkStats{Running: live != nil && live.Running}
	if live != nil {
		out.RunID = live.RunID
	}

	var current types.SandboxNetworkStats
	hasCurrent := live != nil
	if live != nil {
		current = *live
	}
	for _, run := range runs {
		if hasCurrent && run.RunID == current.RunID {
			// Before the first relay push there may be no live rows yet. Keep the durable rows for
			// this run rather than replacing them with an empty snapshot.
			if networkSnapshotEmpty(current) && !networkSnapshotEmpty(run) {
				current = run
				current.Running = live.Running
				current.RunID = live.RunID
			}
			continue
		}
		addNetworkRun(out, run, false)
	}
	if hasCurrent {
		addNetworkRun(out, current, true)
	}
	out.Blocked = foldNetworkBlocked(out.Blocked)
	return out
}

func addNetworkRun(out *types.SandboxNetworkStats, run types.SandboxNetworkStats, current bool) {
	if current {
		for _, flow := range run.Flows {
			flow.RunID = run.RunID
			out.Flows = append(out.Flows, flow)
		}
	} else {
		for _, flow := range run.Flows {
			flow.State = "closed"
			flow.RunID = run.RunID
			out.Closed = append(out.Closed, flow)
		}
	}
	for _, flow := range run.Closed {
		flow.RunID = run.RunID
		out.Closed = append(out.Closed, flow)
	}
	for _, blocked := range run.Blocked {
		blocked.RunID = run.RunID
		out.Blocked = append(out.Blocked, blocked)
	}
	for _, server := range run.DNSServers {
		if !slices.Contains(out.DNSServers, server) {
			out.DNSServers = append(out.DNSServers, server)
		}
	}
	out.RxTotal += run.RxTotal
	out.TxTotal += run.TxTotal
}

func networkSnapshotEmpty(stats types.SandboxNetworkStats) bool {
	return len(stats.Flows) == 0 && len(stats.Closed) == 0 && len(stats.Blocked) == 0 &&
		len(stats.DNSServers) == 0 && stats.RxTotal == 0 && stats.TxTotal == 0
}

type networkBlockedKey struct {
	proto byte
	dest  string
	runID int64
}

func foldNetworkBlocked(rows []types.SandboxNetworkBlocked) []types.SandboxNetworkBlocked {
	if len(rows) < 2 {
		return rows
	}
	indices := make(map[networkBlockedKey]int, len(rows))
	out := make([]types.SandboxNetworkBlocked, 0, len(rows))
	for _, row := range rows {
		key := networkBlockedKey{proto: row.Proto, dest: row.Dest, runID: row.RunID}
		if i, ok := indices[key]; ok {
			out[i].Count += row.Count
			if row.Time >= out[i].Time {
				out[i].Time = row.Time
				out[i].Host = row.Host
			} else if out[i].Host == "" {
				out[i].Host = row.Host
			}
			continue
		}
		indices[key] = len(out)
		out = append(out, row)
	}
	return out
}
