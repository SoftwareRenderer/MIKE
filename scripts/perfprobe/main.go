// Command perfprobe runs the server's performance lane and answers one question: did the tree get
// slower?
//
// It runs the BenchmarkPerf scenarios in backend/server, takes the cheapest of -count repetitions of
// each, and compares every number against scripts/perfprobe/baseline.json. A scenario that got more
// than -max-slower slower, or that grew more than -max-grow in allocations or -max-bytes in bytes,
// fails the run. Bytes have their own, looser threshold because what a request allocates depends on
// the buffers it borrowed, not only on the code it ran.
//
// `make perf` is the gate; `make perf-update` re-freezes the baseline after an intentional change.
//
// The lane measures request handling, stream fan-out, git calls and file watching. To measure a real
// board rather than a synthetic one, seed it from a data directory:
//
//	go run ./scripts/perfprobe --fixture-from ~/data --profile cpu
//
// A fixture is conversation text. It is written under /tmp and is never committed; the baseline holds
// numbers only.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"mike/pkg/subproc"

	_ "modernc.org/sqlite"
)

// fixtureBudget bounds the read of a real data directory. It copies rows out of a live SQLite file, and
// a board that takes longer than this to read is too large to seed from.
const fixtureBudget = 5 * time.Minute

const (
	defaultPkg       = "./backend/server"
	defaultBench     = "BenchmarkPerf"
	defaultCount     = 5
	defaultBenchtime = "200x"
	defaultOut       = "/tmp/mike-perf"
	baselinePath     = "scripts/perfprobe/baseline.json"
)

// Scenario is one benchmark's measured cost.
type Scenario struct {
	Name    string  `json:"name"`
	Ops     int     `json:"ops"`
	NsPerOp float64 `json:"ns_per_op"`
	Bytes   float64 `json:"bytes_per_op"`
	Allocs  float64 `json:"allocs_per_op"`
	// Spread is the coefficient of variation of ns/op across the repetitions. A scenario above
	// noiseWarn is reported as unreliable rather than as a win or a regression.
	Spread float64 `json:"spread"`
	// WorstNsPerOp is the slowest repetition. A large gap to NsPerOp says the measurement varied,
	// rather than that the code is slow.
	WorstNsPerOp float64 `json:"worst_ns_per_op,omitempty"`
}

// Baseline is the frozen expectation: one entry per scenario, plus the machine and the board that
// produced it. The board is part of the identity, because a real board and a synthetic one cost
// different amounts and are not comparable.
type Baseline struct {
	Updated   string `json:"updated"`
	GoVersion string `json:"go_version"`
	GOOS      string `json:"goos"`
	GOARCH    string `json:"goarch"`
	SeedKind  string `json:"seed_kind"`
	SeedRef   string `json:"seed_ref,omitempty"`
	// SeedDigest is the fixture's SHA-256, which says which rows the numbers were measured against. A
	// data directory is live: the server writes it while the lane reads it, so the board a baseline was
	// frozen from is not the same board an hour later, and byte thresholds measured across the two
	// compare different inputs.
	SeedDigest string               `json:"seed_digest,omitempty"`
	Scenarios  map[string]*Scenario `json:"scenarios"`
}

// The two boards the lane can be measured against.
const (
	seedSynthetic = "synthetic"
	seedFixture   = "fixture"
)

// boardCheck reports whether this run measures the board the baseline was frozen from. An empty string
// means it does; anything else is the reason the run cannot be graded, and the gate does not report
// PASS on numbers it cannot compare. An empty baseline has nothing to compare against, so it passes.
func boardCheck(kind, ref, digest string, base *Baseline) string {
	if base == nil || base.Updated == "" {
		return ""
	}
	if base.SeedKind != kind {
		return fmt.Sprintf("the baseline was frozen against a %s board and this run measures a %s one;"+
			" measure the same kind (--fixture, or neither flag) or freeze a new one with --update",
			base.SeedKind, kind)
	}
	if kind != seedFixture {
		return ""
	}
	if base.SeedDigest == "" {
		return "the baseline records no board digest, so nothing says this run seeded the board it was" +
			" frozen from; freeze it again with --update"
	}
	if digest != base.SeedDigest {
		return fmt.Sprintf("the board moved: the baseline was frozen from %s (sha256 %s…) and this run"+
			" seeded %s (sha256 %s…); measure the frozen fixture with --fixture %s, or re-freeze with"+
			" --update if the board was meant to move",
			base.SeedRef, shortDigest(base.SeedDigest), ref, shortDigest(digest), base.SeedRef)
	}
	return ""
}

// shortDigest is a SHA-256 prefix short enough to print in a message.
func shortDigest(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// fileDigest identifies a board by the bytes the lane seeds from.
func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Result is one scenario measured now, against what it was expected to cost.
type Result struct {
	Scenario
	DeltaNS    float64
	DeltaBytes float64
	DeltaAlloc float64
	Regressed  bool
	Reason     string
}

func main() {
	var (
		pkg        = flag.String("pkg", defaultPkg, "package holding the lane")
		bench      = flag.String("bench", defaultBench, "scenario selector, as go test -bench takes it")
		count      = flag.Int("count", defaultCount, "repetitions per scenario; the cheapest of these is the answer")
		benchtime  = flag.String("benchtime", defaultBenchtime, "per-scenario target, as go test -benchtime takes it")
		baseline   = flag.String("baseline", baselinePath, "the frozen numbers to compare against")
		update     = flag.Bool("update", false, "freeze this run as the new baseline")
		maxSlower  = flag.Float64("max-slower", 15, "percent a scenario may slow before the run fails")
		maxGrow    = flag.Float64("max-grow", 10, "percent a scenario's allocations may grow")
		maxBytes   = flag.Float64("max-bytes", 25, "percent a scenario's bytes per operation may grow")
		noiseWarn  = flag.Float64("noise", 25, "percent spread at which a scenario is reported as untrustworthy")
		profile    = flag.String("profile", "", "write pprof files: cpu, mem, alloc or all")
		out        = flag.String("out", defaultOut, "where the profiles and the fixture go")
		fixture    = flag.String("fixture", "", "JSONL board to seed with (see --fixture-from)")
		fixtureDir = flag.String("fixture-from", "", "a data directory holding kanban.db, read read-only")
		fixtureOut = flag.String("fixture-out", "", "where --fixture-from writes (default <out>/fixture.jsonl)")
		quiet      = flag.Bool("quiet", false, "print only the verdict")
	)
	flag.Parse()

	// The program's own root, so the read of a real data directory is bounded from here rather than by a
	// timeout set where the query happens.
	ctx, cancel := context.WithTimeout(context.Background(), fixtureBudget)
	defer cancel()

	if err := os.MkdirAll(*out, 0o755); err != nil {
		fail("output dir: %v", err)
	}

	seed := *fixture
	if *fixtureDir != "" {
		target := *fixtureOut
		if target == "" {
			target = filepath.Join(*out, "fixture.jsonl")
		}
		rows, err := writeFixture(ctx, *fixtureDir, target)
		if err != nil {
			fail("fixture from %s: %v", *fixtureDir, err)
		}
		seed = target
		if !*quiet {
			fmt.Printf("fixture: %s (%d task rows)\n", target, rows)
		}
	}

	run, err := measure(*pkg, *bench, *count, *benchtime, seed, *profile, *out)
	if err != nil {
		fail("%v", err)
	}
	if len(run) == 0 {
		fail("no scenario matched %q in %s", *bench, *pkg)
	}

	base, err := readBaseline(*baseline)
	if err != nil && !os.IsNotExist(err) {
		fail("baseline %s: %v", *baseline, err)
	}
	if base == nil {
		base = &Baseline{Scenarios: map[string]*Scenario{}}
		if !*update && !*quiet {
			fmt.Println("no baseline yet; the first run must be frozen with --update")
		}
	}

	kind, ref := seedSynthetic, ""
	if seed != "" {
		kind, ref = seedFixture, seed
	}
	digest := ""
	if seed != "" {
		if digest, err = fileDigest(seed); err != nil {
			fail("digest the fixture: %v", err)
		}
	}
	// Whether the boards match is knowable before anything is measured, so it is checked now rather than
	// after a full run whose numbers cannot be graded. --update is the answer to it, and freezing does
	// not require the boards to agree.
	if moved := boardCheck(kind, ref, digest, base); moved != "" && !*update {
		fail("not graded: %s", moved)
	}

	// A scenario that reads as slower is measured a second time before it is judged. All repetitions of
	// one run can agree on a slow number when the host was busy, and agreement within a run cannot see
	// that. The better attempt is the measurement: code does not get slower twice and then recover.
	results := compare(run, base, *maxSlower, *maxGrow, *maxBytes)
	for i, res := range results {
		if !res.Regressed {
			continue
		}
		again, err := runScenario(*pkg, res.Name, *count, targetFor(res.Name, *benchtime), seed, *profile, *out)
		if err != nil || len(again) != 1 {
			continue
		}
		if better(again[0], res.Scenario) {
			run[i] = again[0]
		}
	}
	results = compare(run, base, *maxSlower, *maxGrow, *maxBytes)
	if !*quiet {
		report(results, base, *noiseWarn)
	}

	failed := false
	for _, r := range results {
		if r.Regressed {
			failed = true
		}
	}

	if *update {
		base.Updated = time.Now().UTC().Format(time.RFC3339)
		base.GoVersion = runtime.Version()
		base.GOOS, base.GOARCH = runtime.GOOS, runtime.GOARCH
		base.SeedKind, base.SeedRef, base.SeedDigest = kind, ref, digest
		base.Scenarios = map[string]*Scenario{}
		for i := range run {
			base.Scenarios[run[i].Name] = &run[i]
		}
		if err := writeBaseline(*baseline, base); err != nil {
			fail("write baseline: %v", err)
		}
		if !*quiet {
			fmt.Printf("\nbaseline frozen: %s (%d scenarios)\n", *baseline, len(base.Scenarios))
		}
		return
	}

	if failed {
		fmt.Println("\nFAIL: a scenario regressed past the threshold. Fix it, or --update if the cost is the point.")
		os.Exit(1)
	}
	if !*quiet {
		fmt.Println("\nPASS: no scenario regressed past the threshold.")
	}
}

// benchtimes is the per-scenario iteration budget. A keystroke that costs half a second cannot be
// sampled as often as a route that costs microseconds, and one global -benchtime would make the cheap
// scenarios noisy or the expensive ones slow. Anything not listed runs at defaultBenchtime.
var benchtimes = map[string]string{
	"BenchmarkPerfFileWatch": "10x",
}

// measure runs the lane and folds the repetitions of each scenario into one answer. Each scenario runs
// as its own `go test`, because -benchtime is global and the scenarios are not comparable in cost.
func measure(pkg, benchSelector string, count int, benchtime, fixture, profile, out string) ([]Scenario, error) {
	names, err := listScenarios(pkg, benchSelector)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no scenario matched %q in %s", benchSelector, pkg)
	}
	var all []Scenario
	for _, name := range names {
		rows, err := runScenario(pkg, name, count, targetFor(name, benchtime), fixture, profile, out)
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, fmt.Errorf("%s produced %d measurements; a skipped or renamed scenario must not read as a pass", name, len(rows))
		}
		all = append(all, rows[0])
	}
	return all, nil
}

// listScenarios asks the package which scenarios the selector reaches.
func listScenarios(pkg, selector string) ([]string, error) {
	cmd := exec.Command("go", "test", "-run", "^$", "-list", selector, pkg)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("list scenarios: %v\n%s", err, raw)
	}
	var names []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Benchmark") {
			names = append(names, line)
		}
	}
	return names, nil
}

// goEnv is what the `go test` child keeps of the caller's environment. The toolchain reads its own
// settings and a build needs PATH and HOME; anything else is excluded, because a child process that
// inherits everything can inherit a credential too.
//
// GO and LC_ are matched as prefixes: the toolchain's settings grow with each Go release, and a lane
// that stopped honouring one silently would measure a different build.
var goEnv = subproc.Allows(
	map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
		"TMPDIR": true, "TEMP": true, "TMP": true, "CC": true, "CXX": true, "LANG": true,
	},
	[]string{"GO", "LC_"})

// runScenario measures one scenario, -count times.
func runScenario(pkg, name string, count int, benchtime, fixture, profile, out string) ([]Scenario, error) {
	args := []string{"test", "-run", "^$", "-bench", "^" + name + "$", "-benchtime", benchtime,
		"-count", strconv.Itoa(count), "-benchmem", "-timeout", "30m", pkg}
	cmd := exec.Command("go", args...)
	// KeepEmpty: an empty GOPROXY means "off" to the toolchain where an unset one means "the default",
	// so dropping it would measure a build nobody runs.
	cmd.Env = append(subproc.Inherit(goEnv, subproc.KeepEmpty),
		"PERF_FIXTURE="+fixture,
		"PERF_PROFILE="+profile,
		"PERF_OUT="+out,
	)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("go test %s -bench %s: %v\n%s", pkg, name, err, raw)
	}
	return parseBench(string(raw))
}

// benchLine is one row of `go test -bench ... -benchmem` output: name, iterations, ns/op, B/op,
// allocs/op. The memory columns are optional so that a run without -benchmem still parses.
var benchLine = regexp.MustCompile(`^(?P<name>[A-Za-z0-9_./-]+)\s+(?P<ops>\d+)\s+(?P<ns>[0-9.]+)\s+ns/op(?:\s+(?P<bytes>[0-9.]+)\s+B/op)?(?:\s+(?P<allocs>[0-9.]+)\s+allocs/op)?`)

// targetFor is the iteration budget a scenario runs at.
func targetFor(name, benchtime string) string {
	if per, ok := benchtimes[name]; ok && benchtime == defaultBenchtime {
		return per
	}
	return benchtime
}

// better reports whether now is the more reliable measurement: a lower clock, or the same clock with
// fewer bytes. The gate judges the best run, not the unluckiest one.
func better(now, was Scenario) bool {
	if now.NsPerOp != was.NsPerOp {
		return now.NsPerOp < was.NsPerOp
	}
	return now.Bytes < was.Bytes
}

// benchNameOnly matches the bare "BenchmarkFoo-8" line go test prints before the numbers arrive.
var benchNameOnly = regexp.MustCompile(`^Benchmark[A-Za-z0-9_./-]*(?:-\d+)?$`)

// logNoise matches the slog line a server thread can print while a benchmark runs. It is removed
// rather than tolerated: a log between a scenario's name and its numbers makes the row unparseable,
// and an unparseable row reads as a scenario that never ran.
var logNoise = regexp.MustCompile(`\s*time=[0-9T:.+-]+Z? level=[A-Za-z]+ [^\t]*`)

func cleanBenchLine(line string) string {
	return strings.TrimSpace(logNoise.ReplaceAllString(strings.TrimSpace(line), " "))
}

// benchName drops the "-N" go test puts on a parallel benchmark's name.
func benchName(raw string) string {
	if i := strings.LastIndexByte(raw, '-'); i > 0 && isDigits(raw[i+1:]) {
		return raw[:i]
	}
	return raw
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func parseBench(text string) ([]Scenario, error) {
	byName := map[string][]Scenario{}
	var order []string
	// A server thread that logs while a benchmark runs can split a scenario's name from its numbers
	// across lines. `pending` carries the name across the gap, so a scenario is not reported as missing.
	var pending string
	for raw := range strings.SplitSeq(text, "\n") {
		line := cleanBenchLine(raw)
		if line == "" {
			continue
		}
		if !strings.Contains(line, "ns/op") {
			if benchNameOnly.MatchString(line) {
				pending = line
			}
			continue
		}
		if !benchLine.MatchString(line) && pending != "" {
			line = pending + " " + line
		}
		pending = ""
		m := benchLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		get := func(key string) string {
			for i, name := range benchLine.SubexpNames() {
				if name == key {
					return m[i]
				}
			}
			return ""
		}
		ops, _ := strconv.Atoi(get("ops"))
		ns, _ := strconv.ParseFloat(get("ns"), 64)
		bytes, _ := strconv.ParseFloat(get("bytes"), 64)
		allocs, _ := strconv.ParseFloat(get("allocs"), 64)
		name := benchName(get("name"))
		if _, seen := byName[name]; !seen {
			order = append(order, name)
		}
		byName[name] = append(byName[name], Scenario{Name: name, Ops: ops, NsPerOp: ns, Bytes: bytes, Allocs: allocs})
	}
	if len(order) == 0 {
		return nil, nil
	}
	var out []Scenario
	for _, name := range order {
		rows := byName[name]
		vals := func(pick func(Scenario) float64) []float64 {
			v := make([]float64, 0, len(rows))
			for _, r := range rows {
				v = append(v, pick(r))
			}
			sort.Float64s(v)
			return v
		}
		median := func(pick func(Scenario) float64) float64 {
			v := vals(pick)
			return v[len(v)/2]
		}
		fastest := func(pick func(Scenario) float64) float64 {
			v := vals(pick)
			return v[0]
		}
		slowest := func(pick func(Scenario) float64) float64 {
			v := vals(pick)
			return v[len(v)-1]
		}
		// The fastest repetition estimates intrinsic cost, for the clock and for the allocator alike. A
		// preemption, a page fault or a busy neighbour inflates a run's clock but never lowers it, so a
		// median taken on a loaded machine reads as a regression the code never caused. Bytes are not
		// deterministic either: what a request allocates depends on the buffers it borrowed, so the
		// minimum is the figure that describes the code rather than its history.
		ns := fastest(func(r Scenario) float64 { return r.NsPerOp })
		med := median(func(r Scenario) float64 { return r.NsPerOp })
		var sum float64
		for _, r := range rows {
			d := r.NsPerOp - med
			sum += d * d
		}
		spread := 0.0
		if med > 0 {
			spread = math.Sqrt(sum/float64(len(rows))) / med * 100
		}
		out = append(out, Scenario{
			Name:         name,
			Ops:          rows[len(rows)/2].Ops,
			NsPerOp:      ns,
			WorstNsPerOp: slowest(func(r Scenario) float64 { return r.NsPerOp }),
			Bytes:        fastest(func(r Scenario) float64 { return r.Bytes }),
			Allocs:       fastest(func(r Scenario) float64 { return r.Allocs }),
			Spread:       spread,
		})
	}
	return out, nil
}

// compare reports whether each scenario the baseline knows about got slower. A scenario the baseline
// has never seen is reported and passes: the first run of new work cannot be a regression against
// itself.
//
// The growth thresholds are separate because the two quantities are not equally reliable. Allocations
// per operation repeat within 0.3% across repetitions on one board, so 10% is room to spare. Bytes per
// operation do not: encoding/json/v2 pools its encode buffers and the brotli free list is emptied by
// the collector, so how many doublings a response pays for depends on the buffer it borrowed last. Five
// repetitions of the message window on the frozen fixture spread 20% above their own floor, so a byte
// threshold as tight as the allocation one would fail a tree that had not changed.
func compare(run []Scenario, base *Baseline, maxSlower, maxGrow, maxBytes float64) []Result {
	var results []Result
	for _, r := range run {
		res := Result{Scenario: r}
		want, known := base.Scenarios[r.Name]
		if known {
			res.DeltaNS = delta(r.NsPerOp, want.NsPerOp)
			res.DeltaBytes = delta(r.Bytes, want.Bytes)
			res.DeltaAlloc = delta(r.Allocs, want.Allocs)
			switch {
			case res.DeltaNS > maxSlower:
				res.Regressed, res.Reason = true, fmt.Sprintf("%.1f%% slower", res.DeltaNS)
			case res.DeltaBytes > maxBytes:
				res.Regressed, res.Reason = true, fmt.Sprintf("%.1f%% more bytes", res.DeltaBytes)
			case res.DeltaAlloc > maxGrow:
				res.Regressed, res.Reason = true, fmt.Sprintf("%.1f%% more allocations", res.DeltaAlloc)
			}
		} else {
			res.Reason = "new scenario"
		}
		results = append(results, res)
	}
	return results
}

// delta is the percent change from want to now. It returns 0 when want is not positive: a baseline
// number that was never measured is not evidence of a regression.
func delta(now, want float64) float64 {
	if want <= 0 {
		return 0
	}
	return (now - want) / want * 100
}

func report(results []Result, base *Baseline, noiseWarn float64) {
	fmt.Printf("%-32s %12s %8s %12s %8s %9s %8s\n", "scenario", "ns/op", "Δ", "B/op", "Δ", "allocs", "Δ")
	for _, r := range results {
		mark := "  "
		if r.Regressed {
			mark = "!!"
		}
		fmt.Printf("%-32s %12.0f %7.1f%% %12.0f %7.1f%% %9.0f %7.1f%%  %s %s\n",
			r.Name, r.NsPerOp, r.DeltaNS, r.Bytes, r.DeltaBytes, r.Allocs, r.DeltaAlloc, mark, r.Reason)
		if r.Spread > noiseWarn {
			fmt.Printf("%-32s   %.0f%% spread across repetitions — the number is noise, not a result\n",
				"", r.Spread)
		}
	}
	if base.Updated != "" {
		fmt.Printf("\nbaseline: frozen %s on %s/%s with %s\n", base.Updated, base.GOOS, base.GOARCH, base.GoVersion)
	}
}

func readBaseline(path string) (*Baseline, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b Baseline
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if b.Scenarios == nil {
		b.Scenarios = map[string]*Scenario{}
	}
	return &b, nil
}

func writeBaseline(path string, b *Baseline) error {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(path, raw, 0o644)
}

// fixtureMsg is one thread row as the lane reads it. The names are the store's column names, because
// the benchmark decodes them into the rows it writes back.
type fixtureMsg struct {
	Role           string `json:"role"`
	Severity       string `json:"severity"`
	Content        string `json:"content"`
	ToolCalls      string `json:"tool_calls"`
	ToolResult     string `json:"tool_result"`
	AssistantMsgID string `json:"assistant_msg_id"`
	Kind           string `json:"kind"`
	ModelName      string `json:"model_name"`
	ProviderName   string `json:"provider_name"`
	GitCommitHash  string `json:"git_commit_hash"`
	CreatedAt      string `json:"created_at"`
}

// writeFixture copies a working board out of a real data directory, read-only, into the JSONL the lane
// seeds from. Rows are copied verbatim: thread length, role mix, tool mix and payload size are what
// make the measurement meaningful, and they cannot be guessed reliably.
func writeFixture(ctx context.Context, dataDir, target string) (int, error) {
	dbPath := filepath.Join(dataDir, "kanban.db")
	if _, err := os.Stat(dbPath); err != nil {
		return 0, fmt.Errorf("%s: %w", dbPath, err)
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, err
	}
	defer db.Close()

	// The busiest tasks first: they carry most of the payload the board's routes process.
	projects, err := db.QueryContext(ctx, `
		SELECT p.name, t.id, t.prompt, t.status, t.current_thread_id, COUNT(m.id) AS rows
		FROM tasks t
		JOIN projects p ON p.id = t.project_id
		LEFT JOIN task_messages m ON m.task_id = t.id
		GROUP BY t.id
		ORDER BY rows DESC
		LIMIT 90`)
	if err != nil {
		return 0, err
	}
	type taskRow struct{ project, id, prompt, status, thread string }
	var tasks []taskRow
	for projects.Next() {
		var t taskRow
		var n int
		if err := projects.Scan(&t.project, &t.id, &t.prompt, &t.status, &t.thread, &n); err != nil {
			projects.Close()
			return 0, err
		}
		tasks = append(tasks, t)
	}
	if err := projects.Err(); err != nil {
		projects.Close()
		return 0, err
	}
	projects.Close()

	f, err := os.Create(target)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	w := bufio.NewWriter(f)

	rows := 0
	for _, t := range tasks {
		msgs, err := db.QueryContext(ctx, `
			SELECT role, IFNULL(severity,''), IFNULL(content,''), IFNULL(tool_calls,''), IFNULL(tool_result,''),
			       IFNULL(assistant_msg_id,''), IFNULL(kind,''), IFNULL(model_name,''), IFNULL(provider_name,''),
			       IFNULL(git_commit_hash,''), created_at
			FROM (SELECT rowid AS rid, * FROM task_messages WHERE task_id = ? ORDER BY rid DESC LIMIT 250)
			ORDER BY rid`, t.id)
		if err != nil {
			w.Flush()
			return rows, err
		}
		var list []fixtureMsg
		for msgs.Next() {
			var m fixtureMsg
			if err := msgs.Scan(&m.Role, &m.Severity, &m.Content, &m.ToolCalls, &m.ToolResult,
				&m.AssistantMsgID, &m.Kind, &m.ModelName, &m.ProviderName, &m.GitCommitHash, &m.CreatedAt); err != nil {
				msgs.Close()
				w.Flush()
				return rows, err
			}
			list = append(list, m)
		}
		if err := msgs.Err(); err != nil {
			msgs.Close()
			w.Flush()
			return rows, err
		}
		msgs.Close()
		if len(list) == 0 {
			continue
		}
		raw, err := fixtureLine(t.project, t.id, t.prompt, t.thread, t.status, list)
		if err != nil {
			return rows, err
		}
		w.Write(raw)
		w.WriteByte('\n')
		rows += len(list)
	}
	if err := w.Flush(); err != nil {
		return rows, err
	}
	return rows, nil
}

// fixtureLine is one task as the lane reads it: the row, plus the newest 250 of its thread.
func fixtureLine(project, task, prompt, thread, status string, msgs []fixtureMsg) ([]byte, error) {
	if thread == "" {
		thread = "th-" + task
	}
	return json.Marshal(map[string]any{
		"project": project, "task": task, "prompt": cut(prompt, 200),
		"thread": thread, "status": status, "messages": msgs,
	})
}

// cut keeps the first n bytes of s, stopping before a partial UTF-8 sequence.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "perfprobe: "+format+"\n", args...)
	os.Exit(2)
}
