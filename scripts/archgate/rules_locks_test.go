package main

// locks: a hand-written keyed lock table outside pkg/keylock.

import (
	"strings"
	"testing"
)

func TestRuleLockTables(t *testing.T) {
	withSmallMinGoFiles(t)
	dirty := writeFixture(t, map[string]string{
		"backend/git/w.go":  "package git\n\ntype WorktreeManager struct {\n\tstashMu  sync.Map\n\tdiffCache sync.Map\n}\n",
		"backend/exec/e.go": "package exec\n\ntype TaskExecutor struct {\n\tmu sync.Mutex\n}\n",
	})
	findings, _, err := scanLockTables(dirty)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(findings) != 1 || !strings.Contains(findings[0].Detail, "stashMu") {
		t.Fatalf("keyed lock table not found: %+v", findings)
	}
	// A plain sync.Mutex and a non-lock sync.Map are not keyed tables; flagging them would bury the
	// six that matter, which is how a rule gets ignored.
	if contains(details(findings), "diffCache") || contains(details(findings), " mu ") {
		t.Fatalf("non-lock fields flagged: %+v", findings)
	}
}
