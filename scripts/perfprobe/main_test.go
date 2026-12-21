package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The gate has one job: answer "did it get slower" from `go test -bench` output. A parser that
// silently drops a column turns a regression into a pass, so the parsing and the comparison are what
// these tests hold down.

const benchOutput = `
goos: linux
goarch: amd64
pkg: mike/backend/server
BenchmarkPerfRequestMix
BenchmarkPerfRequestMix-8         	     200	   2600000 ns/op	  840000 B/op	    1300 allocs/op
BenchmarkPerfRequestMix-8         	     200	   2400000 ns/op	  800000 B/op	    1200 allocs/op
BenchmarkPerfRequestMix-8         	     200	   2800000 ns/op	  900000 B/op	    1400 allocs/op
BenchmarkPerfGitPanel-8           	     200	  13000000 ns/op	   66000 B/op	     700 allocs/op
PASS
ok  	mike/backend/server	9.9s
`

func TestParseBenchReportsTheFastestRepetitionAsTheCost(t *testing.T) {
	got, err := parseBench(benchOutput)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("scenarios = %d, want 2: %+v", len(got), got)
	}
	mix := got[0]
	if mix.Name != "BenchmarkPerfRequestMix" {
		t.Errorf("name = %q", mix.Name)
	}
	// The clock and the allocator both take the cheapest repetition: a preemption slows a run and never
	// speeds one up, and a buffer borrowed from a pool that the collector just emptied costs more than
	// the same request on a warm run. The floor is the code; the spread above it is history.
	if mix.NsPerOp != 2400000 {
		t.Errorf("ns/op = %v, want the fastest repetition at 2400000", mix.NsPerOp)
	}
	if mix.WorstNsPerOp != 2800000 {
		t.Errorf("worst = %v, want the slowest repetition at 2800000", mix.WorstNsPerOp)
	}
	if mix.Bytes != 800000 || mix.Allocs != 1200 {
		t.Errorf("bytes/allocs = %v/%v, want the cheapest repetition at 800000/1200", mix.Bytes, mix.Allocs)
	}
	if mix.Ops != 200 {
		t.Errorf("ops = %d, want 200", mix.Ops)
	}
	if mix.Spread <= 0 {
		t.Errorf("spread = %v, want a measured spread", mix.Spread)
	}
}

func TestParseBenchLetsOneSpikedRepetitionPassWithoutMovingTheNumber(t *testing.T) {
	// The whole reason the estimate is the fastest run: one preempted repetition must not read as a
	// regression the code never caused.
	spiked := benchOutput + "BenchmarkPerfGitPanel-8   	     200  99000000 ns/op  66000 B/op  700 allocs/op\n"
	got, err := parseBench(spiked)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, r := range got {
		if r.Name == "BenchmarkPerfGitPanel" && r.NsPerOp != 13000000 {
			t.Errorf("GitPanel ns/op = %v, want the unaffected 13000000", r.NsPerOp)
		}
	}
}

func TestParseBenchSurvivesALogLineDroppedIntoTheResult(t *testing.T) {
	// The server logs while the lane runs. A line landing between a scenario's name and its numbers
	// must not turn the scenario into one that never ran.
	messy := "BenchmarkPerfStreamFanout-8   \ttime=2026-12-21T13:12:14.330Z level=INFO msg=\"stopped watching\" component=watcher\n     200   243742 ns/op   32879 B/op   384 allocs/op\n"
	got, err := parseBench(messy)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 1 || got[0].NsPerOp != 243742 {
		t.Fatalf("rows = %+v, want one row at 243742 ns/op", got)
	}
}

func TestParseBenchSurvivesAHeaderAndAMissingMemoryColumn(t *testing.T) {
	got, err := parseBench("BenchmarkBare-8   \t 50  1234 ns/op\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 1 || got[0].NsPerOp != 1234 {
		t.Fatalf("rows = %+v, want one row at 1234 ns/op", got)
	}
	if got[0].Bytes != 0 || got[0].Allocs != 0 {
		t.Errorf("absent memory columns = %v/%v, want zero", got[0].Bytes, got[0].Allocs)
	}
}

func TestParseBenchAnswersNothingForOutputWithoutBenchmarks(t *testing.T) {
	got, err := parseBench("testing: warning: no tests to run\nok  \tmike/backend/other 0.01s\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("rows = %+v, want none", got)
	}
}

func TestCompareCallsSlowerWorkARegressionAndFasterWorkAPass(t *testing.T) {
	base := &Baseline{Scenarios: map[string]*Scenario{
		"Mix": {Name: "Mix", NsPerOp: 1000, Bytes: 1000, Allocs: 10},
	}}
	slower := compare([]Scenario{{Name: "Mix", NsPerOp: 1200, Bytes: 1000, Allocs: 10}}, base, 10, 10, 25)
	if !slower[0].Regressed {
		t.Errorf("20%% slower passed: %+v", slower[0])
	}
	faster := compare([]Scenario{{Name: "Mix", NsPerOp: 500, Bytes: 500, Allocs: 5}}, base, 10, 10, 25)
	if faster[0].Regressed {
		t.Errorf("a speed-up was reported as a regression: %+v", faster[0])
	}
	within := compare([]Scenario{{Name: "Mix", NsPerOp: 1050, Bytes: 1050, Allocs: 10}}, base, 10, 10, 25)
	if within[0].Regressed {
		t.Errorf("5%% drift failed a 10%% threshold: %+v", within[0])
	}
}

func TestCompareReportsGrownAllocationsEvenWhenTheClockBarelyMoved(t *testing.T) {
	base := &Baseline{Scenarios: map[string]*Scenario{
		"Mix": {Name: "Mix", NsPerOp: 1000, Bytes: 1000, Allocs: 100},
	}}
	grown := compare([]Scenario{{Name: "Mix", NsPerOp: 1010, Bytes: 4000, Allocs: 400}}, base, 10, 10, 25)
	if !grown[0].Regressed {
		t.Fatalf("4x the allocations passed: %+v", grown[0])
	}
	if grown[0].Reason == "" {
		t.Error("a regression without a reason cannot be reviewed")
	}
}

func TestCompareLetsAScenarioTheBaselineNeverSawThrough(t *testing.T) {
	base := &Baseline{Scenarios: map[string]*Scenario{}}
	got := compare([]Scenario{{Name: "BrandNew", NsPerOp: 1, Bytes: 1, Allocs: 1}}, base, 10, 10, 25)
	if got[0].Regressed {
		t.Errorf("new work failed the gate: %+v", got[0])
	}
	if got[0].Reason != "new scenario" {
		t.Errorf("reason = %q, want the run to say it is new", got[0].Reason)
	}
}

func TestBaselineRoundTripsThroughTheFileTheGateReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	want := &Baseline{Updated: "2026-12-21T00:00:00Z", GoVersion: "go1.27.5", GOOS: "linux", GOARCH: "amd64",
		Scenarios: map[string]*Scenario{"Mix": {Name: "Mix", Ops: 200, NsPerOp: 2600000, Bytes: 840000, Allocs: 1300, Spread: 3}}}
	if err := writeBaseline(path, want); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := readBaseline(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Updated != want.Updated || got.GoVersion != want.GoVersion {
		t.Errorf("header lost: %+v", got)
	}
	if got.Scenarios["Mix"].NsPerOp != 2600000 || got.Scenarios["Mix"].Allocs != 1300 {
		t.Errorf("scenario lost: %+v", got.Scenarios["Mix"])
	}
}

func TestReadBaselineReportsAMissingFileAsMissingNotBroken(t *testing.T) {
	// --update on a tree with no baseline yet must reach the freeze, not die on the read.
	if _, err := readBaseline(filepath.Join(t.TempDir(), "absent.json")); !os.IsNotExist(err) {
		t.Fatalf("err = %v, want os.IsNotExist", err)
	}
}

func TestReadBaselineRefusesAFileThatIsNotJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readBaseline(path); err == nil {
		t.Fatal("a corrupt baseline read as empty: the gate would pass every regression")
	}
}

func TestFixtureRowCarriesTheColumnsTheLaneSeedsFrom(t *testing.T) {
	// The benchmark decodes these names into task_messages columns; a renamed field silently seeds
	// empty threads and a fast, meaningless benchmark.
	raw, err := fixtureLine("mike", "task-1", "prompt", "", "backlog", []fixtureMsg{{
		Role: "tool_call", ToolCalls: `{"tool_name":"bash"}`, ToolResult: `{"output":"ok"}`,
		AssistantMsgID: "a-1", CreatedAt: "2026-12-21T00:00:00Z",
	}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"role"`, `"tool_calls"`, `"tool_result"`, `"assistant_msg_id"`, `"created_at"`,
		`"thread":"th-task-1"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("fixture row carries no %s: %s", key, raw)
		}
	}
}

// A data directory changes while the lane reads it, so two extractions an hour apart seed different
// boards. The digest stops the gate comparing numbers measured against different inputs.

const fixtureDigest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" // sha256("abc")

func writeFixtureFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func TestFileDigestIsTheBoardsOwn(t *testing.T) {
	path := writeFixtureFile(t, "abc")
	got, err := fileDigest(path)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if got != fixtureDigest {
		t.Errorf("fileDigest = %q, want the SHA-256 of the bytes", got)
	}
	if again, err := fileDigest(path); err != nil || again != got {
		t.Errorf("the same file digested twice gave %q and %q", got, again)
	}

	other := writeFixtureFile(t, "abc\n")
	if changed, err := fileDigest(other); err != nil {
		t.Fatalf("digest: %v", err)
	} else if changed == got {
		t.Error("one more byte in the board did not move its digest")
	}

	if _, err := fileDigest(filepath.Join(t.TempDir(), "absent.jsonl")); err == nil {
		t.Error("digesting a board that is not there reported no error")
	}
}

func TestBoardCheckGradesOnlyTheBoardTheBaselineWasFrozenFrom(t *testing.T) {
	frozen := &Baseline{
		Updated: "2026-01-01T00:00:00Z", SeedKind: seedFixture,
		SeedRef: "/tmp/mike-perf/fixture.jsonl", SeedDigest: fixtureDigest,
	}

	cases := []struct {
		name   string
		kind   string
		ref    string
		digest string
		base   *Baseline
		want   string // "" grades; otherwise a substring of the reason
	}{
		{name: "no baseline yet", kind: seedFixture, ref: frozen.SeedRef, digest: fixtureDigest},
		{name: "an unfrozen baseline", kind: seedFixture, ref: frozen.SeedRef, digest: fixtureDigest, base: &Baseline{}},
		{name: "the same board", kind: seedFixture, ref: frozen.SeedRef, digest: fixtureDigest, base: frozen},
		{
			name: "a board that moved", kind: seedFixture, ref: "/tmp/other/fixture.jsonl",
			digest: strings.Repeat("0", 64), base: frozen, want: "the board moved",
		},
		{
			name: "a baseline that recorded no board", kind: seedFixture, ref: frozen.SeedRef, digest: fixtureDigest,
			base: &Baseline{Updated: "2026-01-01T00:00:00Z", SeedKind: seedFixture, SeedRef: frozen.SeedRef},
			want: "no board digest",
		},
		{
			name: "a synthetic run against a real board", kind: seedSynthetic,
			base: frozen, want: "frozen against a fixture board",
		},
		{
			name: "a real board against the synthetic one", kind: seedFixture, ref: frozen.SeedRef, digest: fixtureDigest,
			base: &Baseline{Updated: "2026-01-01T00:00:00Z", SeedKind: seedSynthetic},
			want: "frozen against a synthetic board",
		},
		{
			name: "the synthetic pair, which is reproducible", kind: seedSynthetic,
			base: &Baseline{Updated: "2026-01-01T00:00:00Z", SeedKind: seedSynthetic},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := boardCheck(tc.kind, tc.ref, tc.digest, tc.base)
			if tc.want == "" {
				if got != "" {
					t.Errorf("boardCheck = %q, want the run graded", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("boardCheck = %q, want a reason naming %q", got, tc.want)
			}
		})
	}
}

// The reason must name the command that fixes the run, so the reader does not have to open the gate's
// source to find it.
func TestBoardCheckNamesTheCommandThatFixesIt(t *testing.T) {
	frozen := &Baseline{
		Updated: "2026-01-01T00:00:00Z", SeedKind: seedFixture,
		SeedRef: "/tmp/mike-perf/fixture.jsonl", SeedDigest: fixtureDigest,
	}
	why := boardCheck(seedFixture, "/tmp/other/fixture.jsonl", strings.Repeat("a", 64), frozen)
	for _, want := range []string{"--update", "--fixture", frozen.SeedRef, shortDigest(fixtureDigest), "/tmp/other/fixture.jsonl"} {
		if !strings.Contains(why, want) {
			t.Errorf("the reason %q does not name %q", why, want)
		}
	}
	if strings.Contains(why, fixtureDigest) {
		t.Error("the reason printed a whole digest where twelve hex characters say the same thing")
	}
}

func TestShortDigestStaysItselfWhenShort(t *testing.T) {
	if got := shortDigest("abc"); got != "abc" {
		t.Errorf("shortDigest = %q, want abc", got)
	}
	if got := shortDigest(""); got != "" {
		t.Errorf("shortDigest of nothing = %q", got)
	}
}

// What a request allocates depends on the buffers it borrowed, so repetitions of one scenario spread
// above a floor. The floor is the code; the spread is history.
func TestParseBenchTakesTheCheapestRepetitionAsTheAllocationCost(t *testing.T) {
	var lines []string
	for _, bytes := range []int{1500000, 1000000, 1010000, 1400000, 1005000} {
		lines = append(lines, fmt.Sprintf("BenchmarkPerfRequestMix-8   200   2600000 ns/op   %d B/op   2600 allocs/op", bytes))
	}
	got, err := parseBench(strings.Join(lines, "\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d scenarios, want 1", len(got))
	}
	if got[0].Bytes != 1000000 {
		t.Errorf("Bytes = %v, want the cheapest repetition (the median would have said 1010000)", got[0].Bytes)
	}
}

// Bytes and allocations have different thresholds because they are not equally reliable: allocations
// repeat within 0.3% across repetitions, bytes spread 20% on an unchanged board.
func TestCompareJudgesBytesByItsOwnThreshold(t *testing.T) {
	base := &Baseline{Scenarios: map[string]*Scenario{
		"Mix": {Name: "Mix", NsPerOp: 1000, Bytes: 1000, Allocs: 10},
	}}

	if got := compare([]Scenario{{Name: "Mix", NsPerOp: 1000, Bytes: 1200, Allocs: 10}}, base, 15, 10, 25)[0]; got.Regressed {
		t.Errorf("20%% more bytes failed against a 25%% threshold: %s", got.Reason)
	}
	if got := compare([]Scenario{{Name: "Mix", NsPerOp: 1000, Bytes: 1300, Allocs: 10}}, base, 15, 10, 25)[0]; !got.Regressed || !strings.Contains(got.Reason, "bytes") {
		t.Errorf("30%% more bytes passed a 25%% threshold: regressed=%v reason=%q", got.Regressed, got.Reason)
	}
	if got := compare([]Scenario{{Name: "Mix", NsPerOp: 1000, Bytes: 1000, Allocs: 12}}, base, 15, 10, 25)[0]; !got.Regressed || !strings.Contains(got.Reason, "allocations") {
		t.Errorf("20%% more allocations passed a 10%% threshold: regressed=%v reason=%q", got.Regressed, got.Reason)
	}
}
