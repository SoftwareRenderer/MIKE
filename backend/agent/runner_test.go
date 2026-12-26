package agent

import (
	"context"
	"encoding/json/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/extensions"
	"mike/pkg/agent"
)

// mockAdapter is an agent.AgentAdapter whose every answer a test sets: the bytes it encodes, the events
// it parses, and the subprocess configuration it reports.
type mockAdapter struct {
	mu               sync.Mutex
	initConfig       []byte
	subprocessConfig agent.SubprocessConfig
	encodeResponses  map[string][]byte        // cmd -> bytes
	parseResponses   map[string][]agent.Event // input bytes key -> events
	uiResponses      map[string][]byte        // "id:method" -> bytes
	closed           bool
}

func newMockAdapter() *mockAdapter {
	return &mockAdapter{
		encodeResponses: make(map[string][]byte),
		parseResponses:  make(map[string][]agent.Event),
		uiResponses:     make(map[string][]byte),
		subprocessConfig: agent.SubprocessConfig{
			Binary: "cat", // harmless binary for testing pipes
			Args:   []string{},
		},
	}
}

func (m *mockAdapter) SetSubprocessConfig(cfg agent.SubprocessConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subprocessConfig = cfg
}

func (m *mockAdapter) SetEncodeResponse(cmd string, bytes []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.encodeResponses[cmd] = bytes
}

func (m *mockAdapter) SetParseResponse(input string, events []agent.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.parseResponses[input] = events
}

func (m *mockAdapter) Init(_ context.Context, config []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.initConfig = config
	return nil
}

func (m *mockAdapter) SubprocessConfig(_ context.Context) agent.SubprocessConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.subprocessConfig
}

func (m *mockAdapter) EncodeCommand(_ context.Context, cmd string, data []byte) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	if resp, ok := m.encodeResponses[cmd]; ok {
		return resp
	}
	// With no response set for the command, the data goes out as its own JSON line.
	if data != nil {
		return append(data, '\n')
	}
	return []byte("{}\n")
}

func (m *mockAdapter) ParseOutput(_ context.Context, data []byte) []agent.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	if events, ok := m.parseResponses[string(data)]; ok {
		return events
	}
	return nil
}

func (m *mockAdapter) HandleUIRequest(_ context.Context, id, method string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := id + ":" + method
	if resp, ok := m.uiResponses[key]; ok {
		return resp
	}
	return nil
}

func (m *mockAdapter) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
}

func (m *mockAdapter) ListModels(_ context.Context) []agent.AgentModel {
	return nil
}

var _ agent.AgentAdapter = (*mockAdapter)(nil)

func newRunnerWithAdapter(t *testing.T, adapter agent.AgentAdapter, ext *extensions.Extension, sessionName string) *AgentRunner {
	t.Helper()
	worktreePath := t.TempDir()
	cfg := RunnerConfig{
		ExtensionName: ext.Name,
		SessionName:   sessionName,
		WorktreePath:  worktreePath,
		Config:        ext.Config,
		AgentManifest: ext.Manifest.Capabilities.GetAgent(),
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal runner config: %v", err)
	}
	if err := adapter.Init(t.Context(), cfgBytes); err != nil {
		t.Fatalf("initialize adapter: %v", err)
	}
	prepared := &Prepared{
		adapter:      adapter,
		spCfg:        adapter.SubprocessConfig(t.Context()),
		worktreePath: worktreePath,
	}
	runner, err := prepared.Start(nil, "test-task")
	if err != nil {
		t.Fatalf("start prepared runner: %v", err)
	}
	return runner
}

// TestNewAgentRunner_Host runs a host-mode run, where the runner starts the binary itself.
func TestNewAgentRunner_Host(t *testing.T) {
	adapter := newMockAdapter()

	ext := &extensions.Extension{
		Name:    "test-agent",
		Version: "1.0.0",
		Type:    extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{
			DisplayName: "Test Agent",
			Version:     "1.0.0",
			Capabilities: &extensions.Capabilities{
				Agent: &extensions.AgentConfig{},
			},
		},
		Config: map[string]any{},
	}

	runner := newRunnerWithAdapter(t, adapter, ext, "test-session")
	defer runner.Close()

	if runner.PID() <= 0 {
		t.Errorf("expected positive PID, got %d", runner.PID())
	}

	var cfg RunnerConfig
	if err := json.Unmarshal(adapter.initConfig, &cfg); err != nil {
		t.Fatalf("unmarshal init config: %v", err)
	}
	if cfg.ExtensionName != "test-agent" {
		t.Errorf("ExtensionName = %q, want %q", cfg.ExtensionName, "test-agent")
	}
	if cfg.SessionName != "test-session" {
		t.Errorf("SessionName = %q, want %q", cfg.SessionName, "test-session")
	}
}

// TestAgentRunner_Prompt sends the adapter's encoded bytes to the run's stdin.
func TestAgentRunner_Prompt(t *testing.T) {
	adapter := newMockAdapter()
	// `cat` echoes what the runner writes, so the run has a subprocess that answers.
	adapter.SetSubprocessConfig(agent.SubprocessConfig{
		Binary: "cat",
		Args:   []string{},
	})
	adapter.SetEncodeResponse(agent.CommandPrompt, []byte("test-prompt-command\n"))

	ext := &extensions.Extension{
		Name: "test-prompt",
		Type: extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{
			Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}},
		},
	}

	runner := newRunnerWithAdapter(t, adapter, ext, "session")
	defer runner.Close()

	err := runner.Prompt(t.Context(), "hello world")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
}

// TestAgentRunner_Close ends a run: the adapter is closed and a second Close changes nothing.
func TestAgentRunner_Close(t *testing.T) {
	adapter := newMockAdapter()

	ext := &extensions.Extension{
		Name: "test-close",
		Type: extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{
			Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}},
		},
	}

	runner := newRunnerWithAdapter(t, adapter, ext, "session")

	runner.Close()

	adapter.mu.Lock()
	closed := adapter.closed
	adapter.mu.Unlock()
	if !closed {
		t.Error("expected adapter to be closed")
	}

	runner.Close()
}

// TestAgentRunner_ModelName covers the name reported before the agent answers: ModelName says "Agent"
// rather than an empty string, which the model picker would show as a blank model.
func TestAgentRunner_ModelName(t *testing.T) {
	adapter := newMockAdapter()

	ext := &extensions.Extension{
		Name: "test-model",
		Type: extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{
			Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}},
		},
	}

	runner := newRunnerWithAdapter(t, adapter, ext, "session")
	defer runner.Close()

	if name := runner.ModelName(); name != "Agent" {
		t.Errorf("ModelName = %q, want %q", name, "Agent")
	}
}

// TestAgentRunner_QueryStats covers a wait that ends with no answer: the caller gets the zero stats the
// runner holds, not a blocked call.
func TestAgentRunner_QueryStats(t *testing.T) {
	adapter := newMockAdapter()

	ext := &extensions.Extension{
		Name: "test-stats",
		Type: extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{
			Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}},
		},
	}

	runner := newRunnerWithAdapter(t, adapter, ext, "session")
	defer runner.Close()

	// The timeout expires before any answer can arrive.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	stats := runner.QueryStats(ctx)
	if stats.ContextWindow != 0 {
		t.Errorf("ContextWindow = %d, want 0", stats.ContextWindow)
	}
}

// TestAgentRunner_Compact routes a compaction request and reads the answer: a summary on success, an
// error when the agent reports failure.
func TestAgentRunner_Compact(t *testing.T) {
	tests := []struct {
		name           string
		mockEvents     []agent.Event
		wantSummary    string
		wantErrContain string
	}{
		{
			name: "success",
			mockEvents: []agent.Event{
				{
					Type: agent.EventTypeStatus,
					RawData: map[string]any{
						"command": "compact",
						"summary": "compacted summary",
						"success": true,
					},
				},
			},
			wantSummary: "compacted summary",
		},
		{
			name: "failure via Status event",
			mockEvents: []agent.Event{
				{
					Type: agent.EventTypeStatus,
					RawData: map[string]any{
						"command": "compact",
						"summary": "",
						"success": false,
						"error":   "session too small",
					},
				},
			},
			wantErrContain: "session too small",
		},
		{
			name: "failure via Error event",
			mockEvents: []agent.Event{
				{
					Type: agent.EventTypeError,
					RawData: map[string]any{
						"command": "compact",
						"message": "critical failure",
					},
				},
			},
			wantErrContain: "critical failure",
		},
		{
			name: "failure via Status event with success=false but no error message",
			mockEvents: []agent.Event{
				{
					Type: agent.EventTypeStatus,
					RawData: map[string]any{
						"command": "compact",
						"summary": "",
						"success": false,
					},
				},
			},
			wantErrContain: "compaction failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter := newMockAdapter()
			adapter.SetSubprocessConfig(agent.SubprocessConfig{Binary: "cat"})
			adapter.SetEncodeResponse(agent.CommandCompact, []byte("compact-req\n"))
			adapter.SetParseResponse("compact-req\n", tt.mockEvents)

			ext := &extensions.Extension{
				Name:     "test-compact",
				Type:     extensions.ExtensionTypeAgent,
				Manifest: extensions.ExtensionManifest{Version: "1.0.0", Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}}},
			}

			runner := newRunnerWithAdapter(t, adapter, ext, "session")
			defer runner.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			result, err := runner.Compact(ctx)
			if err != nil {
				if tt.wantErrContain == "" {
					t.Fatalf("unexpected error: %v", err)
				}
				if !strings.Contains(err.Error(), tt.wantErrContain) {
					t.Errorf("error = %q, want contain %q", err.Error(), tt.wantErrContain)
				}
				return
			}

			if tt.wantErrContain != "" {
				t.Fatalf("expected error containing %q, got nil", tt.wantErrContain)
			}

			if result.Summary != tt.wantSummary {
				t.Errorf("summary = %q, want %q", result.Summary, tt.wantSummary)
			}
			if result.Err != nil {
				t.Errorf("unexpected result.Err: %v", result.Err)
			}
		})
	}
}

// brokenAdapter answers every adapter call with nothing.
type brokenAdapter struct {
	subprocessConfig agent.SubprocessConfig
}

func (b *brokenAdapter) Init(_ context.Context, config []byte) error {
	return nil
}

func (b *brokenAdapter) SubprocessConfig(_ context.Context) agent.SubprocessConfig {
	return b.subprocessConfig
}

func (b *brokenAdapter) EncodeCommand(_ context.Context, cmd string, data []byte) []byte {
	return nil // simulates a broken/stale adapter
}

func (b *brokenAdapter) ParseOutput(_ context.Context, data []byte) []agent.Event {
	return nil
}

func (b *brokenAdapter) HandleUIRequest(_ context.Context, id, method string) []byte {
	return nil
}

func (b *brokenAdapter) Close() {}

func (b *brokenAdapter) ListModels(_ context.Context) []agent.AgentModel {
	return nil
}

var _ agent.AgentAdapter = (*brokenAdapter)(nil)

// TestAgentRunner_PromptNilEncode reports an error when the adapter encodes nothing.
func TestAgentRunner_PromptNilEncode(t *testing.T) {
	adapter := &brokenAdapter{subprocessConfig: agent.SubprocessConfig{Binary: "cat"}}

	ext := &extensions.Extension{
		Name: "test-nil-encode",
		Type: extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{
			Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}},
		},
	}

	runner := newRunnerWithAdapter(t, adapter, ext, "session")
	defer runner.Close()

	err := runner.Prompt(t.Context(), "hello")
	if err == nil {
		t.Fatal("expected error from Prompt with nil EncodeCommand, got nil")
	}
	if !strings.Contains(err.Error(), "nil") {
		t.Errorf("expected 'nil' in error, got: %v", err)
	}
}

// TestAgentRunner_CloseNilEncode covers Close on a runner whose adapter encodes nothing: ending the run
// must not panic, because it is the cleanup a failed turn still runs.
func TestAgentRunner_CloseNilEncode(t *testing.T) {
	adapter := &brokenAdapter{subprocessConfig: agent.SubprocessConfig{Binary: "cat"}}

	ext := &extensions.Extension{
		Name: "test-close-nil",
		Type: extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{
			Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}},
		},
	}

	runner := newRunnerWithAdapter(t, adapter, ext, "session")

	runner.Close()

	runner.Close()
}

// --- Channel teardown and late dispatch ---

// newTeardownRunner builds a runner with only its channels set up: these tests cover channel teardown
// and late dispatch, not the subprocess.
func newTeardownRunner() *AgentRunner {
	return &AgentRunner{
		eventChan: make(chan agent.Event, 1),
		done:      make(chan struct{}),
	}
}

// TestCloseChannels_IdempotentUnderConcurrentTeardown: two teardowns closing the same channel
// must not double-close it. A panic in any of these goroutines takes the whole process down,
// which is the failure asserted here.
func TestCloseChannels_IdempotentUnderConcurrentTeardown(t *testing.T) {
	for range 500 {
		r := newTeardownRunner()

		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				r.closeChannels()
			})
		}
		wg.Wait()

		select {
		case <-r.done:
		default:
			t.Fatal("done must be closed after teardown")
		}
		if _, ok := <-r.eventChan; ok {
			t.Fatal("eventChan must be closed after teardown")
		}
	}
}

// TestDispatchEventAfterCloseDoesNotPanic covers the other half of the same teardown:
// an event the reader was still holding when the channels went down is dropped rather
// than sent.
func TestDispatchEventAfterCloseDoesNotPanic(t *testing.T) {
	r := newTeardownRunner()
	r.closeChannels()

	// Must not panic with "send on closed channel".
	r.dispatchEvent(t.Context(), agent.Event{Type: agent.EventTypeToken, Text: "late"})
}

// TestAgentRunner_CloseWhileReaderActive exercises the real lifecycle: the subprocess has output
// in flight (so readOutput is parsing and dispatching) at the exact moment Close() runs.
func TestAgentRunner_CloseWhileReaderActive(t *testing.T) {
	for range 25 {
		adapter := newMockAdapter()
		adapter.SetSubprocessConfig(agent.SubprocessConfig{Binary: "echo", Args: []string{"line"}})
		adapter.SetParseResponse("line\n", []agent.Event{
			{Type: agent.EventTypeToken, Text: "a"},
			{Type: agent.EventTypeToken, Text: "b"},
		})

		ext := &extensions.Extension{
			Name:     "test-teardown-race",
			Type:     extensions.ExtensionTypeAgent,
			Manifest: extensions.ExtensionManifest{Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}}},
		}

		runner := newRunnerWithAdapter(t, adapter, ext, "session")
		// No drain of EventChan: closing over a full buffer is the interesting case.
		runner.Close()
	}
}

func TestAgentRunner_ProviderNameConcurrentDispatch(t *testing.T) {
	r := newTeardownRunner()
	defer r.closeChannels()
	ctx := t.Context()

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			r.dispatchEvent(ctx, agent.Event{
				Type: agent.EventTypePersist,
				PersistEntries: []agent.PersistEntry{
					{ProviderName: "test-provider", Cost: 1},
				},
			})
		}
	})
	wg.Go(func() {
		for range 100 {
			_ = r.ProviderName()
		}
	})
	wg.Wait()

	if got := r.ProviderName(); got != "test-provider" {
		t.Errorf("ProviderName = %q, want %q", got, "test-provider")
	}
}

// shutdownAdapter blocks output parsing until Close starts, then emits a persist event that takes the
// runner lock. The subprocess fills stdout to keep the reader blocked.
type shutdownAdapter struct {
	*mockAdapter
	parseStarted chan struct{}
	abortStarted chan struct{}
	unblockParse chan struct{}
	parseOnce    sync.Once
	abortOnce    sync.Once
}

func (a *shutdownAdapter) ParseOutput(_ context.Context, _ []byte) []agent.Event {
	a.parseOnce.Do(func() { close(a.parseStarted) })
	<-a.unblockParse
	return []agent.Event{{
		Type: agent.EventTypePersist,
		PersistEntries: []agent.PersistEntry{
			{ProviderName: "test-provider", Cost: 1},
		},
	}}
}

func (a *shutdownAdapter) EncodeCommand(ctx context.Context, cmd string, data []byte) []byte {
	if cmd == agent.CommandAbort {
		a.abortOnce.Do(func() { close(a.abortStarted) })
	}
	return a.mockAdapter.EncodeCommand(ctx, cmd, data)
}

func TestAgentRunner_CloseDoesNotWaitForBlockedOutput(t *testing.T) {
	mock := newMockAdapter()
	mock.SetSubprocessConfig(agent.SubprocessConfig{
		Binary: "sh",
		Args:   []string{"-c", "exec dd if=/dev/zero bs=65536 count=16 2>/dev/null"},
	})
	adapter := &shutdownAdapter{
		mockAdapter:  mock,
		parseStarted: make(chan struct{}),
		abortStarted: make(chan struct{}),
		unblockParse: make(chan struct{}),
	}
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(adapter.unblockParse) }) }
	defer unblock()

	ext := &extensions.Extension{
		Name:     "test-blocked-output",
		Type:     extensions.ExtensionTypeAgent,
		Manifest: extensions.ExtensionManifest{Capabilities: &extensions.Capabilities{Agent: &extensions.AgentConfig{}}},
	}
	runner := newRunnerWithAdapter(t, adapter, ext, "session")

	select {
	case <-adapter.parseStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subprocess output")
	}

	closeReturned := make(chan struct{})
	closeStarted := time.Now()
	go func() {
		runner.Close()
		close(closeReturned)
	}()

	select {
	case <-adapter.abortStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Close to start")
	}
	unblock()

	select {
	case <-closeReturned:
		if elapsed := time.Since(closeStarted); elapsed >= 2*time.Second {
			t.Errorf("Close took %v; blocked output forced the shutdown timeout", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return after blocked output was released")
	}
}
