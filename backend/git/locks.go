package git

import (
	"context"
	"time"

	"mike/pkg/keylock"
)

// tryLockProjectWorktree waits up to timeout for the project's worktree lock. It returns (nil, false) on
// timeout.
func (wm *WorktreeManager) tryLockProjectWorktree(projectID string, timeout time.Duration) (func(), bool) {
	return wm.worktree.TryLock(projectID, timeout)
}

// LockProjectMerge takes the per-project merge lock: interleaved merges would clobber the index and the
// checkout. It is always taken before the project stash lock, and the wait is unbounded.
func (wm *WorktreeManager) LockProjectMerge(projectID string) func() {
	return wm.merge.Lock(projectID)
}

// LockProjectStash takes the per-project stash lock. The stash stack is one per repository, so pushes and
// restores must not interleave. The wait is unbounded.
func (wm *WorktreeManager) LockProjectStash(projectID string) func() {
	return wm.stash.Lock(projectID)
}

// LockProjectStashWatched is LockProjectStash() with the wait reported for user-facing operations and ended by
// the caller's context; see keylock.Table.LockWatchedCtx().
func (wm *WorktreeManager) LockProjectStashWatched(ctx context.Context, projectID string, every time.Duration, notice keylock.WaitNotice) (func(), bool) {
	return wm.stash.LockWatchedCtx(ctx, projectID, every, notice)
}
