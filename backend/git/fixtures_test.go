package git

// The one bootstrap a git test stages its repository from. A test that needs a checkout calls
// newGitFixture; a test that needs only to run a git command calls runGit. Nothing else writes the
// init/config/add/commit sequence, and nothing else opens the throwaway database.
//
// git runs here comes from the package's own Command, so a fixture carries the execution fence and the
// environment allowlist like any production call. The unfenced spawns in env_test.go are the control
// cases that prove the fence is what stops a repository's own code, and stay unfenced on purpose.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/config"
	"mike/backend/store"
	"mike/backend/types"
)

// fixtureSpec names what one repository fixture varies between tests. The zero value is the shape
// nearly every test measures against: a checkout holding one committed README, its task worktrees in a
// directory beside it, one project and one task in the database.
type fixtureSpec struct {
	// worktreesDir is where the manager puts task worktrees. Empty means <tmp>/worktrees; a directory
	// inside the checkout is the other shape tests need, because it is the one the exclude patterns and
	// the project's own status have to reach.
	worktreesDir string
	// worktreesInsideRepo puts the worktrees directory under the checkout root, which is the layout whose
	// status line the exclusion has to catch. It answers before worktreesDir.
	worktreesInsideRepo bool
	// readme is the content of the committed README.md.
	readme string
	// projectID and taskID name the two rows. An empty taskID creates no task row.
	projectID string
	taskID    string
	// taskBranch is the task row's branch column; empty means "task/" + taskID.
	taskBranch string
}

// gitFixture is one project checkout, the database holding its rows, and the manager over both.
type gitFixture struct {
	t            *testing.T
	RepoDir      string
	WorktreesDir string
	ProjectID    string
	TaskID       string
	Store        *store.Store
	Config       *config.ConfigStore
	Manager      *WorktreeManager
}

// newGitFixture is the bootstrap: a repository with one commit, the workspace its task worktrees live
// under, the database holding the project and task rows, and the manager reading both. Every step
// fails the test with the error it met, so a fixture that could not be staged cannot be read as an
// empty repository.
func newGitFixture(t *testing.T, spec fixtureSpec) *gitFixture {
	t.Helper()

	tmpDir := t.TempDir()
	repoDir := filepath.Join(tmpDir, "repo")
	worktreesDir := spec.worktreesDir
	if spec.worktreesInsideRepo {
		worktreesDir = filepath.Join(repoDir, ".worktrees")
	} else if worktreesDir == "" {
		worktreesDir = filepath.Join(tmpDir, "worktrees")
	}
	readme := spec.readme
	if readme == "" {
		readme = "# Test\n"
	}
	projectID := spec.projectID
	if projectID == "" {
		projectID = "test-project"
	}

	f := &gitFixture{t: t, RepoDir: repoDir, WorktreesDir: worktreesDir, ProjectID: projectID, TaskID: spec.taskID}

	f.must(os.MkdirAll(repoDir, 0o755), "create the checkout")
	f.must(os.MkdirAll(worktreesDir, 0o755), "create the worktrees dir")
	initGitRepo(t, repoDir)
	writeFile(t, repoDir, "README.md", readme)
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "Initial")

	dbPath := filepath.Join(tmpDir, "test.db")
	s, err := store.NewStore(dbPath)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	cfgStore := config.NewConfigStore(s, dbPath, "test", nil, config.Restrictions{})
	cfgStore.SetWorkspaceDirOverride(worktreesDir)
	cfg, err := cfgStore.Config()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	f.must(cfgStore.UpdateConfig(cfg), "store the config")

	f.must(s.CreateProject(&types.Project{ID: projectID, Name: "test", Path: repoDir}), "create the project")
	if spec.taskID != "" {
		branch := spec.taskBranch
		if branch == "" {
			branch = "task/" + spec.taskID
		}
		f.must(s.CreateTask(&types.Task{
			ID:        spec.taskID,
			ProjectID: projectID,
			Title:     "Test task",
			Prompt:    "Test prompt",
			Status:    types.StatusInProgress,
			Branch:    branch,
		}), "create the task")
	}

	f.Store = s
	f.Config = cfgStore
	f.Manager = NewWorktreeManager(s, cfgStore)
	return f
}

// must stops the test naming the step that failed, which is what a dropped os.MkdirAll error is
// missing when the failure surfaces later as an empty repository.
func (f *gitFixture) must(err error, step string) {
	f.t.Helper()
	if err != nil {
		f.t.Fatalf("stage the fixture: %s: %v", step, err)
	}
}

// setupTestRepo creates a temporary git repo, store, config, project, and task.
func setupTestRepo(t *testing.T) (string, string, *store.Store, *config.ConfigStore, *WorktreeManager) {
	t.Helper()
	f := newGitFixture(t, fixtureSpec{taskID: "test-task"})
	return f.RepoDir, f.TaskID, f.Store, f.Config, f.Manager
}

// setupStashTest creates a repo with an initial commit and a worktree manager.
func setupStashTest(t *testing.T) (string, string, string, *store.Store, *config.ConfigStore, *WorktreeManager) {
	t.Helper()
	f := newGitFixture(t, fixtureSpec{taskID: "test-task-id"})
	return f.RepoDir, f.ProjectID, f.TaskID, f.Store, f.Config, f.Manager
}

// newBareDiffTestRepo creates a temp git repo with an initial commit and returns the repo dir, the
// worktree manager, and a helper to read HEAD.
func newBareDiffTestRepo(t *testing.T) (string, *WorktreeManager, func() string) {
	t.Helper()
	f := newGitFixture(t, fixtureSpec{readme: "# Test\nOld line\n"})
	return f.RepoDir, f.Manager, func() string { return revParse(t, f.RepoDir, "HEAD") }
}

// initGitRepo makes dir a repository that can commit without reading this machine's configuration.
// The identity is written into the repository rather than passed per command, because a test that
// plants a hostile `.git/config` must not have its own identity come from outside it.
func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "Test")
}

// newGitRepo is a checkout of its own holding one committed README.md, for a test that measures git's
// answer rather than the manager's.
func newGitRepo(t *testing.T) string {
	t.Helper()
	repoDir := newEmptyGitRepo(t)
	writeFile(t, repoDir, "README.md", "# Test\n")
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "Initial")
	return repoDir
}

// newEmptyGitRepo is a checkout with no commit — the state an unborn HEAD and an empty `git status`
// are measured against.
func newEmptyGitRepo(t *testing.T) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("create the checkout: %v", err)
	}
	initGitRepo(t, repoDir)
	return repoDir
}

// runGit runs one git command in dir through the package's own constructor and answers what it printed.
// It is the only way a test starts git, so the fence and the environment allowlist a task's git calls
// carry are the ones the fixture carries.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := Command(dir, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// stubGit replaces the test git executable; tests using it must not call t.Parallel.
func stubGit(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write git stub: %v", err)
	}
	previous := gitBinary
	gitBinary = path
	t.Cleanup(func() { gitBinary = previous })
}

// writeFile puts content at name under dir, making no directory of its own.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// revParse answers the object a ref names, from stdout alone so a warning cannot be read as a hash.
func revParse(t *testing.T, dir, ref string) string {
	t.Helper()
	out, err := Command(dir, "rev-parse", ref).Output()
	if err != nil {
		t.Fatalf("git rev-parse %s: %v", ref, err)
	}
	return strings.TrimSpace(string(out))
}
