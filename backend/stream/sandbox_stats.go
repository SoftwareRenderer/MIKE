package stream

import (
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
)

// SandboxStatsSource provides live sandbox memory stats.
// Satisfied by *sandbox.SandboxManager.
type SandboxStatsSource interface {
	ActiveTaskIDs() []string
	GetMemoryStats(taskID string) *types.SandboxMemoryStats
}

// TaskStatusLookup looks up a task by ID. Satisfied by *store.Store.
type TaskStatusLookup interface {
	GetTaskByID(taskID string) (*types.Task, error)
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

	mu        sync.Mutex
	lastSent  map[string]types.SandboxMemoryStats // taskID -> last pushed value
	latest    map[string]types.SandboxMemoryStats // taskID -> most recent sample
	projectOf map[string]string                   // taskID -> project, from the first sample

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
func NewSandboxStatsSampler(source SandboxStatsSource, tasks TaskStatusLookup, broadcaster SandboxStatsBroadcaster, sampleInterval, sendInterval time.Duration) *SandboxStatsSampler {
	return &SandboxStatsSampler{
		source:         source,
		tasks:          tasks,
		broadcaster:    broadcaster,
		sampleInterval: sampleInterval,
		sendInterval:   sendInterval,
		lastSent:       make(map[string]types.SandboxMemoryStats),
		latest:         make(map[string]types.SandboxMemoryStats),
		projectOf:      make(map[string]string),
		stopCh:         make(chan struct{}),
	}
}

// Start launches the sampling ticker and the slower broadcast ticker.
func (s *SandboxStatsSampler) Start() {
	s.run(s.sampleInterval, s.SampleOnce)
	s.run(s.sendInterval, s.publish)
}

func (s *SandboxStatsSampler) run(every time.Duration, fn func()) {
	if every <= 0 {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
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
	}()
}

// Stop stops both tickers and waits for their goroutines to exit. It is safe before Start.
func (s *SandboxStatsSampler) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	s.wg.Wait()
}

// SampleOnce reads every live container once and records what each holds. The client stats and the memory
// budget both read these values.
func (s *SandboxStatsSampler) SampleOnce() {
	for _, taskID := range s.source.ActiveTaskIDs() {
		task, err := s.tasks.GetTaskByID(taskID)
		if err != nil || task == nil {
			continue // the project's terminal container, or a task deleted mid-sample
		}
		stats := s.source.GetMemoryStats(taskID)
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

// LatestStatsProvider returns the function AppStreamManager.SetSandboxStatsProvider takes, so a client
// subscribing to a task receives its most recent usage.
func (s *SandboxStatsSampler) LatestStatsProvider() func(projectID, taskID string) *types.SandboxMemoryStats {
	return func(projectID, taskID string) *types.SandboxMemoryStats {
		return s.Latest(taskID)
	}
}
