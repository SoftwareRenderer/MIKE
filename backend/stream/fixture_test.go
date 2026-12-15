package stream

// The fixture every watcher test starts from: one initialized repository with one commit, one database, a
// config store pointed at an empty worktrees directory, and one registered project.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/config"
	"mike/backend/store"
	"mike/backend/testutil/testgit"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
)

// writeTestFile puts bytes where a test needs them and answers the failure. A write that failed leaves the
// tree the test believes it owns, and every assertion after it reads a file nobody wrote.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// mkdirTestTree creates the directory a test plants files in.
func mkdirTestTree(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
}

// watcherFixture is one project on one committed repository, with nowhere to put worktrees until the
// test asks for one.
type watcherFixture struct {
	RepoDir      string
	WorktreesDir string
	Store        *store.Store
	Config       *config.ConfigStore
	// MainBranch is the branch the root commit landed on, which the machine's init.defaultBranch
	// decides; a task that names a base ref needs it rather than a guessed "main".
	MainBranch string
}

// newWatcherFixture builds that project under a temporary directory of its own. The id and name are
// the caller's because several tests read the project back by id and one asserts on the name.
func newWatcherFixture(t *testing.T, projectID, projectName string) *watcherFixture {
	t.Helper()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo")
	worktreesDir := filepath.Join(tmpDir, "worktrees")
	for _, dir := range []string{repoDir, worktreesDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testgit.RepoAtMessage(t, repoDir, "Initial")
	main := strings.TrimSpace(testgit.GitOutput(t, repoDir, "rev-parse", "--abbrev-ref", "HEAD"))

	dbPath := filepath.Join(tmpDir, "test.db")
	s := teststore.StoreIn(t, dbPath)
	cfgStore := teststore.ConfigStore(t, s, dbPath)
	cfgStore.SetWorkspaceDirOverride(worktreesDir)
	// The config row is stored: the worktree manager resolves a project's worktree path through the stored
	// config.
	cfg, err := cfgStore.GetConfig()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if err := cfgStore.UpdateConfig(cfg); err != nil {
		t.Fatalf("update config: %v", err)
	}

	if err := s.CreateProject(&types.Project{ID: projectID, Name: projectName, Path: repoDir}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	return &watcherFixture{
		RepoDir:      repoDir,
		WorktreesDir: worktreesDir,
		Store:        s,
		Config:       cfgStore,
		MainBranch:   main,
	}
}
