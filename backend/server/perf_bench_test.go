package server

// The performance lane. These benchmarks measure the paths a real board exercises: a board of seeded
// threads read through the same middleware chain a browser uses, the stream fan-out a subscribed board
// receives, and the file watchers that wake it.
//
// `make perf` runs them through scripts/perfprobe, which compares every number against the frozen
// baseline and fails when the tree got slower. To re-measure by hand:
//
//	go test -run '^$' -bench BenchmarkPerf -benchtime 200x ./backend/server
//
// They seed nothing unless a benchmark runs, and `go test` runs no benchmark, so the lane is inert in
// the normal suite. Point PERF_FIXTURE at a JSONL dump of a real data directory to measure a real board
// (scripts/perfprobe --fixture-from writes one, read-only); without it the lane seeds the same shape
// deterministically, so a machine with no data directory gets comparable numbers. PERF_PROFILE=cpu|mem
// and PERF_BENCH=<regexp> write pprof files to PERF_OUT (default /tmp/mike-perf).

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"mike/backend/startup"
	"mike/backend/testutil/testgit"
	"mike/backend/tls"
	"mike/backend/types"
	"mike/pkg/logging"
)

// perfPrefix names every scenario in this lane. scripts/perfprobe selects on it.
const perfPrefix = "BenchmarkPerf"

// perfWindowQuery is the window the board asks for, and the ceiling the messages route answers. The
// scenarios name it once so the page they measure cannot drift from the page the client sends.
const perfWindowQuery = "limit=25"

// perfTasksPerProject is the synthetic board's shape: one busy project and two quieter ones, matching
// what a real data directory holds (a long tail of tasks, most threads short, a few large).
var perfTasksPerProject = []int{24, 12, 8}

// perfEnv is the one board every scenario reads. It is built once per process: seeding takes seconds,
// and a scenario measures the request path, not the seed.
type perfEnv struct {
	s        *Server
	cookie   string
	csrf     string
	httpSrv  *httptest.Server
	projects []perfProject
	mix      []string
	rows     int
	dataDir  string
	closeOne sync.Once
}

type perfProject struct {
	id string
	// windowTasks are the threads with the most rows, which is where the window rebuild, the redaction
	// and the compression cost what they cost.
	windowTasks []string
	// cursor pages the window backwards, as the client does on scroll.
	cursor string
}

// perfBuildFailure records why the board could not be seeded, so the first scenario fails with the real
// reason and later ones repeat it instead of failing on the half-written board.
type perfBuildFailure struct {
	reason string
	at     time.Time
}

var (
	perfMu      sync.Mutex
	perfBuilt   *perfEnv
	perfFailure *perfBuildFailure
)

// perfSeedStale is how long a refused seed is remembered. A run that starts later is a fresh attempt.
const perfSeedStale = 10 * time.Minute

// perfEnvironment returns the shared board, building it on first use.
func perfEnvironment(b testing.TB) *perfEnv {
	b.Helper()
	perfMu.Lock()
	defer perfMu.Unlock()
	if perfFailure != nil && time.Since(perfFailure.at) < perfSeedStale {
		b.Fatalf("the perf board could not be seeded: %s", perfFailure.reason)
	}
	if perfBuilt == nil {
		env, reason := perfTryBuild(b)
		if reason != "" {
			perfFailure = &perfBuildFailure{reason: reason, at: time.Now()}
			b.Fatalf("seed the perf board: %s", reason)
		}
		perfBuilt = env
	}
	return perfBuilt
}

// TestMain owns the shared board's lifetime: every scenario reads the same seeded database, so it cannot
// be closed when the first benchmark ends. It is closed once, after the last test or benchmark in the
// package has run.
func TestMain(m *testing.M) {
	code := m.Run()
	perfMu.Lock()
	if perfBuilt != nil {
		perfBuilt.close()
		perfBuilt = nil
	}
	perfMu.Unlock()
	os.Exit(code)
}

// perfTryBuild reports a seed failure as a string instead of failing the benchmark, so the reason is
// recorded before the run unwinds.
func perfTryBuild(b testing.TB) (env *perfEnv, reason string) {
	b.Helper()
	defer func() {
		if r := recover(); r != nil {
			env, reason = nil, fmt.Sprintf("%v", r)
		}
	}()
	return perfBuild(b), ""
}

func (e *perfEnv) close() {
	e.closeOne.Do(func() {
		if e.httpSrv != nil {
			e.httpSrv.Close()
		}
		if e.s != nil {
			_ = e.s.Shutdown()
		}
		if e.dataDir != "" {
			_ = os.RemoveAll(e.dataDir)
		}
	})
}

// perfBuild wires a server the way main.go does, with the real middleware chain, stream hub and
// watchers, and seeds it. It does not reuse testServerWith because a benchmark passes a *testing.B and
// the suite's helpers take a *testing.T.
func perfBuild(b testing.TB) *perfEnv {
	b.Helper()
	// The lane is measured, not logged: a watcher writing one line per round would land inside the
	// benchmark's own output line. Errors still print.
	logging.SetLevel("error")
	dir, err := os.MkdirTemp("", "mike-perf-*")
	if err != nil {
		b.Fatalf("perf seed dir: %v", err)
	}
	agentPath, _ := filepath.Abs("../../sandbox/sandbox-bridge")
	cfg := startup.Config{
		Port:                       0,
		Listen:                     "127.0.0.1",
		Addr:                       ":0",
		DataDir:                    dir,
		DBPath:                     filepath.Join(dir, "perf.db"),
		AllowRootFS:                true,
		DangerZone:                 true,
		WorktreesOverride:          filepath.Join(dir, "worktrees"),
		EncryptionKey:              "perf-encryption-key",
		AgentPath:                  agentPath,
		SweepStaleContainersAtBoot: false,
		LoginRateLimit:             100000,
	}
	if err := os.MkdirAll(cfg.WorktreesOverride, 0o755); err != nil {
		b.Fatalf("worktrees dir: %v", err)
	}
	cert, certErr := tls.LoadWithCert(dir, "", "")
	if certErr != nil {
		b.Fatalf("perf tls material: %v", certErr)
	}
	st, serverErr := NewServer(cfg, cert, testAssets(), nil)
	if serverErr != nil {
		b.Fatalf("perf server: %v", serverErr)
	}

	env := &perfEnv{s: st, dataDir: dir}
	env.cookie, env.csrf = perfPair(b, st)
	env.httpSrv = httptest.NewServer(serveChain(st))
	env.seed(b)
	env.buildMix()
	b.Logf("perf seed: %d projects, %d thread rows", len(env.projects), env.rows)
	return env
}

// serveChain is the middleware order the listener installs, so a benchmark measures the request a
// browser sends rather than the handler alone.
func serveChain(s *Server) http.Handler {
	return s.CORSMiddleware(s.SessionMiddleware(s.CSRFMiddleware(CompressMiddleware(s.mux))))
}

// perfPair opens the one session the whole lane uses. The session manager is called directly: the
// passkey ceremony belongs to the browser, and measuring it per request would measure the ceremony
// rather than the route.
func perfPair(b testing.TB, s *Server) (cookie, csrf string) {
	b.Helper()
	_, token, csrf, err := s.sessionMgr.StartSession(context.Background(), "10.0.0.1", "perf harness")
	if err != nil {
		b.Fatalf("open the perf session: %v", err)
	}
	return sessionCookieName + "=" + token, csrf
}

// seed loads a production dump when one is named, and otherwise writes the same shape from a fixed seed
// so a run is reproducible.
func (e *perfEnv) seed(b testing.TB) {
	b.Helper()
	if path := os.Getenv("PERF_FIXTURE"); path != "" {
		e.seedFixture(b, path)
		return
	}
	e.seedSynthetic(b)
}

// perfFixtureTask is one production task: its row plus its newest messages, copied verbatim from a real
// data directory so thread lengths, role mix, tool mix and payload sizes are real ones.
// scripts/perfprobe --fixture-from writes it.
type perfFixtureTask struct {
	Project  string           `json:"project"`
	Task     string           `json:"task"`
	Prompt   string           `json:"prompt"`
	Thread   string           `json:"thread"`
	Status   string           `json:"status"`
	Messages []perfFixtureMsg `json:"messages"`
}

type perfFixtureMsg struct {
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

func (e *perfEnv) seedFixture(b testing.TB, path string) {
	b.Helper()
	f, err := os.Open(path)
	if err != nil {
		b.Fatalf("open fixture: %v", err)
	}
	defer f.Close()

	var order []string
	byName := map[string][]perfFixtureTask{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ft perfFixtureTask
		if err := json.Unmarshal(line, &ft); err != nil {
			b.Fatalf("parse fixture line: %v", err)
		}
		if _, seen := byName[ft.Project]; !seen {
			order = append(order, ft.Project)
		}
		byName[ft.Project] = append(byName[ft.Project], ft)
	}
	if err := sc.Err(); err != nil {
		b.Fatalf("read fixture: %v", err)
	}
	if len(order) == 0 {
		b.Fatalf("fixture %s holds no task", path)
	}

	for _, name := range order {
		pr := e.newProject(b, name)
		fattest := make([]perfFixtureTask, 0, len(byName[name]))
		fattest = append(fattest, byName[name]...)
		for _, ft := range fattest {
			e.insertTask(b, pr.id, ft.Task, ft.Prompt, ft.Status, ft.Thread)
			e.insertMessages(b, pr.id, ft.Task, ft.Thread, ft.Messages)
		}
		// The threads with the most rows carry the payload the scenarios measure.
		pr.windowTasks = topTasks(b, fattest, 5)
		e.projects = append(e.projects, pr)
	}
}

// seedSynthetic writes the production shape without a data directory: 51% tool_call rows over the
// real tool mix, tool payloads at their real average sizes, threads from short to long.
func (e *perfEnv) seedSynthetic(b testing.TB) {
	b.Helper()
	rng := rand.New(rand.NewSource(20261221))
	names := []string{"mike", "dash", "site"}
	for p, ntasks := range perfTasksPerProject {
		pr := e.newProject(b, names[p])
		sizes := make([]int, 0, ntasks)
		for k := 0; k < ntasks; k++ {
			sizes = append(sizes, perfThreadSize(rng, k, ntasks))
		}
		for k := 0; k < ntasks; k++ {
			taskID := fmt.Sprintf("perf-%d-%02d", p, k)
			e.insertTask(b, pr.id, taskID, fmt.Sprintf("perf task %d/%d", p, k), "backlog", "th-"+taskID)
			e.insertMessages(b, pr.id, taskID, "th-"+taskID, perfMessages(rng, sizes[k]))
		}
		// The five threads every round reads: the ones with the most rows.
		type sized struct {
			id   string
			size int
		}
		ranked := make([]sized, 0, ntasks)
		for k := 0; k < ntasks; k++ {
			ranked = append(ranked, sized{fmt.Sprintf("perf-%d-%02d", p, k), sizes[k]})
		}
		slices.SortStableFunc(ranked, func(a, c sized) int { return c.size - a.size })
		for k := 0; k < len(ranked) && k < 5; k++ {
			pr.windowTasks = append(pr.windowTasks, ranked[k].id)
		}
		e.projects = append(e.projects, pr)
	}
}

// perfThreadSize gives a thread its row count: most are short, a few carry a whole session.
func perfThreadSize(rng *rand.Rand, k, ntasks int) int {
	switch {
	case k == 0:
		return 420
	case k == 1:
		return 210
	case k%7 == 0:
		return 60 + rng.Intn(90)
	default:
		return 40 + rng.Intn(50)
	}
}

// perfMessages writes rows in production proportion: bash dominates, edit_file and read_file follow,
// and the payload each carries is the size the real tools return.
func perfMessages(rng *rand.Rand, n int) []perfFixtureMsg {
	out := make([]perfFixtureMsg, 0, n)
	base := time.Now().UTC().Add(-time.Duration(n) * time.Second)
	stamp := func(i int) string { return base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano) }
	body := func(n int) string {
		if n <= 0 {
			return ""
		}
		return strings.Repeat("x", n)
	}
	for i := 0; i < n; i++ {
		switch roll := rng.Intn(100); {
		case roll < 46:
			out = append(out, perfFixtureMsg{Role: "assistant", Content: body(40 + rng.Intn(300)), CreatedAt: stamp(i)})
		case roll < 49:
			out = append(out, perfFixtureMsg{Role: "user", Content: body(300 + rng.Intn(400)), CreatedAt: stamp(i)})
		default:
			_, args, result := perfToolCall(rng, body)
			out = append(out, perfFixtureMsg{
				Role: "tool_call", ToolCalls: args, ToolResult: result,
				AssistantMsgID: fmt.Sprintf("a-%04d", i), CreatedAt: stamp(i),
			})
		}
	}
	return out
}

// perfToolCall answers one tool_call row's two JSON blobs, drawn over the tool mix a real instance
// shows: bash 64%, edit_file 19%, read_file 10%, write_file 4%, everything else the remainder.
func perfToolCall(rng *rand.Rand, body func(int) string) (name, args, result string) {
	type shape struct {
		name         string
		weight       int
		argsBytes    int
		resultAvg    int
		argsHasEdits bool
	}
	shapes := []shape{
		{"bash", 64, 240, 1913, false},
		{"edit_file", 19, 2048, 133, true},
		{"read_file", 10, 180, 9802, false},
		{"write_file", 4, 2048, 116, false},
		{"ask_question", 1, 220, 838, false},
		{"request_review", 1, 90, 72, false},
		{"create_task", 1, 150, 169, false},
	}
	total := 0
	for _, s := range shapes {
		total += s.weight
	}
	roll := rng.Intn(total)
	pick := shapes[0]
	for _, s := range shapes {
		if roll < s.weight {
			pick = s
			break
		}
		roll -= s.weight
	}
	argsBytes := pick.argsBytes
	if pick.argsHasEdits {
		argsBytes = 300 + rng.Intn(2600)
	}
	resultBytes := pick.resultAvg
	if resultBytes > 0 {
		resultBytes = resultBytes/2 + rng.Intn(resultBytes)
	}
	toolID := fmt.Sprintf("call-%d", rng.Intn(1<<20))
	if pick.argsHasEdits {
		args = perfJSON(map[string]any{
			"tool_id": toolID, "tool_name": pick.name,
			"args": map[string]any{"path": fmt.Sprintf("file-%d.go", rng.Intn(200)),
				"edits": []any{map[string]any{"oldText": "func a() {}", "newText": body(argsBytes)}}},
		})
	} else {
		args = perfJSON(map[string]any{
			"tool_id": toolID, "tool_name": pick.name,
			"args": map[string]any{"command": body(argsBytes), "path": fmt.Sprintf("file-%d.go", rng.Intn(200))},
		})
	}
	result = perfJSON(map[string]any{"output": body(resultBytes), "success": true, "duration": 12})
	return pick.name, args, result
}

// perfDirName makes a project name usable as a directory name.
func perfDirName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, name)
}

// newProject creates a project through the POST route rather than through the store: the route owns the
// id and the defaults, and a seed that drifted from them measures a board no client can produce.
func (e *perfEnv) newProject(b testing.TB, name string) perfProject {
	b.Helper()
	// The directory is named after the project, not by os.MkdirTemp: a project's id is the basename of
	// its path, so a random id makes every row of the board a different number of bytes between two runs
	// of the same fixture, and a payload that changes length changes how many doublings the response
	// allocates for it. e.dataDir is unique per process, so the name only has to be unique among the
	// lane's projects.
	dir := filepath.Join(e.dataDir, "repo-"+perfDirName(name))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		b.Fatalf("project dir: %v", err)
	}
	testgit.RepoAtMessage(b, dir, "Initial")
	for _, f := range []string{"main.go", "util.go", "README.md"} {
		testgit.WriteFile(b, dir, f, strings.Repeat("package main\n\nfunc helper() int { return 1 }\n", 40))
	}
	testgit.Git(b, dir, "add", "-A")
	testgit.Git(b, dir, "commit", "-m", "seed the tree")

	req, err := http.NewRequest(http.MethodPost, "https://127.0.0.1/api/projects",
		strings.NewReader(perfJSON(map[string]any{"name": name, "path": dir})))
	if err != nil {
		b.Fatalf("build the create-project request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", e.cookie)
	req.Header.Set("X-CSRF-Token", e.csrf)
	rr := httptest.NewRecorder()
	serveChain(e.s).ServeHTTP(rr, secureRequest(req))
	if rr.Code != http.StatusCreated {
		b.Fatalf("create project %s: %d %s", name, rr.Code, perfTrim(rr.Body.String()))
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil || created.ID == "" {
		b.Fatalf("create project %s answered no id: %v %s", name, err, perfTrim(rr.Body.String()))
	}
	return perfProject{id: created.ID}
}

func (e *perfEnv) insertTask(b testing.TB, projID, taskID, prompt, status, thread string) {
	b.Helper()
	st, ok := types.ParseStatus(status)
	if !ok {
		st = types.StatusBacklog
	}
	now := time.Now().UTC()
	task := &types.Task{ID: taskID, ProjectID: projID, Prompt: prompt, Status: st,
		CurrentThreadID: thread, CreatedAt: now, UpdatedAt: now}
	if err := e.s.store.CreateTask(task); err != nil {
		b.Fatalf("seed task %s: %v", taskID, err)
	}
	// The thread the rows hang off: a message without one is a message no window reads back.
	if err := e.s.store.CreateThread(&types.TaskThread{ID: thread, TaskID: taskID, Name: "main",
		IsActive: true, CreatedAt: now}); err != nil {
		b.Fatalf("seed thread %s: %v", thread, err)
	}
}

func (e *perfEnv) insertMessages(b testing.TB, projID, taskID, thread string, rows []perfFixtureMsg) {
	b.Helper()
	for i := range rows {
		m := rows[i]
		at, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
		if err != nil {
			at = time.Now().UTC().Add(time.Duration(i) * time.Second)
		}
		msg := &types.TaskMessage{
			ID:     fmt.Sprintf("perf-%s-%06d", taskID, i),
			TaskID: taskID,
			Role:   m.Role, Severity: m.Severity, Content: m.Content, ToolCalls: m.ToolCalls,
			ToolResult: m.ToolResult, AssistantMsgID: m.AssistantMsgID, Kind: m.Kind,
			ThreadID: thread, ModelName: m.ModelName, ProviderName: m.ProviderName,
			GitCommitHash: m.GitCommitHash, CreatedAt: at,
		}
		if err := e.s.store.CreateTaskMessage(msg); err != nil {
			b.Fatalf("seed message on %s: %v", taskID, err)
		}
		e.rows++
	}
}

// topTasks returns the ids of the n tasks with the most rows. The git panel reads a checkout for each
// card it shows, so the seeded tasks that get measured need one.
func topTasks(b testing.TB, tasks []perfFixtureTask, n int) []string {
	b.Helper()
	rank := make([]perfFixtureTask, len(tasks))
	copy(rank, tasks)
	slices.SortStableFunc(rank, func(a, c perfFixtureTask) int {
		return len(c.Messages) - len(a.Messages)
	})
	if len(rank) > n {
		rank = rank[:n]
	}
	ids := make([]string, 0, len(rank))
	for _, ft := range rank {
		ids = append(ids, ft.Task)
	}
	return ids
}

// buildMix is the request set one round of the board sends: the open thread's window, its task row,
// the board, the list, the git panel and the file browser, plus the globals every client asks for.
func (e *perfEnv) buildMix() {
	for _, pr := range e.projects {
		for _, taskID := range pr.windowTasks {
			e.mix = append(e.mix,
				"/api/projects/"+pr.id+"/tasks/"+taskID+"/messages?limit=25",
				"/api/projects/"+pr.id+"/tasks/"+taskID,
				"/api/projects/"+pr.id+"/tasks/"+taskID+"/sync",
			)
		}
		e.mix = append(e.mix,
			"/api/projects/"+pr.id+"/board",
			"/api/projects/"+pr.id+"/tasks",
			"/api/projects/"+pr.id+"/stats",
			"/api/projects/"+pr.id+"/git/status",
			"/api/projects/"+pr.id+"/git/branches",
			"/api/projects/"+pr.id+"/git/log?full=1",
			// The explorer's two reads that a project scope answers: a file opened in the editor, and
			// a content search. The tree route is scoped to a task's checkout and is timed by
			// BenchmarkPerfFileWatch, which is where a checkout exists to walk.
			"/api/fs/read?project="+pr.id+"&path=main.go",
			"/api/fs/search?project="+pr.id+"&q=func&content=1",
		)
	}
	e.mix = append(e.mix, "/api/projects", "/api/projects/counts", "/api/health", "/api/version")
}

// get drives one request through the chain with the lane's session.
func (e *perfEnv) get(b testing.TB, path string) *httptest.ResponseRecorder {
	b.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://127.0.0.1"+path, nil)
	if err != nil {
		b.Fatalf("build request %s: %v", path, err)
	}
	req.Header.Set("Cookie", e.cookie)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	rr := httptest.NewRecorder()
	serveChain(e.s).ServeHTTP(rr, secureRequest(req))
	if rr.Code != http.StatusOK {
		b.Fatalf("GET %s: %d %s", path, rr.Code, perfTrim(rr.Body.String()))
	}
	return rr
}

// emptyProfileBytes is the size ceiling of a profile that holds nothing but its header. A gzipped
// profile with no samples stays under it; one sample puts it well over.
const emptyProfileBytes = 200

// emptyProfile reports whether a written profile recorded nothing. The runtime exposes no sample count,
// so size is the only signal: a header-only profile would otherwise read as "this path allocates
// nothing", which is the kind of false clean result this harness exists to prevent.
func emptyProfile(path string) bool {
	fi, err := os.Stat(path)
	return err != nil || fi.Size() < emptyProfileBytes
}

// perfProfiles wraps the measured body with the pprof writers a named scenario asked for.
func perfProfiles(b testing.TB) func() {
	b.Helper()
	kind := os.Getenv("PERF_PROFILE")
	if kind == "" {
		return func() {}
	}
	pattern := os.Getenv("PERF_BENCH")
	if pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil || !re.MatchString(b.Name()) {
			return func() {}
		}
	} else if !strings.Contains(b.Name(), perfPrefix+"RequestMix") {
		return func() {}
	}
	out := os.Getenv("PERF_OUT")
	if out == "" {
		out = "/tmp/mike-perf"
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		b.Fatalf("perf out dir: %v", err)
	}
	name := strings.TrimPrefix(b.Name(), "Benchmark")
	var cpu *os.File
	if kind == "cpu" || kind == "all" {
		f, err := os.Create(filepath.Join(out, "cpu-"+name+".out"))
		if err != nil {
			b.Fatalf("cpu profile: %v", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			b.Fatalf("start cpu profile: %v", err)
		}
		cpu = f
	}
	runtime.MemProfileRate = 1
	return func() {
		if cpu != nil {
			pprof.StopCPUProfile()
			cpu.Close()
		}
		if kind == "mem" || kind == "all" {
			f, err := os.Create(filepath.Join(out, "heap-"+name+".out"))
			if err != nil {
				b.Errorf("heap profile: %v", err)
				return
			}
			defer f.Close()
			runtime.GC()
			if err := pprof.WriteHeapProfile(f); err != nil {
				b.Errorf("write heap profile: %v", err)
			}
			if emptyProfile(f.Name()) {
				b.Errorf("heap profile %s recorded nothing", f.Name())
			}
		}
		if kind == "alloc" || kind == "all" {
			f, err := os.Create(filepath.Join(out, "alloc-"+name+".out"))
			if err != nil {
				b.Errorf("alloc profile: %v", err)
				return
			}
			defer f.Close()
			// "allocs" is the cumulative profile. "heap" — what WriteHeapProfile writes — answers
			// only what is still live, which for a request path that drops every body is nothing.
			p := pprof.Lookup("allocs")
			if p == nil {
				b.Errorf("no allocs profile registered")
				return
			}
			if err := p.WriteTo(f, 0); err != nil {
				b.Errorf("write alloc profile: %v", err)
			}
			if emptyProfile(f.Name()) {
				b.Errorf("alloc profile %s recorded nothing", f.Name())
			}
		}
	}
}

// ---------------------------------------------------------------------------
// The request path
// ---------------------------------------------------------------------------

// BenchmarkPerfRequestMix is the lane's headline number: one round of everything the board sends,
// compressed, over a seeded board.
func BenchmarkPerfRequestMix(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	mix := env.mix
	for i := range b.N {
		env.get(b, mix[int(i)%len(mix)])
	}
}

// BenchmarkPerfMessageWindow measures the hottest single route: one 25-row window of a real thread,
// which is where the window rebuild, the tool-result truncation and the redaction all live.
func BenchmarkPerfMessageWindow(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	pr := env.projects[0]
	path := "/api/projects/" + pr.id + "/tasks/" + pr.windowTasks[0] + "/messages?" + perfWindowQuery
	for range b.N {
		env.get(b, path)
	}
}

// BenchmarkPerfThreadPaging measures the scroll: the page older than the window the client holds.
func BenchmarkPerfThreadPaging(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	pr := env.projects[0]
	base := "/api/projects/" + pr.id + "/tasks/" + pr.windowTasks[0] + "/messages?" + perfWindowQuery
	if pr.cursor == "" {
		rr := env.get(b, base)
		pr.cursor = rr.Header().Get("X-Messages-Before")
	}
	if pr.cursor == "" {
		b.Skip("the seeded thread is shorter than one window")
	}
	path := base + "&before=" + url.QueryEscape(pr.cursor)
	for range b.N {
		env.get(b, path)
	}
}

// BenchmarkPerfBoardAndTaskList measures the board and the task list, the two routes a client polls
// most, on the busiest project.
func BenchmarkPerfBoardAndTaskList(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	pr := env.projects[0]
	board := "/api/projects/" + pr.id + "/board"
	list := "/api/projects/" + pr.id + "/tasks"
	for i := range b.N {
		if i%2 == 0 {
			env.get(b, board)
		} else {
			env.get(b, list)
		}
	}
}

// BenchmarkPerfGitPanel measures the git routes, each of which spawns a git process, so the floor here
// is subprocess cost rather than handler cost.
func BenchmarkPerfGitPanel(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	pr := env.projects[0]
	paths := []string{
		"/api/projects/" + pr.id + "/git/status",
		"/api/projects/" + pr.id + "/git/branches",
		"/api/projects/" + pr.id + "/git/log?full=1",
		"/api/projects/" + pr.id + "/git/diff",
	}
	for i := range b.N {
		env.get(b, paths[int(i)%len(paths)])
	}
}

// BenchmarkPerfCompressed is the request mix with brotli offered; BenchmarkPerfUncompressed is the same
// body with nothing offered. The difference between them is the cost of the compressor, which the rest
// of the lane cannot isolate.
func BenchmarkPerfCompressed(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	env.getEncoding(b, "br, gzip")
}

func BenchmarkPerfUncompressed(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	env.getEncoding(b, "identity")
}

// getEncoding drives the mix with one Accept-Encoding offer, so the compressor's cost is the gap
// between two runs of the same body.
func (e *perfEnv) getEncoding(b *testing.B, offer string) {
	b.Helper()
	mix := e.mix
	for i := range b.N {
		req, err := http.NewRequest(http.MethodGet, "https://127.0.0.1"+mix[int(i)%len(mix)], nil)
		if err != nil {
			b.Fatalf("build request: %v", err)
		}
		req.Header.Set("Cookie", e.cookie)
		req.Header.Set("Accept-Encoding", offer)
		rr := httptest.NewRecorder()
		serveChain(e.s).ServeHTTP(rr, secureRequest(req))
		if rr.Code != http.StatusOK {
			b.Fatalf("GET: %d %s", rr.Code, perfTrim(rr.Body.String()))
		}
	}
}

// perfJSON is the tool payload's wire form: the same encoder the executor writes rows with.
func perfJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// perfTrim keeps a failure message readable when the body is a whole board.
func perfTrim(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// ---------------------------------------------------------------------------
// The stream: what a subscribed board pays
// ---------------------------------------------------------------------------

// BenchmarkPerfStreamFanout measures the hub's cost per broadcast with the clients a real browser
// session has: each subscribed to the project and to the open task, draining frames.
func BenchmarkPerfStreamFanout(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	clients := perfIntEnv("PERF_WS_CLIENTS", 3)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	pr := env.projects[0]
	task := pr.windowTasks[0]
	for i := 0; i < clients; i++ {
		env.perfSubscribe(b, ctx, pr.id, task)
	}

	taskRow, terr := env.s.store.Task(pr.id, task)
	if terr != nil || taskRow == nil {
		b.Fatalf("read the seeded task: %v", terr)
	}
	for range b.N {
		env.s.appStreamMgr.BroadcastTaskUpdated(pr.id, taskRow)
	}
}

// perfSubscribe opens one stream connection and subscribes it the way the frontend does, then drains
// frames so a slow reader never becomes the measurement.
func (e *perfEnv) perfSubscribe(b testing.TB, ctx context.Context, projectID, taskID string) {
	b.Helper()
	wsURL := "ws" + strings.TrimPrefix(e.httpSrv.URL, "http") + "/api/stream"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{e.cookie}},
	})
	if err != nil {
		b.Fatalf("dial the app stream: %v", err)
	}
	sub := func(t string, data map[string]any) {
		raw, _ := json.Marshal(map[string]any{"type": t, "data": data})
		if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
			b.Fatalf("subscribe over the stream: %v", err)
		}
	}
	sub("subscribe_project", map[string]any{"project_id": projectID})
	sub("subscribe_task", map[string]any{"project_id": projectID, "task_id": taskID})

	go func() {
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}()
	b.Cleanup(func() { _ = conn.CloseNow() })
}

// BenchmarkPerfFileWatch measures what one keystroke costs the server: a file lands in a watched
// worktree, the watcher wakes git, and the board is told. This is the path the flight recorder shows
// as most of a live process's blocked time.
func BenchmarkPerfFileWatch(b *testing.B) {
	env := perfEnvironment(b)
	defer perfProfiles(b)()
	pr := env.projects[0]
	task := pr.windowTasks[0]
	// A running task owns a checkout, and that is what the watcher follows, so the scenario creates one
	// the way the executor does. A host where git refuses the checkout skips: the checkout is not what
	// the scenario measures.
	worktree, _, werr := env.s.executor.WorktreeMgr().CreateWorktree(pr.id, task, "task/"+task, "HEAD")
	if werr != nil {
		b.Skipf("no worktree to watch: %v", werr)
	}
	if _, err := os.Stat(worktree); err != nil {
		b.Skipf("the worktree is not on disk: %v", err)
	}
	// One round can take a second on a busy watcher, so the budget is generous: a stream that stops
	// answering must be reported as a failure rather than end the measurement early.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	e2 := env.perfStreamReader(b, ctx, pr.id, task)

	env.s.appStreamMgr.WatchWorktree(task, pr.id)
	for i := range b.N {
		name := fmt.Sprintf("perf_write_%06d.go", i)
		if err := os.WriteFile(filepath.Join(worktree, name), []byte("package main\n"), 0o644); err != nil {
			b.Fatalf("write into the watched tree: %v", err)
		}
		if !e2.waitFor(ctx, name) {
			b.Fatalf("the watcher never reported %s", name)
		}
	}
}

// perfStreamReader is one stream connection that can wait for a frame naming a path.
type perfStreamReader struct {
	conn *websocket.Conn
}

func (e *perfEnv) perfStreamReader(b testing.TB, ctx context.Context, projectID, taskID string) *perfStreamReader {
	b.Helper()
	wsURL := "ws" + strings.TrimPrefix(e.httpSrv.URL, "http") + "/api/stream"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": []string{e.cookie}},
	})
	if err != nil {
		b.Fatalf("dial the app stream: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"type": "subscribe_project", "data": map[string]any{"project_id": projectID}})
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		b.Fatalf("subscribe to the project: %v", err)
	}
	b.Cleanup(func() { _ = conn.CloseNow() })
	return &perfStreamReader{conn: conn}
}

// waitFor reads until a frame names want, so the measurement covers the watcher and the fan-out and not
// only the write. fsnotify coalesces events, so a reader that did not wait would time the cheapest case
// and report it as typical.
func (r *perfStreamReader) waitFor(ctx context.Context, want string) bool {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, raw, err := r.conn.Read(readCtx)
		cancel()
		if err != nil {
			return false
		}
		if strings.Contains(string(raw), want) {
			return true
		}
	}
	return false
}

// perfIntEnv reads a positive integer setting from the environment, or its default.
func perfIntEnv(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n <= 0 {
		return def
	}
	return n
}
