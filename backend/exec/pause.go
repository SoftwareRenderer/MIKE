package exec

import (
	"errors"
	"fmt"
	"slices"

	"mike/backend/types"

	"mike/pkg/logging"
)

// A pause is stored on rows: paused on a task stops it and all descendants. The scheduler reads these
// rows, so a stopped branch stays stopped regardless of run status. A start clears the branch
// (see resumeBranch or memory_supervisor.go).

// branchRows lists a task and its descendants, deepest first, so parents are processed after children.
// An unreadable branch is an error: processing only the named row could leave a paused descendant
// running, or resume only part of a branch the person asked to resume.
func (te *TaskExecutor) branchRows(taskID string) ([]types.Task, error) {
	target, err := te.store.TaskByID(taskID)
	if err != nil {
		return nil, err
	}
	descendants, err := te.store.AllDescendants(taskID)
	if err != nil {
		return nil, fmt.Errorf("list descendants of %s: %w", taskID, err)
	}
	order := make([]types.Task, 0, len(descendants)+1)
	for _, descendant := range slices.Backward(descendants) {
		order = append(order, descendant)
	}
	return append(order, *target), nil
}

// moveBranch transitions rows and broadcasts updates. It returns refused rows and database faults;
// a concurrent start owns a row whose transition was refused.
func (te *TaskExecutor) moveBranch(rows []types.Task, from, to types.ExecutionState) (refused []types.Task, err error) {
	var failures []error
	for _, row := range rows {
		moved, transitionErr := te.store.TransitionTaskExecution(row.ID, row.ProjectID, from, to)
		if transitionErr != nil {
			failures = append(failures, fmt.Errorf("task %s %s→%s: %w", row.ID, from, to, transitionErr))
			continue
		}
		if !moved {
			refused = append(refused, row)
			continue
		}
		row.ExecutionState = to
		te.appStreamMgr.BroadcastTaskUpdated(row.ProjectID, &row)
	}
	return refused, errors.Join(failures...)
}

// resumeBranch clears the pause on a task and its descendants. Manual starts clear the pause;
// the scheduler then decides what runs next. Non-paused rows are ignored.
func (te *TaskExecutor) resumeBranch(taskID string) error {
	rows, err := te.branchRows(taskID)
	if err != nil {
		return err
	}
	_, err = te.moveBranch(rows, types.ExecStatePaused, types.ExecStateIdle)
	return err
}

// resumePausedAncestors clears paused ancestors only in In Progress; other columns stay unchanged.
func (te *TaskExecutor) resumePausedAncestors(taskID string) error {
	task, err := te.store.TaskByID(taskID)
	if err != nil {
		return err
	}
	visited := map[string]struct{}{taskID: {}}
	for id := task.ParentTaskID; id != ""; {
		if _, seen := visited[id]; seen {
			return fmt.Errorf("paused ancestor walk of %s contains a cycle at %s", taskID, id)
		}
		visited[id] = struct{}{}
		ancestor, err := te.store.TaskByID(id)
		if err != nil {
			return fmt.Errorf("read ancestor %s of %s: %w", id, taskID, err)
		}
		if ancestor.ExecutionState == types.ExecStatePaused && ancestor.Status == types.StatusInProgress {
			moved, err := te.store.TransitionTaskExecution(ancestor.ID, ancestor.ProjectID, types.ExecStatePaused, types.ExecStateIdle)
			if err != nil {
				return fmt.Errorf("resume ancestor %s: %w", ancestor.ID, err)
			}
			if moved {
				ancestor.ExecutionState = types.ExecStateIdle
				te.appStreamMgr.BroadcastTaskUpdated(ancestor.ProjectID, ancestor)
			}
		}
		id = ancestor.ParentTaskID
	}
	return nil
}

// PauseTaskAndDescendants stops a task and its descendants: it cancels runs and marks waiting rows
// as paused. Rows are marked before cancellation so the scheduler does not auto-resume the branch.
func (te *TaskExecutor) PauseTaskAndDescendants(taskID string) error {
	order, err := te.branchRows(taskID)
	if err != nil {
		return err
	}
	var failures []error

	// The flag is the memory supervisor's promise to resume this row, and a branch a person stopped is not
	// the supervisor's to start. Only `StopTask()` clears it, and a row already at rest is reached by no
	// stop, so the pause takes it here.
	for _, row := range order {
		if !row.MemorySupervisorPaused {
			continue
		}
		if err := te.store.SetMemorySupervisorPaused(row.ID, false); err != nil {
			logging.For(logging.Exec).With(logging.TaskID, row.ID).Warnf("pause: clearing the supervisor's flag: %v", err)
			failures = append(failures, fmt.Errorf("clear supervisor pause on %s: %w", row.ID, err))
		}
	}

	// The rows holding a run to cancel; a provider-queued run is in_progress+idle.
	held := make(map[string]bool, len(order))
	var waiting []types.Task
	for _, row := range order {
		if row.ExecutionState.InFlight() {
			held[row.ID] = true
		}
		if row.Status == types.StatusInProgress && row.ExecutionState == types.ExecStateIdle {
			waiting = append(waiting, row)
		}
	}

	// Re-read the rows that refused the transition, to see whether they are now in flight.
	refused, moveErr := te.moveBranch(waiting, types.ExecStateIdle, types.ExecStatePaused)
	if moveErr != nil {
		failures = append(failures, moveErr)
	}
	for _, row := range refused {
		if fresh, rerr := te.store.TaskByID(row.ID); rerr == nil && fresh.ExecutionState.InFlight() {
			held[row.ID] = true
		} else if rerr != nil {
			failures = append(failures, fmt.Errorf("re-read %s after pause refusal: %w", row.ID, rerr))
		}
	}

	// StopTask is called for rows holding runs. The named task is handled separately at the end.
	for _, row := range order[:len(order)-1] {
		if !held[row.ID] && !te.hasLiveExecutor(row.ID) {
			continue
		}
		if err := te.StopTask(row.ID); err != nil {
			logging.For(logging.Exec).With(logging.TaskID, row.ID).Warnf("pause: stopping descendant: %v", err)
			failures = append(failures, fmt.Errorf("stop descendant %s: %w", row.ID, err))
		}
	}

	if err := te.StopTask(taskID); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}
