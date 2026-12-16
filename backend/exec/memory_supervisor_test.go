package exec

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/store"
	"mike/backend/types"
)

// recordingSupervisorActions records every stopTask/startTask/startSubtask/reclaimSandbox call.
type recordingSupervisorActions struct {
	mu        sync.Mutex
	stopped   []string
	started   []string // "P/T" for root, "P/T:parent" for subtask
	noted     []string // "pause:T" / "resume:T" for the history notes
	reclaimed []string // containers released to the budget without touching the row
	refused   map[string]bool
	stopErr   error
	startErr  error
}

func (a *recordingSupervisorActions) stopTask(taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopped = append(a.stopped, taskID)
	return a.stopErr
}

func (a *recordingSupervisorActions) startTask(projectID, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started = append(a.started, projectID+"/"+taskID)
	return a.startErr
}

func (a *recordingSupervisorActions) startSubtask(projectID, taskID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started = append(a.started, projectID+"/"+taskID+":parent")
	return a.startErr
}

func (a *recordingSupervisorActions) reclaimSandbox(taskID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refused[taskID] {
		return false
	}
	a.reclaimed = append(a.reclaimed, taskID)
	return true
}

func (a *recordingSupervisorActions) noteMemoryPause(taskID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noted = append(a.noted, "pause:"+taskID)
}

func (a *recordingSupervisorActions) noteMemoryResume(taskID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noted = append(a.noted, "resume:"+taskID)
}

func (a *recordingSupervisorActions) noteKinds() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.noted...)
}

func (a *recordingSupervisorActions) stoppedIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.stopped...)
}

func (a *recordingSupervisorActions) reclaimedIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.reclaimed...)
}

func (a *recordingSupervisorActions) startedIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.started...)
}

func newMemSupTestStore(t *testing.T) *store.Store {
	dir := t.TempDir()
	s, err := store.NewStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateProject(&types.Project{
		ID: "proj-mem", Name: "mem-test", Path: dir,
		SandboxEnabled: true, SandboxMemoryLimit: 1024,
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func seedRunningTask(t *testing.T, s *store.Store, id string, peakMB int64) {
	t.Helper()
	now := time.Now().UTC()
	if err := s.CreateTask(&types.Task{
		ID: id, ProjectID: "proj-mem", Title: id,
		Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
		SandboxMemoryPeakMB: peakMB, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// fixedCharges answers the current cost of each container, keyed by task ID.
type fixedCharges map[string]int64

func (f fixedCharges) Charges() map[string]int64 { return f }

// TestSupervisorPausesSmallestLiveChargeFirst gives the two tasks a live cost the opposite way round
// to their stored peaks, so a decision that read the task rows would pause the wrong one.
func TestSupervisorPausesSmallestLiveChargeFirst(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	seedRunningTask(t, s, "task-heavy", 120) // last run's peak is the small one
	seedRunningTask(t, s, "task-light", 900) // …and this one's is the big one

	charges := fixedCharges{"task-heavy": 950, "task-light": 120}

	gate := &MemoryGate{}
	gate.SetCapacity(900)
	if err := gate.Acquire(t.Context(), 800, nil); err != nil {
		t.Fatal(err)
	}
	// One waiter in the queue keeps QueueLen above zero; the gate's own callback says when it is there.
	enqueued := make(chan struct{})
	ctx := t.Context()
	go func() { _ = gate.Acquire(ctx, 300, func(*memWaiter) { close(enqueued) }) }()
	<-enqueued

	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, gate, charges, actions, time.Second, SandboxReclaim{}).TickOnce()

	stopped := actions.stoppedIDs()
	if len(stopped) != 1 || stopped[0] != "task-light" {
		t.Fatalf("expected task-light paused (120 MB live, smallest), got %v", stopped)
	}

	got, err := s.TaskByID("task-light")
	if err != nil {
		t.Fatal(err)
	}
	if !got.MemorySupervisorPaused {
		t.Error("MemorySupervisorPaused must be true on the paused task")
	}
	gotHeavy, _ := s.TaskByID("task-heavy")
	if gotHeavy.MemorySupervisorPaused {
		t.Error("MemorySupervisorPaused must be false on the non-paused task")
	}
	if notes := actions.noteKinds(); len(notes) != 1 || notes[0] != "pause:task-light" {
		t.Errorf("the paused task alone must get the pause note, got %v", notes)
	}
}

// TestSupervisorFallsBackToReserveWithoutContainerCharges: with no container reading, a task is
// costed at its reserve, never at zero.
func TestSupervisorFallsBackToReserveWithoutContainerCharges(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	narrow := newNarrowMemProject(t, s, "proj-narrow", 256)
	_ = narrow
	seedRunningTask(t, s, "task-wide", 10) // same 1024 MB project as the store's default
	seedRunningTaskIn(t, s, "task-narrow", "proj-narrow", 999)

	gate := &MemoryGate{}
	gate.SetCapacity(900)
	if err := gate.Acquire(t.Context(), 800, nil); err != nil {
		t.Fatal(err)
	}
	queued := make(chan struct{})
	qctx := t.Context()
	go func() { _ = gate.Acquire(qctx, 300, func(*memWaiter) { close(queued) }) }()
	<-queued

	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, gate, nil, actions, time.Second, SandboxReclaim{}).TickOnce()

	stopped := actions.stoppedIDs()
	if len(stopped) != 1 || stopped[0] != "task-narrow" {
		t.Fatalf("expected the 256 MB reserve paused, got %v", stopped)
	}
}

// TestSupervisorPausesOnHostMemoryFloorWithEmptyQueue: a host under its free-memory floor pauses
// tasks even with nothing queued.
func TestSupervisorPausesOnHostMemoryFloorWithEmptyQueue(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	seedRunningTask(t, s, "task-a", 500)

	gate := &MemoryGate{}
	gate.SetCapacity(900)
	// 90 MB free of 2000 total is under the 5 % floor and nothing is queued. MIKE's own charge stays well
	// inside its ceiling: the floor pauses on the host, not on the budget.
	gate.SetMeasurements(500, 500, 90, 2000)

	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, gate, fixedCharges{"task-a": 500}, actions, time.Second, SandboxReclaim{}).TickOnce()

	stopped := actions.stoppedIDs()
	if len(stopped) != 1 || stopped[0] != "task-a" {
		t.Fatalf("the free-memory floor must pause a task with an empty queue, got %v", stopped)
	}
	got, _ := s.TaskByID("task-a")
	if !got.MemorySupervisorPaused {
		t.Error("MemorySupervisorPaused must be true on the paused task")
	}
}

func TestSupervisorNoPauseWhenQueueEmpty(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	seedRunningTask(t, s, "task-a", 500)

	gate := &MemoryGate{}
	gate.SetCapacity(900)
	if err := gate.Acquire(t.Context(), 500, nil); err != nil {
		t.Fatal(err)
	}

	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, gate, nil, actions, time.Second, SandboxReclaim{}).TickOnce()

	if len(actions.stoppedIDs()) > 0 {
		t.Errorf("empty queue must not cause a pause, got %v", actions.stoppedIDs())
	}
}

func TestSupervisorDisablesWhenZeroCapacity(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	seedRunningTask(t, s, "task-x", 9999)

	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, &MemoryGate{}, nil, actions, time.Second, SandboxReclaim{}).TickOnce()

	if len(actions.stoppedIDs()) > 0 {
		t.Errorf("zero capacity must disable the supervisor, got %v", actions.stoppedIDs())
	}
}

func TestSupervisorResumesLowestPausedTask(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	now := time.Now().UTC()
	for _, spec := range []struct {
		id     string
		peakMB int64
	}{
		{"task-b", 200},
		{"task-a", 800},
	} {
		if err := s.CreateTask(&types.Task{
			ID: spec.id, ProjectID: "proj-mem", Title: spec.id,
			Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
			SandboxMemoryPeakMB: spec.peakMB, MemorySupervisorPaused: true,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	gate := &MemoryGate{}
	// Above the project's 1024 MB reserve, otherwise no task could ever resume.
	gate.SetCapacity(2000)

	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, gate, nil, actions, time.Second, SandboxReclaim{}).TickOnce()

	started := actions.startedIDs()
	if len(started) != 1 || started[0] != "proj-mem/task-b" {
		t.Fatalf("expected task-b resumed first (equal reserves, recorded peak breaks the tie), got %v", started)
	}
	if notes := actions.noteKinds(); len(notes) != 1 || notes[0] != "resume:task-b" {
		t.Errorf("the resumed task alone must get the resume note, got %v", notes)
	}
}

// TestSupervisorNeverResumesWhatCannotFit: the resume guard is one arithmetic decision, the reservations
// plus the candidate's reserve against the ceiling, so a resume does not immediately re-queue. A cap no task
// can hold and a budget another task already uses are the same answer, reached from either side of that sum.
func TestSupervisorNeverResumesWhatCannotFit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		capacity int64
		held     int64
		peak     int64
	}{
		{name: "a cap the ceiling itself cannot hold", capacity: 1000},
		{name: "a resume that would re-queue behind a reservation", capacity: 1000, held: 100, peak: 950},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMemSupTestStore(t) // proj-mem caps a sandbox at 1024 MB
			if err := s.CreateTask(&types.Task{
				ID: "task-wide", ProjectID: "proj-mem", Title: "wide",
				Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
				SandboxMemoryPeakMB: tc.peak, MemorySupervisorPaused: true,
				CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}

			gate := &MemoryGate{}
			gate.SetCapacity(tc.capacity)
			if tc.held > 0 {
				if err := gate.Acquire(t.Context(), tc.held, nil); err != nil {
					t.Fatal(err)
				}
			}

			actions := &recordingSupervisorActions{}
			NewMemorySupervisor(s, gate, nil, actions, time.Second, SandboxReclaim{}).TickOnce()

			if started := actions.startedIDs(); len(started) > 0 {
				t.Errorf("must not resume a task that cannot fit the budget, got %v", started)
			}
		})
	}
}

func TestSupervisorResumesSubtaskViaStartSubtask(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	now := time.Now().UTC()
	if err := s.CreateTask(&types.Task{
		ID: "parent-1", ProjectID: "proj-mem", Title: "parent",
		Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(&types.Task{
		ID: "sub-1", ProjectID: "proj-mem", Title: "sub", ParentTaskID: "parent-1",
		Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
		SandboxMemoryPeakMB: 300, MemorySupervisorPaused: true,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	gate := &MemoryGate{}
	gate.SetCapacity(2000)

	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, gate, nil, actions, time.Second, SandboxReclaim{}).TickOnce()

	started := actions.startedIDs()
	if len(started) != 1 || started[0] != "proj-mem/sub-1:parent" {
		t.Fatalf("subtask resume must go through startSubtask, got %v", started)
	}
}

// TestSupervisorStartAndStop: Start's ticker runs the pass, and every other supervisor test calls TickOnce,
// so this is the only proof of the wiring. Stop is safe to call twice.
func TestSupervisorStartAndStop(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	seedRunningTask(t, s, "task-heavy", 120)
	seedRunningTask(t, s, "task-light", 900)

	gate := &MemoryGate{}
	gate.SetCapacity(900)
	if err := gate.Acquire(t.Context(), 800, nil); err != nil {
		t.Fatal(err)
	}
	go func() { _ = gate.Acquire(t.Context(), 300, nil) }()

	actions := &recordingSupervisorActions{}
	sup := NewMemorySupervisor(s, gate, fixedCharges{"task-heavy": 950, "task-light": 120}, actions,
		20*time.Millisecond, SandboxReclaim{})
	sup.Start()
	waitFor(t, 5*time.Second, "Start's ticker to run a pass that pauses a task",
		func() bool { return len(actions.stoppedIDs()) > 0 })
	if got := actions.stoppedIDs(); len(got) != 1 || got[0] != "task-light" {
		t.Errorf("the pass must pause the smallest live charge, got %v", got)
	}

	sup.Stop()
	sup.Stop() // idempotent
}

// newNarrowMemProject adds a second project with its own memory limit.
func newNarrowMemProject(t *testing.T, s *store.Store, id string, limitMB int) string {
	t.Helper()
	if err := s.CreateProject(&types.Project{
		ID: id, Name: id, Path: t.TempDir(),
		SandboxEnabled: true, SandboxMemoryLimit: limitMB,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func seedRunningTaskIn(t *testing.T, s *store.Store, id, projectID string, peakMB int64) {
	t.Helper()
	now := time.Now().UTC()
	if err := s.CreateTask(&types.Task{
		ID: id, ProjectID: projectID, Title: id,
		Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
		SandboxMemoryPeakMB: peakMB, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestSupervisorResumeKeepsRunProvenance: the supervisor picks its victim by memory cost, so
// resuming one answers nothing about who is waiting on it. A subtask its user started by name must
// stay a run somebody is watching after a pause — that flag is what decides whether the parent's
// context answers for the user.
func TestSupervisorResumeKeepsRunProvenance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		autostarted bool
		asSubtask   bool
	}{
		{"user_started_root", false, false},
		{"chain_started_root", true, false},
		{"user_started_subtask", false, true},
		{"chain_started_subtask", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, _, projectID := setupExecutorWithGitForSubtask(t)
			now := time.Now().UTC()
			const parentID = "parent-of-resumed"
			if err := te.store.CreateTask(&types.Task{
				ID: parentID, ProjectID: projectID, Title: "Parent", Prompt: "Parent prompt",
				Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle,
				CurrentThreadID: "thread-parent", LlamaServerURL: "http://localhost:8080",
				ModelName: "test-model", CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create parent: %v", err)
			}

			taskID := "resumed-" + tc.name
			task := &types.Task{
				ID: taskID, ProjectID: projectID, Title: taskID, Prompt: "Task prompt",
				Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle,
				CurrentThreadID: "thread-" + taskID, LlamaServerURL: "http://localhost:8080",
				ModelName: "test-model", Autostarted: tc.autostarted, CreatedAt: now, UpdatedAt: now,
			}
			if tc.asSubtask {
				task.ParentTaskID = parentID
			}
			if err := te.store.CreateTask(task); err != nil {
				t.Fatalf("create task: %v", err)
			}

			var err error
			if tc.asSubtask {
				err = te.startSubtask(projectID, taskID)
			} else {
				err = te.startTask(projectID, taskID)
			}
			if err != nil {
				t.Fatalf("resume: %v", err)
			}
			defer te.StopTask(taskID)

			got, err := te.store.TaskByID(taskID)
			if err != nil {
				t.Fatalf("read task row: %v", err)
			}
			if got.Autostarted != tc.autostarted {
				t.Errorf("Autostarted after resume = %v, want %v: the resume continues the paused run, "+
					"it is not a start of its own", got.Autostarted, tc.autostarted)
			}
		})
	}
}

// TestSupervisorResumesNothingInsideAPausedBranch: a flag standing on a row of a branch a person paused
// starts nothing, and the tick that sees it clears the flag.
func TestSupervisorResumesNothingInsideAPausedBranch(t *testing.T) {
	t.Parallel()
	s := newMemSupTestStore(t)
	now := time.Now().UTC()
	seedWaitingTask(t, s, "branch-paused-parent", types.StatusInProgress, types.ExecStatePaused)
	child := "branch-paused-child"
	if err := s.CreateTask(&types.Task{
		ID: child, ProjectID: "proj-mem", Title: child, ParentTaskID: "branch-paused-parent",
		Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
		MemorySupervisorPaused: true, SandboxMemoryPeakMB: 40, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create the paused descendant: %v", err)
	}

	gate := &MemoryGate{}
	gate.SetCapacity(4096)
	actions := &recordingSupervisorActions{}
	NewMemorySupervisor(s, gate, fixedCharges{}, actions, time.Second, SandboxReclaim{}).TickOnce()

	if got := actions.startedIDs(); len(got) != 0 {
		t.Errorf("the supervisor started %v inside a branch a person paused", got)
	}
	got, err := s.TaskByID(child)
	if err != nil {
		t.Fatalf("read the descendant: %v", err)
	}
	if got.ExecutionState != types.ExecStatePaused {
		t.Errorf("the row left the pause without a person: %s", got.ExecutionState)
	}
	if got.MemorySupervisorPaused {
		t.Error("the row still promises a resume the supervisor no longer owns")
	}
}

func TestSupervisorNotesOnlyFollowASuccessfulTransition(t *testing.T) {
	t.Parallel()
	t.Run("failed stop leaves no pause note", func(t *testing.T) {
		s := newMemSupTestStore(t)
		seedRunningTask(t, s, "task-a", 500)

		gate := &MemoryGate{}
		gate.SetCapacity(900)
		gate.SetMeasurements(500, 500, 90, 2000) // under the free-memory floor: pauses with an empty queue

		actions := &recordingSupervisorActions{stopErr: errors.New("executor gone")}
		NewMemorySupervisor(s, gate, fixedCharges{"task-a": 500}, actions, time.Second, SandboxReclaim{}).TickOnce()

		if notes := actions.noteKinds(); len(notes) != 0 {
			t.Errorf("a stop that failed must record no note, got %v", notes)
		}
	})

	t.Run("failed resume leaves no note and keeps the flag", func(t *testing.T) {
		s := newMemSupTestStore(t)
		now := time.Now().UTC()
		if err := s.CreateTask(&types.Task{
			ID: "task-b", ProjectID: "proj-mem", Title: "task-b",
			Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
			SandboxMemoryPeakMB: 200, MemorySupervisorPaused: true,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		gate := &MemoryGate{}
		gate.SetCapacity(2000)

		actions := &recordingSupervisorActions{startErr: errors.New("slot refused")}
		NewMemorySupervisor(s, gate, nil, actions, time.Second, SandboxReclaim{}).TickOnce()

		if notes := actions.noteKinds(); len(notes) != 0 {
			t.Errorf("a resume that failed must record no note, got %v", notes)
		}
		got, err := s.TaskByID("task-b")
		if err != nil {
			t.Fatal(err)
		}
		if !got.MemorySupervisorPaused {
			t.Error("a resume that failed must leave the task supervisor-paused, not user-paused")
		}
	})
}

func TestMemoryTransitionNotesAreSystemRowsOnTheThread(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	now := time.Now().UTC()
	if err := s.CreateProject(&types.Project{ID: "proj-note", Name: "note", Path: t.TempDir(), SandboxEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(&types.Task{
		ID: "task-note", ProjectID: "proj-note", Title: "note",
		Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
		MemorySupervisorPaused: true, CurrentThreadID: "thread-note",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateThread(&types.TaskThread{ID: "thread-note", TaskID: "task-note", Name: "Main", IsActive: true, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	te.noteMemoryPause("task-note")
	te.noteMemoryResume("task-note")

	rows, err := s.TaskMessages("task-note", "thread-note")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("want one row per transition, got %d: %+v", len(rows), rows)
	}
	pause, resume := rows[0], rows[1]
	if pause.Role != "system" || pause.Kind != memoryPauseNoteKind || pause.Severity != "warning" {
		t.Errorf("pause row = role %q kind %q severity %q, want system/%s/warning", pause.Role, pause.Kind, pause.Severity, memoryPauseNoteKind)
	}
	if !strings.Contains(pause.Content, "memory pressure") {
		t.Errorf("pause row must say why in its own text too (API clients read it, not the catalog): %q", pause.Content)
	}
	if resume.Role != "system" || resume.Kind != memoryResumeNoteKind || resume.Severity != "info" {
		t.Errorf("resume row = role %q kind %q severity %q, want system/%s/info", resume.Role, resume.Kind, resume.Severity, memoryResumeNoteKind)
	}

	got, err := s.TaskByID("task-note")
	if err != nil {
		t.Fatal(err)
	}
	if got.Output != memoryPauseOutput {
		t.Errorf("paused row's output = %q, want %q", got.Output, memoryPauseOutput)
	}
}

func TestMemoryPauseNoteSkipsARowTheSupervisorNoLongerOwns(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	now := time.Now().UTC()
	if err := s.CreateProject(&types.Project{ID: "proj-mine", Name: "mine", Path: t.TempDir(), SandboxEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(&types.Task{
		ID: "task-mine", ProjectID: "proj-mine", Title: "mine", Output: "Paused by user",
		Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
		CurrentThreadID: "thread-mine", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateThread(&types.TaskThread{ID: "thread-mine", TaskID: "task-mine", Name: "Main", IsActive: true, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	te.noteMemoryPause("task-mine") // paused, but with no supervisor flag on the row

	rows, err := s.TaskMessages("task-mine", "thread-mine")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("a pause that is not the supervisor's must record no note, got %+v", rows)
	}
	got, err := s.TaskByID("task-mine")
	if err != nil {
		t.Fatal(err)
	}
	if got.Output != "Paused by user" {
		t.Errorf("output = %q, want the text whoever paused it wrote", got.Output)
	}
}

func TestMemoryTransitionNoteNeedsAThread(t *testing.T) {
	t.Parallel()
	te, s := newTestExecutorWithStore(t)
	now := time.Now().UTC()
	if err := s.CreateProject(&types.Project{ID: "proj-nothread", Name: "nothread", Path: t.TempDir(), SandboxEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(&types.Task{
		ID: "task-nothread", ProjectID: "proj-nothread", Title: "nothread",
		Status: types.StatusInProgress, ExecutionState: types.ExecStatePaused,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	te.noteMemoryPause("task-nothread")

	rows, err := s.TaskMessages("task-nothread", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("a threadless task must record no note, got %+v", rows)
	}
}
