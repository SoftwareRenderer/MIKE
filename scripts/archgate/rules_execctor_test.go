package main

// execctor: who may build the executor's literal.

import (
	"testing"
)

// executorFixture is the one construction the protocol allows: the constructor's own literal.
const executorFixture = `package exec

type TaskExecutor struct {
	store *store.Store
}

type Deps struct {
	store *store.Store
}

func NewTaskExecutor(deps Deps) *TaskExecutor {
	return &TaskExecutor{store: deps.store}
}
`

func TestRuleExecCtor_FindsALiteralOutsideTheConstructor(t *testing.T) {
	withSmallMinGoFiles(t)
	dirty := writeFixture(t, map[string]string{
		"backend/exec/executor.go": executorFixture,
		// A test that hand-builds the struct is the same bypass as one in production: it exercises a
		// TaskExecutor the server never runs, with whatever the constructor sets left unset.
		"backend/exec/thing_test.go": `package exec

func newThing() *TaskExecutor { return &TaskExecutor{} }

func newOtherThing() *TaskExecutor {
	e := &TaskExecutor{}
	f := &TaskExecutor{}
	return []*TaskExecutor{e, f}[0]
}
`,
		"backend/server/wire.go": `package server

import "mike/backend/exec"

func wire() *exec.TaskExecutor { return &exec.TaskExecutor{} }
`,
	})
	findings, checked, err := scanExecutorConstruction(dirty)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked != 5 {
		t.Errorf("population is the tree's literals: got %d, want 5", checked)
	}
	if len(findings) != 3 {
		t.Fatalf("literal outside the constructor not found: %+v", findings)
	}
	for _, want := range []string{"newThing|x1", "newOtherThing|x2", "wire|x1"} {
		if !contains(details(findings), want) {
			t.Errorf("missing finding %q in %v", want, details(findings))
		}
	}
	for _, f := range findings {
		if f.Why == "" {
			t.Errorf("a new violation must name the constructor to use: %+v", f)
		}
	}
	if findings[0].File == "backend/exec/executor.go" {
		t.Errorf("the constructor itself was reported: %+v", findings)
	}

	clean := writeFixture(t, map[string]string{
		"backend/exec/executor.go": executorFixture,
		"backend/server/wire.go": `package server

import "mike/backend/exec"

func wire() *exec.TaskExecutor { return exec.NewTaskExecutor(exec.Deps{}) }
`,
	})
	findings, checked, err = scanExecutorConstruction(clean)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("the constructor and its callers are the protocol, not violations: %+v", findings)
	}
	if checked != 1 {
		t.Errorf("the constructor's own literal must still be counted: got %d, want 1", checked)
	}
}

// A tree with no literal at all is a matcher that stopped recognising one — the empty baseline would
// otherwise read as clean code forever.
func TestRuleExecCtor_RefusesATreeWithNoLiteral(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/exec/executor.go": "package exec\n\ntype TaskExecutor struct {\n\tstore *store.Store\n}\n",
		"backend/api/a.go":         "package api\n\nfunc Nop() {}\n",
	})
	if _, _, err := scanExecutorConstruction(root); err == nil {
		t.Fatal("a tree with no TaskExecutor literal must fail the scan, not pass it")
	}
}
