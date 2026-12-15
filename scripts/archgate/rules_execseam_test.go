package main

// execseam: what a collaborator may hold.

import (
	"strings"
	"testing"
)

// collaboratorFixture holds every shape the protocol prescribes, and none it forbids.
const collaboratorFixture = `package exec

import "sync"

type TaskExecutor struct {
	taskMu sync.Mutex
	tasks  map[string]*executionState
}

func (te *TaskExecutor) runningState(taskID string) *executionState {
	te.taskMu.Lock()
	defer te.taskMu.Unlock()
	return te.tasks[taskID]
}

type executionState struct {
	sandboxMu sync.Mutex
	sandbox   func() sandboxState
}

func (s *executionState) setSandbox(sb sandboxState) {
	s.sandboxMu.Lock()
	defer s.sandboxMu.Unlock()
}

type mergeOrchestrator struct {
	store        *store.Store
	runningState func(taskID string) *executionState
	lockWorktree func(taskID string) func()
	commitDone   struct {
		mu    sync.Mutex
		tasks map[string]struct{}
	}
}

func newMergeOrchestrator(store *store.Store, lock func(string) func()) *mergeOrchestrator {
	return &mergeOrchestrator{store: store, lockWorktree: lock}
}

func (m *mergeOrchestrator) withWorktreeLocked(taskID string, run func()) {
	release := m.lockWorktree(taskID)
	defer release()
	run()
}
`

func TestRuleExecSeam_FindsEachForbiddenShape(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"backend/exec/collaborator.go": `package exec

import "sync"

type badCollaborator struct {
	te         *TaskExecutor
	shared     *sync.RWMutex
	newRunning func(te *TaskExecutor) *executionState
}

func newBadCollaborator(te *TaskExecutor, taskMu *sync.Mutex) *badCollaborator {
	return nil
}

func giveMeTheLock() *sync.Mutex { return nil }

func (c *badCollaborator) run(taskID string) {
	c.te.taskMu.Lock()
	defer c.te.taskMu.Unlock()
	_ = c.te.tasks[taskID]
}

type secondStateCopy struct {
	sandboxMu sync.Mutex
}
`,
		"backend/exec/clean.go": collaboratorFixture,
	})
	findings, checked, err := scanExecSeam(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked < 15 {
		t.Errorf("population is the fields and parameters examined: got %d", checked)
	}
	got := details(findings)
	for _, want := range []string{
		"badCollaborator.te holds *TaskExecutor",
		"badCollaborator.shared is a *sync.RWMutex field",
		"badCollaborator.newRunning holds func(*TaskExecutor)",
		"newBadCollaborator takes *TaskExecutor",
		"newBadCollaborator takes *sync.Mutex",
		"newBadCollaborator reaches taskMu",
		"giveMeTheLock returns *sync.Mutex",
		"badCollaborator.run reaches taskMu",
		"secondStateCopy.sandboxMu is a copy of the executionState lock",
	} {
		if !contains(got, want) {
			t.Errorf("forbidden shape not reported: %q (got %v)", want, got)
		}
	}
	// The prescribed shapes are not violations, and one false accusation per release func is how a
	// rule like this gets switched off.
	for _, g := range got {
		for _, prescribed := range []string{"lockWorktree", "commitDone", "setSandbox", "withWorktreeLocked", "runningState", "mergeOrchestrator", "store"} {
			if strings.Contains(g, prescribed) {
				t.Errorf("prescribed shape reported: %q (all findings %v)", g, got)
			}
		}
	}
	// One finding per shape, not one per line: the same lock taken twice in one function is one breach.
	if len(got) != 9 {
		t.Errorf("want one finding per forbidden shape, got %d: %v", len(got), got)
	}
}

// The owner of a lock may take it. executionState owns sandboxMu and TaskExecutor owns taskMu, and
// their own methods are spread over fifteen files, so the exemption follows the receiver.
func TestRuleExecSeam_TheOwnersMayReachTheirOwnLocks(t *testing.T) {
	root := writeFixture(t, map[string]string{"backend/exec/clean.go": collaboratorFixture})
	findings, checked, err := scanExecSeam(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("the executor and its own state reported for using their own locks: %+v", findings)
	}
	if checked == 0 {
		t.Fatal("the scan examined no fields or parameters")
	}
}

// A package the rule cannot read must fail the run: an empty backend/exec would otherwise report the
// two baselined exemptions as the whole truth.
func TestRuleExecSeam_RefusesAPackageItCannotRead(t *testing.T) {
	withSmallMinGoFiles(t)
	missing := writeFixture(t, map[string]string{"backend/api/a.go": "package api\n\nfunc Nop() {}\n"})
	if _, _, err := scanExecSeam(missing); err == nil {
		t.Fatal("a tree with no backend/exec must fail the scan")
	}

	broken := writeFixture(t, map[string]string{
		"backend/exec/clean.go":  collaboratorFixture,
		"backend/exec/broken.go": "package exec\n\ntype oops struct {\n\tte *TaskExecutor\n",
	})
	if _, _, err := scanExecSeam(broken); err == nil {
		t.Fatal("a file that does not parse must fail the scan, not be skipped")
	}
}
