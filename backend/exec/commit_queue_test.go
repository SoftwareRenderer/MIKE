package exec

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommitQueue_ConcurrentSameProjectBlocks(t *testing.T) {
	t.Parallel()
	cq := NewCommitQueue()

	var order atomic.Int64
	var wg sync.WaitGroup

	release1 := cq.Acquire("proj-1")

	wg.Go(func() {
		release2 := cq.Acquire("proj-1")
		order.Add(1)
		release2()
	})

	// The second goroutine needs time to reach the lock.
	time.Sleep(50 * time.Millisecond)

	if order.Load() != 0 {
		t.Fatal("second acquire should have been blocked")
	}

	release1()
	wg.Wait()

	if order.Load() != 1 {
		t.Fatal("second acquire should have proceeded after first release")
	}
}

func TestCommitQueue_ConcurrentDifferentProjectsParallel(t *testing.T) {
	t.Parallel()
	cq := NewCommitQueue()

	var order atomic.Int64
	var wg sync.WaitGroup

	release1 := cq.Acquire("proj-1")

	wg.Go(func() {
		release2 := cq.Acquire("proj-2")
		order.Add(1)
		release2()
	})

	// proj-2 proceeds at once.
	time.Sleep(50 * time.Millisecond)
	if order.Load() != 1 {
		t.Fatal("proj-2 acquire should have proceeded in parallel")
	}

	release1()
	wg.Wait()
}

// taskLockIsHeld asks the question the old test-only mutex accessor answered — is this task's lock held
// — without handing a lock to the test. The bounded form is used so the probe cannot itself block the
// suite if the behaviour it is checking has regressed.
func taskLockIsHeld(te *TaskExecutor, taskID string) bool {
	release, got := te.worktreeMu.TryLock(taskID, 10*time.Millisecond)
	if !got {
		return true
	}
	release()
	return false
}

// TestLockWorktreeIsPerTask is the table's reason for existing: one task's worktree work must not stop
// another's, two calls for the same task land on the same lock, and a second waiter queues behind the
// first the way production reaches it.
func TestLockWorktreeIsPerTask(t *testing.T) {
	t.Parallel()

	t.Run("the table is keyed on the task", func(t *testing.T) {
		te := newBareTestExecutor(t)

		release := te.LockWorktree("task-1")
		if !taskLockIsHeld(te, "task-1") {
			release()
			t.Fatal("LockWorktree returned without holding the task's lock")
		}
		if taskLockIsHeld(te, "task-2") {
			release()
			t.Fatal("a second task's lock is the first task's — the table is keyed on something else")
		}
		release()
		if taskLockIsHeld(te, "task-1") {
			t.Fatal("the release function did not release")
		}
	})

	t.Run("a waiter queues while another task runs", func(t *testing.T) {
		te := newBareTestExecutor(t)

		var observed int
		var mu sync.Mutex
		done := make(chan struct{})

		// G1 holds the task-1 lock.
		go func() {
			release := te.LockWorktree("task-1")
			mu.Lock()
			observed++
			mu.Unlock()
			<-done
			release()
		}()

		time.Sleep(50 * time.Millisecond)

		// G2 waits for the task-1 lock.
		gotSecond := make(chan struct{})
		go func() {
			release := te.LockWorktree("task-1")
			mu.Lock()
			observed++
			mu.Unlock()
			release()
			close(gotSecond)
		}()

		// G3 takes a different task's lock and is not held up.
		gotThird := make(chan struct{})
		go func() {
			release := te.LockWorktree("task-2")
			mu.Lock()
			observed++
			mu.Unlock()
			release()
			close(gotThird)
		}()

		// G3 reaches its own lock while G2 still waits for task-1's.
		select {
		case <-gotThird:
		case <-time.After(1 * time.Second):
			t.Fatal("goroutine 3 should not have blocked")
		}

		// G2 still waits.
		select {
		case <-gotSecond:
			t.Fatal("goroutine 2 should still be blocked")
		default:
		}

		close(done)

		// G2 proceeds.
		select {
		case <-gotSecond:
		case <-time.After(1 * time.Second):
			t.Fatal("goroutine 2 should have unblocked")
		}

		mu.Lock()
		finalObserved := observed
		mu.Unlock()
		if finalObserved != 3 {
			t.Fatalf("expected 3 observations, got %d", finalObserved)
		}
	})
}
