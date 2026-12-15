package main

// Tests for the gate itself. A ratchet has two failure modes and both are tested: it lets a new
// violation through, and it stops matching so that a real violation reads as clean. The second is
// the one that survives review, so every rule is pinned from both sides — a planted violation must be
// found, a clean fixture must produce nothing, and a rule that reports the shape the protocol prescribes
// is the rule someone deletes.

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// withSmallMinGoFiles lets a fixture tree pass the anti-blindness guard. Production refuses a scan
// that sees fewer than minGoFiles files; a three-file fixture is exactly what the guard rejects, so
// detection tests opt out and one test below pins the guard itself.
func withSmallMinGoFiles(t *testing.T) {
	t.Helper()
	saved := minGoFiles
	minGoFiles = 1
	t.Cleanup(func() { minGoFiles = saved })
}

// writeFixture lays out a fake repo root from a path→content map.
func writeFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return root
}

func details(findings []Finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Detail)
	}
	return out
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if strings.Contains(h, needle) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// The baseline mechanism: both directions, because a stale baseline is the silent half.
// ---------------------------------------------------------------------------

func TestCompare_FlagsNewViolation(t *testing.T) {
	baseline := map[string]bool{"a.go|imports \"net/http\"": true}
	findings := []Finding{
		{File: "a.go", Detail: `imports "net/http"`},
		{File: "b.go", Detail: `imports "net/http"`},
	}
	cmp := Compare(findings, baseline)
	if len(cmp.New) != 1 || cmp.New[0].File != "b.go" {
		t.Fatalf("new violation not isolated: %+v", cmp.New)
	}
	if len(cmp.Stale) != 0 {
		t.Fatalf("nothing should be stale: %v", cmp.Stale)
	}
}

func TestCompare_FlagsStaleBaselineEntry(t *testing.T) {
	// The violation is repaired but the baseline is not regenerated: a gate that only looked for
	// additions would print "clean" and quietly keep room for the violation to come back.
	baseline := map[string]bool{"a.go|imports \"net/http\"": true}
	cmp := Compare([]Finding{}, baseline)
	if len(cmp.Stale) != 1 {
		t.Fatalf("stale baseline entry not reported: %+v", cmp)
	}
	if len(cmp.New) != 0 {
		t.Fatalf("no new violation expected: %v", cmp.New)
	}
}

func TestCompare_KeyIgnoresLineNumbers(t *testing.T) {
	// An edit above a violation moves its line and must not churn the baseline: churn gets
	// regenerated wholesale, and that is when the ratchet stops holding.
	baseline := map[string]bool{"a.go|keyed lock table stashMu": true}
	moved := []Finding{{File: "a.go", Line: 4000, Detail: "keyed lock table stashMu"}}
	if cmp := Compare(moved, baseline); len(cmp.New) != 0 || len(cmp.Stale) != 0 {
		t.Fatalf("line move must not change the verdict: %+v", cmp)
	}
}

func TestBaselineRoundTrip(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, BaselinePath("demo"))
	findings := []Finding{
		{File: "z.go", Detail: "second"},
		{File: "a.go", Detail: "first"},
		{File: "a.go", Detail: "first"}, // duplicate: the same violation seen twice
	}
	if err := WriteBaseline(path, findings); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := LoadBaseline(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("expected 2 deduplicated keys, got %d: %v", len(loaded), loaded)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "never by adding to it") {
		t.Errorf("baseline header must state its own rule, or someone will hand-edit it: %s", raw)
	}
	if cmp := Compare(findings, loaded); len(cmp.New) != 0 || len(cmp.Stale) != 0 {
		t.Errorf("a baseline written from findings must compare clean: %+v", cmp)
	}
}

// ---------------------------------------------------------------------------
// Wiring and the walker guard.
// ---------------------------------------------------------------------------

func TestGoFiles_RefusesABrokenWalk(t *testing.T) {
	root := writeFixture(t, map[string]string{"backend/one.go": "package backend\n"})
	if _, err := goFiles(root); err == nil || !strings.Contains(err.Error(), "refusing to report clean") {
		t.Fatalf("a walk that finds one file must fail, not report clean: %v", err)
	}
}

func TestGoFiles_SkipsWorktreesAndTestFiles(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/a.go":                   "package backend\n",
		"backend/a_test.go":              "package backend\n",
		"backend/.worktrees/x/b.go":      "package x\n",
		"backend/testdata/c.go":          "package c\n",
		"frontend/src/node_modules/d.go": "package d\n",
		"main.go":                        "package main\n",
	})
	files, err := goFiles(root)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	got := strings.Join(files, ",")
	if strings.Contains(got, "_test.go") || strings.Contains(got, ".worktrees") ||
		strings.Contains(got, "testdata") || strings.Contains(got, "node_modules") {
		t.Fatalf("scanner walked a tree it must skip: %v", files)
	}
	if len(files) != 2 {
		t.Fatalf("expected backend/a.go and main.go, got %v", files)
	}
}

func TestSelectRules_UnknownNameIsAnError(t *testing.T) {
	// A typo in `make test-archgate -rule envv` must not run zero rules and exit 0.
	if _, err := selectRules(rules, "envv"); err == nil {
		t.Fatal("unknown rule name accepted")
	}
	if got, err := selectRules(rules, ""); err != nil || len(got) != len(rules) {
		t.Fatalf("empty selection must mean all rules: %v %v", got, err)
	}
}

// -v is how a baselined violation is repaired, so it has to say where it is. A listing of keys alone
// sends the reader to grep, and a violation they cannot locate is a violation that stays baselined.
func TestRun_VerboseListsBaselinedViolationsWithTheirLocation(t *testing.T) {
	withSmallMinGoFiles(t)
	dir := writeFixture(t, map[string]string{
		"backend/echo.go": "package exec\n\nimport \"net/http\"\n\nfunc h(w http.ResponseWriter) {\n" +
			"\tJSONError(w, http.StatusInternalServerError, err.Error())\n}\n",
		"backend/other.go":                        "package exec\n\nfunc unused() {}\n",
		"scripts/archgate/baseline/status500.txt": "backend/echo.go|500 echoes err\n",
	})

	out := captureStdout(t, func() { run(Options{Rule: "status500", Verbose: true, Root: dir}) })
	if !regexp.MustCompile(`backend/echo\.go:[0-9]+`).MatchString(out) {
		t.Errorf("-v must print file:line so a baselined violation can be opened; got:\n%s", out)
	}
}

// captureStdout runs fn with os.Stdout redirected to a pipe.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(r)
		done <- string(raw)
	}()
	fn()
	w.Close()
	os.Stdout = old
	return <-done
}

func TestRun_IsIdempotentAgainstTheRealTree(t *testing.T) {
	root := repoRoot(t)
	for _, rule := range rules {
		findings, checked, err := rule.Scan(root)
		if err != nil {
			t.Fatalf("%s: %v", rule.Name, err)
		}
		if checked == 0 {
			t.Fatalf("%s examined nothing", rule.Name)
		}
		baselinePath := filepath.Join(root, BaselinePath(rule.Name))
		baseline, err := LoadBaseline(baselinePath)
		if err != nil {
			t.Fatalf("%s: no baseline at %s (%v) — run -update", rule.Name, baselinePath, err)
		}
		if cmp := Compare(findings, baseline); len(cmp.New) != 0 || len(cmp.Stale) != 0 {
			t.Errorf("%s: baseline out of date (new=%d stale=%d) — re-run -update and read the diff",
				rule.Name, len(cmp.New), len(cmp.Stale))
		}
	}
}

// countRegistrations is the independent grep: it counts the registration call, not the pattern shape,
// so it cannot share a bug with the scanner's matcher.
func countRegistrations(t *testing.T, root string) int {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, "backend", "server", "routes.go"))
	if err != nil {
		t.Fatal(err)
	}
	return len(regexp.MustCompile(`s\.mux\.Handle`).FindAllIndex(body, -1))
}

// TestMeasuredNumbersAgreeWithTheReview locks the tool to the Phase 0 measurements, so a matcher that
// drifts away from the tree it describes fails here rather than shrinking the register silently.
// The numbers and where they diverge from the original claims are in TODO.md, "0. Validate the findings".
func TestMeasuredNumbersAgreeWithTheReview(t *testing.T) {
	root := repoRoot(t)

	// What `grep -c 's\.mux\.Handle' backend/server/routes.go` answers: the verb-carrying routes plus
	// the extensions file subtree. The frontend is served behind this mux, so it is no longer a subtree.
	// A new registration moves this number and nothing else here.
	const routeRegistrations = 144
	if routes, checked, err := scanRoutes(root); err != nil {
		t.Fatalf("scanRoutes: %v", err)
	} else if checked != routeRegistrations {
		t.Fatalf("routes.go holds %d registrations by this test's count; the scanner examined %d", routeRegistrations, checked)
	} else if n := countRegistrations(t, root); n != checked {
		t.Fatalf("the file has %d s.mux.Handle lines but the scanner counted %d — the matcher is blind to a shape", n, checked)
	} else if len(routes) == 0 {
		t.Fatal("no route findings at all")
	}

	// The rule finds exactly pkg/bridge/agent's hand-rolled table — a different process with a
	// stdio-only lifetime, and migrating it would re-sign a committed binary for no behavioural gain.
	// That is why it stays a baselined exception rather than a silent absence. A new table lands here.
	tables, _, err := scanLockTables(root)
	if err != nil {
		t.Fatalf("locks: %v", err)
	}
	if len(tables) != 1 || !strings.Contains(details(tables)[0], "fileLocks") {
		t.Fatalf("expected only pkg/bridge/agent's fileLocks to be a hand-rolled keyed table, got %d: %v",
			len(tables), details(tables))
	}

	// F19: exactly one GET writes state, and it is the done-diff snapshot.
	writes, _, err := scanCancellableWrites(root)
	if err != nil {
		t.Fatalf("writeselect: %v", err)
	}
	if len(writes) == 0 || !contains(details(writes), "MaterializeDoneTaskDiff") {
		t.Fatalf("the one writable GET is %s: %v", "GET .../tasks/{id}/diff", details(writes))
	}

	// F9: no app-stream event is unreferenced by the frontend.
	events, vocabulary, err := scanWSEvents(root)
	if err != nil {
		t.Fatalf("wsevents: %v", err)
	}
	if vocabulary < 20 {
		t.Fatalf("app-stream vocabulary shrank to %d constants", vocabulary)
	}
	if len(events) != 0 {
		t.Fatalf("drift appeared between the Go events and the frontend: %v", details(events))
	}

	// The HTTP twin of the check above: no registered /api route is uncalled. Its population is the
	// routes carrying a verb — every registration above but the 1 file subtree.
	uncalled, apiRoutes, err := scanAPIRoutes(root)
	if err != nil {
		t.Fatalf("apiroutes: %v", err)
	}
	if apiRoutes != routeRegistrations-1 {
		t.Fatalf("apiroutes examined %d routes; the route table registers %d and 1 is a file subtree",
			apiRoutes, routeRegistrations)
	}
	if len(uncalled) != 0 {
		t.Fatalf("a route with no caller came back: %v", details(uncalled))
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	// Tests run with the package directory as the working directory.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "backend", "server", "routes.go")); err != nil {
		t.Fatalf("the real-tree rules read the repository, and %s holds no routes.go: %v", root, err)
	}
	return root
}

// --- branch-aware GET selection (writeselect) --------------------------------
//
// A handler registered for GET+POST+DELETE reports the writes in its POST branch as GET writes
// unless the rule follows the dispatch. 22 such false accusations appeared the moment the route table
// gained method prefixes, which is exactly the noise that makes a team ignore a gate — so the shapes
// are pinned individually, including the one where a GET write must still be caught.

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	// The population guard would refuse a synthetic tree, correctly: it exists so a matcher that
	// walked nothing cannot print a clean bill. Lowering it here is what it is a var for.
	saved := minGoFiles
	minGoFiles = 1
	t.Cleanup(func() { minGoFiles = saved })
	root := t.TempDir()
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
