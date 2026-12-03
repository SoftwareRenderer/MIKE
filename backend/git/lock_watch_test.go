package git

// The stash table carries the same watched-wait contract as the executor's twin: two stashers on
// different tables trade entries through a stack they both think they own.

import (
	"context"
	"testing"
	"time"

	"mike/pkg/keylock"
)

func TestLockProjectStashWatchedQueuesOnTheSameTableAsLockProjectStash(t *testing.T) {
	wm := NewWorktreeManager(nil, nil)
	const projectID = "proj-watched-stash"

	holder := wm.LockProjectStash(projectID)
	got := make(chan struct{})
	go func() {
		release, _ := wm.LockProjectStashWatched(context.Background(), projectID, 5*time.Millisecond,
			func(time.Duration, keylock.WaitOutcome) {})
		close(got)
		release()
	}()

	select {
	case <-got:
		t.Fatal("the watched waiter took the stash lock while the plain holder held it")
	case <-time.After(120 * time.Millisecond):
	}

	holder()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the watched waiter never proceeded after the release")
	}
}
