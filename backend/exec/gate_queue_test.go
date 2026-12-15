package exec

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// TestAcquire_RateLimit_Spacing: with maxRPS=4 (250ms interval),
// sequential acquires on a provider are spaced at least one interval apart even
// when concurrency slots are plentiful.
func TestAcquire_RateLimit_Spacing(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	ctx := t.Context()

	starts := make([]time.Time, 0, 3)
	for i := range 3 {
		if _, err := g.Acquire(ctx, "http://p", 5, 4, nil); err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		starts = append(starts, time.Now()) // Acquire returning == request start
		g.Release("http://p")
	}

	for i := 1; i < len(starts); i++ {
		gap := starts[i].Sub(starts[i-1])
		if gap < 180*time.Millisecond {
			t.Fatalf("gap between start %d and %d is %v, want >= 180ms", i-1, i, gap)
		}
	}
	if total := starts[2].Sub(starts[0]); total < 450*time.Millisecond {
		t.Fatalf("total elapsed %v, want >= 450ms", total)
	}
}

// TestAcquire_RateLimit_ZeroUnlimited: maxRPS=0 imposes no rate wait — 10 sequential acquires complete
// well under any rate-limit interval.
func TestAcquire_RateLimit_ZeroUnlimited(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	ctx := t.Context()

	start := time.Now()
	for i := range 10 {
		if _, err := g.Acquire(ctx, "http://p", 2, 0, nil); err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		g.Release("http://p")
	}
	if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
		t.Fatalf("10 sequential acquires with maxRPS=0 took %v, want < 100ms", elapsed)
	}
}

// TestAcquire_RateLimit_PerProviderIsolation: one provider's rate window
// does not delay acquires for a different provider.
func TestAcquire_RateLimit_PerProviderIsolation(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	ctx := t.Context()

	// Provider A: in-flight request with maxRPS=1 → its next start is ~1s away
	if _, err := g.Acquire(ctx, "http://a", 5, 1, nil); err != nil {
		t.Fatalf("acquire A: %v", err)
	}

	start := time.Now()
	if _, err := g.Acquire(ctx, "http://b", 5, 1, nil); err != nil {
		t.Fatalf("acquire B: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("acquire B took %v despite provider A's rate window; want immediate", elapsed)
	}

	g.Release("http://a")
	g.Release("http://b")
}

// TestAcquire_RateLimit_Cancellation: a rate-blocked Acquire returns the
// context error promptly when cancelled, and the gate stays consistent afterwards.
func TestAcquire_RateLimit_Cancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewConcurrencyGate()
		ctx := t.Context()

		// The rate window is full: maxRPS=1 with one request in flight, so the next start is ~1s away.
		if _, err := g.Acquire(ctx, "http://p", 5, 1, nil); err != nil {
			t.Fatalf("acquire 1: %v", err)
		}

		cancelCtx, cancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() {
			_, err := g.Acquire(cancelCtx, "http://p", 5, 1, nil)
			errCh <- err
		}()

		// The waiter stands in the rate wait: the bubble says so.
		synctest.Wait()
		cancel()

		select {
		case err := <-errCh:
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

		// State consistent: release the in-flight request, then a fresh acquire
		// succeeds (it still honors the rate window, so it may block briefly).
		g.Release("http://p")
		if _, err := g.Acquire(ctx, "http://p", 5, 1, nil); err != nil {
			t.Fatalf("acquire after cancellation: %v", err)
		}
		g.Release("http://p")
	})
}

// TestAcquire_RateLimit_WithSlotWait: slot wait and rate wait compose — with concurrency=1 and maxRPS=1,
// a second request that gains the slot at ~0.3s still waits for the rate window (total from the first start
// >= ~1s).
func TestAcquire_RateLimit_WithSlotWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewConcurrencyGate()
		ctx, ctxCancel := context.WithCancel(t.Context())
		defer ctxCancel()

		t0 := time.Now()

		// Request 1 holds the only slot; its grant sets the rate window to t0+1s
		if _, err := g.Acquire(ctx, "http://p", 1, 1, nil); err != nil {
			t.Fatalf("acquire 1: %v", err)
		}

		// Request 2 acquires while blocked on the slot
		done := make(chan struct{})
		go func() {
			if _, err := g.Acquire(ctx, "http://p", 1, 1, nil); err != nil {
				t.Errorf("acquire 2: %v", err)
				return
			}
			close(done)
		}()

		// Release the slot at exactly 0.3s on the bubble's clock — request 2 gets the slot but must still
		// wait for the rate window, which opened at 1s from t0.
		synctest.Sleep(300 * time.Millisecond)
		g.Release("http://p")

		select {
		case <-done:
			if total := time.Since(t0); total != time.Second {
				t.Fatalf("request 2 acquired after %v, want exactly the 1s rate window (slot wait + rate wait must compose)", total)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for rate-blocked request 2")
		}

		g.Release("http://p")
	})
}

// TestAcquire_RateLimit_FIFO: FIFO ordering holds when waiters are blocked by both slot and rate — the
// first-enqueued waiter is served first.
func TestAcquire_RateLimit_FIFO(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewConcurrencyGate()
		ctx := t.Context()

		// Hold the only slot (maxRPS=1 → also blocks rate for ~1s)
		if _, err := g.Acquire(ctx, "http://p", 1, 1, nil); err != nil {
			t.Fatalf("acquire holder: %v", err)
		}

		// Enqueue waiter 0 and wait for it to be queued, then enqueue waiter 1
		// behind it — queue order [0, 1] is deterministic.
		serveOrder := make(chan int, 2)
		go func() {
			if _, err := g.Acquire(ctx, "http://p", 1, 1, nil); err != nil {
				t.Errorf("acquire 0: %v", err)
				return
			}
			serveOrder <- 0
			g.Release("http://p")
		}()
		synctest.Wait() // waiter 0 stands in the queue

		go func() {
			if _, err := g.Acquire(ctx, "http://p", 1, 1, nil); err != nil {
				t.Errorf("acquire 1: %v", err)
				return
			}
			serveOrder <- 1
			g.Release("http://p")
		}()
		synctest.Wait() // waiter 1 stands behind it

		pos := g.Position("http://p", nil)
		if pos != 2 {
			t.Fatalf("expected 2 queue entries, got %d", pos)
		}

		// Release the held slot; waiters are also rate-blocked (~1s window from holder grant)
		g.Release("http://p")

		var order []int
		for len(order) < 2 {
			select {
			case idx := <-serveOrder:
				order = append(order, idx)
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for waiters, got %d of 2", len(order))
			}
		}
		if order[0] != 0 || order[1] != 1 {
			t.Fatalf("expected FIFO serve order [0 1], got %v", order)
		}
	})
}

// TestAcquire_RateLimit_ReleaseServeSpacing: a waiter served by Release advances the rate window when it
// starts, spacing the next waiter by a full interval.
func TestAcquire_RateLimit_ReleaseServeSpacing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewConcurrencyGate()
		ctx, ctxCancel := context.WithCancel(t.Context())
		defer ctxCancel()

		// concurrency=1, maxRPS=10 (100ms interval). A holds the only slot.
		if _, err := g.Acquire(ctx, "http://p", 1, 10, nil); err != nil {
			t.Fatalf("acquire A: %v", err)
		}
		// B queues (slot full); Release — not B's own timer — grants it.
		bStart := make(chan time.Time, 1)
		go func() {
			if _, err := g.Acquire(ctx, "http://p", 1, 10, nil); err != nil {
				t.Errorf("acquire B: %v", err)
				return
			}
			bStart <- time.Now()
		}()
		synctest.Wait() // B stands in the queue
		// C queues behind B.
		cStart := make(chan time.Time, 1)
		go func() {
			if _, err := g.Acquire(ctx, "http://p", 1, 10, nil); err != nil {
				t.Errorf("acquire C: %v", err)
				return
			}
			cStart <- time.Now()
		}()
		synctest.Sleep(100 * time.Millisecond) // A's window (100ms) has now opened

		// Release A's slot: window open, so Release serves B directly.
		g.Release("http://p")

		b := <-bStart
		// B releases its slot so C can proceed (concurrency=1).
		g.Release("http://p") // B
		c := <-cStart
		if gap := c.Sub(b); gap < 80*time.Millisecond {
			t.Fatalf("B->C start gap is %v, want >= 80ms (a waiter served by Release must advance the rate window)", gap)
		}
		g.Release("http://p") // C
	})
}

func TestPromote_ServesThePromotedWaiterNext(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	const url = "http://p"

	g.Acquire(t.Context(), url, 1, 0, nil) // the only slot

	// The claim is about the order the two started waiting in, so the second waiter is not started until
	// the first is already queued.
	queueA, servedA := queueWaiter(t, g, url, "a")
	entryA := waitEntry(t, queueA)
	queueB, servedB := queueWaiter(t, g, url, "b")
	entryB := waitEntry(t, queueB)

	if pos := g.Position(url, entryB); pos != 2 {
		t.Fatalf("b should start behind a at position 2, got %d", pos)
	}
	if !g.Promote(entryB) {
		t.Fatal("Promote said a queued waiter was not queued")
	}
	if pos := g.Position(url, entryB); pos != 1 {
		t.Fatalf("a promoted waiter should read position 1, got %d", pos)
	}
	if pos := g.Position(url, entryA); pos != 2 {
		t.Fatalf("promotion should push a back to position 2, got %d", pos)
	}

	g.Release(url) // the holder gives the slot up

	var order []string
	for len(order) < 2 {
		select {
		case n := <-servedA:
			order = append(order, n)
			g.Release(url)
		case n := <-servedB:
			order = append(order, n)
			g.Release(url)
		case <-time.After(2 * time.Second):
			t.Fatalf("waiters never finished, served %v", order)
		}
	}
	if order[0] != "b" || order[1] != "a" {
		t.Fatalf("promotion did not reorder the queue: served %v, want [b a]", order)
	}
}

func TestPromote_AnswersFalseForAWaiterNoLongerQueued(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	const url = "http://p"

	if g.Promote(nil) {
		t.Error("Promote(nil) claimed a promotion")
	}

	// Granted: the entry left the queue together with the slot it was handed.
	g.Acquire(t.Context(), url, 1, 0, nil)
	enqueued, served := queueWaiter(t, g, url, "granted")
	grantedEntry := waitEntry(t, enqueued)
	g.Release(url)
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("the waiter never got the slot")
	}
	if g.Promote(grantedEntry) {
		t.Error("a waiter that already holds its slot is not queued — promoting it decides nothing")
	}

	// Given up: a cancelled waiter is out of the queue.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelled := make(chan *queueEntry, 1)
	returned := make(chan struct{})
	go func() {
		_, _ = g.Acquire(cancelCtx, url, 1, 0, func(e *queueEntry) { cancelled <- e })
		close(returned)
	}()
	cancelledEntry := waitEntry(t, cancelled)
	cancel()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("the cancelled waiter never returned")
	}
	if g.Promote(cancelledEntry) {
		t.Error("a cancelled waiter is not queued")
	}

	g.Release(url) // the slot the granted waiter holds
}

func TestPromote_DoesNotJumpAnotherProviderWaiter(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	const urlA, urlB = "http://a", "http://b"

	g.Acquire(t.Context(), urlA, 1, 0, nil)
	g.Acquire(t.Context(), urlB, 1, 0, nil)

	queueA, servedA := queueWaiter(t, g, urlA, "a")
	queueB, servedB := queueWaiter(t, g, urlB, "b")
	waitEntry(t, queueA)
	entryB := waitEntry(t, queueB)

	if !g.Promote(entryB) {
		t.Fatal("Promote said a queued waiter was not queued")
	}

	g.Release(urlA)
	select {
	case <-servedA:
	case <-time.After(2 * time.Second):
		t.Fatal("provider a's waiter was passed by a promotion on provider b")
	}
	select {
	case <-servedB:
		t.Fatal("provider b's waiter was served while b's slot was still held")
	case <-time.After(200 * time.Millisecond):
	}

	g.Release(urlB)
	select {
	case <-servedB:
	case <-time.After(2 * time.Second):
		t.Fatal("provider b's waiter never got its own provider's slot")
	}
}

// TestPromote_LeavesLaterWaitersBehind: the bump belongs to one queue entry, not to whoever queued
// it: a waiter behind the promoted pair stays behind both of them, which is what makes a second
// wait by the same caller an ordinary one.
func TestPromote_LeavesLaterWaitersBehind(t *testing.T) {
	t.Parallel()
	g := NewConcurrencyGate()
	const url = "http://p"

	g.Acquire(t.Context(), url, 1, 0, nil)

	queueA, servedA := queueWaiter(t, g, url, "a")
	entryA := waitEntry(t, queueA)
	queueB, servedB := queueWaiter(t, g, url, "b")
	entryB := waitEntry(t, queueB)
	if !g.Promote(entryB) {
		t.Fatal("Promote said a queued waiter was not queued")
	}

	queueC, servedC := queueWaiter(t, g, url, "c")
	entryC := waitEntry(t, queueC)

	for _, want := range []struct {
		who string
		e   *queueEntry
		pos int
	}{{"b", entryB, 1}, {"a", entryA, 2}, {"c", entryC, 3}} {
		if got := g.Position(url, want.e); got != want.pos {
			t.Errorf("%s reads position %d, want %d", want.who, got, want.pos)
		}
	}

	for range 3 {
		g.Release(url)
		select {
		case <-servedA:
		case <-servedB:
		case <-servedC:
		case <-time.After(2 * time.Second):
			t.Fatal("a waiter never got its slot")
		}
	}
}
