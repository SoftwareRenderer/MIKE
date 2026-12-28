package stream

import (
	"errors"
	"sync"
	"testing"

	"mike/backend/types"
)

type fakeStatsSource struct {
	ids   []string
	stats map[string]*types.SandboxMemoryStats
	net   map[string]*types.SandboxNetworkStats
}

func (f *fakeStatsSource) ActiveTaskIDs() []string { return f.ids }
func (f *fakeStatsSource) MemoryStats(taskID string) *types.SandboxMemoryStats {
	if s, ok := f.stats[taskID]; ok {
		return s
	}
	return &types.SandboxMemoryStats{} // tracked but container not running
}
func (f *fakeStatsSource) NetworkStats(taskID string) *types.SandboxNetworkStats {
	if s, ok := f.net[taskID]; ok {
		return s
	}
	return &types.SandboxNetworkStats{} // tracked but container not running
}

type fakeTaskLookup map[string]*types.Task

func (f fakeTaskLookup) TaskByID(taskID string) (*types.Task, error) {
	if t, ok := f[taskID]; ok {
		return t, nil
	}
	return nil, errors.New("task not found")
}

type broadcastEvent struct {
	projectID string
	taskID    string
	event     types.StreamEvent
}

type fakeBroadcaster struct {
	mu     sync.Mutex
	events []broadcastEvent
}

func (f *fakeBroadcaster) SendTaskEvent(projectID, taskID string, event types.StreamEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, broadcastEvent{projectID: projectID, taskID: taskID, event: event})
}

func (f *fakeBroadcaster) eventsSnapshot() []broadcastEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]broadcastEvent, len(f.events))
	copy(out, f.events)
	return out
}

func newTestSampler(source *fakeStatsSource, tasks fakeTaskLookup, b *fakeBroadcaster) *SandboxStatsSampler {
	return NewSandboxStatsSampler(source, tasks, b, 0, 0, 0)
}

func TestSandboxStatsSampler_PushOnChangeOnly(t *testing.T) {
	source := &fakeStatsSource{
		ids: []string{"task-1"},
		stats: map[string]*types.SandboxMemoryStats{
			"task-1": {Running: true, CurrentMB: 100, LimitMB: 512},
		},
	}
	tasks := fakeTaskLookup{
		"task-1": {ID: "task-1", ProjectID: "proj-1", Status: types.StatusInProgress},
	}
	b := &fakeBroadcaster{}
	s := newTestSampler(source, tasks, b)

	s.SampleOnce()
	s.publish()
	events := b.eventsSnapshot()
	if len(events) != 1 {
		t.Fatalf("first tick: got %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.projectID != "proj-1" || ev.taskID != "task-1" || ev.event.Type != types.WSTypeSandboxStats {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if got := ev.event.Data.(*types.SandboxMemoryStats); got.CurrentMB != 100 || got.LimitMB != 512 {
		t.Fatalf("unexpected stats: %+v", got)
	}

	// Unchanged value: no re-push.
	s.SampleOnce()
	s.publish()
	if got := len(b.eventsSnapshot()); got != 1 {
		t.Fatalf("unchanged tick: got %d events, want 1 (no re-push)", got)
	}

	// Changed value: one more push with the new value.
	source.stats["task-1"] = &types.SandboxMemoryStats{Running: true, CurrentMB: 200, LimitMB: 512}
	s.SampleOnce()
	s.publish()
	events = b.eventsSnapshot()
	if len(events) != 2 {
		t.Fatalf("changed tick: got %d events, want 2", len(events))
	}
	if got := events[1].event.Data.(*types.SandboxMemoryStats); got.CurrentMB != 200 {
		t.Fatalf("second push stats = %+v, want CurrentMB 200", got)
	}

	latest := s.Latest("task-1")
	if latest == nil || latest.CurrentMB != 200 {
		t.Fatalf("Latest = %+v, want CurrentMB 200", latest)
	}
}

// TestSandboxStatsSampler_SkipsContainersWithNoTaskRow: the project's terminal container shares the
// container map with task containers, and nothing can be said about which task its memory belongs to.
func TestSandboxStatsSampler_SkipsContainersWithNoTaskRow(t *testing.T) {
	source := &fakeStatsSource{
		ids: []string{"ghost-task", "proj:proj-1"},
		stats: map[string]*types.SandboxMemoryStats{
			"ghost-task":  {Running: true, CurrentMB: 100, LimitMB: 512},
			"proj:proj-1": {Running: true, CurrentMB: 100, LimitMB: 512},
		},
	}
	tasks := fakeTaskLookup{} // neither ID has a row
	b := &fakeBroadcaster{}
	s := newTestSampler(source, tasks, b)

	s.SampleOnce()
	s.publish()
	if got := len(b.eventsSnapshot()); got != 0 {
		t.Fatalf("got %d events for containers with no task row, want 0", got)
	}
	if latest := s.Latest("proj:proj-1"); latest != nil {
		t.Fatalf("Latest(proj:…) = %+v, want nil (never sampled)", latest)
	}
}

// TestSandboxStatsSampler_IdleTaskWithContainerIsTracked: a task that went idle with its container
// alive still holds RAM, and the budget decides admissions from these samples. Skipping it would let
// the container grow to its cap unmeasured.
func TestSandboxStatsSampler_IdleTaskWithContainerIsTracked(t *testing.T) {
	source := &fakeStatsSource{
		ids: []string{"idle-task"},
		stats: map[string]*types.SandboxMemoryStats{
			"idle-task": {Running: true, CurrentMB: 100, LimitMB: 512},
		},
	}
	tasks := fakeTaskLookup{
		"idle-task": {ID: "idle-task", ProjectID: "proj-1", Status: types.StatusReview},
	}
	b := &fakeBroadcaster{}
	s := newTestSampler(source, tasks, b)

	s.SampleOnce()
	s.publish()
	events := b.eventsSnapshot()
	if len(events) != 1 || events[0].projectID != "proj-1" {
		t.Fatalf("got %d events for an idle task with a live container, want 1: %+v", len(events), events)
	}

	// It grows while idle: the new number is sampled and pushed.
	source.stats["idle-task"] = &types.SandboxMemoryStats{Running: true, CurrentMB: 400, LimitMB: 512}
	s.SampleOnce()
	s.publish()
	events = b.eventsSnapshot()
	if len(events) != 2 {
		t.Fatalf("got %d events after idle growth, want 2", len(events))
	}
	if latest := s.Latest("idle-task"); latest == nil || latest.CurrentMB != 400 {
		t.Fatalf("Latest = %+v, want CurrentMB 400", latest)
	}
}

func TestSandboxStatsSampler_LatestRetainedAfterIdle(t *testing.T) {
	source := &fakeStatsSource{
		ids: []string{"task-1"},
		stats: map[string]*types.SandboxMemoryStats{
			"task-1": {Running: true, CurrentMB: 300, LimitMB: 512, OOMKills: 1},
		},
	}
	tasks := fakeTaskLookup{
		"task-1": {ID: "task-1", ProjectID: "proj-1", Status: types.StatusInProgress},
	}
	b := &fakeBroadcaster{}
	s := newTestSampler(source, tasks, b)

	s.SampleOnce()
	s.publish()
	if got := len(b.eventsSnapshot()); got != 1 {
		t.Fatalf("first tick: got %d events, want 1", got)
	}

	// Task goes idle with the container's value unchanged: nothing new is pushed, and the most
	// recent value is retained for a client that subscribes now.
	tasks["task-1"] = &types.Task{ID: "task-1", ProjectID: "proj-1", Status: types.StatusReview}
	s.SampleOnce()
	s.publish()
	if got := len(b.eventsSnapshot()); got != 1 {
		t.Fatalf("idle tick: got %d events, want 1 (no new pushes)", got)
	}
	latest := s.Latest("task-1")
	if latest == nil || latest.CurrentMB != 300 || latest.OOMKills != 1 {
		t.Fatalf("Latest after idle = %+v, want CurrentMB 300, OOMKills 1", latest)
	}

	// The provider returns the retained value (and only for known tasks).
	provider := s.LatestStatsProvider()
	if got := provider("proj-1", "task-1"); got == nil || got.CurrentMB != 300 {
		t.Fatalf("provider = %+v, want retained stats", got)
	}
	if got := provider("proj-1", "unknown"); got != nil {
		t.Fatalf("provider(unknown) = %+v, want nil", got)
	}
}

func TestSandboxStatsSampler_NotRunningSampledOnce(t *testing.T) {
	// In-progress task whose container is not running: the not-running value
	// is pushed once, then not repeated.
	source := &fakeStatsSource{ids: []string{"task-1"}} // no stats entry
	tasks := fakeTaskLookup{
		"task-1": {ID: "task-1", ProjectID: "proj-1", Status: types.StatusInProgress},
	}
	b := &fakeBroadcaster{}
	s := newTestSampler(source, tasks, b)

	s.SampleOnce()
	s.publish()
	events := b.eventsSnapshot()
	if len(events) != 1 {
		t.Fatalf("first tick: got %d events, want 1", len(events))
	}
	if got := events[0].event.Data.(*types.SandboxMemoryStats); got.Running {
		t.Fatalf("expected not-running stats, got %+v", got)
	}

	s.SampleOnce()
	s.publish()
	if got := len(b.eventsSnapshot()); got != 1 {
		t.Fatalf("second tick: got %d events, want 1 (unchanged)", got)
	}
}

// countingMeasure answers the budget with fixed numbers and counts how often it was asked.
type countingMeasure struct{ calls int }

func (m *countingMeasure) Measure() (int64, int64, int64, int64, bool) {
	m.calls++
	return 512, 300, 4096, 15000, true
}

// TestSamplerMeasuresTheBudgetOncePerSample checks that the budget is measured once per sample
// tick.
func TestSamplerMeasuresTheBudgetOncePerSample(t *testing.T) {
	s := newTestSampler(&fakeStatsSource{ids: []string{"task-1"}}, fakeTaskLookup{}, &fakeBroadcaster{})
	m := &countingMeasure{}
	var got [4]int64
	s.SetBudget(m, func(mikeMB, heldMB, availableMB, totalMB int64) {
		got = [4]int64{mikeMB, heldMB, availableMB, totalMB}
	})

	s.SampleOnce()
	s.SampleOnce()

	if m.calls != 2 {
		t.Errorf("budget measured %d times, want one measure per sample tick", m.calls)
	}
	if got != [4]int64{512, 300, 4096, 15000} {
		t.Errorf("sink received %v, want the measured numbers unchanged", got)
	}
}

// A host that cannot be read is passed on as unmeasured rather than as a host holding nothing.
func TestSamplerSkipsUnmeasuredBudget(t *testing.T) {
	s := newTestSampler(&fakeStatsSource{}, fakeTaskLookup{}, &fakeBroadcaster{})
	s.SetBudget(unmeasuredBudget{}, func(_, _, _, _ int64) {
		t.Error("an unmeasured host must not push numbers into the budget")
	})
	s.SampleOnce()
}

type unmeasuredBudget struct{}

func (unmeasuredBudget) Measure() (int64, int64, int64, int64, bool) {
	return 0, 0, 0, 0, false
}

// TestSandboxStatsSampler_NetworkClosedFlowsKeepCounting: the relay child meters every packet at the
// instant it moves, so its snapshot already carries closed flows and the run's totals. The sampler
// forwards whole ledgers — the closed history must survive a tick without the sampler owning any
// flow state of its own, which is what let the old sock_diag lane lose sockets that left between
// samples.
func TestSandboxStatsSampler_NetworkClosedFlowsKeepCounting(t *testing.T) {
	flowA := types.SandboxNetworkFlow{State: "open", Local: "10.0.2.100:5000", Remote: "1.2.3.4:443", RxBytes: 100, TxBytes: 10}
	flowB := types.SandboxNetworkFlow{State: "closed", Local: "10.0.2.100:5001", Remote: "5.6.7.8:80", RxBytes: 200, TxBytes: 20}
	source := &fakeStatsSource{
		ids: []string{"task-1"},
		net: map[string]*types.SandboxNetworkStats{
			"task-1": {Running: true, RunID: 7, Flows: []types.SandboxNetworkFlow{flowA}, RxTotal: 100, TxTotal: 10},
		},
	}
	tasks := fakeTaskLookup{"task-1": {ID: "task-1", ProjectID: "proj-1", Status: types.StatusInProgress}}
	b := &fakeBroadcaster{}
	s := newTestSampler(source, tasks, b)

	s.SampleNetworkOnce()
	s.publishNet()
	events := b.eventsSnapshot()
	if len(events) != 1 || events[0].event.Type != types.WSTypeSandboxNetStats {
		t.Fatalf("first net tick: %v", events)
	}
	first := events[0].event.Data.(*types.SandboxNetworkStats)
	if len(first.Flows) != 1 || len(first.Closed) != 0 || first.RxTotal != 100 || first.TxTotal != 10 {
		t.Fatalf("first sample = %+v, want the live flow only", first)
	}

	// flowB closed inside the child: the next ledger already carries it, closed and counted.
	source.net["task-1"] = &types.SandboxNetworkStats{Running: true, RunID: 7, Flows: []types.SandboxNetworkFlow{flowA}, Closed: []types.SandboxNetworkFlow{flowB}, RxTotal: 300, TxTotal: 30}
	s.SampleNetworkOnce()
	s.publishNet()
	events = b.eventsSnapshot()
	got := events[len(events)-1].event.Data.(*types.SandboxNetworkStats)
	if len(got.Flows) != 1 || len(got.Closed) != 1 || got.Closed[0].Remote != "5.6.7.8:80" {
		t.Fatalf("after close = %+v, want flowB forwarded from the child's ledger", got)
	}
	if got.RxTotal != 300 || got.TxTotal != 30 {
		t.Fatalf("totals after close = %d/%d, want 300/30", got.RxTotal, got.TxTotal)
	}

	// An unchanged ledger re-pushes nothing.
	before := len(events)
	s.SampleNetworkOnce()
	s.publishNet()
	if after := len(b.eventsSnapshot()); after != before {
		t.Fatalf("unchanged net tick pushed %d events, want 0", after-before)
	}

	// The manager combines a new run with the durable runs before the sampler sees it. The sampler
	// forwards that complete frame rather than owning a second, different history.
	source.net["task-1"] = &types.SandboxNetworkStats{
		Running: true, RunID: 8, Flows: []types.SandboxNetworkFlow{flowA},
		Closed: []types.SandboxNetworkFlow{flowB}, RxTotal: 400, TxTotal: 40,
	}
	s.SampleNetworkOnce()
	latest := s.LatestNetwork("task-1")
	if latest == nil || len(latest.Closed) != 1 || latest.RxTotal != 400 || latest.TxTotal != 40 {
		t.Fatalf("new run = %+v, want the manager's accumulated ledger", latest)
	}
}

func TestSandboxStatsSampler_NetworkProviderRestoresDoneHistory(t *testing.T) {
	closed := types.SandboxNetworkFlow{State: "closed", Remote: "192.0.2.1:443", RxBytes: 30, TxBytes: 4, RunID: 1}
	source := &fakeStatsSource{net: map[string]*types.SandboxNetworkStats{
		"task-1": {Running: false, Closed: []types.SandboxNetworkFlow{closed}, RxTotal: 30, TxTotal: 4},
	}}
	tasks := fakeTaskLookup{"task-1": {ID: "task-1", ProjectID: "proj-1", Status: types.StatusDone}}
	b := &fakeBroadcaster{}
	s := newTestSampler(source, tasks, b)

	provider := s.LatestNetworkStatsProvider()
	got := provider("proj-1", "task-1")
	if got == nil || got.Running || len(got.Closed) != 1 || got.Closed[0].RunID != 1 || got.RxTotal != 30 {
		t.Fatalf("restored provider stats = %+v, want the Done task's durable rows", got)
	}

	s.RefreshNetwork("task-1")
	events := b.eventsSnapshot()
	if len(events) != 1 || events[0].event.Type != types.WSTypeSandboxNetStats {
		t.Fatalf("refresh events = %+v, want one network frame", events)
	}
	published := events[0].event.Data.(*types.SandboxNetworkStats)
	if published.Running || len(published.Closed) != 1 || published.RxTotal != 30 {
		t.Fatalf("published refresh = %+v, want historical rows and totals", published)
	}
}

// A container the manager does not track reports not-running, and the network lane keeps the last
// ledger rather than inventing an empty one — the panel must not blink while the container is gone.
func TestSandboxStatsSampler_NetworkIgnoresNotRunning(t *testing.T) {
	source := &fakeStatsSource{
		ids: []string{"task-1"},
		net: map[string]*types.SandboxNetworkStats{"task-1": {Running: true, RunID: 1, Flows: []types.SandboxNetworkFlow{
			{State: "open", Local: "10.0.2.100:5000", Remote: "1.2.3.4:443", RxBytes: 5, TxBytes: 6},
		}, RxTotal: 5, TxTotal: 6}},
	}
	tasks := fakeTaskLookup{"task-1": {ID: "task-1", ProjectID: "proj-1"}}
	s := newTestSampler(source, tasks, &fakeBroadcaster{})
	s.SampleNetworkOnce()
	source.net["task-1"] = &types.SandboxNetworkStats{}
	s.SampleNetworkOnce()
	merged := s.LatestNetwork("task-1")
	if merged == nil || !merged.Running || merged.RxTotal != 5 {
		t.Fatalf("sample after not-running = %+v, want the last ledger kept", merged)
	}
}
