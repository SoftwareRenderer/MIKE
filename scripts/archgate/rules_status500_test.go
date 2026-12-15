package main

// status500: a status chosen from an error outside the transport helpers.

import (
	"strings"
	"testing"
)

// The 500 rule must find the echo in both shapes it appears in, and must not flag the two shapes that are
// deliberate: a literal "internal error", and a 4xx whose sentence is written for the caller.
func TestRuleStatus500(t *testing.T) {
	withSmallMinGoFiles(t)
	dirty := writeFixture(t, map[string]string{
		"backend/api/a.go": "package api\n\n" +
			"func (h *H) A() {\n\thtputil.JSONError(w, http.StatusInternalServerError, err.Error())\n}\n\n" +
			"func (h *H) B() {\n\thtputil.JSONError(w, http.StatusInternalServerError,\n\t\tfmt.Sprintf(\"get children: %v\", err))\n}\n",
		"backend/api/b.go": "package api\n\n" +
			"func (h *H) C() {\n\thtputil.JSONError(w, http.StatusInternalServerError, \"internal error\")\n}\n\n" +
			"func (h *H) D() {\n\thtputil.JSONError(w, http.StatusBadRequest, fmt.Sprintf(\"invalid path %v\", err))\n}\n\n" +
			"func (h *H) E() {\n\thtputil.JSONError(w, http.StatusInternalServerError, fmt.Sprintf(\"limit %v\", limit))\n}\n",
	})
	findings, checked, err := scanStatusEcho(dirty)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(findings) != 2 {
		t.Fatalf("want the two echoes (same-line and continued), got %+v", findings)
	}
	if checked != 5 {
		t.Errorf("population = %d, want 5 status responses examined", checked)
	}
	for _, f := range findings {
		if !strings.Contains(f.Detail, "err") {
			t.Errorf("detail %q must name the echoed value", f.Detail)
		}
	}
}

// A rule that stopped matching prints the same "0 violations" as a clean codebase, so the
// population is asserted separately from the count.
func TestRuleStatus500_ReportsItsPopulation(t *testing.T) {
	withSmallMinGoFiles(t)
	clean := writeFixture(t, map[string]string{
		"backend/api/a.go": "package api\n\nfunc (h *H) A() {\n\thtputil.Fail(w, err, \"get task\", \"task not found\")\n}\n",
	})
	findings, checked, err := scanStatusEcho(clean)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("httputil.Fail is the answer this rule asks for, so it must not be flagged: %+v", findings)
	}
	if checked != 0 {
		t.Fatalf("population = %d, want 0 for a tree with no JSONError call", checked)
	}
	if _, _, err := scanStatusEcho(repoRoot(t)); err != nil {
		t.Fatalf("scan the real tree: %v", err)
	}
}
