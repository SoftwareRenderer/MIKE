package server

import (
	"context"
	"strings"
	"testing"

	"mike/pkg/logging"
)

// TestShutdownOrderIsWhatWeDeclared keeps the declared sequence: [stageCount] names, and Shutdown() runs the
// registered steps in exactly that order whatever order they were registered in. Construction order cannot
// express this sequence (the LSP handler is built after the sandbox manager but closes before it), so the order
// is a declaration, and only the declaration holds it. The names are part of the declaration: when the
// shutdown deadline fires, the last line in the log is the only thing that names what wedged, so a stage with
// no name is a wedge with no owner.
func TestShutdownOrderIsWhatWeDeclared(t *testing.T) {
	var ran []string
	record := func(name string) func() { return func() { ran = append(ran, name) } }
	logged, restore := logging.TestSink()
	defer restore()

	s := &Server{}
	// Registered back to front, so an implementation that walked registration order fails here.
	for st := stageCount - 1; st >= 0; st-- {
		if stageNames[st] == "" {
			t.Errorf("stage %d has no name; add it to stageNames", int(st))
			continue
		}
		if err := s.reg(st, stageNames[st], record(stageNames[st])); err != nil {
			t.Fatalf("register %s: %v", stageNames[st], err)
		}
	}
	if err := s.Shutdown(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	want := strings.Join(stageNames[:], ",")
	got := strings.Join(ran, ",")
	if got != want {
		t.Errorf("shutdown order =\n  %s\nwant (the declared order)\n  %s", got, want)
	}

	// Every step names itself before it runs, in the order it was run.
	out := logged.String()
	last := -1
	for st := stage(0); st < stageCount; st++ {
		if stageNames[st] == "" {
			continue
		}
		at := strings.Index(out, "shutdown: "+stageNames[st])
		if at < 0 {
			t.Errorf("no log line for the %q step", stageNames[st])
			continue
		}
		if at < last {
			t.Errorf("the log line for %q came out of order", stageNames[st])
		}
		last = at
	}
}

// TestRegistrationRefusesAStepItCannotRun refuses both shapes that cannot run. A second registration of one
// stage would silently drop a step, which is a leaked goroutine discovered later as a shutdown that never
// returns; a step registered as nil — the method value of a component that is not assigned yet — is a nil-func
// panic during an exit. Both are boot failures instead, and neither may occupy the stage it was refused for.
func TestRegistrationRefusesAStepItCannotRun(t *testing.T) {
	t.Run("the same stage twice", func(t *testing.T) {
		s := &Server{}
		if err := s.reg(stageDatabase, "database", func() {}); err != nil {
			t.Fatalf("first registration: %v", err)
		}
		err := s.reg(stageDatabase, "database", func() {})
		if err == nil {
			t.Fatal("a second registration of the same stage was accepted")
		}
		if !strings.Contains(err.Error(), "registered twice") {
			t.Errorf("error = %v, want it to name the double registration", err)
		}
	})

	t.Run("an invalid stage", func(t *testing.T) {
		for _, st := range []stage{-1, stageCount} {
			s := &Server{}
			err := s.reg(st, "invalid", func() {})
			if err == nil {
				t.Fatalf("stage %d was accepted", st)
			}
			if !strings.Contains(err.Error(), "outside the declared sequence") {
				t.Errorf("stage %d error = %v, want an invalid-stage refusal", st, err)
			}
		}
	})

	t.Run("a nil step", func(t *testing.T) {
		s := &Server{}
		err := s.reg(stageTerminalSessions, "terminal sessions", nil)
		if err == nil {
			t.Fatal("a nil step was accepted")
		}
		if !strings.Contains(err.Error(), "no step") {
			t.Errorf("error = %v, want it to name the missing step", err)
		}
		if s.shutdown[stageTerminalSessions] != nil {
			t.Error("a refused registration still occupied its stage")
		}
	})
}

func TestCleanupFailedConstructionRunsShutdownAndStoreClose(t *testing.T) {
	s := &Server{}
	var ran []string
	if err := s.reg(stageDetachedWork, "detached work", func() { ran = append(ran, "detached") }); err != nil {
		t.Fatalf("register detached work: %v", err)
	}
	if err := s.reg(stageDatabase, "database", func() { ran = append(ran, "database") }); err != nil {
		t.Fatalf("register database: %v", err)
	}

	cleanupFailedConstruction(s, func() { ran = append(ran, "store") })
	if got, want := strings.Join(ran, ","), "detached,database,store"; got != want {
		t.Errorf("cleanup order = %q, want %q", got, want)
	}
}

// TestShutdownRunsOnlyWhatWasRegistered skips a component a test never built, which has no step, rather than
// failing the sequence.
func TestShutdownRunsOnlyWhatWasRegistered(t *testing.T) {
	var ran []string
	s := &Server{}
	if err := s.reg(stageTerminalSessions, "terminal sessions", func() { ran = append(ran, "terminal sessions") }); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := s.Shutdown(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if len(ran) != 1 || ran[0] != "terminal sessions" {
		t.Errorf("ran %v, want only the one registered step", ran)
	}
}

// TestNewServerRegistersEveryStage walks the whole declared sequence for a server built by the production
// constructor: NewServer() registers the real steps. This is the check that a component cannot be added without
// its step.
func TestNewServerRegistersEveryStage(t *testing.T) {
	s := testServer(t)
	var missing []string
	for st := stage(0); st < stageCount; st++ {
		if s.shutdown[st] == nil {
			missing = append(missing, stageNames[st])
		}
	}
	if len(missing) != 0 {
		t.Errorf("stages with no registered step: %v", missing)
	}

	// No Shutdown() here: testServer registers one as a cleanup, and a step run twice (a closed channel, a
	// closed database) is a different failure.
}

// TestDetachedContextsShareTheBaseAndNothingElse keeps a detached operation outliving the request that started
// it and dying with the process. Both halves matter: cancelling one operation must not cancel another (they
// share the base only for the shutdown signal), and the base has no deadline, because the bound on a merge is
// the work finishing, not a timer.
func TestDetachedContextsShareTheBaseAndNothingElse(t *testing.T) {
	s := testServer(t)

	a, cancelA := s.Detached()
	b, _ := s.Detached()
	defer cancelA()

	cancelA()
	if a.Err() == nil {
		t.Error("the cancelled detached context is still live")
	}
	if b.Err() != nil {
		t.Errorf("cancelling one detached operation cancelled another: %v", b.Err())
	}
	if _, ok := a.Deadline(); ok {
		t.Error("a detached context has a deadline; the bound is the process stopping, not a timer")
	}
}

// TestShutdownCancelsTheBaseForEverythingStillRunning puts the base cancellation first, so every step that runs
// afterwards can still be written to. A task that unwinds into a closed database is how a shutdown starts
// reporting phantom failures the operator cannot reproduce.
func TestShutdownCancelsTheBaseForEverythingStillRunning(t *testing.T) {
	s := &Server{}
	// The server owns this base; Shutdown() is its only cancellation, not the test's end.
	base, cancel := context.WithCancel(context.Background())
	s.base, s.baseCancel = base, cancel
	if err := s.reg(stageDetachedWork, "detached work", cancel); err != nil {
		t.Fatalf("register detached work: %v", err)
	}

	detached, _ := s.Detached()
	if detached.Err() != nil {
		t.Fatalf("a detached context is dead before shutdown: %v", detached.Err())
	}
	if err := s.Shutdown(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if detached.Err() == nil {
		t.Error("shutdown left a detached operation running — nothing will ever cancel it")
	}
}
