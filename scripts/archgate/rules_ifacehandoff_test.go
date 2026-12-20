package main

import (
	"strings"
	"testing"
)

// --- ifacehandoff ------------------------------------------------------------
//
// `func (s *Store) RawSQL() RawSQL { return s }` was the shape that motivated this rule: one accessor,
// one interface, and a copy of the same three methods declared again in the package that took the
// result. Zero baseline, so both directions have to be proven.

const ifaceHandoffTree = `package store

// Scheduler is a same-package interface, so returning the receiver as it is what the rule refuses.
type Scheduler interface {
	Schedule()
}

// State is a struct: returning the receiver as a struct is a conversion, not a handoff.
type State struct{}

type Store struct{ next Scheduler; count int }

func (s *Store) Schedule() {}

`

func TestIfaceHandoff_CatchesTheAccessor(t *testing.T) {
	root := writeTree(t, map[string]string{
		// The two shapes the same method is written in.
		"backend/store/one.go": ifaceHandoffTree + `
func (s *Store) AsScheduler() Scheduler { return s }
`,
		"backend/store/two.go": ifaceHandoffTree + `
func (s *Store) AsScheduler() Scheduler {
	return s
}
`,
	})
	findings, checked, err := scanInterfaceHandoff(root)
	if err != nil {
		t.Fatalf("scanInterfaceHandoff: %v", err)
	}
	if checked != 2 {
		t.Errorf("examined %d single-return methods, want 2", checked)
	}
	if len(findings) != 2 {
		t.Fatalf("a receiver handed out as its own package's interface went unreported: %v", details(findings))
	}
	for _, f := range findings {
		if !strings.Contains(f.Detail, "Scheduler") {
			t.Errorf("the finding does not name the interface: %q", f.Detail)
		}
	}
}

// The neighbouring shapes are not this one. A method that returns somebody else's value answers what
// the object holds, not what it is; an interface from another package is that package's own contract,
// which is where the rule wants the declaration to live; and a function with no receiver hands out a
// value it built.
func TestIfaceHandoff_LeavesTheNeighbouringShapesAlone(t *testing.T) {
	root := writeTree(t, map[string]string{
		"backend/store/a.go": ifaceHandoffTree + `
func (s *Store) Pick() Scheduler { return s.next }

func (s *Store) Count() int { return s.count }

func (s *Store) Both() Scheduler {
	_ = s.next
	return s
}

func NewScheduler() Scheduler { return &Store{} }

func (s *Store) Reader() io.Reader { return s }
`,
		"backend/other/b.go": `package other

type Scheduler interface{ Schedule() }
`,
	})
	findings, checked, err := scanInterfaceHandoff(root)
	if err != nil {
		t.Fatalf("scanInterfaceHandoff: %v", err)
	}
	// Three: Pick, Count and Reader. `Both` is a two-statement body, and `NewScheduler` has no
	// receiver, so neither is the shape — and neither counts as examined.
	if checked != 3 {
		t.Errorf("examined %d single-return methods, want 3 — the matcher is narrowing", checked)
	}
	if len(findings) != 0 {
		t.Errorf("a neighbouring shape was reported: %v", details(findings))
	}
}

// A rule whose matcher stopped matching prints the same clean line as a tree with nothing to fix.
func TestIfaceHandoff_RefusesToReportCleanWhenItSeesNothing(t *testing.T) {
	root := writeTree(t, map[string]string{
		"backend/a/quiet.go": "package a\n\nfunc f() int {\n\tx := 1\n\treturn x\n}\n",
	})
	if _, _, err := scanInterfaceHandoff(root); err == nil {
		t.Fatal("the rule reported clean over a tree with no single-return method at all")
	}
}
