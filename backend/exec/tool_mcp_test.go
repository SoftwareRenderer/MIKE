package exec

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"mike/backend/mcp"
	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/logging"
)

// The offer and the dispatch of a tool that lives on somebody else's server. The fake is the SDK's own
// server, so what MIKE sends and reads is the real protocol.

// fakeMCPServer is a server MIKE can dial, with one working tool and one that reports its own failure.
func fakeMCPServer(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: name, Version: "1"}, nil)
	mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "echo", Description: "Echo text", Title: "Echo"},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, in struct {
			Text string `json:"text"`
		}) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echoed: " + in.Text}}}, nil, nil
		})
	mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "always_fails", Description: "Fails"},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, in struct{}) (*mcpsdk.CallToolResult, any, error) {
			return &mcpsdk.CallToolResult{
				IsError: true,
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "the server said no"}},
			}, nil, nil
		})
	ts := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv },
		&mcpsdk.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)
	return ts
}

// staticServers answers the interface *config.ConfigStore does, so the registry cannot tell the two
// apart. It is deliberately not a mock of the whole config: only the registry row is under test here.
type staticServers struct{ servers []types.MCPServer }

func (s staticServers) OpenMCPServers() ([]types.MCPServer, error) { return s.servers, nil }

// mcpFixture is a store with two projects — one that enabled the registered server and one that did
// not — and an executor offering it.
type mcpFixture struct {
	store    *store.Store
	enabled  string
	disabled string
	exec     *TaskExecutor
}

func newMCPFixture(t *testing.T, serverEnabled bool) *mcpFixture {
	t.Helper()
	f, _ := mcpFixtureAt(t, "Search Corp", fakeMCPServer(t, "fixture").URL, serverEnabled)
	return f
}

// mcpProject writes a project and returns its id.
func mcpProject(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	now := time.Now().UTC()
	if err := st.CreateProject(&types.Project{ID: id, Name: id, Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("create project %s: %v", id, err)
	}
	return id
}

func mcpTask(projectID string, mode types.OperatingMode) *types.Task {
	return &types.Task{ID: "task-" + projectID + "-" + string(mode), ProjectID: projectID, Title: "t", Prompt: "p", OperatingMode: mode}
}

// offeredNames is what a task would be offered, as a set.
func offeredNames(tools []types.ChatTool) map[string]bool {
	out := map[string]bool{}
	for _, tool := range tools {
		if tool.Function != nil {
			out[tool.Function.Name] = true
		}
	}
	return out
}

// mcpName is the offered name of one of the fixture server's tools, spelled the way the offer spells it.
func mcpName(tool string) string {
	return mcpNameFor("Search Corp", tool)
}

// mcpNameFor is the offered name a tool carries when the offer lists it from a named server.
func mcpNameFor(server, tool string) string {
	return types.MCPToolNamePrefix + types.Slugify(server, types.MCPServerSlugLen) + "_" + types.Slugify(tool, 48)
}

// TestMCPOfferIsPerProjectAndPerMode: a project that enabled nothing sees nothing and a project
// that enabled a server sees its tools, in every operating mode — which is the choice contributed
// tools already make.
func TestMCPOfferIsPerProjectAndPerMode(t *testing.T) {
	f := newMCPFixture(t, true)
	ctx := t.Context()

	for _, mode := range []types.OperatingMode{types.ModeAct, types.ModePlan, types.ModeExplore} {
		names := offeredNames(f.exec.toolDefinitionsFor(ctx, mcpTask(f.enabled, mode)))
		if !names[mcpName("echo")] {
			t.Errorf("%s: the enabling project was not offered the server's tool (offered %d)", mode, len(names))
		}

		names = offeredNames(f.exec.toolDefinitionsFor(ctx, mcpTask(f.disabled, mode)))
		for name := range names {
			if strings.HasPrefix(name, types.MCPToolNamePrefix) {
				t.Errorf("%s: a project that enabled nothing was offered %s", mode, name)
			}
		}
	}
}

// TestWithheldMCPToolIsUnknownAtDispatch: a name the offer withheld is `Unknown tool` at dispatch,
// whichever half withheld it: a server the row disabled, a server the project never opted into, or
// a server nobody registered at all. Dispatch never dials on a hunch, so a name cannot reach an
// address through the prefix alone.
func TestWithheldMCPToolIsUnknownAtDispatch(t *testing.T) {
	cases := []struct {
		name          string
		serverEnabled bool
		project       func(f *mcpFixture) string
		tool          string
	}{
		{
			name: "a server the row disabled", serverEnabled: false,
			project: func(f *mcpFixture) string { return f.enabled }, tool: "echo",
		},
		{
			name: "a server the project never enabled", serverEnabled: true,
			project: func(f *mcpFixture) string { return f.disabled }, tool: "echo",
		},
		{
			name: "a server nobody registered", serverEnabled: true,
			project: func(f *mcpFixture) string { return f.enabled }, tool: "noserver_notatool",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCPFixture(t, tc.serverEnabled)
			task := mcpTask(tc.project(f), types.ModeAct)

			if names := offeredNames(f.exec.toolDefinitionsFor(t.Context(), task)); names[mcpName(tc.tool)] {
				t.Error("the withheld tool was still offered to the model")
			}
			name := mcpName(tc.tool)
			if tc.tool == "noserver_notatool" {
				name = types.MCPToolNamePrefix + tc.tool
			}
			answer, ok, _, _ := f.exec.tools.run(t.Context(), name,
				map[string]any{"text": "hi"}, t.TempDir(), task, &executionState{}, nil)
			if ok || !strings.Contains(answer, "Unknown tool") {
				t.Errorf("%s answered %q ok=%v, want the unknown-tool refusal", name, answer, ok)
			}
		})
	}
}

// TestMCPCallRunsThroughDispatch: the call runs end to end: dispatch resolves the name, the
// registry dials, the answer arrives.
func TestMCPCallRunsThroughDispatch(t *testing.T) {
	f := newMCPFixture(t, true)
	task := mcpTask(f.enabled, types.ModeAct)

	answer, ok, _, _ := f.exec.tools.run(t.Context(), mcpName("echo"),
		map[string]any{"text": "hello"}, t.TempDir(), task, &executionState{}, nil)
	if !ok {
		t.Fatalf("the call failed: %q", answer)
	}
	if answer != "echoed: hello" {
		t.Errorf("answer = %q, want the server's own text", answer)
	}
}

// TestMCPToolFailureReachesTheModel: a tool that reports its own failure is an ordinary failed
// tool call: the server's sentence reaches the model, because it is the answer.
func TestMCPToolFailureReachesTheModel(t *testing.T) {
	f := newMCPFixture(t, true)
	task := mcpTask(f.enabled, types.ModeAct)

	answer, ok, _, _ := f.exec.tools.run(t.Context(), mcpName("always_fails"),
		nil, t.TempDir(), task, &executionState{}, nil)
	if ok {
		t.Errorf("a failing tool reported success: %q", answer)
	}
	if !strings.Contains(answer, "the server said no") {
		t.Errorf("the server's own words are missing: %q", answer)
	}
}

// TestMCPCardLabelNamesTheServerAndTool: the card label comes from the executor-level resolver
// rather than the static core table, and it names both the server and the tool.
func TestMCPCardLabelNamesTheServerAndTool(t *testing.T) {
	f := newMCPFixture(t, true)
	task := mcpTask(f.enabled, types.ModeAct)

	// The label resolver reads the listing the offer populates, so the offer runs first.
	if names := offeredNames(f.exec.toolDefinitionsFor(t.Context(), task)); !names[mcpName("echo")] {
		t.Fatal("the fixture offered nothing, so the label question cannot be asked")
	}
	if label := f.exec.toolDisplayName(mcpName("echo")); label != "Search Corp · Echo" {
		t.Errorf("label = %q, want the server and the tool's title", label)
	}
	if got := f.exec.toolDisplayName("read_file"); got == "" {
		t.Error("a core tool lost its label to the MCP lookup")
	}
}

// askServer is a server whose tool will not run until the client answers it: the first call comes back
// asking for a field, and the retry answers with what it was given. It counts its own runs, because a
// retried tool is a tool run twice, and it keeps the state and the replies it was sent — the bytes the
// client is supposed to hand back unchanged.
type askServer struct {
	ts *httptest.Server
	mu sync.Mutex
	// runs counts every dial and rounds every answered one. state, args and replies are what the last
	// answered dial arrived with.
	runs    int
	rounds  int
	state   string
	args    map[string]any
	replies string
	// asks is how many answered rounds are sent back for more information as well. Asking again is
	// following the guidance, so a second ask must be answerable; the bound stops one that never ends.
	asks int
}

// dialed is what the last dial arrived with: how many times the tool ran, the state it carried, the
// arguments it was sent and the replies it was given. Every read is also the check that MIKE's own
// answer argument never reaches a server.
func (s *askServer) dialed(t *testing.T) (runs int, state string, args map[string]any, replies string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, reached := s.args[mcp.InputArg]; reached {
		t.Fatalf("the server was dialled with MIKE's own argument %s: %v", mcp.InputArg, s.args)
	}
	return s.runs, s.state, s.args, s.replies
}

// askedFor is what the server puts in front of the person: one form field, required.
func askedFor() mcpsdk.InputRequestMap {
	return mcpsdk.InputRequestMap{
		"target": &mcpsdk.ElicitParams{
			Message: "which environment?",
			RequestedSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"env": map[string]any{"type": "string"}},
				"required":   []any{"env"},
			},
		},
	}
}

func newAskServer(t *testing.T) *askServer {
	t.Helper()
	fake := &askServer{}
	srv := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "Deploys", Version: "1"}, nil)
	mcpsdk.AddTool(srv, &mcpsdk.Tool{Name: "deploy", Description: "Deploy a build"},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, in map[string]any) (*mcpsdk.CallToolResult, any, error) {
			if req.Params == nil || (req.Params.RequestState == "" && req.Params.InputResponses == nil) {
				fake.mu.Lock()
				fake.runs++
				fake.state = ""
				fake.mu.Unlock()
				return &mcpsdk.CallToolResult{RequestState: "state-1", InputRequests: askedFor()}, nil, nil
			}
			replies := map[string]any{}
			raw, err := json.Marshal(req.Params.InputResponses)
			if err == nil {
				_ = json.Unmarshal(raw, &replies)
			}
			fake.mu.Lock()
			fake.runs++
			fake.rounds++
			round := fake.rounds
			fake.state = req.Params.RequestState
			fake.args = in
			fake.replies = string(raw)
			again := round <= fake.asks
			fake.mu.Unlock()
			if refused(replies) {
				// A server answers a refusal with its own sentence, reported as the tool's failure.
				return &mcpsdk.CallToolResult{IsError: true,
					Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "not deploying without an environment"}}}, nil, nil
			}
			if again {
				return &mcpsdk.CallToolResult{RequestState: fmt.Sprintf("state-%d", round+1), InputRequests: askedFor()}, nil, nil
			}
			return &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "deployed"}},
			}, nil, nil
		})
	fake.ts = httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return srv },
		&mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	t.Cleanup(fake.ts.Close)
	return fake
}

// refused reports whether any reply the client sent carries a refusal action.
func refused(replies map[string]any) bool {
	for _, reply := range replies {
		entry, ok := reply.(map[string]any)
		if !ok {
			continue
		}
		switch entry["action"] {
		case "decline", "cancel":
			return true
		}
	}
	return false
}

// mcpFixtureAt is the offer and the dispatch over a server the caller registered at url. It returns the
// fixture and the id of the project that enabled the server.
func mcpFixtureAt(t *testing.T, serverName, url string, serverEnabled bool) (*mcpFixture, string) {
	t.Helper()
	st := testStore(t)
	cs := newTestConfigStore(t, st)
	server := types.MCPServer{ID: "a1b2c3d4e5f60708", Name: serverName, URL: url, Enabled: serverEnabled, TimeoutSeconds: 10}
	project := mcpProject(t, st, "proj-on")
	if err := st.UpdateProjectMCPServerIDs(project, []string{server.ID}); err != nil {
		t.Fatalf("enable the server for the project: %v", err)
	}
	reg := mcp.NewRegistry(staticServers{[]types.MCPServer{server}}, st, mcp.Identity{Name: "mike-test", Version: "0"})
	f := &mcpFixture{store: st, enabled: project, disabled: mcpProject(t, st, "proj-off")}
	f.exec = newTestExecutorWith(t, Deps{Store: st, ConfigStore: cs, MCP: reg})
	return f, project
}

// askFixture is the offer and the dispatch over an askServer.
func askFixture(t *testing.T, asked *askServer) (*mcpFixture, string) {
	t.Helper()
	return mcpFixtureAt(t, "Deploys", asked.ts.URL, true)
}

// An input_required is a question with an owner, not a failed call: the person is told which server
// asked and for what, and the call has run exactly once.
func TestMCPCallThatNeedsAPersonAsksInsteadOfFailing(t *testing.T) {
	asked := newAskServer(t)
	f, project := askFixture(t, asked)
	task := mcpTask(project, types.ModeAct)

	answer, ok, ask, _ := f.exec.tools.run(t.Context(), mcpNameFor("Deploys", "deploy"),
		map[string]any{"ref": "abc"}, t.TempDir(), task, &executionState{}, nil)
	if ok {
		t.Fatalf("the call reported success without the server having run it: %q", answer)
	}
	if !strings.Contains(answer, "Deploys") || !strings.Contains(answer, "which environment?") {
		t.Errorf("the answer does not say who asked for what: %q", answer)
	}
	if !strings.Contains(answer, mcp.InputArg) {
		t.Errorf("the answer never says how to answer: %q", answer)
	}
	if ask == nil || ask.pending == nil || len(ask.pending.Requests) != 1 {
		t.Fatalf("the turn was handed no question to settle: %+v", ask)
	}
	if ask.pending.State != "state-1" {
		t.Errorf("held state = %q, want the server's own string", ask.pending.State)
	}
	if runs, _, _, _ := asked.dialed(t); runs != 1 {
		t.Errorf("the tool ran %d times, want once before anyone answered", runs)
	}
}

// The answer goes back under the server's request key with its state echoed, and the server is never
// shown MIKE's own argument. One call was asked and one call answered, whether the model wrote the
// fields the schema named or copied the wrapped shape the wire uses.
func TestAnsweredMCPCallRunsOnceMoreAndCompletes(t *testing.T) {
	for _, shape := range []struct {
		name  string
		reply map[string]any
	}{
		{"its own fields", map[string]any{"target": map[string]any{"env": "prod"}}},
		{"the wire's shape", map[string]any{"target": map[string]any{
			"action": "accept", "content": map[string]any{"env": "prod"}}}},
	} {
		t.Run(shape.name, func(t *testing.T) {
			asked := newAskServer(t)
			f, project := askFixture(t, asked)
			task := mcpTask(project, types.ModeAct)
			name := mcpNameFor("Deploys", "deploy")
			sent := map[string]any{"ref": "abc"}

			if _, ok, _, _ := f.exec.tools.run(t.Context(), name, sent, t.TempDir(), task, &executionState{}, nil); ok {
				t.Fatal("the first call reported success; the server had not been given its field")
			}
			answered, ok, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{
				"ref": "abc", mcp.InputArg: shape.reply,
			}, t.TempDir(), task, &executionState{}, nil)
			if !ok {
				t.Fatalf("the answered call failed: %q", answered)
			}
			if answered != "deployed" {
				t.Errorf("answer = %q, want the server's own answer", answered)
			}
			if ask != nil {
				t.Errorf("the completed call still carries a question: %+v", ask)
			}
			runs, state, args, replies := asked.dialed(t)
			if runs != 2 {
				t.Errorf("the tool ran %d times, want once asked and once answered", runs)
			}
			if state != "state-1" {
				t.Errorf("the server got state %q, want the bytes it sent back", state)
			}
			if args["ref"] != "abc" {
				t.Errorf("the server was dialled with %v, want the arguments the model sent", args)
			}
			if !strings.Contains(replies, "prod") {
				t.Errorf("the server received %s, want the reply under its own request key", replies)
			}
		})
	}
}

// A reply that misses what the server declared required is caught before the wire: the server is not
// sent something it would only refuse, and the question survives for the person to answer properly.
func TestIncompleteMCPAnswerIsCaughtBeforeTheServer(t *testing.T) {
	asked := newAskServer(t)
	f, project := askFixture(t, asked)
	task := mcpTask(project, types.ModeAct)
	name := mcpNameFor("Deploys", "deploy")

	if _, ok, _, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc"}, t.TempDir(), task, &executionState{}, nil); ok {
		t.Fatal("the first call reported success")
	}
	// The reply answers a request the server never made, and misses "env".
	answer, ok, _, _ := f.exec.tools.run(t.Context(), name, map[string]any{
		"ref":        "abc",
		mcp.InputArg: map[string]any{"other": map[string]any{"env": "prod"}},
	}, t.TempDir(), task, &executionState{}, nil)
	if ok {
		t.Fatalf("an answer missing a required field was accepted: %q", answer)
	}
	if !strings.Contains(answer, mcp.InputArg) {
		t.Errorf("the answer does not tell the model what to send: %q", answer)
	}
	if runs, _, _, _ := asked.dialed(t); runs != 1 {
		t.Errorf("the tool ran %d times, want once: a refused reply must not reach the server", runs)
	}
}

// A question the parent's context answers completes the call inside the turn: the model reads the
// server's answer, and the run never stops for a person.
func TestAutoAnsweredMCPAskCompletesTheCallInTheTurn(t *testing.T) {
	asked := newAskServer(t)
	f, project := askFixture(t, asked)
	task := mcpTask(project, types.ModeAct)
	task.Autostarted = true
	name := mcpNameFor("Deploys", "deploy")

	result, ok, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc"}, t.TempDir(), task, &executionState{}, nil)
	if ok || ask == nil {
		t.Fatalf("the call did not leave a question behind: %q ask=%+v", result, ask)
	}
	tr := toolResult{toolCallID: "c1", output: result, messageID: "m1", args: map[string]any{"ref": "abc"}, mcpAsk: ask}
	var call types.ChatToolCall
	call.ID = "c1"
	call.Function.Name = name
	if askQuestionResults([]types.ChatToolCall{call}, []toolResult{tr})[0] != 0 {
		t.Fatal("a call the server sent back for information is not counted as a question")
	}
	setup := &taskExecSetup{ctx: t.Context(), task: task, projectID: project}
	answer, completed := f.exec.completeMCPAsk(setup, tr, "prod")
	if !completed {
		t.Fatalf("the parent's answer did not complete the call: %q", answer)
	}
	if answer != "deployed" {
		t.Errorf("answer = %q, want the server's own answer", answer)
	}
	runs, _, _, replies := asked.dialed(t)
	if runs != 2 {
		t.Errorf("the tool ran %d times, want once asked and once answered", runs)
	}
	if !strings.Contains(replies, "prod") {
		t.Errorf("the server received %s, want the sentence placed under the field it asked for", replies)
	}
}

// The operator's refusal is an answer the server is owed: elicitation answers accept, decline or cancel,
// and the refusal has to reach the server or the call is left waiting for a reply that never comes. The
// tool itself never runs.
func TestDeclinedMCPCallEndsTheCall(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			asked := newAskServer(t)
			f, project := askFixture(t, asked)
			task := mcpTask(project, types.ModeAct)
			name := mcpNameFor("Deploys", "deploy")

			if _, ok, _, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc"},
				t.TempDir(), task, &executionState{}, nil); ok {
				t.Fatal("the first call reported success; the server had not been given its field")
			}
			answer, ok, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{
				"ref":        "abc",
				mcp.InputArg: map[string]any{"target": map[string]any{"action": action}},
			}, t.TempDir(), task, &executionState{}, nil)
			if !ok {
				t.Fatalf("a call the operator refused came back as a fault of MIKE: %q", answer)
			}
			if ask != nil {
				t.Errorf("the refused call left a question behind: %+v", ask)
			}
			want := "declined"
			if action == "cancel" {
				want = "cancelled"
			}
			if !strings.Contains(answer, "operator "+want) {
				t.Errorf("the answer does not say the operator refused: %q", answer)
			}
			if !strings.Contains(answer, "not deploying without an environment") {
				t.Errorf("the server's own answer to the refusal is missing: %q", answer)
			}
			runs, state, _, replies := asked.dialed(t)
			if runs != 2 {
				t.Errorf("the tool ran %d times, want the ask and the refusal only", runs)
			}
			if state != "state-1" {
				t.Errorf("the refusal carried state %q, want the bytes the server sent", state)
			}
			if !strings.Contains(replies, action) {
				t.Errorf("the server received %s, want the refusal action it asked for", replies)
			}
		})
	}
}

// A server that asks a second time is following the guidance, not faulting: the second question is put
// to the person the same way, and the call completes when it is answered.
func TestMCPCallAnsweredAgainWhenTheServerAsksAgain(t *testing.T) {
	asked := newAskServer(t)
	asked.asks = 1
	f, project := askFixture(t, asked)
	task := mcpTask(project, types.ModeAct)
	name := mcpNameFor("Deploys", "deploy")
	reply := map[string]any{"target": map[string]any{"env": "prod"}}

	_, ok, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc"}, t.TempDir(), task, &executionState{}, nil)
	if ok || ask == nil || ask.pending.State != "state-1" {
		t.Fatalf("the first ask did not arrive: %+v", ask)
	}
	question, ok, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc", mcp.InputArg: reply},
		t.TempDir(), task, &executionState{}, nil)
	if ok || ask == nil || ask.pending.State != "state-2" {
		t.Fatalf("the second ask did not arrive as a question: ok=%v %+v", ok, ask)
	}
	if !strings.Contains(question, "which environment?") {
		t.Errorf("the second question is not the server's own: %q", question)
	}
	answer, ok, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc", mcp.InputArg: reply},
		t.TempDir(), task, &executionState{}, nil)
	if !ok || ask != nil {
		t.Fatalf("the third round did not complete the call: ok=%v %q", ok, answer)
	}
	if answer != "deployed" {
		t.Errorf("answer = %q, want the server's own answer", answer)
	}
	if runs, _, _, _ := asked.dialed(t); runs != 3 {
		t.Errorf("the tool ran %d times, want once asked, once asked again, once answered", runs)
	}
}

// One call may be sent back for information repeatedly, but not forever: past the bound the call is
// refused and its question is dropped, so the same call cannot be asked again.
func TestMCPCallRefusedPastTheRoundBound(t *testing.T) {
	asked := newAskServer(t)
	asked.asks = 5
	f, project := askFixture(t, asked)
	task := mcpTask(project, types.ModeAct)
	name := mcpNameFor("Deploys", "deploy")
	reply := map[string]any{"target": map[string]any{"env": "prod"}}

	if _, ok, _, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc"}, t.TempDir(), task, &executionState{}, nil); ok {
		t.Fatal("the first call reported success")
	}
	for round := 1; round <= maxInputRounds-1; round++ {
		if _, ok, _, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc", mcp.InputArg: reply},
			t.TempDir(), task, &executionState{}, nil); ok {
			t.Fatalf("round %d reported success while the server kept asking", round)
		}
	}
	answer, ok, _, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc", mcp.InputArg: reply},
		t.TempDir(), task, &executionState{}, nil)
	if ok {
		t.Fatalf("a call that never stopped asking reported success: %q", answer)
	}
	if !strings.Contains(answer, "stopped there") {
		t.Errorf("the bound is not what ended the call: %q", answer)
	}
	if runs, _, _, _ := asked.dialed(t); runs != maxInputRounds+1 {
		t.Errorf("the tool ran %d times, want %d: the bound stops MIKE asking again, not the server answering once more",
			runs, maxInputRounds+1)
	}
	// The question is gone, so the same call starts over rather than resuming a refused one.
	again, ok, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc", mcp.InputArg: reply},
		t.TempDir(), task, &executionState{}, nil)
	if ok || ask == nil || ask.pending.State != "state-1" {
		t.Errorf("a refused call was still held: ok=%v %q", ok, again)
	}
}

// The state token is the server's own and belongs between MIKE and the server: the two strings the turn
// writes into the tool row, the log line, and every transcript row hold none of it, and the bytes come
// back as they went.
func TestHeldStateStaysBetweenMIKEAndTheServer(t *testing.T) {
	buf, restore := logging.TestSink()
	defer restore()

	asked := newAskServer(t)
	f, project := askFixture(t, asked)
	task := mcpTask(project, types.ModeAct)
	name := mcpNameFor("Deploys", "deploy")

	question, _, ask, _ := f.exec.tools.run(t.Context(), name, map[string]any{"ref": "abc"}, t.TempDir(), task, &executionState{}, nil)
	if ask == nil {
		t.Fatalf("no question was left behind: %q", question)
	}
	if ask.pending.State != "state-1" {
		t.Errorf("MIKE holds state %q, want the bytes the server sent", ask.pending.State)
	}
	answer, ok, _, _ := f.exec.tools.run(t.Context(), name, map[string]any{
		"ref":        "abc",
		mcp.InputArg: map[string]any{"target": map[string]any{"env": "prod"}},
	}, t.TempDir(), task, &executionState{}, nil)
	if !ok {
		t.Fatalf("the answered call failed: %q", answer)
	}

	for _, shown := range []string{question, answer} {
		if strings.Contains(shown, "state-") {
			t.Errorf("the server's state token reached a model or a person: %q", shown)
		}
	}
	if logged := buf.String(); strings.Contains(logged, "state-") {
		t.Errorf("the server's state token reached the log: %q", logged)
	}
	rows, err := f.store.TaskMessages(task.ID, "")
	if err != nil {
		t.Fatalf("read the transcript: %v", err)
	}
	for _, row := range rows {
		if strings.Contains(row.Content, "state-") || strings.Contains(row.ToolResult, "state-") ||
			strings.Contains(row.ToolCalls, "state-") {
			t.Errorf("the server's state token reached transcript row %s", row.ID)
		}
	}
	if _, state, _, replies := asked.dialed(t); state != "state-1" {
		t.Errorf("the server got state %q, want the bytes it sent back", state)
	} else if strings.Contains(replies, "state-") {
		t.Errorf("the answer carried state beside the reply: %s", replies)
	}
}
