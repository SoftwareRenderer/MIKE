package store

import (
	"encoding/json/v2"
	"fmt"

	"mike/backend/types"
)

// NetworkRuns returns the durable snapshots for one task, oldest run first. A snapshot is historical:
// Running is false even when the relay that produced it was live when the snapshot was written.
func (s *Store) NetworkRuns(taskID string) ([]types.SandboxNetworkStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`SELECT snapshot FROM task_network_runs WHERE task_id = ? ORDER BY run_id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("read network runs: %w", err)
	}
	defer rows.Close()

	var out []types.SandboxNetworkStats
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan network run: %w", err)
		}
		var run types.SandboxNetworkStats
		if err := json.Unmarshal([]byte(raw), &run); err != nil {
			return nil, fmt.Errorf("decode network run for task %s: %w", taskID, err)
		}
		run.Running = false
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read network runs: %w", err)
	}
	return out, nil
}

// RecordNetworkRun inserts or replaces one run's snapshot. The task and run ID form the identity, so
// a later run cannot overwrite an earlier run's history.
func (s *Store) RecordNetworkRun(taskID string, run types.SandboxNetworkStats) error {
	if run.RunID == 0 {
		return fmt.Errorf("record network run for task %s: missing run ID", taskID)
	}
	run.Running = false
	raw, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("encode network run for task %s: %w", taskID, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`
INSERT INTO task_network_runs (task_id, run_id, snapshot)
VALUES (?, ?, ?)
ON CONFLICT(task_id, run_id) DO UPDATE SET snapshot = excluded.snapshot`,
		taskID, run.RunID, string(raw))
	if err != nil {
		return fmt.Errorf("record network run for task %s: %w", taskID, err)
	}
	return nil
}
