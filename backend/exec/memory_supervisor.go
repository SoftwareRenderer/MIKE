package exec

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"mike/backend/store"
	"mike/backend/types"

	"mike/pkg/logging"
)

// DefaultMemSupervisorInterval is how often MemorySupervisor.TickOnce runs in production.
const DefaultMemSupervisorInterval = 5 * time.Second

// memoryPauseOutput is the output the supervisor writes when it pauses a task for memory pressure.
// StopTask's transition overwrites this text, so the supervisor writes it after stop returns.
const memoryPauseOutput = "Paused for memory pressure — resumes automatically when memory frees"

// defaultIdleSandboxGrace is how long a container may belong to a task that is not working before the
// supervisor may take it back.
const defaultIdleSandboxGrace = 5 * time.Minute

// memorySupervisorActions is the surface MemorySupervisor uses to pause, resume and annotate tasks.
// TaskExecutor implements it; tests substitute a recording mock.
type memorySupervisorActions interface {
	stopTask(taskID string) error
	startTask(projectID, taskID string) error
	startSubtask(projectID, taskID string) error
	noteMemoryPause(taskID string)
	noteMemoryResume(taskID string)
	reclaimSandbox(taskID string) bool
}

// MemorySupervisor keeps sandbox memory within budget. If the gate queue is non-empty, it pauses
// the running task that frees the least memory, one per tick, and resumes paused tasks as budget admits.
// Only supervisor-paused tasks are auto-resumed; user actions clear the flag.
//
// Pausing the smallest reserve is deliberate: larger tasks are more likely to finish soon and
// free their own memory.
type MemorySupervisor struct {
	store    *store.Store
	gate     *MemoryGate
	charges  liveCharges // the cost of each live container; nil when no container manager is wired
	actions  memorySupervisorActions
	interval time.Duration
	reclaim  SandboxReclaim

	// idleSince is when this process first saw each live container of a task that was not working. No
	// stored column answers that; docs/sandbox-runtime.md.
	idleSince map[string]time.Time

	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
	started  atomic.Bool
}

// liveCharges reports what each live container costs the memory budget. It is implemented by
// *sandbox.SandboxManager.
type liveCharges interface {
	Charges() map[string]int64
}

// SandboxReclaim is the wiring for releasing the container of a task waiting on a person; the zero value
// never does. Each field is read on the tick that uses it, so the preference needs no restart.
type SandboxReclaim struct {
	// Enabled is the stored preference. nil means nobody ever switched it on.
	Enabled func() bool
	// Holds reports that a terminal session owns this container.
	Holds func(taskID string) bool
	Now   func() time.Time // nil = time.Now
}

func (r SandboxReclaim) active() bool { return r.Enabled != nil && r.Enabled() }

func (r SandboxReclaim) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r SandboxReclaim) heldByOther(taskID string) bool {
	return r.Holds != nil && r.Holds(taskID)
}

// NewMemorySupervisor builds a supervisor. A nil charges means there are no container readings, so
// every task is costed at the reserve the budget holds for it.
func NewMemorySupervisor(store *store.Store, gate *MemoryGate, charges liveCharges, actions memorySupervisorActions, interval time.Duration, reclaim SandboxReclaim) *MemorySupervisor {
	return &MemorySupervisor{
		store:     store,
		gate:      gate,
		charges:   charges,
		actions:   actions,
		interval:  interval,
		reclaim:   reclaim,
		idleSince: make(map[string]time.Time),
		stopCh:    make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// Start launches the periodic supervisor goroutine.
func (s *MemorySupervisor) Start() {
	s.started.Store(true)
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
				s.TickOnce()
			}
		}
	}()
}

// Stop terminates the supervisor goroutine, waits for it to exit, and is safe when Start never ran.
func (s *MemorySupervisor) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	if s.started.Load() {
		<-s.done
	}
}

// TickOnce performs one supervisor scan. Exported for deterministic tests.
func (s *MemorySupervisor) TickOnce() {
	capacity := s.gate.Capacity()
	if capacity == 0 {
		return
	}

	running, err := s.store.RunningSandboxedTasks()
	if err != nil {
		logging.For(logging.Exec).Warnf("memory supervisor: reading running tasks: %v", err)
		return
	}
	budget := s.gate.Budget()
	// Held and charge are logged together to distinguish budget ceiling from actual RAM usage.
	logging.For(logging.Exec).Debugf(
		"memory budget: %d/%d MB (MIKE %d, held %d, reservations %d), host free %d, measured=%t, running %d, queued %d",
		budget.InUseMB, budget.CapacityMB, budget.MikeMB, budget.HeldMB, budget.ReservationsMB,
		budget.AvailableMB, budget.Measured, len(running), s.gate.QueueLen())

	// A queue implies tasks are waiting for others to finish and free memory. A host below its
	// free-RAM floor requires immediate memory reclamation.
	queueBlocked := s.gate.QueueLen() > 0
	emergency := s.gate.HostMemoryTight()
	charges := s.liveCharges()
	now := s.reclaim.clock()
	// trackIdleContainers updates the idle clock; it must predate the activation of the reclaim preference.
	s.trackIdleContainers(charges, running, now)
	if queueBlocked || emergency {
		if len(running) > 0 {
			victim, cost := s.smallestReserve(running, charges)
			if err := s.actions.stopTask(victim.ID); err != nil {
				logging.For(logging.Exec).With(logging.TaskID, victim.ID).Warnf("memory supervisor: pause failed: %v", err)
				return
			}
			// Set after stopTask returns to avoid overwriting a concurrent user-initiated start.
			if err := s.store.SetMemorySupervisorPaused(victim.ID, true); err != nil {
				logging.For(logging.Exec).With(logging.TaskID, victim.ID).Warnf("memory supervisor: setting paused flag: %v", err)
			}
			// The note promises the auto-resume armed by the flag.
			s.actions.noteMemoryPause(victim.ID)
			if emergency {
				logging.For(logging.Exec).With(logging.TaskID, victim.ID).Warnf(
					"memory supervisor: host has %d MB free, under %d%% of its RAM — paused (frees %d MB), waiting on the host itself, queued %d",
					budget.AvailableMB, memoryAvailableFloorPct, cost, s.gate.QueueLen())
			} else {
				logging.For(logging.Exec).With(logging.TaskID, victim.ID).Infof(
					"memory supervisor: paused (frees %d MB) to free memory for queued task(s)", cost)
			}
			return
		}
		// If no tasks are in flight, memory is held by tasks waiting on users and cannot be paused.
		s.reclaimIdleSandbox(charges, budget.AvailableMB, emergency, now)
	}

	// Resume: no queue and a paused task fits the budget.
	paused, err := s.store.MemorySupervisorPausedTasks()
	if err != nil {
		logging.For(logging.Exec).Warnf("memory supervisor: reading paused tasks: %v", err)
		return
	}
	if len(paused) == 0 {
		return
	}
	used := s.gate.InUse()
	candidate := paused[0]
	// A pause by a person outranks the flag, which records only a pause of this supervisor's own.
	pausedAncestor, err := s.store.HasPausedAncestor(candidate.ID)
	if err != nil {
		// Leave the flag set: a later pass can verify the branch, but this pass must not resume blindly.
		logging.For(logging.Exec).With(logging.TaskID, candidate.ID).Warnf("memory supervisor: cannot verify paused ancestors, leaving paused: %v", err)
		return
	}
	if pausedAncestor {
		if err := s.store.SetMemorySupervisorPaused(candidate.ID, false); err != nil {
			logging.For(logging.Exec).With(logging.TaskID, candidate.ID).Warnf("memory supervisor: clearing the flag of a row on a paused branch: %v", err)
			return
		}
		logging.For(logging.Exec).With(logging.TaskID, candidate.ID).Debugf("memory supervisor: left stopped — the branch belongs to the person who paused it")
		return
	}
	candEst := reserveForTask(s.store, candidate) // use the same reserve as acquireMemSlot
	if used+candEst > capacity {
		return // would immediately re-queue
	}
	if err := s.store.SetMemorySupervisorPaused(candidate.ID, false); err != nil {
		logging.For(logging.Exec).With(logging.TaskID, candidate.ID).Warnf("memory supervisor: clearing paused flag: %v", err)
		return
	}
	var startErr error
	if candidate.ParentTaskID != "" {
		startErr = s.actions.startSubtask(candidate.ProjectID, candidate.ID)
	} else {
		startErr = s.actions.startTask(candidate.ProjectID, candidate.ID)
	}
	if startErr != nil {
		logging.For(logging.Exec).With(logging.TaskID, candidate.ID).Warnf("memory supervisor: resume failed: %v", startErr)
		// Restore flag so a start failure does not leave the task orphaned as user-paused.
		_ = s.store.SetMemorySupervisorPaused(candidate.ID, true)
		return
	}
	s.actions.noteMemoryResume(candidate.ID)
	logging.For(logging.Exec).With(logging.TaskID, candidate.ID).Infof(
		"memory supervisor: resumed (reserve %d MB, used %d/%d MB)", candEst, used, capacity)
}

func (te *TaskExecutor) noteMemoryPause(taskID string) {
	// The guarded write checks ownership; rows started or stopped by others since the flag was set get no note.
	set, err := te.store.SetMemoryPressurePausedOutput(taskID, memoryPauseOutput)
	if err != nil {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("memory supervisor note: output text: %v", err)
		return
	}
	if !set {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Debugf("memory supervisor note: pause no longer the supervisor's, note not recorded")
		return
	}
	te.noteMemoryTransition(taskID, memoryPauseNoteKind, "warning",
		"Task has been temporarily paused due to memory pressure, and will automatically resume")
}

func (te *TaskExecutor) noteMemoryResume(taskID string) {
	te.noteMemoryTransition(taskID, memoryResumeNoteKind, "info",
		"Memory freed up, so the task resumed automatically")
}

// noteMemoryTransition re-reads the row because the preceding stop rewrote it.
func (te *TaskExecutor) noteMemoryTransition(taskID, kind, severity, content string) {
	task, err := te.store.TaskByID(taskID)
	if err != nil {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("memory supervisor note: task unreadable: %v", err)
		return
	}
	note := systemNote{kind: kind, severity: severity, content: content}
	row := note.recordOnThread(te.store, taskID, task.CurrentThreadID)
	if row.id == "" {
		return
	}
	note.show(te.appStreamMgr, task.ProjectID, taskID, row, nil)
}

// smallestReserve picks the running task whose pause costs the memory budget least. A task with no
// live container is costed at the reserve the budget holds for it rather than at zero, so it cannot
// become the permanent first choice. Tasks of equal cost keep the order the store returns.
func (s *MemorySupervisor) smallestReserve(running []types.Task, charges map[string]int64) (types.Task, int64) {
	var best types.Task
	var bestCost int64
	for i, task := range running {
		cost, live := charges[task.ID]
		if !live {
			cost = reserveForTask(s.store, task)
		}
		if i == 0 || cost < bestCost {
			best, bestCost = task, cost
		}
	}
	return best, bestCost
}

// liveCharges reads what each live container costs the budget, or nil when no container manager is wired.
func (s *MemorySupervisor) liveCharges() map[string]int64 {
	if s.charges == nil {
		return nil
	}
	return s.charges.Charges()
}

// trackIdleContainers aligns idleSince with the containers alive right now: one that is gone, or whose row
// is in flight, stops counting, and one seen idle for the first time starts counting now.
func (s *MemorySupervisor) trackIdleContainers(charges map[string]int64, running []types.Task, now time.Time) {
	inFlight := make(map[string]bool, len(running))
	for i := range running {
		inFlight[running[i].ID] = true
	}
	for id := range s.idleSince {
		if _, alive := charges[id]; !alive || inFlight[id] {
			delete(s.idleSince, id)
		}
	}
	for id := range charges {
		if inFlight[id] {
			continue
		}
		if _, seen := s.idleSince[id]; !seen {
			s.idleSince[id] = now
		}
	}
}

// idleContainer is one reclaim candidate.
type idleContainer struct {
	id    string
	since time.Time
	cost  int64
}

// reclaimIdleSandbox releases the container of the task that has waited longest, after pausing anything in
// flight. Candidates come off the idle clock alone — whether the row still allows a release is the action's
// decision — so the oldest candidate can be refused and the next one asked.
func (s *MemorySupervisor) reclaimIdleSandbox(charges map[string]int64, availableMB int64, emergency bool, now time.Time) {
	if !s.reclaim.active() {
		return
	}
	var idle []idleContainer
	for id, cost := range charges {
		since, seen := s.idleSince[id]
		if !seen || now.Sub(since) < defaultIdleSandboxGrace || s.reclaim.heldByOther(id) {
			continue
		}
		idle = append(idle, idleContainer{id: id, since: since, cost: cost})
	}
	slices.SortFunc(idle, func(a, b idleContainer) int { return a.since.Compare(b.since) })

	for _, cand := range idle {
		if !s.actions.reclaimSandbox(cand.id) {
			continue // refused: ask the next candidate
		}
		if emergency {
			logging.For(logging.Exec).With(logging.TaskID, cand.id).Warnf(
				"memory supervisor: host has %d MB free, under %d%% of its RAM — released the sandbox container of an idle task (frees %d MB), waited %s",
				availableMB, memoryAvailableFloorPct, cand.cost, now.Sub(cand.since).Truncate(time.Second))
			return
		}
		logging.For(logging.Exec).With(logging.TaskID, cand.id).Infof(
			"memory supervisor: released the sandbox container of a task idle %s (frees %d MB) for %d queued task(s)",
			now.Sub(cand.since).Truncate(time.Second), cand.cost, s.gate.QueueLen())
		return
	}
}
