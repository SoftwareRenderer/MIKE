package stream

import (
	"encoding/json"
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
	// DefaultSandboxNetworkSampleInterval is how often each container's relay ledger is read. It is
	// slower than the memory tick because a read only matters as a push: the ledger itself is
	// metered at packet time inside the relay child.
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

	// The network lane forwards what the container's relay last pushed: the child meters every
	// packet into flows, closed history, and totals at packet time, so the sampler only throttles
	// sends — it holds no flow history of its own (docs/sandbox-runtime.md).
	lastNetSent map[string]types.SandboxNetworkStats
	latestNet   map[string]types.SandboxNetworkStats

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

// SampleNetworkOnce reads each live container's relay ledger once. The ledger is already the
// run's complete history — closed rows and totals included — so this tick stores and forwards.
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
		s.latestNet[taskID] = *stats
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

// RefreshNetwork reloads and publishes one task's network history after relay teardown.
func (s *SandboxStatsSampler) RefreshNetwork(taskID string) {
	task, err := s.tasks.TaskByID(taskID)
	if err != nil || task == nil {
		return
	}
	stats := presentNetworkStats(s.source.NetworkStats(taskID))
	if stats == nil {
		return
	}
	s.mu.Lock()
	s.latestNet[taskID] = *stats
	s.projectOf[taskID] = task.ProjectID
	s.mu.Unlock()
	s.publishNet()
}

// LatestNetworkStatsProvider returns the function AppStreamManager.SetSandboxNetworkStatsProvider takes.
// It reads durable history from the source and falls back to the last sample when the source is nil.
func (s *SandboxStatsSampler) LatestNetworkStatsProvider() func(projectID, taskID string) *types.SandboxNetworkStats {
	return func(_ string, taskID string) *types.SandboxNetworkStats {
		stats := s.source.NetworkStats(taskID)
		if stats == nil {
			return presentNetworkStats(s.LatestNetwork(taskID))
		}
		return presentNetworkStats(stats)
	}
}

// presentNetworkStats suppresses empty, non-running history.
func presentNetworkStats(stats *types.SandboxNetworkStats) *types.SandboxNetworkStats {
	if stats == nil || (!stats.Running && len(stats.Flows) == 0 && len(stats.Closed) == 0 &&
		len(stats.Blocked) == 0 && stats.RxTotal == 0 && stats.TxTotal == 0) {
		return nil
	}
	return stats
}

// LatestStatsProvider returns the function AppStreamManager.SetSandboxStatsProvider takes, so a client
// subscribing to a task receives its most recent usage.
func (s *SandboxStatsSampler) LatestStatsProvider() func(projectID, taskID string) *types.SandboxMemoryStats {
	return func(projectID, taskID string) *types.SandboxMemoryStats {
		return s.Latest(taskID)
	}
}
