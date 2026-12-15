package main

// env: an environment read below startup.

import (
	"strings"
	"testing"
)

func TestRuleEnv(t *testing.T) {
	withSmallMinGoFiles(t)
	dirty := writeFixture(t, map[string]string{
		"backend/sandbox/dz.go": "package sandbox\n\nimport \"os\"\n\nfunc On() bool { return os.Getenv(\"DANGER_ZONE\") == \"1\" }\n",
		"backend/store/ok.go":   "package store\n\nfunc Nop() {}\n",
	})
	findings, _, err := scanEnv(dirty)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(findings) != 1 {
		t.Fatalf("call-time env read not found: %+v", findings)
	}
	// The key names the variable, so two variables in one file are two entries and cannot merge.
	if !strings.Contains(findings[0].Key(), "DANGER_ZONE") {
		t.Errorf("baseline key must name the variable, got %q", findings[0].Key())
	}

	clean := writeFixture(t, map[string]string{
		"backend/store/ok.go": "package store\n\nfunc Nop() {}\n",
		"main.go":             "package main\n\nimport \"os\"\n\nvar _ = os.Getenv(\"MIKE_PORT\")\n",
	})
	if findings, _, err := scanEnv(clean); err != nil || len(findings) != 0 {
		t.Fatalf("the resolution points themselves must be allowed: %+v (%v)", findings, err)
	}
}
