package main

// http: an HTTP decision taken outside the transport packages.

import (
	"testing"
)

func TestRuleHTTP(t *testing.T) {
	withSmallMinGoFiles(t)
	dirty := writeFixture(t, map[string]string{
		"backend/api/h.go":      "package api\n\nimport (\n\t\"net/http\"\n)\n\nvar _ = http.StatusOK\n",
		"backend/server/ok.go":  "package server\n\nimport \"net/http\"\n\nvar _ = http.StatusOK\n",
		"backend/exec/clean.go": "package exec\n\nfunc Nop() {}\n",
	})
	findings, checked, err := scanHTTP(dirty)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked != 3 {
		t.Errorf("population wrong: %d", checked)
	}
	if len(findings) != 1 || findings[0].File != "backend/api/h.go" {
		t.Fatalf("http violation in a domain package not found: %+v", findings)
	}
	if findings[0].Why == "" {
		t.Error("a new violation must explain itself, not just point at a file")
	}

	clean := writeFixture(t, map[string]string{
		"backend/server/ok.go":  "package server\n\nimport \"net/http\"\n\nvar _ = http.StatusOK\n",
		"backend/exec/clean.go": "package exec\n\nfunc Nop() {}\n",
	})
	if findings, _, err := scanHTTP(clean); err != nil || len(findings) != 0 {
		t.Fatalf("clean tree reported violations: %+v (%v)", findings, err)
	}
}
