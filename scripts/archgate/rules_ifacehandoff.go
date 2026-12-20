package main

// The interface-handoff rule.
//
// `func (s *Store) RawSQL() RawSQL { return s }` says nothing the type does not already say, and it
// costs the reader three things: a method to find, an interface to follow, and a second place the same
// method set is spelled when the package that consumes it declares its own copy (which it must, or it
// imports the provider for a type it only calls). Such an accessor exists only to hand the receiver to
// somebody else wearing an interface, so the shape is refused rather than carried.
//
// What the rule looks for is exactly that: a method whose entire body is `return <its own receiver>`
// and whose single result is an interface declared in the same package. A method that returns a value
// of a same-package interface (a factory, a narrowed view of a field) answers a different question and
// is left alone, and an interface declared in another package is that package's own contract, which is
// the shape this rule wants instead.
//
// Zero baseline: nothing in the tree does this today.

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// reIfaceDecl matches a package-level interface declaration.
var reIfaceDecl = regexp.MustCompile(`^type\s+([A-Za-z_]\w*)\s+interface\s*\{`)

// reMethodDecl matches a method with one result and no parenthesised type in the parameter list —
// enough of a signature to know the receiver's name and the result's type, which is all this rule
// reads. A method it cannot parse is a method it does not examine, which is why the population is
// reported: a rule that stopped parsing prints the same clean line as a tree with nothing to fix.
var reMethodDecl = regexp.MustCompile(`^func \(([a-z_]\w*) [^)]+\) [A-Za-z_]\w*\([^)]*\) (\*?[A-Za-z_][\w.]*) \{(.*)$`)

// reReturnOnly is a whole body of one return of a single expression.
var reReturnOnly = regexp.MustCompile(`^return ([\w.]+)$`)

func scanInterfaceHandoff(root string) ([]Finding, int, error) {
	files, err := goFiles(root)
	if err != nil {
		return nil, 0, err
	}

	// Interfaces by package directory: the pairing this rule refuses is a method and an interface
	// that share a package. Anything else is another package's contract.
	ifaces := map[string]map[string]bool{}
	for _, rel := range files {
		for _, line := range read(root, rel) {
			m := reIfaceDecl.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			dir := path.Dir(rel)
			if ifaces[dir] == nil {
				ifaces[dir] = map[string]bool{}
			}
			ifaces[dir][m[1]] = true
		}
	}

	var out []Finding
	checked := 0
	for _, rel := range files {
		lines := read(root, rel)
		dir := path.Dir(rel)
		for i, line := range lines {
			m := reMethodDecl.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			receiver, result, body := m[1], strings.TrimPrefix(m[2], "*"), strings.TrimSpace(m[3])
			if body == "" {
				body = oneLineBody(lines, i)
			} else {
				body = strings.TrimSpace(strings.TrimSuffix(body, "}"))
			}
			returned := reReturnOnly.FindStringSubmatch(body)
			if returned == nil {
				continue
			}
			checked++
			if returned[1] != receiver || !ifaces[dir][result] {
				continue
			}
			out = append(out, Finding{
				File: rel, Line: i + 1,
				Detail: "returns its receiver as the same-package interface " + result,
				Why: "the accessor adds an interface to find and a second spelling of the method set; " +
					"let callers take the concrete type, or declare the methods they need where they are used",
			})
		}
	}
	if checked == 0 {
		return nil, 0, fmt.Errorf("no method of the form `func (x T) M() R { return e }` under %s — the matcher is blind, not the tree", root)
	}
	return out, checked, nil
}

// oneLineBody returns the single statement of a body opened on the declaration line and closed two
// lines down, or "" for any method whose body is longer than that.
func oneLineBody(lines []string, decl int) string {
	if decl+2 >= len(lines) {
		return ""
	}
	if strings.TrimSpace(lines[decl+2]) != "}" {
		return ""
	}
	return strings.TrimSpace(lines[decl+1])
}
