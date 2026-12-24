package main

import (
	"testing"
	"time"
)

func TestTraceRotationStopWaitsForRotation(t *testing.T) {
	rotation := newTraceRotation()
	ticks := make(chan time.Time, 1)
	ticks <- time.Time{}
	rotateStarted := make(chan struct{})
	releaseRotate := make(chan struct{})
	rotateFinished := make(chan struct{})
	finishCalled := make(chan struct{})

	rotation.wg.Go(func() {
		rotation.run(func() {
			close(rotateStarted)
			<-releaseRotate
			close(rotateFinished)
		}, func() {
			close(finishCalled)
		}, ticks)
	})

	select {
	case <-rotateStarted:
	case <-time.After(time.Second):
		t.Fatal("rotation did not start")
	}

	stopReturned := make(chan struct{})
	go func() {
		rotation.stop()
		close(stopReturned)
	}()
	select {
	case <-rotation.stopCh:
	case <-time.After(time.Second):
		t.Fatal("stop did not signal the rotation owner")
	}

	// Rotation is still blocked; cleanup and stop must remain blocked.
	select {
	case <-stopReturned:
		t.Fatal("stop returned while rotation was blocked")
	case <-finishCalled:
		t.Fatal("final cleanup ran while rotation was blocked")
	default:
	}

	close(releaseRotate)
	select {
	case <-rotateFinished:
	case <-time.After(time.Second):
		t.Fatal("rotation did not finish")
	}
	select {
	case <-finishCalled:
	case <-time.After(time.Second):
		t.Fatal("final cleanup did not run")
	}
	select {
	case <-stopReturned:
	case <-time.After(time.Second):
		t.Fatal("stop did not return after rotation finished")
	}
}
