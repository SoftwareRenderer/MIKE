package exec

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestAcquireRelease_SlotAvailable(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()

	ctx := t.Context()
	entry, err := g.Acquire(ctx, "http://provider-a", 2, 0, nil)
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if entry != nil {
		t.Fatalf("immediate grant should return a nil queue entry, got %v", entry)
	}

	g.Release("http://provider-a")
}

func TestAcquireRelease_ConcurrencyLimit(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	ctx := t.Context()

	if _, err := g.Acquire(ctx, "http://p", 2, 0, nil); err != nil {
		t.Fatalf("Acquire 1 failed: %v", err)
	}
	if _, err := g.Acquire(ctx, "http://p", 2, 0, nil); err != nil {
		t.Fatalf("Acquire 2 failed: %v", err)
	}

	// The third acquire blocks; the onEnqueued callback exposes its queue
	// entry while it is blocked, so Position can report its own position.
	done := make(chan struct{})
	enqueued := make(chan *queueEntry, 1)
	go func() {
		if _, err := g.Acquire(ctx, "http://p", 2, 0, func(e *queueEntry) { enqueued <- e }); err != nil {
			t.Errorf("Acquire failed: %v", err)
			return
		}
		close(done)
	}()

	var waiterEntry *queueEntry
	select {
	case waiterEntry = <-enqueued:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the blocked Acquire to enqueue")
	}

	pos := g.Position("http://p", waiterEntry)
	if pos != 1 {
		t.Fatalf("expected queue position 1, got %d", pos)
	}

	// Releasing a slot unblocks the waiting goroutine.
	g.Release("http://p")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for blocked Acquire to unblock")
	}

	g.Release("http://p")
	g.Release("http://p")
}

func TestAcquireRelease_PerProviderIsolation(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	ctx := t.Context()

	// Provider A's only slot is held.
	g.Acquire(ctx, "http://a", 1, 0, nil)

	// Provider B keeps its own slot.
	if _, err := g.Acquire(ctx, "http://b", 1, 0, nil); err != nil {
		t.Fatalf("Acquire for provider B failed: %v", err)
	}

	g.Release("http://a")
	g.Release("http://b")
}

func TestAcquireRelease_ContextCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewConcurrencyGate()

		// The only slot is held.
		ctx, ctxCancel := context.WithCancel(t.Context())
		defer ctxCancel()
		g.Acquire(ctx, "http://p", 1, 0, nil)

		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := g.Acquire(cancelCtx, "http://p", 1, 0, nil)
			errCh <- err
		}()

		// The waiter stands in the queue: the bubble says so, instead of the test guessing a duration.
		synctest.Wait()

		cancel()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected error from cancelled Acquire, got nil")
			}
			if err != context.Canceled {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for cancelled Acquire")
		}

		pos := g.Position("http://p", nil)
		if pos != 0 {
			t.Fatalf("expected queue position 0 after cancellation cleanup, got %d", pos)
		}

		g.Release("http://p")
	})
}

func TestAcquireRelease_CancelledEntrySkipped(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewConcurrencyGate()
		ctx, ctxCancel := context.WithCancel(t.Context())
		defer ctxCancel()

		// The only slot is held.
		g.Acquire(ctx, "http://p", 1, 0, nil)

		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done1 := make(chan struct{})
		go func() {
			g.Acquire(cancelCtx, "http://p", 1, 0, nil)
			close(done1)
		}()
		synctest.Wait() // the first waiter stands in the queue

		// The second waiter queues behind the cancelled one; the
		// onEnqueued callback exposes its entry while blocked.
		done2 := make(chan struct{})
		secondEnqueued := make(chan *queueEntry, 1)
		go func() {
			if _, err := g.Acquire(ctx, "http://p", 1, 0, func(e *queueEntry) { secondEnqueued <- e }); err != nil {
				t.Errorf("second acquire: %v", err)
				return
			}
			close(done2)
		}()
		var secondEntry *queueEntry
		select {
		case secondEntry = <-secondEnqueued:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for second waiter to enqueue")
		}

		cancel()
		<-done1 // an abandoned waiter leaves the queue before it returns, so Position is settled

		// A cancelled entry is skipped, so the second waiter sits at position 1.
		pos := g.Position("http://p", secondEntry)
		if pos != 1 {
			t.Fatalf("expected queue position 1 for second waiter, got %d", pos)
		}

		// Releasing the held slot serves the second waiter; the first is cancelled.
		g.Release("http://p")

		select {
		case <-done2:
			// Success — second waiter was served
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for second waiter to be served")
		}

		g.Release("http://p")
	})
}

// TestEstimateWait covers the queue-time figure the browser shows. With no history it falls back to the
// 30s-per-position default; once the gate has watched requests hold slots it prices from what it saw, which
// is how a fast provider stops being advertised as a half-minute wait.
func TestEstimateWait(t *testing.T) {
	t.Parallel()

	t.Run("no history uses the default", func(t *testing.T) {
		g := NewConcurrencyGate()
		ctx := t.Context()

		g.Acquire(ctx, "http://p", 1, 0, nil)
		enqueued, done := queueWaiterAt(t, g, "http://p")
		waiterEntry := waitEntry(t, enqueued)

		est := g.EstimateWait("http://p", waiterEntry)
		if est != 30 {
			t.Fatalf("expected default estimate 30, got %d", est)
		}

		g.Release("http://p")
		<-done
		g.Release("http://p")
	})

	t.Run("observed slot times replace the default", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := NewConcurrencyGate()
			ctx, ctxCancel := context.WithCancel(t.Context())
			defer ctxCancel()

			// Three requests each hold a slot for exactly 1.2s on the bubble's clock, to build history.
			for range 3 {
				g.Acquire(ctx, "http://p", 5, 0, nil)
				synctest.Sleep(1200 * time.Millisecond)
				g.Release("http://p")
			}
			for range 2 {
				g.Acquire(ctx, "http://p", 2, 0, nil)
			}

			enqueued, done := queueWaiterAt(t, g, "http://p")
			waiterEntry := waitEntry(t, enqueued)

			// Position is 1 and every observed slot lasted exactly 1.2s, so the queue behind it is priced
			// from what the gate watched: one second per position, not the 30s a provider with no history gets.
			est := g.EstimateWait("http://p", waiterEntry)
			if est != 1 {
				t.Fatalf("estimate = %d, want 1 for one position behind a 1.2s slot", est)
			}

			g.Release("http://p")
			g.Release("http://p")
			<-done
			g.Release("http://p")
		})
	})
}

// queueWaiterAt starts one blocked waiter on a provider whose slots are all held and hands back the
// channel its queue entry arrives on plus the channel it announces itself on once served.
func queueWaiterAt(t *testing.T, g *ConcurrencyGate, url string) (chan *queueEntry, chan struct{}) {
	t.Helper()
	// A context of the caller's own: its Done channel belongs to the bubble this helper is called from.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	enqueued := make(chan *queueEntry, 1)
	done := make(chan struct{})
	go func() {
		if _, err := g.Acquire(ctx, url, 1, 0, func(e *queueEntry) { enqueued <- e }); err != nil {
			return
		}
		close(done)
	}()
	return enqueued, done
}

func TestAcquireRelease_MultipleWaitersPositions(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewConcurrencyGate()
		ctx := t.Context()

		// The only slot is held.
		g.Acquire(ctx, "http://p", 1, 0, nil)

		// Three waiters queue, each blocked on a shared barrier after acquiring.
		barrier := make(chan struct{})
		var held sync.WaitGroup

		for range 3 {
			held.Go(func() {
				g.Acquire(ctx, "http://p", 1, 0, nil)
				<-barrier // block until test unblocks us
				g.Release("http://p")
			})
		}

		synctest.Wait() // all three stand in the queue

		// Position with a nil entry counts the whole queue.
		pos := g.Position("http://p", nil)
		if pos != 3 {
			t.Fatalf("expected 3 queue entries, got %d", pos)
		}

		// The released slot goes to the first waiter, which blocks on the barrier. Release took the entry
		// out of the queue before it returned, so the count needs no wait.
		g.Release("http://p")

		// Two entries remain: the served waiter holds its slot and is out of the queue.
		pos = g.Position("http://p", nil)
		if pos != 2 {
			t.Fatalf("expected 2 queue entries after first served, got %d", pos)
		}

		// Releasing the barrier cascades: each waiter releases and the next is served.
		close(barrier)
		held.Wait() // the cascade is over: every waiter served, released and left

		pos = g.Position("http://p", nil)
		if pos != 0 {
			t.Fatalf("expected 0 queue entries at end, got %d", pos)
		}
	})
}

func TestAcquireRelease_TrailingSlashNormalization(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	ctx := t.Context()

	// One URL spelling fills the only slot.
	if _, err := g.Acquire(ctx, "http://p", 1, 0, nil); err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}

	// The trailing-slash spelling must queue on the same provider, not on a fresh,
	// empty gate key.
	enqueued := make(chan *queueEntry, 1)
	done := make(chan struct{})
	go func() {
		if _, err := g.Acquire(ctx, "http://p/", 1, 0, func(e *queueEntry) { enqueued <- e }); err != nil {
			t.Errorf("Acquire with trailing slash failed: %v", err)
			return
		}
		close(done)
	}()

	select {
	case <-enqueued:
	case <-time.After(2 * time.Second):
		t.Fatal("trailing-slash acquire did not queue behind the other URL form")
	}
	if pos := g.Position("http://p", nil); pos != 1 {
		t.Fatalf("expected 1 queue entry for the shared key, got %d", pos)
	}

	g.Release("http://p/") // release must also hit the shared key
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trailing-slash waiter to be served")
	}
	g.Release("http://p")
}

func TestMinConcurrency_One(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	ctx := t.Context()

	// concurrency=0 means one slot.
	if _, err := g.Acquire(ctx, "http://p", 0, 0, nil); err != nil {
		t.Fatalf("Acquire with concurrency=0 failed: %v", err)
	}

	// The second acquire blocks, because the limit is 1.
	done := make(chan struct{}, 1)
	go func() {
		g.Acquire(ctx, "http://p", 0, 0, nil)
		done <- struct{}{}
	}()

	select {
	case <-done:
		t.Fatal("second Acquire should have blocked")
	case <-time.After(50 * time.Millisecond):
		// Expected: the acquire is blocked.
	}

	g.Release("http://p")
	<-done
	g.Release("http://p")
}

// activeSlotsFor reads how many slots the gate currently holds for a provider.
// A value that stays above 0 while nothing is running means slots leaked, which
// is what the assertions below are looking for; production never asks, so this
// stays on the test side of the boundary.
func activeSlotsFor(g *ConcurrencyGate, providerURL string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ps, ok := g.providers[gateKey(providerURL)]; ok && ps.active > 0 {
		return ps.active
	}
	return 0
}

// TestAcquireRelease_CancelledAfterServeReturnsSlot returns the slot of a waiter cancelled after Release
// handed it a slot but before its request started — the "a person stops a Pending task" case on a provider
// with a rate limit set.
//
// Choreography (concurrency=2, 1 request/second, no timing luck involved):
//  1. A takes a slot, closing the 1s rate window.
//  2. D joins the queue and is held inside onEnqueued, that is, at the instant
//     after joining the queue and before its wait loop runs.
//  3. The window opens; A releases, so Release pre-counts D's slot and hands
//     over the serve signal.
//  4. E takes the freed allowance, closing the window again.
//  5. D finally waits out the window and is cancelled while waiting.
//
// D never issues a request, so its slot must return to the pool: afterwards only E's slot is held (A's went
// to D and was abandoned with it). A leaked slot here permanently shrinks the provider — twice, and a
// concurrency-3 provider serves one request at a time until the server restarts.
func TestAcquireRelease_CancelledAfterServeReturnsSlot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const url = "http://rate-limited:8080/v1"
		g := NewConcurrencyGate()
		ctx, ctxCancel := context.WithCancel(t.Context())
		defer ctxCancel()

		if _, err := g.Acquire(ctx, url, 2, 1, nil); err != nil { // A
			t.Fatalf("A acquire: %v", err)
		}

		releaseD := make(chan struct{})
		started := make(chan struct{})
		dCtx, dCancel := context.WithCancel(t.Context())
		dResult := make(chan error, 1)
		go func() {
			_, err := g.Acquire(dCtx, url, 2, 1, func(*queueEntry) {
				close(started)
				<-releaseD // hold D at the moment it joins the queue
			})
			dResult <- err
		}()
		<-started

		// The rate window opens, then A's slot goes to D.
		synctest.Sleep(1100 * time.Millisecond)
		releaseDone := make(chan struct{})
		go func() { g.Release(url); close(releaseDone) }()
		<-releaseDone // Release handed D's slot over and returned

		if _, err := g.Acquire(ctx, url, 2, 1, nil); err != nil { // E
			t.Fatalf("E acquire: %v", err)
		}

		close(releaseD)
		synctest.Wait() // D stands in its rate wait
		dCancel()

		select {
		case err := <-dResult:
			if err == nil {
				t.Fatal("waiter returned success after its context was cancelled")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancelled waiter never returned - it wedged on the Release handoff")
		}
		select {
		case <-releaseDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Release never returned - wedged handing off to a cancelled waiter")
		}

		if active := activeSlotsFor(g, url); active != 1 {
			t.Fatalf("active slots = %d, want 1: the cancelled waiter kept the slot Release pre-counted for it", active)
		}
	})
}

// TestConcurrencyGate_CancellationNeverWedgesOrShrinksCapacity hammers the window where a queued waiter is
// cancelled in the same instant Release hands it a slot. Two permanent faults live there. The handoff may
// block — which wedges both the releasing executor goroutine (that task never finishes and never frees its
// slot) and the cancelled waiter — and the slot Release pre-counted for the waiter may never come back, so
// the provider loses capacity one cancellation at a time until the server restarts: after enough cancelled
// waits a provider configured for 3 runs one request at a time. Which of the two ready select cases the
// runtime picks is not controllable, so this is a race hammer rather than a deterministic repro (the
// deterministic one is `TestAcquireRelease_CancelledAfterServeReturnsSlot()` above); the wedge showed up in
// roughly one cycle in a hundred, which is what sets the cycle count.
func TestConcurrencyGate_CancellationNeverWedgesOrShrinksCapacity(t *testing.T) {
	t.Parallel()
	const url = "http://churn:8080/v1"
	g := NewConcurrencyGate()
	ctx := t.Context()

	// One slot held, one waiter queued, the slot handed over and the waiter
	// cancelled in the same instant. Every cycle must end with no goroutine
	// waiting and the provider holding no slots.
	for cycle := range 60 {
		if _, err := g.Acquire(ctx, url, 1, 0, nil); err != nil {
			t.Fatalf("cycle %d: holder acquire: %v", cycle, err)
		}
		wCtx, wCancel := context.WithCancel(ctx)
		enqueued := make(chan struct{}, 1)
		result := make(chan error, 1)
		go func() {
			_, err := g.Acquire(wCtx, url, 1, 0, func(*queueEntry) { enqueued <- struct{}{} })
			result <- err
		}()
		<-enqueued

		releaseDone := make(chan struct{})
		go func() { g.Release(url); close(releaseDone) }()
		time.Sleep(time.Duration(cycle%3) * time.Millisecond) // cancel inside the handoff
		wCancel()

		var err error
		select {
		case err = <-result:
		case <-time.After(5 * time.Second):
			t.Fatalf("cycle %d: queued waiter wedged while being cancelled", cycle)
		}
		select {
		case <-releaseDone:
		case <-time.After(5 * time.Second):
			t.Fatalf("cycle %d: Release wedged handing off to a cancelled waiter", cycle)
		}
		if err == nil {
			g.Release(url) // the waiter did get the slot and owns it
		}
		wCancel()
		if active := activeSlotsFor(g, url); active != 0 {
			t.Fatalf("cycle %d: %d slot(s) leaked - provider capacity shrinks over time", cycle, active)
		}
	}

	// Capacity is still the configured 3, all at the same time.
	start := make(chan struct{}, 3)
	for range 3 {
		go func() {
			if _, err := g.Acquire(ctx, url, 3, 0, nil); err == nil {
				start <- struct{}{}
			}
		}()
	}
	for k := range 3 {
		select {
		case <-start:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of 3 concurrent requests can start - the provider lost capacity", k)
		}
	}
}

// waitEntry hands back the queue entry a blocked waiter announced, or fails the test.
func waitEntry(t *testing.T, enqueued chan *queueEntry) *queueEntry {
	t.Helper()
	select {
	case e := <-enqueued:
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the waiter to enqueue")
		return nil
	}
}

// queueWaiter starts a blocked Acquire on a provider whose only slot is held. It returns the channel the
// waiter's entry arrives on, and the channel it names itself on once it holds the slot. A caller that
// cares which order two waiters queued in starts them one at a time and waits for each entry.
func queueWaiter(t *testing.T, g *ConcurrencyGate, url, name string) (enqueued chan *queueEntry, served chan string) {
	t.Helper()
	// A context of the caller's own: its Done channel belongs to the bubble this helper is called from.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	enqueued = make(chan *queueEntry, 1)
	served = make(chan string, 1)
	go func() {
		if _, err := g.Acquire(ctx, url, 1, 0, func(e *queueEntry) { enqueued <- e }); err != nil {
			return
		}
		served <- name
	}()
	return enqueued, served
}
