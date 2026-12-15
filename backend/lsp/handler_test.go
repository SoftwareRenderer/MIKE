package lsp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"mike/backend/types"
)

// mockRegistry is the test double for lspRegistry. It resolves a .go file to a gopls ServerConfig,
// mirroring the default registry the handler tests depend on, and answers nothing else.
type mockRegistry struct{}

// newTestRegistry returns the lspRegistry test double.
func newTestRegistry() lspRegistry {
	return mockRegistry{}
}

func (mockRegistry) Lookup(fileOrPath string) *ServerConfig {
	ext := strings.TrimPrefix(filepath.Ext(fileOrPath), ".")
	if ext == "go" {
		return &ServerConfig{
			Command:  "gopls",
			Language: "go",
		}
	}
	return nil
}

// mockProcessManager is the test double for the handler's lspManager: it captures the messages it was
// sent and can inject server answers.
type mockProcessManager struct {
	mu        sync.Mutex
	processes map[string]*mockProcess // key: "workspace\tlanguage"
	nextID    int
	// sentMessages are the messages sent to the server, in order.
	sentMessages []jsontext.Value
	// sendErr, when set, is what every send to the server answers with.
	sendErr   error
	messageCh chan ServerMessage
	// memoryQuery records the last (workspace, file) the memory endpoint asked about, so a
	// refusal can be proved to have asked the manager nothing.
	memoryQuery [2]string
	// initReplies is the connection-level initialize answer the manager carries, keyed by
	// process key: it outlives every socket because the connection that answered outlives them.
	initReplies map[string]jsontext.Value
}

// mockProcess wraps LSPProcess with a test-only reference count.
type mockProcess struct {
	*LSPProcess
	refCount int
}

// wsKey is the connection key a test's workspace speaks under — the string the manager stamps a server
// frame with and the handler matches a notification against.
func wsKey(workspacePath string) string { return ProcessKey(workspacePath, "go") }

func newMockProcessManager() *mockProcessManager {
	return &mockProcessManager{
		processes: make(map[string]*mockProcess),
		messageCh: make(chan ServerMessage, 1024),
	}
}

func (m *mockProcessManager) EnsureProcess(_ context.Context, workspacePath, language string) (*LSPProcess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := ProcessKey(workspacePath, language)
	if mp, ok := m.processes[key]; ok {
		mp.refCount++
		return mp.LSPProcess, nil
	}
	m.nextID++
	mp := &mockProcess{
		LSPProcess: &LSPProcess{
			Workspace: workspacePath,
			Language:  language,
		},
		refCount: 1,
	}
	m.processes[key] = mp
	return mp.LSPProcess, nil
}

func (m *mockProcessManager) Release(workspacePath, language string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := ProcessKey(workspacePath, language)
	if mp, ok := m.processes[key]; ok {
		mp.refCount--
		if mp.refCount <= 0 {
			delete(m.processes, key)
		}
	}
}

func (m *mockProcessManager) SendToServer(_ context.Context, process *LSPProcess, msg jsontext.Value) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentMessages = append(m.sentMessages, msg)
	return m.sendErr
}

func (m *mockProcessManager) ServerMessageCh() <-chan ServerMessage {
	return m.messageCh
}

func (m *mockProcessManager) InitReply(workspacePath, language string) (jsontext.Value, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply, ok := m.initReplies[ProcessKey(workspacePath, language)]
	return reply, ok
}

func (m *mockProcessManager) RecordInitReply(workspacePath, language string, reply jsontext.Value) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.initReplies == nil {
		m.initReplies = make(map[string]jsontext.Value)
	}
	m.initReplies[ProcessKey(workspacePath, language)] = reply
}

// seedInitReply stands in for the tool-path handshake having answered before the first editor
// speaks on the connection.
func (m *mockProcessManager) seedInitReply(workspacePath, language string, reply jsontext.Value) {
	m.RecordInitReply(workspacePath, language, reply)
}

func (m *mockProcessManager) SandboxMemory(workspacePath, filePath string) *types.LSPSandboxMemory {
	m.mu.Lock()
	m.memoryQuery = [2]string{workspacePath, filePath}
	m.mu.Unlock()
	return &types.LSPSandboxMemory{Running: true, CurrentMB: 42, LimitMB: 256, PeakMB: 64, OOMKills: 1}
}

func (m *mockProcessManager) memoryAsked() (string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.memoryQuery[0], m.memoryQuery[1]
}

// goStale makes every send fail, as a bridge whose language server is gone does. A test that follows an
// editor past one refusal must stop being stale: the editor recovers from one recycle and no more.
func (m *mockProcessManager) goStale(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sendErr = err
}

// goHealthy ends what goStale started.
func (m *mockProcessManager) goHealthy() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sendErr = nil
}

// Deliver hands the router one frame from one workspace's server, stamped the way the manager stamps
// every frame it forwards.
func (m *mockProcessManager) Deliver(workspaceKey string, msg jsontext.Value) {
	select {
	case m.messageCh <- ServerMessage{WorkspaceKey: workspaceKey, Msg: msg}:
	default:
	}
}

func (m *mockProcessManager) SentMessages() []jsontext.Value {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := make([]jsontext.Value, len(m.sentMessages))
	copy(copied, m.sentMessages)
	return copied
}

func (m *mockProcessManager) ProcessCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.processes)
}

// testClient wraps a WebSocket connection for a test.
type testClient struct {
	conn      *websocket.Conn
	channelID int64
	workspace string
	language  string
}

// send sends a raw JSON message to the server, with no hints added.
func (c *testClient) send(t *testing.T, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write error: %v", err)
	}
}

// sendLSP sends a JSON-RPC message with _ch, _workspace, _lang, _file hints.
func (c *testClient) sendLSP(t *testing.T, v any) {
	t.Helper()
	msgMap, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("sendLSP expects map[string]any, got %T", v)
	}
	msgMap["_ch"] = c.channelID
	msgMap["_workspace"] = c.workspace
	msgMap["_lang"] = c.language
	c.send(t, msgMap)
}

// receive reads one JSON message from the server.
func (c *testClient) receive(t *testing.T) jsontext.Value {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, data, err := c.conn.Read(ctx)
	if err != nil {
		t.Fatalf("read error: %v", err)
	}
	return data
}

// receiveJSON reads one message and unmarshals it as JSON-RPC.
func (c *testClient) receiveJSON(t *testing.T) jsonRPCMessage {
	t.Helper()
	data := c.receive(t)
	var msg jsonRPCMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatalf("unmarshal error: %v, data: %s", err, data)
	}
	return msg
}

// startTestServer starts a test HTTP server and returns its base URL.
func startTestServer(t *testing.T, handler *LSPHandler) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/lsp", handler.HandleLSP)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// connectClient connects a WebSocket client to the test server.
func connectClient(t *testing.T, url string) *testClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, url+"/api/lsp", nil)
	if err != nil {
		t.Fatalf("dial error: %v", err)
	}
	return &testClient{conn: conn}
}

// subscribeClient connects and subscribes to a workspace with a channel ID, and drains the
// $server/lspReady notification the handler sends.
func subscribeClient(t *testing.T, url string, channelID int64, workspace, file, language string) *testClient {
	t.Helper()
	client := &testClient{
		conn:      nil,
		channelID: channelID,
		workspace: workspace,
		language:  language,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, url+"/api/lsp", nil)
	if err != nil {
		t.Fatalf("dial error: %v", err)
	}
	client.conn = conn

	client.send(t, map[string]any{
		"_ch":    channelID,
		"method": "workspace/subscribe",
		"params": map[string]any{
			"workspace": workspace,
			"file":      file,
		},
	})

	// The $server/lspReady notification handleSubscription sent: the read below waits for it.
	client.receiveJSON(t)

	return client
}

// subscribeClientDefault subscribes with channelID=1 and language="go".
func subscribeClientDefault(t *testing.T, url, workspace, file string) *testClient {
	return subscribeClient(t, url, 1, workspace, file, "go")
}

// sendRequestFrame sends one JSON-RPC request over an editor socket. The params travel only when
// the method has them.
func sendRequestFrame(t *testing.T, c *testClient, id int, method string, params map[string]any) {
	t.Helper()
	frame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		frame["params"] = params
	}
	c.sendLSP(t, frame)
}

// sendHover asks for the hover position every pipeline test has open.
func sendHover(t *testing.T, c *testClient, id int) {
	t.Helper()
	sendRequestFrame(t, c, id, "textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": "file:///main.go"}})
}

// sendInitialize sends the bare initialize request, without the routing stamps a subscribed
// client puts on its frames.
func sendInitialize(t *testing.T, c *testClient, id int) {
	t.Helper()
	sendRequestFrame(t, c, id, "initialize", nil)
}

// TestRequestIsAnsweredWhenItsServerIsGone: the browser is answered even when its language server is
// gone, instead of waiting on a request nobody will answer. A request dropped without an answer also
// leaves the id mappings behind, and those route every later answer.
func TestRequestIsAnsweredWhenItsServerIsGone(t *testing.T) {
	mgr := newMockProcessManager()
	// The real manager wraps the sentinel; the double has to, or it tests a shape nothing sends.
	mgr.sendErr = fmt.Errorf("sandbox client %w for workspace=/tmp/test-project lang=go", errStaleClient)
	reg := newTestRegistry()
	handler := NewLSPHandler(reg, mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, "/tmp/test-project", "main.go")

	client.sendLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "textDocument/completion",
		"params":  map[string]any{"textDocument": map[string]any{"uri": "file:///main.go"}},
	})

	msg := client.receiveJSON(t)
	if msg.ID == nil || msg.ID.String() != "5" {
		t.Fatalf("the answer carried id=%v, want the client's own id 5", msg.ID)
	}
	if msg.Error == nil {
		t.Fatalf("a request whose server was gone was answered without an error: %+v", msg)
	}
	if !strings.Contains(msg.Error.Message, "stopped") {
		t.Errorf("error message = %q, want the sentence that says the server stopped", msg.Error.Message)
	}
}

// awaitSentMethod waits until n messages with the method have reached the language server.
func awaitSentMethod(t *testing.T, mgr *mockProcessManager, method string, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := countSentMethods(mgr.SentMessages(), method)
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d %q messages reached the language server, want %d", got, method, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRequestIDsAreRemappedAndAnswersRouteBack: the browser and this handler number requests
// independently, so a request never leaves with the id it arrived with, and its answer comes back
// under the browser's own id. Sent several at once, which is what an editor with open tabs does:
// the numbering has to be unique, because a repeated backend id routes one answer to the wrong
// waiter.
func TestRequestIDsAreRemappedAndAnswersRouteBack(t *testing.T) {
	browserIDs := []int{5, 20, 30}
	mgr := newMockProcessManager()
	handler := NewLSPHandler(newTestRegistry(), mgr)
	defer handler.Close()

	url := startTestServer(t, handler)
	client := subscribeClientDefault(t, url, "/tmp/test-project", "main.go")

	for _, id := range browserIDs {
		client.sendLSP(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "textDocument/definition",
			"params":  map[string]any{"textDocument": map[string]any{"uri": "file:///main.go"}},
		})
	}

	sent := waitForSentMessages(t, mgr, len(browserIDs))
	if len(sent) != len(browserIDs) {
		t.Fatalf("%d requests reached the language server, want %d", len(sent), len(browserIDs))
	}
	backendIDs := map[string]bool{}
	for _, msg := range sent {
		var m map[string]any
		if err := json.Unmarshal(msg, &m); err != nil {
			t.Fatalf("a forwarded request is not JSON: %v", err)
		}
		backendID := fmt.Sprint(m["id"])
		if backendIDs[backendID] {
			t.Errorf("two requests were forwarded under backend id %s", backendID)
		}
		for _, want := range browserIDs {
			if backendID == fmt.Sprint(want) {
				t.Errorf("request %s reached the language server under the browser's own id", backendID)
			}
		}
		backendIDs[backendID] = true
	}

	for _, msg := range sent {
		var m map[string]any
		if err := json.Unmarshal(msg, &m); err != nil {
			t.Fatalf("a forwarded request is not JSON: %v", err)
		}
		resp, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": []any{}})
		if err != nil {
			t.Fatal(err)
		}
		mgr.Deliver(wsKey("/tmp/test-project"), resp)
	}

	answered := map[string]bool{}
	for range browserIDs {
		resp := client.receiveJSON(t)
		if resp.ID == nil {
			t.Fatal("an answer arrived with no id")
		}
		if resp.Result == nil {
			t.Errorf("the answer for id=%s carried no result", resp.ID)
		}
		answered[resp.ID.String()] = true
	}
	for _, want := range browserIDs {
		if !answered[fmt.Sprint(want)] {
			t.Errorf("the browser never got an answer under its own id %d; got %v", want, answered)
		}
	}
}

// writeInit writes an initialize request and returns the failure instead of reporting it, so the caller
// can send it from a goroutine the test goroutine joins later.
func writeInit(t *testing.T, c *testClient, id int, workspace, file string) error {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"jsonrpc":    "2.0",
		"id":         id,
		"method":     "initialize",
		"_ch":        c.channelID,
		"_workspace": workspace,
		"_lang":      c.language,
		"_file":      file,
		"params":     map[string]any{"rootUri": "file://" + workspace, "capabilities": map[string]any{}},
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, data)
}

// awaitSentMethodID waits for a request with the method to reach the language server and returns its
// remapped id, which is what a fake server must answer for the response to route.
func awaitSentMethodID(t *testing.T, mgr *mockProcessManager, method string) any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, m := range mgr.SentMessages() {
			var req struct {
				Method string `json:"method"`
				ID     any    `json:"id"`
			}
			if err := json.Unmarshal(m, &req); err == nil && req.Method == method {
				return req.ID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q request reached the language server", method)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// receiveResponseFor reads until the client gets a response, because $/lspReady may arrive on either side
// of it, and fails when the response is not the client's own id and channel, or carries no result.
func receiveResponseFor(t *testing.T, c *testClient, wantID string, wantCh int64) jsonRPCMessage {
	t.Helper()
	for range 4 {
		data := c.receive(t)
		var msg jsonRPCMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("unmarshal error: %v, data: %s", err, data)
		}
		if msg.ID == nil || msg.Method != "" {
			continue
		}
		if msg.ID.String() != wantID {
			t.Fatalf("client %d: response carried id=%s, want its own id %s (data: %s)", c.channelID, msg.ID, wantID, data)
		}
		var hint struct {
			Ch int64 `json:"_ch"`
		}
		if err := json.Unmarshal(data, &hint); err != nil || hint.Ch != wantCh {
			t.Fatalf("client %d: response for id=%s carried _ch=%d (data: %s)", c.channelID, wantID, hint.Ch, data)
		}
		if msg.Error != nil {
			t.Fatalf("client %d: response for id=%s was an error: %s", c.channelID, wantID, msg.Error.Message)
		}
		if msg.Result == nil {
			t.Fatalf("client %d: response for id=%s carried no result", c.channelID, wantID)
		}
		return msg
	}
	t.Fatalf("client %d: no response for id=%s among the first 4 messages", c.channelID, wantID)
	return jsonRPCMessage{}
}

func countSentMethods(sent []jsontext.Value, method string) int {
	count := 0
	for _, m := range sent {
		var req struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(m, &req); err == nil && req.Method == method {
			count++
		}
	}
	return count
}

// subscribeRaceChannel connects and subscribes without the pause subscribeClient takes: the drain read
// already waits for $/lspReady, and this test repeats the handoff often enough to need cheap rounds.
func subscribeRaceChannel(t *testing.T, url string, channelID int64, workspace, file, language string) *testClient {
	t.Helper()
	c := connectClient(t, url)
	c.channelID, c.workspace, c.language = channelID, workspace, language
	c.send(t, map[string]any{
		"_ch":    channelID,
		"method": "workspace/subscribe",
		"params": map[string]any{"workspace": workspace, "file": file},
	})
	c.receiveJSON(t) // $/lspReady for this channel
	return c
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	return data
}

// waitForSentMessages waits until n messages have reached the language server.
func waitForSentMessages(t *testing.T, mgr *mockProcessManager, n int) []jsontext.Value {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		sent := mgr.SentMessages()
		if len(sent) >= n {
			return sent
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d sent message(s), have %d", n, len(sent))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sendInit sends an initialize with the routing hints and no workspace/subscribe.
func sendInit(t *testing.T, c *testClient, id int, workspace, file string) {
	t.Helper()
	c.send(t, map[string]any{
		"jsonrpc":    "2.0",
		"id":         id,
		"method":     "initialize",
		"_ch":        c.channelID,
		"_workspace": workspace,
		"_lang":      c.language,
		"_file":      file,
		"params":     map[string]any{"rootUri": "file://" + workspace, "capabilities": map[string]any{}},
	})
}

// ─── HandleSandboxMemory (GET /api/lsp/memory) ──────────────────────────────

// The POST-is-refused case is asserted at backend/server/routes_method_test.go: the route pattern
// "GET /api/lsp/memory" carries the verb, so a handler-level call cannot reach that decision.

// TestHandleSandboxMemoryAnswersTheQuery: the memory panel asks by query pair, and the two checks
// that guard it happen before anything is asked of the manager that owns the container — a missing
// half of the pair is a 400, a workspace the validator refuses is a 403, and only an allowed pair
// reaches the manager and comes back as the stats object the panel decodes.
func TestHandleSandboxMemoryAnswersTheQuery(t *testing.T) {
	const workspace, file = "/tmp/ws", "/tmp/ws/main.go"
	cases := []struct {
		name      string
		target    string
		validator func(string) bool
		want      int
		asked     bool
	}{
		{"no query at all", "/api/lsp/memory", nil, http.StatusBadRequest, false},
		{"no file", "/api/lsp/memory?workspace=" + workspace, nil, http.StatusBadRequest, false},
		{"no workspace", "/api/lsp/memory?file=" + file, nil, http.StatusBadRequest, false},
		{"a workspace the validator refuses", "/api/lsp/memory?workspace=/etc&file=/etc/passwd",
			func(ws string) bool { return ws == workspace }, http.StatusForbidden, false},
		{"the allowed pair is served", "/api/lsp/memory?workspace=" + workspace + "&file=" + file,
			nil, http.StatusOK, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := newMockProcessManager()
			handler := NewLSPHandler(newTestRegistry(), mgr)
			if tc.validator != nil {
				handler.SetWorkspaceValidator(tc.validator)
			}
			defer handler.Close()

			w := httptest.NewRecorder()
			handler.HandleSandboxMemory(w, httptest.NewRequest(http.MethodGet, tc.target, nil))

			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, tc.want, w.Body.String())
			}
			askedWorkspace, askedFile := mgr.memoryAsked()
			if !tc.asked {
				if askedWorkspace != "" || askedFile != "" {
					t.Errorf("a refused request asked the manager about %q/%q", askedWorkspace, askedFile)
				}
				return
			}
			if askedWorkspace != workspace || askedFile != file {
				t.Errorf("the manager was asked about %q/%q, want %q/%q", askedWorkspace, askedFile, workspace, file)
			}
			var stats types.SandboxMemoryStats
			if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
				t.Fatalf("the body is not the stats object the panel reads: %v (body %s)", err, w.Body.String())
			}
			if !stats.Running || stats.CurrentMB != 42 || stats.LimitMB != 256 || stats.PeakMB != 64 || stats.OOMKills != 1 {
				t.Errorf("stats = %+v, want the manager's answer delivered intact", stats)
			}
		})
	}
}
