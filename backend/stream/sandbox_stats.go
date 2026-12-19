package stream

import (
	"encoding/json"
	"sort"
	"sync"
	"time"

	"mike/backend/types"
)

const (
	// DefaultSandboxSampleInterval is how often every live container is read. The memory budget is
	// measured at the same interval, which bounds the growth it does not see.
	DefaultSandboxSampleInterval = 500 * time.Millisecond
	// DefaultSandboxStatsInterval is how often a changed value is pushed to clients.
	DefaultSandboxStatsInterval = 2 * time.Second
	// DefaultSandboxNetworkSampleInterval is how often the host's socket table is read per container.
	// It is slower than the memory tick: one pass costs a podman inspect and a full sock_diag dump.
	DefaultSandboxNetworkSampleInterval = 2 * time.Second
)

// SandboxStatsSource provides live sandbox memory stats.
// Satisfied by *sandbox.SandboxManager.
type SandboxStatsSource interface {
	ActiveTaskIDs() []string
	MemoryStats(taskID string) *types.SandboxMemoryStats
	NetworkStats(taskID string) *types.SandboxNetworkStats
}

// TaskStatusLookup looks up a task by ID. Satisfied by *store.Store.
type TaskStatusLookup interface {
	TaskByID(taskID string) (*types.Task, error)
}

// SandboxStatsBroadcaster sends task-scoped events. Satisfied by *AppStreamManager.
type SandboxStatsBroadcaster interface {
	SendTaskEvent(projectID, taskID string, event types.StreamEvent)
}

// BudgetMeasure reports, in megabytes, what MIKE costs the memory budget. mikeMB is the sum of the
// container limits and the server process; heldMB is actual usage. ok is false when the host read fails,
// and the budget then uses its own ledger.
type BudgetMeasure interface {
	Measure() (mikeMB, heldMB, availableMB, totalMB int64, ok bool)
}

// SandboxStatsSampler samples every live sandbox container and pushes a sandbox_stats task event to
// subscribers when a sampled value changes. It samples containers regardless of task status, so idle memory
// stays visible, and it does not sample project terminal containers.
type SandboxStatsSampler struct {
	source         SandboxStatsSource
	tasks          TaskStatusLookup
	broadcaster    SandboxStatsBroadcaster
	sampleInterval time.Duration
	sendInterval   time.Duration
	netInterval    time.Duration

	mu        sync.Mutex
	lastSent  map[string]types.SandboxMemoryStats // taskID -> last pushed value
	latest    map[string]types.SandboxMemoryStats // taskID -> most recent sample
	projectOf map[string]string                   // taskID -> project, from the first sample

	// The network lane accumulates what one read of the host's socket table cannot show: flows that
	// closed between ticks, and the run's totals. netSeen holds each live flow by its 4-tuple, netClosed
	// the last seen value of flows that vanished, both per task; netRun is the run generation those maps
	// belong to.
	lastNetSent map[string]types.SandboxNetworkStats
	latestNet   map[string]types.SandboxNetworkStats
	netSeen     map[string]map[string]types.SandboxNetworkFlow
	netClosed   map[string]map[string]types.SandboxNetworkFlow
	netRun      map[string]int64

	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup

	// The budget is measured on every sample tick. mu guards it because SetBudget can run while the
	// sampler is started.
	budget     BudgetMeasure
	budgetSink func(mikeMB, heldMB, availableMB, totalMB int64)
}

// SetBudget wires the memory budget's inputs. A nil argument leaves the budget unmeasured.
func (s *SandboxStatsSampler) SetBudget(measure BudgetMeasure, sink func(mikeMB, heldMB, availableMB, totalMB int64)) {
	s.mu.Lock()
	s.budget, s.budgetSink = measure, sink
	s.mu.Unlock()
}

// NewSandboxStatsSampler creates a sampler that reads nothing until Start. A zero interval disables that
// ticker, so a test drives SampleOnce and publish by hand.
func NewSandboxStatsSampler(source SandboxStatsSource, tasks TaskStatusLookup, broadcaster SandboxStatsBroadcaster, sampleInterval, sendInterval, netInterval time.Duration) *SandboxStatsSampler {
	return &SandboxStatsSampler{
		source:         source,
		tasks:          tasks,
		broadcaster:    broadcaster,
		sampleInterval: sampleInterval,
		sendInterval:   sendInterval,
		netInterval:    netInterval,
		lastSent:       make(map[string]types.SandboxMemoryStats),
		latest:         make(map[string]types.SandboxMemoryStats),
		projectOf:      make(map[string]string),
		lastNetSent:    make(map[string]types.SandboxNetworkStats),
		latestNet:      make(map[string]types.SandboxNetworkStats),
		netSeen:        make(map[string]map[string]types.SandboxNetworkFlow),
		netClosed:      make(map[string]map[string]types.SandboxNetworkFlow),
		netRun:         make(map[string]int64),
		stopCh:         make(chan struct{}),
	}
}

// Start launches the sampling tickers and the slower broadcast ticker.
func (s *SandboxStatsSampler) Start() {
	s.run(s.sampleInterval, s.SampleOnce)
	s.run(s.netInterval, s.SampleNetworkOnce)
	s.run(s.sendInterval, func() {
		s.publish()
		s.publishNet()
	})
}

func (s *SandboxStatsSampler) run(every time.Duration, fn func()) {
	if every <= 0 {
		return
	}
	s.wg.Go(func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
				fn()
			}
		}
	})
}

// Stop stops all tickers and waits for their goroutines to exit. It is safe before Start.
func (s *SandboxStatsSampler) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	s.wg.Wait()
}

// SampleOnce reads every live container once and records what each holds. The client stats and the memory
// budget both read these values.
func (s *SandboxStatsSampler) SampleOnce() {
	for _, taskID := range s.source.ActiveTaskIDs() {
		task, err := s.tasks.TaskByID(taskID)
		if err != nil || task == nil {
			continue // the project's terminal container, or a task deleted mid-sample
		}
		stats := s.source.MemoryStats(taskID)
		if stats == nil {
			continue
		}

		s.mu.Lock()
		s.latest[taskID] = *stats
		s.projectOf[taskID] = task.ProjectID
		s.mu.Unlock()
	}
	s.reportBudget()
}

// reportBudget passes this tick's numbers to the memory budget.
func (s *SandboxStatsSampler) reportBudget() {
	s.mu.Lock()
	measure, sink := s.budget, s.budgetSink
	s.mu.Unlock()
	if measure == nil || sink == nil {
		return
	}
	if mikeMB, heldMB, availableMB, totalMB, ok := measure.Measure(); ok {
		sink(mikeMB, heldMB, availableMB, totalMB)
	}
}

// publish sends one sandbox_stats event per task whose sample differs from what was last sent.
func (s *SandboxStatsSampler) publish() {
	type pending struct {
		projectID, taskID string
		stats             *types.SandboxMemoryStats
	}
	var out []pending

	s.mu.Lock()
	for taskID, stats := range s.latest {
		if prev, sent := s.lastSent[taskID]; sent && prev == stats {
			continue
		}
		s.lastSent[taskID] = stats
		snapshot := stats
		out = append(out, pending{projectID: s.projectOf[taskID], taskID: taskID, stats: &snapshot})
	}
	s.mu.Unlock()

	for _, p := range out {
		s.broadcaster.SendTaskEvent(p.projectID, p.taskID, types.StreamEvent{
			Type: types.WSTypeSandboxStats,
			Data: p.stats,
		})
	}
}

// Latest returns the most recent sample for a task, or nil when the task was never sampled. The value
// persists while the task is idle.
func (s *SandboxStatsSampler) Latest(taskID string) *types.SandboxMemoryStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats, ok := s.latest[taskID]
	if !ok {
		return nil
	}
	return &stats
}

// closedFlowsCap bounds how many closed flows one run's history carries, keeping the frame small on a
// container that dials a lot.
const closedFlowsCap = 32

// SampleNetworkOnce reads each live container's host flows and merges them into the run's history: a
// flow seen last tick and missing now moves to the closed ledger with its last bytes, which is also how
// a socket that left sock_diag (closed, or TIME_WAIT without accounting) keeps counting.
func (s *SandboxStatsSampler) SampleNetworkOnce() {
	for _, taskID := range s.source.ActiveTaskIDs() {
		task, err := s.tasks.TaskByID(taskID)
		if err != nil || task == nil {
			continue // the project's terminal container, or a task deleted mid-sample
		}
		stats := s.source.NetworkStats(taskID)
		if stats == nil || !stats.Running {
			continue
		}

		s.mu.Lock()
		if s.netRun[taskID] != stats.RunID {
			s.netRun[taskID] = stats.RunID
			s.netSeen[taskID] = nil
			s.netClosed[taskID] = nil
		}
		if s.netSeen[taskID] == nil {
			s.netSeen[taskID] = map[string]types.SandboxNetworkFlow{}
		}
		if s.netClosed[taskID] == nil {
			s.netClosed[taskID] = map[string]types.SandboxNetworkFlow{}
		}
		current := make(map[string]types.SandboxNetworkFlow, len(stats.Flows))
		for _, f := range stats.Flows {
			current[f.Local+"|"+f.Remote] = f
		}
		for key, last := range s.netSeen[taskID] {
			if _, live := current[key]; !live {
				s.netClosed[taskID][key] = last
			}
		}
		s.netSeen[taskID] = current

		merged := types.SandboxNetworkStats{Running: true, RunID: stats.RunID, Blocked: stats.Blocked}
		for _, f := range current {
			merged.Flows = append(merged.Flows, f)
			merged.RxTotal += f.RxBytes
			merged.TxTotal += f.TxBytes
		}
		for _, f := range s.netClosed[taskID] {
			merged.Closed = append(merged.Closed, f)
			merged.RxTotal += f.RxBytes
			merged.TxTotal += f.TxBytes
		}
		byAddress := func(a []types.SandboxNetworkFlow) {
			sort.Slice(a, func(i, j int) bool {
				if a[i].Remote != a[j].Remote {
					return a[i].Remote < a[j].Remote
				}
				return a[i].Local < a[j].Local
			})
		}
		byAddress(merged.Flows)
		byAddress(merged.Closed)
		if len(merged.Closed) > closedFlowsCap {
			merged.Closed = merged.Closed[:closedFlowsCap]
		}
		s.latestNet[taskID] = merged
		s.projectOf[taskID] = task.ProjectID
		s.mu.Unlock()
	}
}

// publishNet sends one sandbox_network_stats event per task whose merged value differs from what was
// last sent. The flows list makes JSON bytes the change test; it is small and this tick is slow.
func (s *SandboxStatsSampler) publishNet() {
	type pendingNet struct {
		projectID, taskID string
		stats             *types.SandboxNetworkStats
	}
	var out []pendingNet

	s.mu.Lock()
	for taskID, stats := range s.latestNet {
		if prev, sent := s.lastNetSent[taskID]; sent {
			if a, err := json.Marshal(prev); err == nil {
				if b, err := json.Marshal(stats); err == nil && string(a) == string(b) {
					continue
				}
			}
		}
		s.lastNetSent[taskID] = stats
		snapshot := stats
		out = append(out, pendingNet{projectID: s.projectOf[taskID], taskID: taskID, stats: &snapshot})
	}
	s.mu.Unlock()

	for _, p := range out {
		s.broadcaster.SendTaskEvent(p.projectID, p.taskID, types.StreamEvent{
			Type: types.WSTypeSandboxNetStats,
			Data: p.stats,
		})
	}
}

// LatestNetwork returns the most recent merged network sample for a task, or nil when it was never
// sampled. Like the memory sample, it persists while the task is idle.
func (s *SandboxStatsSampler) LatestNetwork(taskID string) *types.SandboxNetworkStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats, ok := s.latestNet[taskID]
	if !ok {
		return nil
	}
	return &stats
}

// LatestNetworkStatsProvider returns the function AppStreamManager.SetSandboxNetworkStatsProvider takes.
func (s *SandboxStatsSampler) LatestNetworkStatsProvider() func(projectID, taskID string) *types.SandboxNetworkStats {
	return func(projectID, taskID string) *types.SandboxNetworkStats {
		return s.LatestNetwork(taskID)
	}
}

// LatestStatsProvider returns the function AppStreamManager.SetSandboxStatsProvider takes, so a client
// subscribing to a task receives its most recent usage.
func (s *SandboxStatsSampler) LatestStatsProvider() func(projectID, taskID string) *types.SandboxMemoryStats {
	return func(projectID, taskID string) *types.SandboxMemoryStats {
		return s.Latest(taskID)
	}
}
