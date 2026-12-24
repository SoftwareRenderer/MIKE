package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

// testStore opens a Store on a database in t.TempDir, and closes it when the test ends.
func testStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	s, err := NewStore(dbPath)
	if err != nil {
		t.Fatalf("create test store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// seedProject creates the one project a test's rows hang off, on a store the caller already holds. The
// path is a placeholder: a test that reads a project's path back creates the project itself.
func seedProject(t *testing.T, s *Store, projectID string) {
	t.Helper()
	if err := s.CreateProject(newProject(projectID, "test", "/tmp/test")); err != nil {
		t.Fatalf("create project: %v", err)
	}
}

// seedTask creates that project and the one task inside it — the two rows every task, thread, message
// and stats read is keyed by.
func seedTask(t *testing.T, s *Store, projectID, taskID string) {
	t.Helper()
	seedProject(t, s, projectID)
	if err := s.CreateTask(newTask(taskID, projectID)); err != nil {
		t.Fatalf("create task: %v", err)
	}
}

// testStoreWithProject opens a store holding one project, so a test's first statement is the row it is
// really about.
func testStoreWithProject(t *testing.T, projectID string) *Store {
	t.Helper()
	s := testStore(t)
	seedProject(t, s, projectID)
	return s
}

// testStoreWithTask opens a store holding one project and one task in it.
func testStoreWithTask(t *testing.T, projectID, taskID string) *Store {
	t.Helper()
	s := testStore(t)
	seedTask(t, s, projectID, taskID)
	return s
}

// newTask returns a Task with default values.
func newTask(id, projectID string) *types.Task {
	now := time.Now().UTC()
	return &types.Task{
		ID:             id,
		ProjectID:      projectID,
		Title:          id,
		Prompt:         "test prompt",
		Status:         types.StatusBacklog,
		ExecutionState: types.ExecStateIdle,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}

// newProject returns a Project with default values.
func newProject(id, name, path string) *types.Project {
	now := time.Now().UTC()
	return &types.Project{
		ID:        id,
		Name:      name,
		Path:      path,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// newMessage returns a TaskMessage with default values.
func newMessage(id, taskID, role, content string) *types.TaskMessage {
	return &types.TaskMessage{
		ID:        id,
		TaskID:    taskID,
		Role:      role,
		Content:   content,
		CreatedAt: time.Now().UTC(),
	}
}

// newThread returns a TaskThread with default values.
func newThread(id, taskID, name string) *types.TaskThread {
	return &types.TaskThread{
		ID:        id,
		TaskID:    taskID,
		Name:      name,
		IsActive:  false,
		CreatedAt: time.Now().UTC(),
	}
}

// TestNewStoreFilePermissions pins that the database and its directory are not
// readable by anyone but the owner — the file holds session token hashes and
// encrypted provider secrets.
func TestNewStoreFilePermissions(t *testing.T) {
	t.Run("creates a private database", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "private", "kanban.db")
		s, err := NewStore(dbPath)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		s.Close()

		dirMode, err := os.Stat(filepath.Dir(dbPath))
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if perm := dirMode.Mode().Perm(); perm != 0o700 {
			t.Errorf("data dir mode = %o; want 700", perm)
		}
		fileMode, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("stat db: %v", err)
		}
		if perm := fileMode.Mode().Perm(); perm != 0o600 {
			t.Errorf("db file mode = %o; want 600", perm)
		}
	})

	t.Run("tightens a pre-existing world-readable database", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "kanban.db")
		if err := os.WriteFile(dbPath, []byte{}, 0o644); err != nil {
			t.Fatalf("seed db: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}

		s, err := NewStore(dbPath)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		// WAL sidecars hold the same rows as the main file until checkpointed.
		restrictSidecarModes(dbPath)
		s.Close()

		if perm := mustPerm(t, dir); perm != 0o700 {
			t.Errorf("data dir mode = %o; want 700", perm)
		}
		if perm := mustPerm(t, dbPath); perm != 0o600 {
			t.Errorf("db file mode = %o; want 600", perm)
		}
		if _, err := os.Stat(dbPath + "-wal"); err == nil {
			if perm := mustPerm(t, dbPath+"-wal"); perm != 0o600 {
				t.Errorf("wal sidecar mode = %o; want 600", perm)
			}
		}
	})
}

func mustPerm(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

func TestQueryHoldsTheStoreLockThroughScan(t *testing.T) {
	s := testStore(t)
	var key string
	if err := s.Query(`SELECT key FROM config ORDER BY key LIMIT 1`, func(rows *sql.Rows) error {
		if !rows.Next() {
			return sql.ErrNoRows
		}
		if err := rows.Scan(&key); err != nil {
			return err
		}
		if s.mu.TryLock() {
			s.mu.Unlock()
			t.Error("Query released the store lock before the row scan finished")
		}
		return nil
	}); err != nil {
		t.Fatalf("query: %v", err)
	}
	if key == "" {
		t.Fatal("query returned no config key")
	}
	if !s.mu.TryLock() {
		t.Error("Query did not release the store lock")
	} else {
		s.mu.Unlock()
	}

	// An early callback return must still release the only pooled connection.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `UPDATE config SET value = value WHERE key = ?`, key); err != nil {
		t.Fatalf("statement after an early row callback: %v", err)
	}
}

func TestQueryRowHoldsTheStoreLockThroughScan(t *testing.T) {
	s := testStore(t)
	var value string
	if err := s.QueryRow(`SELECT value FROM config WHERE key = 'providers'`, func(row *sql.Row) error {
		if err := row.Scan(&value); err != nil {
			return err
		}
		if s.mu.TryLock() {
			s.mu.Unlock()
			t.Error("QueryRow released the store lock before the row scan finished")
		}
		return nil
	}); err != nil {
		t.Fatalf("query row: %v", err)
	}
	if !s.mu.TryLock() {
		t.Error("QueryRow did not release the store lock")
	} else {
		s.mu.Unlock()
	}
}

func TestQueryClosesRowsWhenScanStopsEarly(t *testing.T) {
	s := testStore(t)
	want := errors.New("stop scanning")
	if err := s.Query(`SELECT key FROM config`, func(rows *sql.Rows) error {
		return want
	}); !errors.Is(err, want) {
		t.Fatalf("query error = %v, want the callback error", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `UPDATE config SET value = value WHERE key = 'providers'`); err != nil {
		t.Fatalf("statement after an early callback error: %v", err)
	}
}

func TestInitStoreFailureClosesDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "init.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE VIEW projects AS SELECT 1 AS id`); err != nil {
		t.Fatalf("create conflicting view: %v", err)
	}
	if db.Stats().OpenConnections == 0 {
		t.Fatal("the fault-injection setup did not open a connection")
	}

	s, err := initStore(db, dbPath)
	if err == nil {
		if s != nil {
			_ = s.Close()
		}
		t.Fatal("initStore succeeded with a view where the schema needs a table")
	}
	if !strings.Contains(err.Error(), "init schema") {
		t.Fatalf("initStore error = %v, want the schema initialization failure", err)
	}
	if got := db.Stats().OpenConnections; got != 0 {
		t.Errorf("open connections after initialization failure = %d, want 0", got)
	}
}
