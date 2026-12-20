package main

// funclen: how long a function may get.

import (
	"strings"
	"testing"
)

func TestRuleFuncLen_FindsTheGiantOnly(t *testing.T) {
	withSmallMinGoFiles(t)
	saved := funcLineCeiling
	funcLineCeiling = 10
	t.Cleanup(func() { funcLineCeiling = saved })

	root := writeFixture(t, map[string]string{
		"backend/exec/loop.go": `package exec

func (te *TaskExecutor) finalizeTurn() {
	a := 1
	b := 2
	c := 3
	d := func() {
		e := "}{ these braces are text, not structure"
		_ = e
	}
	f := 4
	g := 5
	h := 6
	i := 7
	j := 8
	_ = a
	_ = b
	_ = c
	_ = d
	_ = f
	_ = g
	_ = h
	_ = i
	_ = j
}

func short() {
	x := 1
	_ = x
}
`,
		"pkg/gate/gate.go": "package gate\n\nfunc Tiny() {}\n",
	})
	findings, checked, err := scanFunctionLength(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked != 3 {
		t.Errorf("population is the functions measured: got %d, want 3", checked)
	}
	if len(findings) != 1 || findings[0].Detail != "TaskExecutor.finalizeTurn" {
		t.Fatalf("the over-ceiling function not found (or a closure reported as its own function): %+v", findings)
	}
	if !strings.Contains(findings[0].Why, "400") && !strings.Contains(findings[0].Why, "10") {
		t.Errorf("the finding must state the ceiling it crossed: %q", findings[0].Why)
	}
	if !strings.Contains(findings[0].Key(), "TaskExecutor.finalizeTurn") {
		t.Errorf("the key must name the function, not its line: %q", findings[0].Key())
	}
}

// A tree with no function bodies at all is a walk that broke, not a codebase of declarations.
func TestRuleFuncLen_RefusesATreeWithNoFunctions(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/exec/types.go": "package exec\n\ntype TaskExecutor struct {\n\tstore *store.Store\n}\n",
	})
	if _, _, err := scanFunctionLength(root); err == nil {
		t.Fatal("a tree with no function declarations must fail the scan")
	}
}

// The independent measurement: brace depth at column zero, counted by a different mechanism than the
// AST walk, must agree about which functions are over the ceiling. The agreement is measured across
// the whole tree at a lowered ceiling, because what is being checked is that the two mechanisms
// measure the same thing. Held to the shipped ceiling, the claim would quietly stop being a check the
// moment the tree stopped carrying a function that long — which is what a cleared baseline does.
func TestFuncLen_RealTreeAgreesWithAnIndependentCount(t *testing.T) {
	root := repoRoot(t)
	const measure = 100
	saved := funcLineCeiling
	funcLineCeiling = measure
	t.Cleanup(func() { funcLineCeiling = saved })

	findings, _, err := scanFunctionLength(root)
	if err != nil {
		t.Fatalf("scanFunctionLength: %v", err)
	}
	files, err := goFiles(root)
	if err != nil {
		t.Fatalf("goFiles: %v", err)
	}
	scanned := map[string]bool{}
	for _, f := range findings {
		scanned[f.File+"|"+f.Detail] = true
	}
	counted := map[string]bool{}
	for _, rel := range files {
		for _, name := range longFuncsInFile(t, root, rel, measure) {
			counted[rel+"|"+name] = true
		}
	}
	if len(counted) == 0 {
		t.Fatalf("no function in the tree is over %d lines by the independent count — the comparison measures nothing", measure)
	}
	for key := range counted {
		if !scanned[key] {
			t.Errorf("the independent count says %s is over the ceiling; the rule did not report it", key)
		}
	}
	for key := range scanned {
		if !counted[key] {
			t.Errorf("the rule says %s is over the ceiling; the independent count did not", key)
		}
	}
}

// longFuncsInFile measures each top-level function from its `func` line to the first `}` at column 0,
// which is where gofmt puts the end of a top-level declaration.
func longFuncsInFile(t *testing.T, root, rel string, ceiling int) []string {
	t.Helper()
	lines := read(root, rel)
	var out []string
	for i := 0; i < len(lines); {
		if !strings.HasPrefix(lines[i], "func ") {
			i++
			continue
		}
		// A top-level function may also be legal written on one line, closing brace and all; there
		// is no column-0 `}` for such a body, and counting past it would read the rest of the file
		// as its length.
		if strings.HasSuffix(strings.TrimSpace(lines[i]), "}") {
			i++
			continue
		}
		end := i
		for end < len(lines) && lines[end] != "}" {
			end++
		}
		if end-i+1 > ceiling {
			out = append(out, signatureName(lines[i]))
		}
		i = end + 1
	}
	return out
}

// signatureName renders "func (te *TaskExecutor) finalizeTurn(...) {" as "TaskExecutor.finalizeTurn",
// the same label the rule keys on.
func signatureName(line string) string {
	rest := strings.TrimPrefix(line, "func ")
	recv := ""
	if strings.HasPrefix(rest, "(") {
		if end := strings.Index(rest, ")"); end >= 0 {
			inner := strings.TrimSpace(rest[1:end])
			if sp := strings.LastIndex(inner, " "); sp >= 0 {
				recv = strings.TrimSpace(inner[sp+1:])
			}
			rest = strings.TrimSpace(rest[end+1:])
		}
	}
	if paren := strings.Index(rest, "("); paren >= 0 {
		rest = rest[:paren]
	}
	if recv != "" {
		return strings.TrimPrefix(recv, "*") + "." + rest
	}
	return rest
}
