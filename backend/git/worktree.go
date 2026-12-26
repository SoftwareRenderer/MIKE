// Package git is the version-control layer: one worktree and branch per task, plus the status,
// diff, stash, merge and checkpoint operations the UI needs. Client refs are validated and then
// fenced with --end-of-options, and clones are restricted to allowed transports (clone.go).
package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"mike/backend/config"
	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/keylock"
	"mike/pkg/logging"
)

// EmptyTreeHash is git's SHA-1 of "tree 0\0" — the empty tree object.
const EmptyTreeHash = "4b825dc642cb6eb9a060e54bf899d69f826635b6"

// hexRe matches a string of exactly 40 hex characters (a git SHA-1).
var hexRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// WorktreeManager owns the per-task worktree, its branch, and the three per-project locks that keep
// git's shared state — the worktree registrations, the one stash stack and the main checkout — in one
// order.
type WorktreeManager struct {
	store       *store.Store
	configStore *config.ConfigStore

	// Three lock domains, all keyed by project, each a distinct named type over its own table. A task ID
	// and a project ID come from the same alphabet, so one shared table would let two domains fuse
	// silently; a type per domain makes that mistake fail to compile.
	worktree worktreeLocks // worktree creation
	stash    stashLocks    // the one stash stack, shared by every worktree and by the user's own entries
	merge    mergeLocks    // the main checkout, which has a single HEAD and index

	// taskSpaceWarn keeps the reason MeasureProjectTaskSpace could not price one project's worktrees to
	// one line: the measurement runs again on every refresh.
	taskSpaceWarn sync.Once
}

// Embedded by value, not by pointer: a domain is then usable at its zero value, and `go vet` copylocks
// refuses a copy of the owning struct instead of letting two callers hold two guards over one map.
type (
	worktreeLocks struct{ keylock.Table }
	stashLocks    struct{ keylock.Table }
	mergeLocks    struct{ keylock.Table }
)

// worktreeLockTimeout is how long a caller waits for a project's worktree lock. Creating a worktree
// runs a handful of git commands and waits on nothing else, so it is the one bounded git wait and a
// longer wait means something is wedged.
const worktreeLockTimeout = 30 * time.Second

// gitSlowWait is when a lock wait is worth a log line. The stash and merge sections can legitimately
// wait on a task's worktree lock — `exec/merge.go:654` takes mergeMu and then waits for the task's own
// tool lock at `:672`, which one tool call holds for up to 300 s — so a seconds-scale bound there would
// fail the merges and checkpoints it is meant to protect. The wait is reported instead of bounded.
const gitSlowWait = 2 * time.Second

// slowWaitReporter names the domain in the slow-wait line: a project can be contended on any of the
// three locks, and which one is the first thing the answer needs to say.
func slowWaitReporter(domain string) keylock.WaitReport {
	return func(projectID string, waited time.Duration) {
		logging.For(logging.Git).With(logging.ProjectID, projectID).Warnf(
			"waited %s for the project's %s lock - another git operation holds it",
			waited.Round(time.Millisecond), domain)
	}
}

func NewWorktreeManager(store *store.Store, configStore *config.ConfigStore) *WorktreeManager {
	wm := &WorktreeManager{store: store, configStore: configStore}
	wm.worktree.Configure(gitSlowWait, slowWaitReporter("worktree"))
	wm.stash.Configure(gitSlowWait, slowWaitReporter("stash"))
	wm.merge.Configure(gitSlowWait, slowWaitReporter("merge"))
	return wm
}

// TaskByID reads a task by its ID, which is unique across projects.
func (wm *WorktreeManager) TaskByID(taskID string) (*types.Task, error) {
	return wm.store.TaskByID(taskID)
}

// worktreesRoot is the directory every task worktree lives under.
func (wm *WorktreeManager) worktreesRoot() string {
	return wm.configStore.WorkspaceDir()
}

// projectWorktreesDir is the directory holding one project's task worktrees: <root>/<projectID>.
func (wm *WorktreeManager) projectWorktreesDir(projectID string) string {
	return filepath.Join(wm.worktreesRoot(), projectID)
}

// taskWorktreePath is one task's worktree directory: <worktreesDir>/<projectID>/<taskID>. Every caller
// that names a task's directory goes through here, so creation, removal and the lookup on a task row
// cannot drift apart while the layout is derived in one chain.
func (wm *WorktreeManager) taskWorktreePath(projectID, taskID string) string {
	return filepath.Join(wm.projectWorktreesDir(projectID), taskID)
}

// RemoveProjectWorktrees removes a project's worktree directory. Each task's own removal takes only its
// own directory, so this is what takes the parent and anything a failed removal left in it.
func (wm *WorktreeManager) RemoveProjectWorktrees(projectID string) error {
	return os.RemoveAll(wm.projectWorktreesDir(projectID))
}

// WorktreePath returns the path of a task's worktree: <worktreesDir>/<projectID>/<taskID>.
func (wm *WorktreeManager) WorktreePath(taskID string) (string, error) {
	task, err := wm.store.TaskByID(taskID)
	if err != nil {
		return "", err
	}
	return wm.taskWorktreePath(task.ProjectID, taskID), nil
}

// WorktreeHolder returns the path git registered for the worktree that has branch checked out, or ""
// when no registration names it. The answer is git's whether or not the directory is still on disk, and
// the two states ask for different things: a missing directory is what `worktree prune` clears.
func WorktreeHolder(repoPath, branch string) string {
	out, err := Run(repoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return ""
	}
	var path, ref string
	for _, line := range strings.Split(out, "\n") {
		switch line = strings.TrimSpace(line); {
		case strings.HasPrefix(line, "worktree "):
			path, ref = strings.TrimPrefix(line, "worktree "), ""
		case ref == "" && strings.HasPrefix(line, "branch "):
			ref = strings.TrimPrefix(line, "branch refs/heads/")
			if ref == branch {
				return path
			}
		}
	}
	return ""
}

// CreateWorktree creates the task's worktree and its branch on the name it is given, and returns the worktree
// path, the branch to merge back into, and an error. A caller that will name the task's branch in its row
// afterwards wants CreateTaskWorktree, which answers with the name it made.
func (wm *WorktreeManager) CreateWorktree(projectID, taskID, branchName, sourceBranch string) (string, string, error) {
	path, baseRef, _, err := wm.createWorktree(projectID, taskID, branchName, sourceBranch, dontRename)
	return path, baseRef, err
}

// CreateTaskWorktree makes a task's worktree and its branch from baseName, and reports the worktree path, the
// branch to merge back into, and the branch it actually made — which is not always baseName.
//
// A name is safe to take only when no other task holds it, and git will not say so: the branch is made with
// checkout -B, which resets a branch it finds instead of refusing it. So a name another task's row holds is
// given a random tail here, before the branch is made. The decision and the creation share the project's
// worktree lock, so the second task whose model chose the same words sees the first one's claim.
func (wm *WorktreeManager) CreateTaskWorktree(projectID, taskID, baseName, sourceBranch string) (worktreePath, baseRef, branch string, err error) {
	return wm.createWorktree(projectID, taskID, baseName, sourceBranch, takeFreeName)
}

// namePolicy tells createWorktree whether it chooses the branch name or takes the one it was handed.
type namePolicy bool

const (
	// takeFreeName lets createWorktree choose a name no other task holds.
	takeFreeName namePolicy = true
	// dontRename makes the branch the name it was handed.
	dontRename namePolicy = false
)

// createWorktree makes the worktree and its branch from baseName. A worktree starts from a committed ref: an
// uncommitted edit in the project checkout is not carried into it.
func (wm *WorktreeManager) createWorktree(projectID, taskID, baseName, sourceBranch string, policy namePolicy) (worktreePath, baseRef, branch string, err error) {
	// A 40-hex branch name is ambiguous with a commit SHA, so such a name is never used.
	if baseName == "" || (len(baseName) == 40 && baseName == hexRe.FindString(baseName)) {
		baseName = types.TaskBranchPrefix + taskID
	}

	project, err := wm.store.Project(projectID)
	if err != nil {
		return "", "", "", fmt.Errorf("get project: %w", err)
	}

	projectDir := wm.projectWorktreesDir(projectID)
	worktreePath = wm.taskWorktreePath(projectID, taskID)

	unlockWorktree, locked := wm.tryLockProjectWorktree(projectID, worktreeLockTimeout)
	if !locked {
		return "", "", "", fmt.Errorf("timeout waiting for worktree lock (another task is initializing)")
	}
	defer unlockWorktree()

	if policy == takeFreeName {
		branch, err = wm.freeBranchName(projectID, taskID, baseName)
		if err != nil {
			return "", "", "", err
		}
	} else {
		branch = baseName
	}

	// Keep worktree content out of the project's git state when the worktrees
	// dir lives inside the project directory.
	wm.ensureWorktreesExcluded(project, wm.worktreesRoot())

	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		return "", "", "", fmt.Errorf("create worktrees dir: %w", err)
	}

	originalBranch, _ := wm.gitCurrentBranch(project.Path)

	if _, err := os.Stat(worktreePath); err == nil {
		return worktreePath, originalBranch, branch, nil
	}

	if originalBranch != "" {
		_ = wm.store.UpdateProjectOriginBranch(projectID, originalBranch)
	}

	sourceRef := "HEAD"
	if sourceBranch != "" {
		sourceRef = sourceBranch
	}

	// A registration a failed removal left behind is what `worktree add` refuses on, and it lives in the
	// common git dir.
	if common, err := CommonGitDir(project.Path); err == nil {
		_ = os.RemoveAll(filepath.Join(common, "worktrees", taskID))
	}

	cmd := Command(project.Path, "worktree", "add", "--detach", worktreePath, sourceRef)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", "", newWorktreeCreateError(project.Path, "create the task's worktree", branch, string(out), err)
	}

	// A branch ensureParentBranch already made for a parent whose subtask started first is checked out
	// rather than recreated: -B would move it off the commit that branch holds.
	checkout := []string{"checkout", "-B", branch}
	if wm.branchExistsInRepo(project.Path, branch) {
		checkout = []string{"checkout", branch}
	}
	if out, err := Run(worktreePath, checkout...); err != nil {
		logging.For(logging.Git).With(logging.TaskID, taskID).Debugf("checkout of %s refused (%s); pruning dead registrations and trying once", branch, gitMessage(out, err))
		// `worktree prune` drops only registrations whose directory is missing, so the worktree of a
		// running task is never swept. One retry, then report.
		_ = wm.gitRun(project.Path, "worktree", "prune")
		out, retryErr := Run(worktreePath, checkout...)
		if retryErr != nil {
			logging.For(logging.Git).With(logging.TaskID, taskID).Warnf("checkout of %s refused: %s", branch, gitMessage(out, retryErr))
			wm.gitRun(project.Path, "worktree", "remove", "--force", worktreePath)
			return "", "", "", newWorktreeCreateError(project.Path, "check out the task's branch", branch, out, retryErr)
		}
	}

	// The returned ref is the merge target and diff baseline: the parent's branch for a child task,
	// otherwise the branch the project checkout stood on.
	baseRef = sourceBranch
	if baseRef == "" {
		baseRef = originalBranch
	}

	return worktreePath, baseRef, branch, nil
}

// freeBranchName answers with baseName when no other task of the project holds it, and with baseName plus a
// random tail when one does. A branch that exists with no row behind it is not a collision: that is a
// recovered Main branch, a parent's branch made before its own turn, or a name the person gave the task, and
// each of those is meant to be taken up rather than sidestepped. The caller holds the project's worktree lock,
// so no other creation can claim a name between this reading and the checkout that makes it real.
func (wm *WorktreeManager) freeBranchName(projectID, taskID, baseName string) (string, error) {
	holder, held, err := wm.store.TaskHoldingBranch(projectID, baseName, taskID)
	if err != nil {
		return "", err
	}
	if !held {
		return baseName, nil
	}
	if len(baseName)+1+types.TaskBranchSuffixLen > types.MaxBranchName {
		return "", fmt.Errorf("branch %s belongs to task %s and leaves no room for a tail inside %d characters", baseName, holder, types.MaxBranchName)
	}
	tailored := baseName + "-" + types.RandomTaskBranchSuffix()
	if other, also, err := wm.store.TaskHoldingBranch(projectID, tailored, taskID); err != nil {
		return "", err
	} else if also {
		return "", fmt.Errorf("branch %s belongs to task %s, and so does %s", baseName, holder, other)
	}
	logging.For(logging.Git).With(logging.TaskID, taskID).Infof("branch %s belongs to task %s; this task takes %s", baseName, holder, tailored)
	return tailored, nil
}

// RemoveWorktree removes a task's worktree directory, its registration and its branch. The directory is
// named by the arguments, so no row has to survive for this to take it.
//
// The order is directory, prune, branch, and no other order deletes anything: the
// .git/worktrees/ registration, not the directory, is what stops git deleting the branch, and a prune
// run while the directory is on disk prunes nothing.
func (wm *WorktreeManager) RemoveWorktree(projectID, taskID, branchName string) error {
	worktreePath := wm.taskWorktreePath(projectID, taskID)

	// The prune and branch delete run even when the directory could not be removed, so a directory
	// this process cannot delete does not strand the branch.
	var errs []error
	// Each half stands on its own: a directory this process cannot delete does not strand the branch,
	// and a project row that is gone costs only the prune and the branch, not the directory above.
	if err := os.RemoveAll(worktreePath); err != nil {
		errs = append(errs, fmt.Errorf("remove worktree dir: %w", err))
	}
	project, err := wm.store.Project(projectID)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("get project: %w", err))...)
	}
	_ = wm.gitRun(project.Path, "worktree", "prune")
	// A populated submodule registered a worktree of its own under the project's shared store, and that
	// registration outlives this directory the project's own would.
	PruneSubmoduleWorktrees(project.Path)
	if branchName != "" {
		if err := wm.deleteBranch(project.Path, branchName); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// taskWorktree resolves the task's worktree directory and refuses one that is gone, so a task whose
// worktree was deleted never runs git somewhere else.
func (wm *WorktreeManager) taskWorktree(taskID string) (string, error) {
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
		return "", ErrWorktreeNotFound
	}
	return worktreePath, nil
}

// ResetWorktreeTo restores the files a snapshot captured and never moves HEAD: they land as unstaged and
// untracked changes, which is what git status, the diff views and the commit flow read. The snapshot is
// read as a tree, not applied as a patch — a patch cannot carry a binary file, and `reset --hard` would
// move the branch onto the snapshot commit.
func (wm *WorktreeManager) ResetWorktreeTo(taskID, hash string) error {
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(hash) == "" {
		return fmt.Errorf("restore: no snapshot given for task %s", taskID)
	}
	// The snapshot is checked before the current work is thrown away.
	if _, err := Run(worktreePath, "rev-parse", "--verify", hash+"^{tree}"); err != nil {
		return fmt.Errorf("%w: snapshot %.12s is not in this repository: %w", ErrSnapshotMissing, hash, err)
	}

	if out, err := wm.gitRunInGitDir(worktreePath, "checkout", "-f", "HEAD"); err != nil {
		return fmt.Errorf("restore task %s: checkout HEAD: %s: %w", taskID, gitMessage(out, err), err)
	}
	if out, err := wm.gitRunInGitDir(worktreePath, "clean", "-fd"); err != nil {
		return fmt.Errorf("restore task %s: clean worktree: %s: %w", taskID, gitMessage(out, err), err)
	}

	// --reset overwrites local changes, so index and working tree match the snapshot exactly.
	if err := wm.gitRun(worktreePath, "read-tree", "--reset", "-u", hash); err != nil {
		return fmt.Errorf("restore task %s to snapshot %.12s: %w", taskID, hash, err)
	}
	// A `stash push -u` entry keeps its untracked files in a third parent, absent from the tree above.
	if untracked, ok := wm.stashUntrackedCommit(worktreePath, hash); ok {
		if err := wm.gitRun(worktreePath, "checkout", untracked, "--", "."); err != nil {
			return fmt.Errorf("restore untracked files of snapshot %.12s: %w", hash, err)
		}
	}
	// Unstaged again, so the restored files read as the task's own changes rather than a staged commit.
	if err := wm.gitRun(worktreePath, "reset", "-q"); err != nil {
		return fmt.Errorf("unstage restored files for task %s: %w", taskID, err)
	}
	return nil
}
