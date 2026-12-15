package main

// ctxroot: the register of base contexts. Both blindness modes are pinned, and so is the
// subtler one this rule was rewritten to catch — a second context.Background() inside a function
// that is already classified.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuleCtxRoot_CountsSitesAndFlagsUnclassified(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/a/a.go": `package a

import "context"

func Root() { _ = context.Background() }

func TwoSites() {
	ctx := context.Background()
	_ = ctx
	_ = context.TODO()
}

func Unclassified() { _ = context.Background() }
`,
		"backend/a/b.go": `package a

type T struct{}

func (T) Method() { _ = context.Background() }
`,
	})
	baseline := []string{
		"backend/a/a.go|Root|root|x1",
		"backend/a/a.go|TwoSites|detached|x2",
		"backend/a/b.go|T.Method|root|x1",
	}
	if err := WriteBaseline(filepath.Join(root, BaselinePath("ctxroot")), toFindings(baseline)); err != nil {
		t.Fatalf("write baseline: %v", err)
	}

	findings, checked, err := scanContextRoots(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked == 0 {
		t.Fatal("no files examined")
	}
	cmp := Compare(findings, mustBaseline(t, filepath.Join(root, BaselinePath("ctxroot"))))
	if len(cmp.New) != 1 || !strings.Contains(cmp.New[0].Detail, "Unclassified|unclassified|x1") {
		t.Fatalf("want exactly the unclassified site flagged, got new=%v", details(cmp.New))
	}
	if !strings.Contains(cmp.New[0].Why, "root|detached|legacy") {
		t.Errorf("the finding must name the vocabulary it needs, got %q", cmp.New[0].Why)
	}
	if len(cmp.Stale) != 0 {
		t.Fatalf("classified sites must keep their entries alive, got stale=%v", cmp.Stale)
	}
	// The count is part of the identity: TwoSites has two base contexts and its entry says x2.
	if !contains(details(findings), "TwoSites|detached|x2") {
		t.Fatalf("want the two-site function reported with its count, got %v", details(findings))
	}
}

func TestRuleCtxRoot_OneMoreContextInAClassifiedFunctionIsAFinding(t *testing.T) {
	withSmallMinGoFiles(t)
	write := func(body string) string {
		return writeFixture(t, map[string]string{
			"backend/a/a.go": "package a\n\nimport \"context\"\n\nfunc Root() {\n" + body + "}\n",
		})
	}
	root := write("\t_ = context.Background()\n")
	if err := WriteBaseline(filepath.Join(root, BaselinePath("ctxroot")),
		toFindings([]string{"backend/a/a.go|Root|root|x1"})); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	clean := func(r string) Comparison {
		t.Helper()
		f, _, err := scanContextRoots(r)
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		return Compare(f, mustBaseline(t, filepath.Join(r, BaselinePath("ctxroot"))))
	}
	if cmp := clean(root); len(cmp.New) != 0 || len(cmp.Stale) != 0 {
		t.Fatalf("fixture must start clean: new=%v stale=%v", details(cmp.New), cmp.Stale)
	}

	grown := write("\t_ = context.Background()\n\t_ = context.Background()\n")
	if err := WriteBaseline(filepath.Join(grown, BaselinePath("ctxroot")),
		toFindings([]string{"backend/a/a.go|Root|root|x1"})); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	cmp := clean(grown)
	if len(cmp.New) != 1 || !strings.Contains(cmp.New[0].Detail, "|x2") {
		t.Fatalf("a second base context in a classified function must be a finding, got new=%v", details(cmp.New))
	}
	if len(cmp.Stale) != 1 {
		t.Fatalf("and its x1 entry must read as stale, got %v", cmp.Stale)
	}
}

func TestRuleCtxRoot_RefusesAMalformedRegister(t *testing.T) {
	withSmallMinGoFiles(t)
	for name, line := range map[string]string{
		"missing count":  "backend/a/a.go|Root|root",
		"unknown reason": "backend/a/a.go|Root|because|x1",
		"wrong shape":    "backend/a/a.go|root|x1|extra",
	} {
		t.Run(name, func(t *testing.T) {
			root := writeFixture(t, map[string]string{
				"backend/a/a.go": "package a\n\nimport \"context\"\n\nfunc Root() { _ = context.Background() }\n",
			})
			path := filepath.Join(root, BaselinePath("ctxroot"))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(line+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := scanContextRoots(root); err == nil {
				t.Fatalf("entry %q must refuse the run — a register that accepts a line it cannot read "+
					"will silently stop classifying the site it names", line)
			}
		})
	}
}

func TestCtxRootRealRegister_IsCompleteAndNamesRealFunctions(t *testing.T) {
	root := repoRoot(t)
	findings, _, err := scanContextRoots(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(findings) < 20 {
		t.Fatalf("the register holds %d entries; Phase 0 measured 46 base contexts across the tree and the "+
			"register holds 26 today (a thread of a context through a boundary retires its entry), so a count "+
			"this small means the matcher stopped seeing them", len(findings))
	}
	for _, f := range findings {
		if strings.Contains(f.Detail, "unclassified") {
			t.Errorf("%s is not classified — every base context must be root, detached or legacy", f.Location())
		}
		if strings.Contains(f.Detail, "<file>") {
			t.Errorf("%s: a base context outside any function body is reported as <file>; the register must name "+
				"where it lives", f.Location())
		}
	}
	var legacy, rootCtx, detached int
	for _, f := range findings {
		switch {
		case strings.Contains(f.Detail, "|legacy|"):
			legacy++
		case strings.Contains(f.Detail, "|root|"):
			rootCtx++
		case strings.Contains(f.Detail, "|detached|"):
			detached++
		}
	}
	if legacy == 0 {
		t.Fatal("no legacy entries: the register claims every base context is justified, which is not what " +
			"Phase 0 measured (F1.2 and F1.3 both found sites where a caller has a context and does not pass one)")
	}
	t.Logf("base contexts: root=%d detached=%d legacy=%d", rootCtx, detached, legacy)
}

// toFindings builds findings from baseline keys ("file|detail"), which is how a test states the register
// it wants without hand-writing the Finding struct at every case.
func toFindings(keys []string) []Finding {
	out := make([]Finding, 0, len(keys))
	for _, k := range keys {
		file, detail, _ := strings.Cut(k, "|")
		if rest := strings.TrimPrefix(k, file+"|"); rest != detail {
			detail = rest
		}
		out = append(out, Finding{File: file, Detail: detail})
	}
	return out
}

func mustBaseline(t *testing.T, path string) map[string]bool {
	t.Helper()
	m, err := LoadBaseline(path)
	if err != nil {
		t.Fatalf("load baseline %s: %v", path, err)
	}
	return m
}
