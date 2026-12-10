// Package store is the persistence layer: one SQLite database, its schema, and typed accessors for
// tasks, messages, threads, projects, sessions, stats and config. One connection, so the PRAGMAs apply
// everywhere, and s.mu is the serialisation point. The schema is created whole from its DDL
// (migrations.go). A database written by an older release is completed in place (schema_upgrade.go), and the
// data work that shape test cannot see is recorded in the schema marker (schema_meta.go).
package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mike/backend/types"

	"mike/pkg/logging"

	_ "modernc.org/sqlite"
)

// Store provides thread-safe access to the SQLite database.
type Store struct {
	db *sql.DB
	// mu is the serialisation point AGENTS.md names: the pool is one connection, so this is what makes
	// "no other caller can interleave" true, and it must be held for a whole multi-statement section, not
	// per statement. It is not a substitute for tx — see tx for what a transaction adds on top.
	mu sync.RWMutex
	// configGen counts config-table writes, so a consumer that caches a parsed config can tell
	// "nothing changed" from "something changed". Bumped under mu.
	configGen atomic.Uint64
}

// NewStore opens the database and creates the schema when it is missing.
func NewStore(dbPath string) (*Store, error) {
	// The database holds session credentials and encrypted provider secrets, so
	// neither the directory nor the file may be world-readable. MkdirAll applies the
	// mode only to directories it creates and sql.Open would create the file under
	// the umask (0644), so both modes are set explicitly — also for pre-existing
	// 0755 ones.
	dbDir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	if err := os.Chmod(dbDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod data dir: %w", err)
	}
	// The file is created before the path reaches the driver.
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create db file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close db file: %w", err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		return nil, fmt.Errorf("chmod db file: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// One connection, so PRAGMA settings (foreign_keys, journal_mode) apply to all operations.
	// s.mu already serializes access, so pooling adds nothing.
	db.SetMaxOpenConns(1)
	// WAL mode lets a reader keep going while a writer holds the lock.
	if err := pragma(db, "PRAGMA journal_mode = WAL", "set journal mode"); err != nil {
		return nil, err
	}
	// The WAL sidecars (-wal/-shm) are written by the driver under the umask and can
	// hold the same rows as the main file until checkpointed.
	restrictSidecarModes(dbPath)
	// The busy timeout waits out a lock another process holds, as parallel test runs cause.
	if err := pragma(db, "PRAGMA busy_timeout = 10000", "set busy timeout"); err != nil {
		return nil, err
	}
	// Foreign keys are off by default in SQLite.
	if err := pragma(db, "PRAGMA foreign_keys = ON", "enable foreign keys"); err != nil {
		return nil, err
	}

	if err := ensureIncrementalAutovacuum(db); err != nil {
		logging.For(logging.Store).Warnf("database is not in incremental autovacuum: %v", err)
	}
	s := &Store{db: db}
	var added []string
	for _, init := range []struct {
		label string
		run   func() ([]string, error)
	}{
		{"init schema", s.initSchema},
		{"init schema meta", s.initSchemaMeta},
		{"init sessions", s.initSessions},
		{"init api tokens", s.initAPITokens},
		{"init passkeys", s.initPasskeys},
	} {
		changes, err := init.run()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", init.label, err)
		}
		added = append(added, changes...)
	}
	// A boot that added columns logs them, and that line is the whole announcement.
	if len(added) > 0 {
		logging.For(logging.Store).Infof("upgraded an older database in place, added: %s", strings.Join(added, " "))
	}
	// A file from a newer build is judged before any step runs.
	if err := s.checkSchemaStepsAhead(schemaSteps); err != nil {
		return nil, err
	}
	if err := s.warnIfPredatesTheBaseline(); err != nil {
		return nil, err
	}
	// The shape pass has run, so a step may name a column this release added.
	if err := s.runSchemaSteps(schemaSteps); err != nil {
		return nil, err
	}
	if err := s.stampSchemaMarker(); err != nil {
		return nil, err
	}
	if err := s.initConfigDefaults(); err != nil {
		return nil, fmt.Errorf("init config defaults: %w", err)
	}
	// Schema creation above is the first write — the WAL sidecar exists by now.
	restrictSidecarModes(dbPath)
	return s, nil
}

// pragma runs one of the startup PRAGMAs, naming in the error which setting was refused.
func pragma(db *sql.DB, stmt, setting string) error {
	if _, err := db.Exec(stmt); err != nil {
		return fmt.Errorf("%s: %w", setting, err)
	}
	return nil
}

// restrictSidecarModes tightens the WAL sidecar files (-wal/-shm) to 0600.
// Best-effort: they may not exist yet, and a file this process does not own is no
// reason to refuse to start.
func restrictSidecarModes(dbPath string) {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(dbPath+suffix, 0o600); err != nil && !os.IsNotExist(err) {
			logging.For(logging.Store).Warnf("could not restrict permissions of %s: %v", dbPath+suffix, err)
		}
	}
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// RawSQL exposes the three database primitives and nothing else, for packages that own their own
// tables — today only backend/extensions — which keeps raw SQL to one grep-able caller.
type RawSQL interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// RawSQL returns the store as raw SQL access. It stays behind the store's lock:
// several accessors hold that lock across statements in place of a transaction, and handing
// out *sql.DB directly would let raw callers interleave with them.
func (s *Store) RawSQL() RawSQL { return s }

// DBStats returns the handle's counters as a value, so a caller cannot reach the handle.
// WaitCount/WaitDuration say whether callers had to queue for the single connection - the
// only wait here that a context could cut short.
func (s *Store) DBStats() sql.DBStats {
	return s.db.Stats()
}

// Exec runs a raw SQL statement. Outside the store it is reachable only through RawSQL.
func (s *Store) Exec(query string, args ...any) (sql.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Exec(query, args...)
}

// Query runs a raw SQL query that returns rows. See Exec.
func (s *Store) Query(query string, args ...any) (*sql.Rows, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.db.Query(query, args...)
}

// QueryRow runs a raw SQL query that returns a single row. See Exec.
func (s *Store) QueryRow(query string, args ...any) *sql.Row {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.db.QueryRow(query, args...)
}

// initSchema runs the DDL, which creates what is missing and adds columns to tables that predate this
// release.
func (s *Store) initSchema() ([]string, error) {
	return s.applyDDL(baseSchemaSQL)
}

// initConfigDefaults seeds the keys a first boot has no row for. Each default is one statement, so the
// helper's lock covers each write and no section of its own is needed.
func (s *Store) initConfigDefaults() error {
	defaults := map[string]string{
		"providers":        "",
		"worker_provider":  "",
		"worker_model":     "",
		"utility_provider": "",
		"utility_model":    "",
	}

	for k, v := range defaults {
		if err := s.insertConfigIfAbsent(k, v); err != nil {
			return fmt.Errorf("init config %s: %w", k, err)
		}
	}
	return nil
}

// scanner is the common interface for sql.Row and sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// B2I converts a bool to an integer (0 or 1) for storage.
func B2I(b bool) int {
	if b {
		return 1
	}
	return 0
}

// I2B converts an integer (0 or 1) from storage to a bool.
func I2B(i int) bool {
	return i != 0
}

// ptrStr returns a pointer to a string, or nil when the string is empty.
func ptrStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ptrTime formats a time pointer as an RFC3339 UTC string, or nil when it is zero. UTC because the
// stored text is compared as text: task_threads.checkpoint_message_time is matched against a message's
// created_at rendered by the caller, and that one is UTC too (see messageTimeLayout).
func ptrTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// ptrMessageTime is ptrTime() at message precision. Use it for an instant that a range over
// task_messages.created_at takes as its floor: both sides of that comparison must carry the same
// precision. A floor stored at whole seconds drops the rows that share its second. A nil or zero instant
// stores NULL.
func ptrMessageTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := formatMessageTime(*t)
	return &s
}

// scanTime scans a TEXT column (RFC3339) into a time.Time.
func scanTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Time{}
		}
	}
	return t
}

// scanTask scans a row into a Task, handling bool/time conversions.
func scanTask(s scanner, t *types.Task) error {
	var autoCommit, autoMerge, subtasksAutoMerge, titleGenerating, titleLLM, summarizing, hasMergeConflict, autostarted, memSupPaused int
	var memAlertAcked int
	var ackPeakMB, ackOOMKills, ackLimitMB int64
	var createdAt, updatedAt, movedAt string
	var parentTaskID, currentThreadID, reasoningEffort, baseRef, baseCommit, branchTip, committedAt, assignedPortsJSON sql.NullString
	err := s.Scan(&t.ID, &t.ProjectID, &t.Title, &t.Prompt, &t.Status,
		&t.SessionID, &t.Branch, &baseRef, &baseCommit, &branchTip, &committedAt, &t.Output, &t.ExecutionState, &hasMergeConflict,
		&t.LlamaServerURL, &t.ModelName, &reasoningEffort, &t.MaxConsecutiveFailedTurns,
		&autoCommit, &autoMerge, &subtasksAutoMerge, &t.OperatingMode, &parentTaskID, &autostarted, &titleGenerating, &titleLLM, &summarizing, &currentThreadID, &createdAt, &updatedAt, &movedAt, &assignedPortsJSON, &t.SessionCost, &t.SandboxMemoryPeakMB, &t.SandboxOOMKills, &memSupPaused,
		&memAlertAcked, &ackPeakMB, &ackOOMKills, &ackLimitMB)
	if err != nil {
		return err
	}
	t.MemoryAlertAck = memoryAlertAck(memAlertAcked, ackPeakMB, ackOOMKills, ackLimitMB)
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

// scanJSONColumn reads a column holding one JSON value into dest. A value that does not decode leaves
// dest as the row left it: the reader writes what it reached before it fails, and a half-read column
// must not become members no one wrote.
func scanJSONColumn[T any](raw sql.NullString, dest *T) {
	if !raw.Valid || raw.String == "" {
		return
	}
	var v T
	if err := json.Unmarshal([]byte(raw.String), &v); err == nil {
		*dest = v
	}
}

// scanTaskThread scans a row into a TaskThread.
func scanTaskThread(s scanner, th *types.TaskThread) error {
	var parentThreadID, gitBranch, checkpointMsgID, checkpointMsgTime, checkpointCommitHash, worktreeStashHash sql.NullString
	var createdAt string
	err := s.Scan(&th.ID, &th.TaskID, &parentThreadID, &th.Name, &th.IsActive, &gitBranch, &checkpointMsgID, &checkpointMsgTime, &checkpointCommitHash, &worktreeStashHash, &createdAt)
	if err != nil {
		return err
	}
	th.ParentThreadID = parentThreadID.String
	th.GitBranch = gitBranch.String
	th.CheckpointMessageID = checkpointMsgID.String
	if checkpointMsgTime.Valid {
		t := scanTime(checkpointMsgTime.String)
		th.CheckpointMessageTime = &t
	}
	th.CheckpointCommitHash = checkpointCommitHash.String
	th.WorktreeStashHash = worktreeStashHash.String
	th.CreatedAt = scanTime(createdAt)
	return nil
}

// tx runs a multi-statement write as one transaction: every statement lands, or none does. The pool
// is one connection and s.mu is held across the section, so this buys failure atomicity, not
// isolation - a reader outside the section never sees a half-applied write, and never sees an
// intermediate state either.
//
// tx takes no context; txContext is the only section that does. docs/storage.md → One transaction per
// section that must land entirely says why.
func (s *Store) tx(fn func(tx *sql.Tx) error) error {
	return s.txContext(context.Background(), fn)
}

// txContext is tx with a deadline from ctx. If the deadline passes, the whole section is rolled back and
// nothing is written.
func (s *Store) txContext(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		// The rollback must not replace the failure that caused it: an operator reading
		// "rollback: ..." wants to know what broke, not that the cleanup also failed.
		if rbErr := tx.Rollback(); rbErr != nil {
			logging.For(logging.Store).Errorf("rollback after %v failed: %v", err, rbErr)
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// deleteRows runs one DELETE under s.mu and reports how many rows went. A single statement needs no tx,
// so only the mutex is taken.
func (s *Store) deleteRows(ctx context.Context, query, op string, arg string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, query, arg)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// execer is satisfied by both *sql.DB and *sql.Tx for the three entry points this package uses. A
// multi-statement section hands it to its helpers, so the same query text runs either on the transaction
// or — outside one — on the pool, instead of the two copies that drift apart.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

var (
	_ execer = (*sql.DB)(nil)
	_ execer = (*sql.Tx)(nil)
)

// newID mints an identifier no row holds yet. IDs come from a small word list, so a collision is
// possible; `taken` says whether the candidate is already someone's primary key.
func newID(mint func() string, taken func(string) bool) string {
	for {
		if id := mint(); !taken(id) {
			return id
		}
	}
}
