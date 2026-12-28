package store

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"mike/backend/types"
)

// marshalAssignedPorts encodes the assigned_ports column. An empty slice
// stores "" (not "null"), which is what every reader expects.
func marshalAssignedPorts(ports []types.AssignedPort) string {
	if len(ports) == 0 {
		return ""
	}
	if b, err := json.Marshal(ports); err == nil {
		return string(b)
	}
	return ""
}

// taskColumns lists the tasks table columns in the exact order scanTask reads
// them, and is the single source of truth for every query that returns a task
// (and for CreateTask's INSERT). The mapping is positional, so a column added to
// the schema but not to this list — or listed in a different order than scanTask
// expects — breaks at scan time rather than at compile time.
const taskColumns = `id, project_id, title, prompt, status, session_id, branch, branch_name, base_ref, base_commit, branch_tip, committed_at, output, execution_state, has_merge_conflict, llama_server_url, model_name, reasoning_effort, max_consecutive_failed_turns, auto_commit, auto_merge, subtasks_auto_merge, operating_mode, parent_task_id, autostarted, title_generating, title_llm, summarizing, current_thread_id, created_at, updated_at, moved_at, assigned_ports, session_cost, sandbox_memory_peak_mb, sandbox_oom_kills, sandbox_net_rx_total, sandbox_net_tx_total, memory_supervisor_paused, memory_alert_acked, memory_alert_ack_peak_mb, memory_alert_ack_oom_kills, memory_alert_ack_limit_mb`

// aliasedTaskColumns is taskColumns with every name qualified by the JOIN's `t` alias, so the one
// query that needs it qualified does not carry a second column list.
func aliasedTaskColumns() string {
	names := strings.Split(taskColumns, ",")
	for i, name := range names {
		names[i] = "t." + strings.TrimSpace(name)
	}
	return strings.Join(names, ", ")
}

// scanTask scans a row into a Task, handling bool/time conversions.
func scanTask(s scanner, t *types.Task) error {
	var autoCommit, autoMerge, subtasksAutoMerge, titleGenerating, titleLLM, summarizing, hasMergeConflict, autostarted, memSupPaused int
	var memAlertAcked int
	var ackPeakMB, ackOOMKills, ackLimitMB int64
	var netRx, netTx int64
	var createdAt, updatedAt, movedAt string
	var parentTaskID, currentThreadID, reasoningEffort, baseRef, baseCommit, branchTip, committedAt, assignedPortsJSON sql.NullString
	err := s.Scan(&t.ID, &t.ProjectID, &t.Title, &t.Prompt, &t.Status,
		&t.SessionID, &t.Branch, &t.BranchName, &baseRef, &baseCommit, &branchTip, &committedAt, &t.Output, &t.ExecutionState, &hasMergeConflict,
		&t.LlamaServerURL, &t.ModelName, &reasoningEffort, &t.MaxConsecutiveFailedTurns,
		&autoCommit, &autoMerge, &subtasksAutoMerge, &t.OperatingMode, &parentTaskID, &autostarted, &titleGenerating, &titleLLM, &summarizing, &currentThreadID, &createdAt, &updatedAt, &movedAt, &assignedPortsJSON, &t.SessionCost, &t.SandboxMemoryPeakMB, &t.SandboxOOMKills, &netRx, &netTx, &memSupPaused,
		&memAlertAcked, &ackPeakMB, &ackOOMKills, &ackLimitMB)
	if err != nil {
		return err
	}
	t.MemoryAlertAck = memoryAlertAck(memAlertAcked, ackPeakMB, ackOOMKills, ackLimitMB)
	t.SandboxNetRxTotal, t.SandboxNetTxTotal = uint64(netRx), uint64(netTx)
	t.AutoCommit = I2B(autoCommit)
	t.AutoMerge = I2B(autoMerge)
	t.SubtasksAutoMerge = I2B(subtasksAutoMerge)
	t.HasMergeConflict = I2B(hasMergeConflict)
	t.ParentTaskID = parentTaskID.String
	t.Autostarted = I2B(autostarted)
	t.TitleGenerating = I2B(titleGenerating)
	t.TitleLLM = I2B(titleLLM)
	t.Summarizing = I2B(summarizing)
	t.MemorySupervisorPaused = I2B(memSupPaused)
	t.CurrentThreadID = currentThreadID.String
	t.ReasoningEffort = reasoningEffort.String
	t.BaseRef = baseRef.String
	t.BaseCommit = baseCommit.String
	t.BranchTip = branchTip.String
	if committedAt.Valid {
		if at := scanTime(committedAt.String); !at.IsZero() {
			t.CommittedAt = &at
		}
	}
	t.CreatedAt = scanTime(createdAt)
	t.UpdatedAt = scanTime(updatedAt)
	// A row with no moved_at keeps created_at as its board position, so it never sorts as the epoch.
	if movedAt == "" {
		movedAt = createdAt
	}
	t.MovedAt = scanTime(movedAt)
	scanJSONColumn(assignedPortsJSON, &t.AssignedPorts)
	return nil
}

// CreateTask inserts a new task. With no ID it mints one here, beside the insert that claims it, so
// no other writer can take it first; callers read the ID back from the struct.
func (s *Store) CreateTask(t *types.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.ID == "" {
		t.ID = newID(types.GenerateTaskID, func(id string) bool {
			_, err := s.queryTask("id = ?", id)
			return err == nil
		})
	}
	assignedPortsJSON := marshalAssignedPorts(t.AssignedPorts)
	// A new task has never been moved, so its position is its creation time.
	movedAt := t.MovedAt
	if movedAt.IsZero() {
		movedAt = t.CreatedAt
	}
	args := []any{
		t.ID, t.ProjectID, t.Title, t.Prompt, t.Status, t.SessionID, t.Branch, t.BranchName, ptrStr(t.BaseRef), ptrStr(t.BaseCommit), ptrStr(t.BranchTip), ptrMessageTime(t.CommittedAt), t.Output, t.ExecutionState, B2I(t.HasMergeConflict),
		t.LlamaServerURL, t.ModelName, ptrStr(t.ReasoningEffort), t.MaxConsecutiveFailedTurns, B2I(t.AutoCommit), B2I(t.AutoMerge), B2I(t.SubtasksAutoMerge), t.OperatingMode,
		ptrStr(t.ParentTaskID), B2I(t.Autostarted), B2I(t.TitleGenerating), B2I(t.TitleLLM), B2I(t.Summarizing), ptrStr(t.CurrentThreadID), t.CreatedAt.Format(time.RFC3339), t.UpdatedAt.Format(time.RFC3339), movedAt.UTC().Format(time.RFC3339), assignedPortsJSON, t.SessionCost, t.SandboxMemoryPeakMB, t.SandboxOOMKills, int64(0), int64(0), B2I(t.MemorySupervisorPaused),
	}
	args = append(args, ackValues(t.MemoryAlertAck)...)
	_, err := s.db.Exec(
		`INSERT INTO tasks (`+taskColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		args...,
	)
	return err
}

// ackValues stores a task nobody dismissed as the flag off.
func ackValues(a *types.MemoryAlertAck) []any {
	if a == nil {
		return []any{0, 0, 0, 0}
	}
	return []any{1, a.PeakMB, a.OOMKills, a.LimitMB}
}

// memoryAlertAck is the inverse of ackValues.
func memoryAlertAck(acked int, peakMB, oomKills, limitMB int64) *types.MemoryAlertAck {
	if acked == 0 {
		return nil
	}
	return &types.MemoryAlertAck{PeakMB: peakMB, OOMKills: oomKills, LimitMB: limitMB}
}

// Task retrieves a task by ID within a project.
func (s *Store) Task(projectID, taskID string) (*types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryTask(`id = ? AND project_id = ?`, taskID, projectID)
}

// TaskByID retrieves a task by its ID alone (without project ID).
func (s *Store) TaskByID(taskID string) (*types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryTask(`id = ?`, taskID)
}

// queryTask reads a single task matched by `WHERE <where>`. Callers must hold
// s.mu. sql.ErrNoRows is mapped to ErrTaskNotFound: every caller treats
// a missing row the same way, and doing it here keeps the two readers identical.
func (s *Store) queryTask(where string, args ...any) (*types.Task, error) {
	var t types.Task
	err := scanTask(s.db.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE `+where, args...), &t)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// TasksByProject returns all tasks for a project, newest created first. The board
// re-orders by moved_at and uses this order to break ties.
func (s *Store) TasksByProject(projectID string) ([]types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.query(taskColumns, "tasks", `project_id = ? ORDER BY created_at DESC, rowid DESC`, scanTask, projectID)
}

// InFlightTasks returns all tasks whose execution state indicates an
// active run (running/pulling_image). Executors live in memory and die with
// the process, so at startup every such row is stale and needs recovery.
func (s *Store) InFlightTasks() ([]types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.query(taskColumns, "tasks", `execution_state IN ('running', 'pulling_image')`, scanTask)
}

// PendingIdleTasks returns the tasks shown as "In Progress + Pending". Nothing may rest
// in that pair, so at startup — with no live executors — every row here needs a look; see
// TaskExecutor.normalizePendingTasks.
func (s *Store) PendingIdleTasks() ([]types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.query(taskColumns, "tasks", `status = 'in_progress' AND execution_state = 'idle' ORDER BY updated_at ASC`, scanTask)
}

// UpdateTaskSessionCost writes only session_cost, so a run's bookkeeping cannot clobber the task's status
// or execution_state with a stale copy. It runs after every priced call, so updated_at stays out: that
// column orders the pending queue and keys the cached done-task diff stats.
func (s *Store) UpdateTaskSessionCost(taskID string, cost float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE tasks SET session_cost = ? WHERE id = ?`, cost, taskID)
	return err
}

// RecordTaskSandboxMemory is the only writer of a run's peak and OOM count. An unknown ID is a no-op.
func (s *Store) RecordTaskSandboxMemory(taskID string, peakMB int64, oomKills int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// updated_at stays out: a teardown must not reorder the pending queue.
	_, err := s.db.Exec(`UPDATE tasks SET sandbox_memory_peak_mb = ?, sandbox_oom_kills = ? WHERE id = ?`, peakMB, oomKills, taskID)
	return err
}

// RecordTaskSandboxNetTotals is the fallback totals writer. It adds each stopped run, including
// zero for a quiet run; unknown IDs are no-ops and updated_at stays unchanged.
func (s *Store) RecordTaskSandboxNetTotals(taskID string, rxTotal, txTotal uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE tasks
		SET sandbox_net_rx_total = sandbox_net_rx_total + ?, sandbox_net_tx_total = sandbox_net_tx_total + ?
		WHERE id = ?`, int64(rxTotal), int64(txTotal), taskID)
	return err
}

// DismissTaskMemoryAlert is the only writer of the four acknowledgement columns, and leaves updated_at alone.
func (s *Store) DismissTaskMemoryAlert(taskID string, peakMB int64, oomKills int64, limitMB int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE tasks SET memory_alert_acked = 1, memory_alert_ack_peak_mb = ?, memory_alert_ack_oom_kills = ?, memory_alert_ack_limit_mb = ? WHERE id = ?`,
		peakMB, oomKills, limitMB, taskID)
	return err
}

// SetMemorySupervisorPaused writes the flag directly: UpdateTask must not carry this column, so
// only the supervisor and prepareTaskExecution write it.
func (s *Store) SetMemorySupervisorPaused(taskID string, paused bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE tasks SET memory_supervisor_paused = ? WHERE id = ?`, B2I(paused), taskID)
	return err
}

// SetMemoryPressurePausedOutput replaces the output text of a pause the supervisor caused. The guard is
// the flag it owns: once a start or stop clears it, whoever acted next owns the text.
func (s *Store) SetMemoryPressurePausedOutput(taskID, text string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE tasks SET output = ?, updated_at = ? WHERE id = ? AND execution_state = 'paused' AND memory_supervisor_paused = 1`,
		text, time.Now().UTC().Format(time.RFC3339), taskID)
	if err != nil {
		return false, err
	}
	return rowsAffected(res) > 0, nil
}

// RunningSandboxedTasks returns running/pulling_image tasks in sandbox-enabled projects,
// ordered by sandbox_memory_peak_mb ascending — the pause order the supervisor uses.
func (s *Store) RunningSandboxedTasks() ([]types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Bare column names would be ambiguous after the JOIN with projects.
	cols := aliasedTaskColumns()
	rows, err := s.db.Query(
		`SELECT ` + cols + ` FROM tasks t JOIN projects p ON p.id = t.project_id` +
			` WHERE p.sandbox_enabled = 1 AND t.execution_state IN ` + inFlightStates +
			` ORDER BY t.sandbox_memory_peak_mb ASC`,
	)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, scanInto(scanTask))
}

// MemorySupervisorPausedTasks returns supervisor-paused tasks still startable, ascending by peak.
func (s *Store) MemorySupervisorPausedTasks() ([]types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.query(taskColumns, "tasks", `memory_supervisor_paused = 1 AND status = 'in_progress' AND execution_state = 'paused' ORDER BY sandbox_memory_peak_mb ASC`, scanTask)
}

// inFlightStates are the execution_state values that mean a run is live: types.ExecutionState.InFlight
// in SQL. TestInFlightStatesSQLIsTheGoSet fails if the two stop agreeing.
const inFlightStates = "('running','pulling_image')"

// UpdateTask updates all fields of the task. Ownership guard: it must not move a row into an
// in-flight execution_state — callers hand in a long-lived copy, so a stale one (a shutting
// down executor) would restart a run StopTask had ended. UpdateTaskClaimingExecution is
// the version that may start a run.
//
// moved_at advances only when the column changes: SQLite evaluates SET expressions against the
// pre-update row. RETURNING puts the stored value back into t, so a broadcast right after is
// exact.
func (s *Store) UpdateTask(t *types.Task) error {
	return s.updateTask(t, false, false)
}

// UpdateTaskClaimingExecution is UpdateTask for the caller that owns the run.
func (s *Store) UpdateTaskClaimingExecution(t *types.Task) error {
	return s.updateTask(t, true, false)
}

// UpdateTaskPreservingBranch preserves the current branch and model name in an executor copy.
// The branch read and write share the store lock.
func (s *Store) UpdateTaskPreservingBranch(t *types.Task) error {
	return s.updateTask(t, false, true)
}

// UpdateTaskClaimingExecutionPreservingBranch preserves branch fields while claiming execution.
func (s *Store) UpdateTaskClaimingExecutionPreservingBranch(t *types.Task) error {
	return s.updateTask(t, true, true)
}

// UpdateTaskBranch applies an explicit branch choice and clears the pending model name.
// It moves task-named threads in one transaction; fork branches keep their own names.
func (s *Store) UpdateTaskBranch(t *types.Task) error {
	empty := ""
	return s.tx(func(tx *sql.Tx) error {
		var previous string
		err := tx.QueryRow(`SELECT branch FROM tasks WHERE id = ? AND project_id = ?`, t.ID, t.ProjectID).Scan(&previous)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read current task branch: %w", err)
		}
		if err := s.updateTaskWithBranchNameOnDB(tx, t, false, false, &empty); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE task_threads SET git_branch = ? WHERE task_id = ? AND (
			(name = 'Main' AND (git_branch = '' OR git_branch IS NULL OR git_branch = ?))
			OR (git_branch = ? AND git_branch LIKE 'task/%')
		)`, t.Branch, t.ID, previous, previous)
		if err != nil {
			return fmt.Errorf("update task threads for explicit branch: %w", err)
		}
		return nil
	})
}

func (s *Store) updateTask(t *types.Task, claim, preserveBranch bool) error {
	return s.updateTaskWithBranchName(t, claim, preserveBranch, nil)
}

func (s *Store) updateTaskWithBranchName(t *types.Task, claim, preserveBranch bool, branchName *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateTaskWithBranchNameOnDB(s.db, t, claim, preserveBranch, branchName)
}

func (s *Store) updateTaskWithBranchNameOnDB(db execer, t *types.Task, claim, preserveBranch bool, branchName *string) error {
	if preserveBranch {
		var branch, branchName string
		err := db.QueryRow(`SELECT branch, branch_name FROM tasks WHERE id = ? AND project_id = ?`, t.ID, t.ProjectID).Scan(&branch, &branchName)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read current task branch: %w", err)
		}
		if err == nil {
			t.Branch = branch
			t.BranchName = branchName
		}
	}
	now := time.Now().UTC()
	assignedPortsJSON := marshalAssignedPorts(t.AssignedPorts)

	// A bare column name in SET reads the old row, so the CASE keeps the stored
	// state whenever the write would start a run.
	execSet := `execution_state = CASE WHEN ? IN ` + inFlightStates + ` THEN execution_state ELSE ? END`
	execArgs := []any{t.ExecutionState, t.ExecutionState}
	if claim {
		execSet = `execution_state = ?`
		execArgs = []any{t.ExecutionState}
	}

	args := []any{t.Status, now.Format(time.RFC3339), t.Title, t.Prompt, t.Status, t.SessionID, t.Branch}
	branchNameSet := ""
	if branchName != nil {
		branchNameSet = ", branch_name = ?"
		args = append(args, *branchName)
	}
	args = append(args, ptrStr(t.BaseRef), ptrStr(t.BaseCommit), ptrStr(t.BranchTip), t.Output)
	args = append(args, execArgs...)
	args = append(args, B2I(t.HasMergeConflict),
		t.LlamaServerURL, t.ModelName, ptrStr(t.ReasoningEffort), t.MaxConsecutiveFailedTurns, B2I(t.AutoCommit), B2I(t.AutoMerge), B2I(t.SubtasksAutoMerge), t.OperatingMode, ptrStr(t.ParentTaskID), B2I(t.Autostarted), B2I(t.TitleGenerating), B2I(t.TitleLLM), ptrStr(t.CurrentThreadID), assignedPortsJSON, t.SessionCost, now.Format(time.RFC3339), t.ID)

	var movedAt string
	var storedUpdatedAt string
	// The row answers with the state it holds; typing the scan target keeps
	// the assignment below from accepting anything the database happened to contain.
	var storedExec types.ExecutionState
	// Both writers can run while this copy lives: the sandbox sink and the dismiss route.
	var memAlerted int
	var ackPeak, ackKills, ackLimit int64
	// Same race for the relayed totals: the totals sink may land while this copy lives.
	var netRx, netTx int64
	err := db.QueryRow(
		`UPDATE tasks SET moved_at = CASE WHEN status <> ? THEN ? ELSE moved_at END, title = ?, prompt = ?, status = ?, session_id = ?, branch = ?`+branchNameSet+`, base_ref = ?, base_commit = ?, branch_tip = ?, output = ?, `+execSet+`, has_merge_conflict = ?, llama_server_url = ?, model_name = ?, reasoning_effort = ?, max_consecutive_failed_turns = ?, auto_commit = ?, auto_merge = ?, subtasks_auto_merge = ?, operating_mode = ?, parent_task_id = ?, autostarted = ?, title_generating = ?, title_llm = ?, current_thread_id = ?, assigned_ports = ?, session_cost = ?, updated_at = ? WHERE id = ? RETURNING moved_at, updated_at, execution_state, sandbox_memory_peak_mb, sandbox_oom_kills, sandbox_net_rx_total, sandbox_net_tx_total, memory_alert_acked, memory_alert_ack_peak_mb, memory_alert_ack_oom_kills, memory_alert_ack_limit_mb`,
		args...,
	).Scan(&movedAt, &storedUpdatedAt, &storedExec, &t.SandboxMemoryPeakMB, &t.SandboxOOMKills, &netRx, &netTx, &memAlerted, &ackPeak, &ackKills, &ackLimit)
	if err != nil {
		// No row matched (task deleted concurrently): the same outcome as 0 rows affected,
		// which is not an error.
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	t.MovedAt = scanTime(movedAt)
	t.UpdatedAt = scanTime(storedUpdatedAt)
	t.ExecutionState = storedExec
	t.MemoryAlertAck = memoryAlertAck(memAlerted, ackPeak, ackKills, ackLimit)
	t.SandboxNetRxTotal, t.SandboxNetTxTotal = uint64(netRx), uint64(netTx)
	return nil
}

// SetTaskAssignedPorts writes only the assigned_ports column. Ports are set
// while a run is live and cleared when it ends, so this must not touch the
// status or execution_state of the row.
func (s *Store) SetTaskAssignedPorts(taskID, projectID string, ports []types.AssignedPort) error {
	return s.updateTaskColumn(taskID, projectID, "assigned_ports", marshalAssignedPorts(ports))
}

// taskColumn is one column to write and its value.
type taskColumn struct {
	name  string
	value any
}

// updateTaskColumn updates a single tasks column, scoped to the task's project.
// The column name comes from internal call sites only (never user input).
func (s *Store) updateTaskColumn(taskID, projectID, column string, value any) error {
	return s.updateTaskColumns(taskID, projectID, taskColumn{column, value})
}

// updateTaskColumns writes several columns of one task in a single statement, scoped to the task's
// project, and refreshes updated_at. A caller that changes more than one column at once must not do
// it in two statements: the reader that saw the first without the second would act on half a change.
// Column names come from internal call sites only (never user input).
func (s *Store) updateTaskColumns(taskID, projectID string, sets ...taskColumn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.updateTaskColumnsLocked(s.db, time.Now().UTC(), taskID, projectID, sets...)
	return err
}

// updateTaskColumnsLocked is updateTaskColumns on the caller's handle, for a section inside a transaction.
// The caller holds s.mu and passes the same instant it stamps its own copy with, so the row and a broadcast
// from that copy agree on when the change happened. It reports the rows moved: a section whose write must
// land fails on 0 instead of committing what came before it.
func (s *Store) updateTaskColumnsLocked(db execer, now time.Time, taskID, projectID string, sets ...taskColumn) (int64, error) {
	clauses := make([]string, 0, len(sets))
	args := make([]any, 0, len(sets)+3)
	for _, c := range sets {
		clauses = append(clauses, c.name+" = ?")
		args = append(args, c.value)
	}
	args = append(args, now.Format(time.RFC3339), taskID, projectID)
	res, err := db.Exec("UPDATE tasks SET "+strings.Join(clauses, ", ")+", updated_at = ? WHERE id = ? AND project_id = ?", args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// UpdateTaskExecutionState updates only the execution_state of a task.
func (s *Store) UpdateTaskExecutionState(taskID, projectID string, executionState types.ExecutionState) error {
	return s.updateTaskColumn(taskID, projectID, "execution_state", string(executionState))
}

// TransitionInFlightTask atomically moves an in-flight task (running /
// pulling_image) to the given execution state
func (s *Store) TransitionInFlightTask(taskID, projectID string, executionState types.ExecutionState, output *string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	var res sql.Result
	var err error
	if output != nil {
		res, err = s.db.Exec(`UPDATE tasks SET execution_state = ?, output = ?, updated_at = ? WHERE id = ? AND project_id = ? AND execution_state IN `+inFlightStates,
			executionState, *output, now.Format(time.RFC3339), taskID, projectID)
	} else {
		res, err = s.db.Exec(`UPDATE tasks SET execution_state = ?, updated_at = ? WHERE id = ? AND project_id = ? AND execution_state IN `+inFlightStates,
			executionState, now.Format(time.RFC3339), taskID, projectID)
	}
	if err != nil {
		return false, err
	}
	return rowsAffected(res) > 0, nil
}

// TransitionTaskExecution moves a task from one execution_state to another, reporting whether the row
// moved: a run that claimed the row in between owns it, so the write is skipped rather than forced. Only
// execution_state is written, since a pause or a resume makes no other claim about the row.
func (s *Store) TransitionTaskExecution(taskID, projectID string, from, to types.ExecutionState) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE tasks SET execution_state = ?, updated_at = ? WHERE id = ? AND project_id = ? AND execution_state = ?`,
		to, time.Now().UTC().Format(time.RFC3339), taskID, projectID, from)
	if err != nil {
		return false, err
	}
	return rowsAffected(res) > 0, nil
}

// SetTaskTitle updates the task title and clears the title_generating flag
// in a single targeted statement — the async title-generation goroutine must
// not write the full row (it read the row at task creation, so a full-row
// update would clobber concurrent changes such as status on task start).
func (s *Store) SetTaskTitle(projectID, taskID, title string) error {
	return s.updateTaskColumns(taskID, projectID,
		taskColumn{"title", title},
		taskColumn{"title_llm", 1},
		taskColumn{"title_generating", 0})
}

// ClearTitleGenerating marks title generation as finished without touching
// any other field of the task row.
func (s *Store) ClearTitleGenerating(projectID, taskID string) error {
	return s.updateTaskColumn(taskID, projectID, "title_generating", 0)
}

// SetTaskBranchIfEmpty writes branch only when it is empty, and reports whether it wrote.
func (s *Store) SetTaskBranchIfEmpty(taskID, projectID, branch string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	res, err := s.db.Exec(`UPDATE tasks SET branch = ?, updated_at = ? WHERE id = ? AND project_id = ? AND branch = ''`,
		branch, now.Format(time.RFC3339), taskID, projectID)
	if err != nil {
		return false, err
	}
	return rowsAffected(res) > 0, nil
}

// ClearTaskBranch clears the branch field of a task, to roll back an orphaned branch name when
// worktree creation fails after SetTaskBranchIfEmpty.
func (s *Store) ClearTaskBranch(taskID, projectID string) error {
	return s.updateTaskColumn(taskID, projectID, "branch", "")
}

// SetTaskBranch writes a branch directly; automatic renames must also reconcile task-named threads.
func (s *Store) SetTaskBranch(taskID, projectID, branch string) error {
	return s.updateTaskColumn(taskID, projectID, "branch", branch)
}

// SetTaskBranchName records the branch name the model chose, already judged by types.BranchNameSlug — a
// line that failed that judge leaves the column empty, which is what keeps the ID-named branch. One
// targeted statement, for the reason SetTaskTitle() states.
func (s *Store) SetTaskBranchName(projectID, taskID, slug string) error {
	return s.updateTaskColumn(taskID, projectID, "branch_name", slug)
}

// TasksNeedingRename lists tasks whose model name still needs reconciliation.
func (s *Store) TasksNeedingRename() ([]types.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT ` + taskColumns + ` FROM tasks
		 WHERE branch_name <> '' AND branch <> ''
		 ORDER BY project_id, created_at`)
	if err != nil {
		return nil, fmt.Errorf("list tasks holding a branch name: %w", err)
	}
	defer rows.Close()
	var out []types.Task
	for rows.Next() {
		var t types.Task
		if err := scanTask(rows, &t); err != nil {
			return nil, fmt.Errorf("read task holding a branch name: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TaskHoldingBranch reports another task row or task-named thread that claims branch.
// exceptTaskID excludes the task performing the lookup.
func (s *Store) TaskHoldingBranch(projectID, branch, exceptTaskID string) (string, bool, error) {
	if branch == "" {
		return "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var holder string
	err := s.db.QueryRow(
		`SELECT id FROM tasks WHERE project_id = ? AND branch = ? AND id <> ? LIMIT 1`,
		projectID, branch, exceptTaskID).Scan(&holder)
	if err == nil {
		return holder, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("find the task holding branch %s: %w", branch, err)
	}
	err = s.db.QueryRow(
		`SELECT t.id FROM tasks t JOIN task_threads th ON th.task_id = t.id
		 WHERE t.project_id = ? AND th.git_branch = ? AND t.id <> ? LIMIT 1`,
		projectID, branch, exceptTaskID).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find the task thread holding branch %s: %w", branch, err)
	}
	return holder, true, nil
}

// RenameTaskBranch reconciles the task and task-named threads in one transaction.
// A concurrent branch change moves nothing and reports false.
func (s *Store) RenameTaskBranch(projectID, taskID, from, to string) (bool, error) {
	return s.ReconcileTaskBranch(projectID, taskID, []string{from}, to)
}

// TaskBranchRenamed reports whether automatic history connects two branch names.
// The history flag lets callers disable legacy name matching after a rename.
func (s *Store) TaskBranchRenamed(projectID, taskID, from, to string) (related, history bool, err error) {
	if from == "" || to == "" {
		return false, false, nil
	}
	if from == to {
		return true, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT from_branch, to_branch FROM task_branch_renames WHERE project_id = ? AND task_id = ?`, projectID, taskID)
	if err != nil {
		return false, false, fmt.Errorf("read task branch rename history: %w", err)
	}
	defer rows.Close()
	next := make(map[string][]string)
	for rows.Next() {
		var fromBranch, toBranch string
		if err := rows.Scan(&fromBranch, &toBranch); err != nil {
			return false, false, fmt.Errorf("read task branch rename history: %w", err)
		}
		history = true
		next[fromBranch] = append(next[fromBranch], toBranch)
	}
	if err := rows.Err(); err != nil {
		return false, false, fmt.Errorf("read task branch rename history: %w", err)
	}
	seen := map[string]bool{from: true}
	queue := []string{from}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, candidate := range next[current] {
			if candidate == to {
				return true, history, nil
			}
			if !seen[candidate] {
				seen[candidate] = true
				queue = append(queue, candidate)
			}
		}
	}
	return false, history, nil
}

// ReloadTaskBranchCopy reloads a stale copy when the current row or rename history connects the names.
// It returns the current row, the replaced copy, and whether branch rows need reconciliation.
func (s *Store) ReloadTaskBranchCopy(projectID, taskID string, task *types.Task) (current, stale *types.Task, reconcile bool, err error) {
	if task == nil {
		current, err = s.Task(projectID, taskID)
		return current, nil, true, err
	}
	if task.Branch == "" {
		return task, nil, false, nil
	}
	current, err = s.Task(projectID, taskID)
	if err != nil {
		return nil, nil, false, err
	}
	replace := func() {
		copy := *task
		stale = &copy
		*task = *current
	}
	if current.Branch == task.Branch {
		replace()
		return current, stale, true, nil
	}
	if current.BranchName == "" {
		if task.BranchName == "" {
			return task, nil, false, nil
		}
		// A stale model-era copy must not override the current explicit row.
		replace()
		return current, stale, false, nil
	}
	related, history, err := s.TaskBranchRenamed(projectID, taskID, task.Branch, current.Branch)
	if err != nil {
		return nil, nil, false, err
	}
	if !related && !history {
		related = types.TaskBranchRenameRelated(task, current)
	}
	if related {
		replace()
		return current, stale, true, nil
	}
	return task, nil, false, nil
}

// recordTaskBranchRename records provenance inside ReconcileTaskBranch's transaction.
func recordTaskBranchRename(tx *sql.Tx, projectID, taskID, from, to, createdAt string) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO task_branch_renames
		(task_id, project_id, from_branch, to_branch, created_at) VALUES (?, ?, ?, ?, ?)`,
		taskID, projectID, from, to, createdAt); err != nil {
		return fmt.Errorf("record task branch rename: %w", err)
	}
	return nil
}

// ReconcileTaskBranch atomically moves the task and task-named threads to to.
// Empty Main branches inherit the task branch; compare-and-set prevents overwriting a concurrent choice.
func (s *Store) ReconcileTaskBranch(projectID, taskID string, from []string, to string) (bool, error) {
	if to == "" {
		return false, nil
	}
	return txValue(s, func(tx *sql.Tx) (bool, error) {
		now := time.Now().UTC().Format(time.RFC3339)
		var current string
		err := tx.QueryRow(`SELECT branch FROM tasks WHERE id = ? AND project_id = ?`, taskID, projectID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read task branch for reconciliation: %w", err)
		}

		old := make(map[string]bool, len(from))
		for _, branch := range from {
			if branch != "" && branch != to {
				old[branch] = true
			}
		}
		if current != to {
			if !old[current] {
				return false, nil
			}
			res, err := tx.Exec(`UPDATE tasks SET branch = ?, updated_at = ? WHERE id = ? AND project_id = ? AND branch = ?`,
				to, time.Now().UTC().Format(time.RFC3339), taskID, projectID, current)
			if err != nil {
				return false, fmt.Errorf("rename task branch: %w", err)
			}
			if rowsAffected(res) == 0 {
				return false, nil
			}
		}

		names := make([]string, 0, len(old))
		for branch := range old {
			names = append(names, branch)
		}
		slices.Sort(names)
		placeholders := make([]string, 0, len(names)+1)
		args := []any{to, taskID}
		for _, branch := range names {
			placeholders = append(placeholders, "?")
			args = append(args, branch)
		}
		condition := "(git_branch = '' OR git_branch IS NULL) AND name = 'Main'"
		if len(placeholders) > 0 {
			condition = "git_branch IN (" + strings.Join(placeholders, ",") + ") OR " + condition
		}
		if _, err := tx.Exec(`UPDATE task_threads SET git_branch = ? WHERE task_id = ? AND (`+condition+`)`, args...); err != nil {
			return false, fmt.Errorf("rename thread branch: %w", err)
		}
		for branch := range old {
			if err := recordTaskBranchRename(tx, projectID, taskID, branch, to, now); err != nil {
				return false, err
			}
		}
		return true, nil
	})
}

// SetTaskMergeConflict sets or clears the merge conflict flag on a task.
func (s *Store) SetTaskMergeConflict(taskID, projectID string, hasConflict bool) error {
	return s.updateTaskColumn(taskID, projectID, "has_merge_conflict", B2I(hasConflict))
}

// SetTaskCommittedAt records when a commit of the task's work landed. It is the column's only writer:
// UpdateTask() does not write it, so a task copy taken before the commit cannot clear it.
func (s *Store) SetTaskCommittedAt(taskID, projectID string, at time.Time) error {
	return s.updateTaskColumn(taskID, projectID, "committed_at", formatMessageTime(at))
}

// DeleteTask removes a task.
func (s *Store) DeleteTask(projectID, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM tasks WHERE id = ? AND project_id = ?`, taskID, projectID)
	return err
}

// AllTaskIDs returns all task IDs across all projects.
func (s *Store) AllTaskIDs() ([]string, error) {
	return s.queryColumn(`SELECT id FROM tasks`)
}

// AllTaskBranches returns all non-empty branch names referenced by tasks.
func (s *Store) AllTaskBranches() ([]string, error) {
	return s.queryColumn(`SELECT DISTINCT branch FROM tasks WHERE branch != ''`)
}

// Children returns all tasks whose parent_task_id matches the given taskID.
func (s *Store) Children(taskID string) ([]types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.query(taskColumns, "tasks", `parent_task_id = ? ORDER BY created_at DESC, rowid DESC`, scanTask, taskID)
}

// ParentTaskIDs returns the task IDs that have at least one child. A caller uses it to skip the
// subtree walk for a task that has no child. It is not scoped to a project: a task can name a parent
// in another project (see AllDescendants).
func (s *Store) ParentTaskIDs() (map[string]bool, error) {
	ids, err := s.queryColumn(`SELECT DISTINCT parent_task_id FROM tasks WHERE parent_task_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	parents := make(map[string]bool, len(ids))
	for _, id := range ids {
		parents[id] = true
	}
	return parents, nil
}

// maxDescendantDepth bounds the subtree walk. Nothing stops parent_task_id from forming a cycle, so an
// unbounded walk can repeat forever.
const maxDescendantDepth = 64

// descendantsSQL walks one subtree in a single statement. The pool has one connection, so a read per
// generation would make every other query in the process wait behind it. The text stays a constant so
// the plan check in indexReads (schema_test.go) explains the statement this read runs.
const descendantsSQL = `
	WITH RECURSIVE subtree(task_id, depth) AS (
		SELECT ?, 0
		UNION ALL
		SELECT t.id, subtree.depth + 1
		FROM tasks t JOIN subtree ON t.parent_task_id = subtree.task_id
		WHERE subtree.depth < ?
	),
	nearest(task_id, depth) AS (
		SELECT task_id, MIN(depth) FROM subtree GROUP BY task_id
	)
	SELECT ` + taskColumns + ` FROM tasks
	JOIN nearest ON tasks.id = nearest.task_id
	WHERE nearest.depth > 0
	ORDER BY nearest.depth, tasks.created_at DESC, tasks.rowid DESC`

// AllDescendants returns every task below taskID, nearest generation first. A parent therefore
// precedes its own descendants, so reversing the list gives leaves first. eachDescendant() and
// branchRows() write a branch in that reversed order.
//
// The walk follows parent_task_id only, not project_id. edit_task and the extension tool store a
// caller's parent ID without checking its project, so one branch can cross projects.
func (s *Store) AllDescendants(taskID string) ([]types.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(descendantsSQL, taskID, maxDescendantDepth)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, scanInto(scanTask))
}

// HasPausedAncestor reports whether any ancestor is paused. It returns an error for an unreadable row
// or parent cycle instead of treating an unknown branch as unpaused.
func (s *Store) HasPausedAncestor(taskID string) (bool, error) {
	task, err := s.TaskByID(taskID)
	if err != nil {
		return false, err
	}
	visited := make(map[string]struct{})
	visited[taskID] = struct{}{}
	for id := task.ParentTaskID; id != ""; {
		if _, seen := visited[id]; seen {
			return false, fmt.Errorf("paused ancestor walk of %s contains a cycle at %s", taskID, id)
		}
		visited[id] = struct{}{}
		ancestor, err := s.TaskByID(id)
		if err != nil {
			return false, fmt.Errorf("read ancestor %s of %s: %w", id, taskID, err)
		}
		if ancestor.ExecutionState == types.ExecStatePaused {
			return true, nil
		}
		id = ancestor.ParentTaskID
	}
	return false, nil
}

// clearStaleFlag sets a 0/1 tasks flag column to 0 for all tasks where it is 1.
// Called on server startup to clear flags left by crashed/restarted goroutines.
func (s *Store) clearStaleFlag(column string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec("UPDATE tasks SET "+column+" = 0, updated_at = ? WHERE "+column+" = 1",
		time.Now().UTC().Format(time.RFC3339))
	return err
}

// ClearStaleTitleGenerating sets title_generating to false for all tasks.
// Called on server startup to clear flags left by crashed/restarted title generation goroutines.
func (s *Store) ClearStaleTitleGenerating() error {
	return s.clearStaleFlag("title_generating")
}

// ClearStaleSummarizing sets summarizing to false for all tasks.
// Called on server startup to clear flags left by crashed/restarted summarization.
func (s *Store) ClearStaleSummarizing() error {
	return s.clearStaleFlag("summarizing")
}

// SetTaskSummarizing updates only the summarizing flag (and updated_at) in a
// single targeted statement. The flag is transition-owned — never written by
// the full-row UpdateTask — so concurrent full-row writes from stale task
// copies cannot resurrect a flag that was already cleared (which would leave
// the UI summarization spinner spinning forever).
func (s *Store) SetTaskSummarizing(taskID string, summarizing bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE tasks SET summarizing = ?, updated_at = ? WHERE id = ?`,
		B2I(summarizing), time.Now().UTC().Format(time.RFC3339), taskID)
	return err
}
