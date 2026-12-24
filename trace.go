package main

import (
	"sync"
	"time"
)

// traceRotation serializes rotation and final cleanup; stop waits for an active rotation.
type traceRotation struct {
	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

func newTraceRotation() *traceRotation {
	return &traceRotation{stopCh: make(chan struct{})}
}

func (r *traceRotation) start(rotate, finish func(), interval time.Duration) {
	r.wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		r.run(rotate, finish, ticker.C)
	})
}

func (r *traceRotation) run(rotate, finish func(), ticks <-chan time.Time) {
	defer finish()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticks:
			rotate()
		}
	}
}

func (r *traceRotation) stop() {
	r.stopOnce.Do(func() { close(r.stopCh) })
	r.wg.Wait()
}
