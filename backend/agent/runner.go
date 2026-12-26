// Package agent runs agent-type extensions as subprocesses. A WASM adapter translates the agent's
// protocol; this package owns the subprocess, its stdin and stdout bridge, and the model listing. A
// subprocess receives SafeAgentEnv, so no server secret reaches it.
package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"mike/backend/extensions"
	"mike/backend/sandbox"
	pkgagent "mike/pkg/agent"
	"mike/pkg/logging"
)

// AgentRunner holds one agent adapter and its subprocess and bridges the two.
//
// Data flow:
//
//	Backend ──Prompt()──► Runner ──EncodeCommand()──► Adapter ──bytes──► Agent stdin
//	Agent stdout ──bytes──► Adapter ──ParseOutput()──► pkgagent.Events ──► Runner ──► Backend
type AgentRunner struct {
	adapter pkgagent.AgentAdapter
	stdin   io.WriteCloser
	stdout  io.Reader
	cmd     *exec.Cmd
	mu      sync.Mutex
	closed  bool
	// sendMu guards eventChan against a close during a send.
	sendMu         sync.RWMutex
	channelsClosed bool
	// runCloseOnce makes subprocess and adapter teardown idempotent.
	runCloseOnce sync.Once
	// closeOnce makes channel teardown idempotent.
	closeOnce   sync.Once
	eventChan   chan pkgagent.Event
	statsChan   chan pkgagent.SessionStatsData
	compactChan chan *pkgagent.CompactResult
	// modelUpdated carries one buffered signal, and senders never block on it.
	modelUpdated chan struct{}
	done         chan struct{}

	// modelName is the model in the agent's last get_state answer.
	modelName string
	// providerName is the provider in the agent's persist entries, which price the stats.
	providerName string
	// lastStats is the agent's last get_session_stats answer, kept for persistence after the agent exits.
	lastStats pkgagent.SessionStatsData
	// sessionCost is the cost summed from the agent's persist entries.
	sessionCost float64
	// sessionFile is the session path in the agent's last get_state answer.
	sessionFile string
}

// RunnerConfig is one agent run's own settings. Three of its fields are interchangeable strings, so a
// call site names each one. Its tags are the adapter's input: a WASM adapter unmarshals this JSON and no
// Go file selects these fields.
type RunnerConfig struct {
	ExtensionName string                  `json:"extension_name"`
	SessionName   string                  `json:"session_name"`
	WorktreePath  string                  `json:"worktree_path"`
	Sandbox       bool                    `json:"sandbox"`
	Config        map[string]any          `json:"config,omitempty"`
	AgentManifest *extensions.AgentConfig `json:"agent_manifest,omitzero"`
}

// RunnerDeps is one agent run. Its three string fields are interchangeable to the compiler, so a call
// site names each one.
type RunnerDeps struct {
	Ext            *extensions.Extension
	SandboxMgr     *sandbox.SandboxManager
	TaskID         string
	WorktreePath   string
	SessionName    string
	SandboxEnabled bool
}

// NewAgentRunner starts one agent run and returns its runner.
func NewAgentRunner(ctx context.Context, deps RunnerDeps) (*AgentRunner, error) {
	prepared, err := PrepareAgent(ctx, deps)
	if err != nil {
		return nil, err
	}
	return prepared.Start(deps.SandboxMgr, deps.TaskID)
}

// Prepared is an adapter that is loaded but not started, so a caller can check the binary first.
type Prepared struct {
	adapter      pkgagent.AgentAdapter
	spCfg        pkgagent.SubprocessConfig
	worktreePath string
	sandbox      bool
}

// PrepareAgent loads the adapter, reads the subprocess configuration from it, and refuses an empty
// binary.
func PrepareAgent(ctx context.Context, deps RunnerDeps) (*Prepared, error) {
	ext, worktreePath, sessionName, sandboxEnabled := deps.Ext, deps.WorktreePath, deps.SessionName, deps.SandboxEnabled
	cfg := RunnerConfig{
		ExtensionName: ext.Name,
		SessionName:   sessionName,
		WorktreePath:  worktreePath,
		Sandbox:       sandboxEnabled,
		Config:        ext.Config,
		AgentManifest: ext.Manifest.Capabilities.GetAgent(),
	}
	if cfg.AgentManifest != nil {
		resolved := *cfg.AgentManifest
		resolved.Sandbox = cfg.AgentManifest.ResolveSandboxTemplates(ext.Manifest.ConfigSchema)
		cfg.AgentManifest = &resolved
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal runner config: %w", err)
	}

	adapter, err := LoadAdapter(ext)
	if err != nil {
		return nil, fmt.Errorf("load adapter: %w", err)
	}
	if err := adapter.Init(ctx, cfgBytes); err != nil {
		adapter.Close()
		return nil, fmt.Errorf("init adapter: %w", err)
	}

	spCfg := adapter.SubprocessConfig(ctx)
	if spCfg.Binary == "" {
		adapter.Close()
		return nil, errors.New("adapter returned empty binary name")
	}

	return &Prepared{
		adapter:      adapter,
		spCfg:        spCfg,
		worktreePath: worktreePath,
		sandbox:      sandboxEnabled,
	}, nil
}

// Binary is the program the run would start.
func (p *Prepared) Binary() string { return p.spCfg.Binary }

// Close releases the adapter of a run that was never started.
func (p *Prepared) Close() { p.adapter.Close() }

// Start launches the subprocess, in a container when the project is sandboxed, and returns the running
// runner.
func (p *Prepared) Start(sandboxMgr *sandbox.SandboxManager, taskID string) (*AgentRunner, error) {
	if p.sandbox && sandboxMgr == nil {
		return nil, fmt.Errorf("agent %q is configured to run in a sandbox container, which needs a sandbox manager", p.spCfg.Binary)
	}

	r := &AgentRunner{
		adapter:      p.adapter,
		eventChan:    make(chan pkgagent.Event, 64),
		statsChan:    make(chan pkgagent.SessionStatsData, 16),
		compactChan:  make(chan *pkgagent.CompactResult, 4),
		modelUpdated: make(chan struct{}, 1),
		done:         make(chan struct{}),
	}

	if p.sandbox {
		ph, err := sandboxMgr.StartProcess(taskID, p.spCfg.Binary, p.spCfg.Args)
		if err != nil {
			p.adapter.Close()
			return nil, fmt.Errorf("start agent in container: %w", err)
		}
		r.cmd = ph.Cmd
		r.stdin = ph.Stdin
		r.stdout = ph.Stdout
	} else {
		cmd := exec.Command(p.spCfg.Binary, p.spCfg.Args...)
		cmd.Dir = p.worktreePath
		cmd.Env = SafeAgentEnv(p.spCfg.Env...)

		stdin, err := cmd.StdinPipe()
		if err != nil {
			p.adapter.Close()
			return nil, fmt.Errorf("create stdin pipe: %w", err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			stdin.Close()
			p.adapter.Close()
			return nil, fmt.Errorf("create stdout pipe: %w", err)
		}
		cmd.Stderr = nil // stderr goes to parent

		if err := cmd.Start(); err != nil {
			stdin.Close()
			stdout.Close()
			p.adapter.Close()
			return nil, fmt.Errorf("start agent process: %w", err)
		}

		r.cmd = cmd
		r.stdin = stdin
		r.stdout = stdout
	}

	// Detached from the caller's context on purpose: the reader must outlive the turn that started the
	// run, and it ends when the runner closes.
	readCtx, readCancel := context.WithCancel(context.Background())
	go func() {
		<-r.done
		readCancel()
	}()
	go r.readOutput(readCtx)

	logging.For(logging.Agent).With(logging.TaskID, taskID).Infof("runner started (binary=%s, pid=%d)", p.spCfg.Binary, r.PID())
	return r, nil
}

// Prompt sends one message to the agent, with an optional behaviour the adapter names.
func (r *AgentRunner) Prompt(ctx context.Context, message string, behavior ...string) error {
	data := map[string]any{"message": message}
	if len(behavior) > 0 && behavior[0] != "" {
		data["behavior"] = behavior[0]
	}
	dataBytes, _ := json.Marshal(data)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("agent runner closed")
	}

	bytes := r.adapter.EncodeCommand(ctx, pkgagent.CommandPrompt, dataBytes)
	if bytes == nil {
		return errors.New("adapter EncodeCommand returned nil (adapter may be broken)")
	}
	_, err := r.stdin.Write(bytes)
	return err
}

// send writes one argument-less command to the runner's stdin, best-effort: a closed runner has
// nowhere to put it, and a command the adapter cannot encode is reported by the answer that never
// arrives. The lock is what makes the closed check mean "this writer has finished".
func (r *AgentRunner) send(ctx context.Context, command string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	bytes := r.adapter.EncodeCommand(ctx, command, nil)
	if bytes == nil {
		return
	}
	_, _ = r.stdin.Write(bytes)
}

// EventChan is the channel the runner publishes its agent events on.
func (r *AgentRunner) EventChan() <-chan pkgagent.Event {
	return r.eventChan
}

// Compact asks the agent to compact its context and waits for the result, ctx, or two minutes.
func (r *AgentRunner) Compact(ctx context.Context) (*pkgagent.CompactResult, error) {
	r.send(ctx, pkgagent.CommandCompact)
	timeout := time.NewTimer(120 * time.Second)
	defer timeout.Stop()
	select {
	case result := <-r.compactChan:
		return result, result.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timeout.C:
		return nil, errors.New("compaction timed out")
	}
}

// QueryStats asks the agent for its session stats. A wait that ends without an answer returns the last
// figure the runner saw.
func (r *AgentRunner) QueryStats(ctx context.Context) pkgagent.SessionStatsData {
	r.send(ctx, pkgagent.CommandStats)
	select {
	case stats := <-r.statsChan:
		return stats
	case <-ctx.Done():
		return r.LastStats()
	case <-time.After(3 * time.Second):
		return r.LastStats()
	}
}

// QueryModel asks the agent for its state and returns the model name, or the last one seen.
func (r *AgentRunner) QueryModel(ctx context.Context) string {
	r.send(ctx, pkgagent.CommandGetState)
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()

	select {
	case <-r.modelUpdated:
	case <-timeout.C:
	case <-ctx.Done():
		return r.ModelName()
	}

	return r.ModelName()
}

// SetModel tells the agent which model to use and waits for the state that confirms it.
func (r *AgentRunner) SetModel(ctx context.Context, modelName string) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	data, _ := json.Marshal(map[string]any{"model_name": modelName})
	bytes := r.adapter.EncodeCommand(ctx, pkgagent.CommandSetModel, data)
	if bytes != nil {
		_, _ = r.stdin.Write(bytes) // best-effort: a silent agent is answered by the timeout below
	}
	r.mu.Unlock()

	// The answer that names the model signals modelUpdated; a silent agent is answered by the timeout.
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()

	select {
	case <-r.modelUpdated:
	case <-timeout.C:
		logging.For(logging.Agent).Warn("SetModel timed out waiting for response")
	case <-ctx.Done():
	}
}

// SwitchSession tells the agent to load an existing session file.
func (r *AgentRunner) SwitchSession(ctx context.Context, sessionPath string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	data, _ := json.Marshal(map[string]any{"session_path": sessionPath})
	bytes := r.adapter.EncodeCommand(ctx, pkgagent.CommandSwitchSession, data)
	if bytes == nil {
		return false
	}
	_, err := r.stdin.Write(bytes)
	return err == nil
}

// SessionFile is the session path in the agent's last get_state answer.
func (r *AgentRunner) SessionFile() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionFile
}

// ModelName is the model in the agent's last get_state answer, or "Agent" before one arrives.
func (r *AgentRunner) ModelName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.modelName == "" {
		return "Agent"
	}
	return r.modelName
}

// ProviderName is the provider in the agent's persist entries.
func (r *AgentRunner) ProviderName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.providerName
}

// LastStats is the agent's last session stats answer, with SessionCost replacing its cost.
func (r *AgentRunner) LastStats() pkgagent.SessionStatsData {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.lastStats
	if r.sessionCost > 0 {
		s.Cost = r.sessionCost
	}
	return s
}

// SessionCost is the cost summed from the agent's persist entries.
func (r *AgentRunner) SessionCost() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionCost
}

// PID is the subprocess's process id, or -1 before one starts.
func (r *AgentRunner) PID() int {
	if r.cmd == nil || r.cmd.Process == nil {
		return -1
	}
	return r.cmd.Process.Pid
}

// Close ends the run: it aborts, waits for the process, and tears the channels down.
func (r *AgentRunner) Close() {
	r.runCloseOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()

		if r.stdin != nil {
			// Detached: the abort goes to the child after the caller's own context is already spent.
			abortCtx, abortCancel := context.WithTimeout(context.Background(), 2*time.Second)
			bytes := r.adapter.EncodeCommand(abortCtx, pkgagent.CommandAbort, nil)
			abortCancel()
			if bytes != nil {
				_, _ = r.stdin.Write(bytes) // best-effort: a child already gone answers nothing
			}
			r.stdin.Close()
		}

		if r.cmd != nil && r.cmd.Process != nil {
			// Ends when the child exits; done is buffered, so a caller that gave up never blocks it.
			done := make(chan error, 1)
			go func() { done <- r.cmd.Wait() }()

			select {
			case <-done:
			case <-time.After(2 * time.Second):
				r.cmd.Process.Signal(syscall.SIGTERM)
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					r.cmd.Process.Kill()
					<-done
				}
			}
		}

		r.adapter.Close()

		r.closeChannels()
	})
}

// closeChannels closes the runner's channels, once.
func (r *AgentRunner) closeChannels() {
	r.closeOnce.Do(func() {
		r.sendMu.Lock()
		defer r.sendMu.Unlock()
		r.channelsClosed = true
		close(r.eventChan)
		close(r.done)
	})
}

func (r *AgentRunner) readOutput(ctx context.Context) {
	defer r.closeChannels()

	buf := make([]byte, 32*1024)
	for {
		n, err := r.stdout.Read(buf)
		if n > 0 {
			events := r.adapter.ParseOutput(ctx, buf[:n])
			for _, event := range events {
				r.dispatchEvent(ctx, event)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				logging.For(logging.Agent).Warnf("stdout read error: %v", err)
			}
			break
		}
	}
}

func (r *AgentRunner) dispatchEvent(ctx context.Context, event pkgagent.Event) {
	if event.Type == pkgagent.EventTypeStats {
		r.mu.Lock()
		if event.Stats.ContextWindow > 0 {
			r.lastStats = event.Stats
			// A stats event that carries a context window reports the session total, so it replaces the
			// running cost.
			if event.Stats.Cost > 0 {
				r.sessionCost = event.Stats.Cost
			}
		} else if event.Stats.Cost > 0 {
			// A message's own cost adds to the running total.
			r.sessionCost += event.Stats.Cost
		}
		r.mu.Unlock()
		select {
		case r.statsChan <- event.Stats:
		default:
			logging.For(logging.Agent).Infof("stats channel full, dropping")
		}
		return
	}

	if event.RawData != nil {
		if cmd, ok := event.RawData["command"].(string); ok && cmd == "compact" {
			result := &pkgagent.CompactResult{}
			if event.Type == pkgagent.EventTypeStatus {
				if summary, ok := event.RawData["summary"].(string); ok {
					result.Summary = summary
				} else if event.RawData["summary"] != nil {
					result.Summary = fmt.Sprint(event.RawData["summary"])
				}
				if errStr, ok := event.RawData["error"].(string); ok {
					result.Err = errors.New(errStr)
				} else if event.RawData["error"] != nil {
					result.Err = errors.New(fmt.Sprint(event.RawData["error"]))
				}
				if success, ok := event.RawData["success"].(bool); ok && !success {
					if result.Err == nil {
						result.Err = errors.New("compaction failed")
					}
				}
			} else if event.Type == pkgagent.EventTypeError {
				if msg, ok := event.RawData["message"].(string); ok {
					result.Err = errors.New(msg)
				} else {
					result.Err = errors.New("compaction failed")
				}
			}
			select {
			case r.compactChan <- result:
			default:
				logging.For(logging.Agent).Infof("compact channel full, dropping")
			}
			return
		}
	}

	if event.Type == pkgagent.EventTypeStatus && event.RawData != nil {
		if method, ok := event.RawData["ui_request_method"].(string); ok && method != "" {
			if uiID, ok := event.RawData["ui_request_id"].(string); ok {
				respBytes := r.adapter.HandleUIRequest(ctx, uiID, method)
				if respBytes != nil && r.stdin != nil {
					r.mu.Lock()
					if !r.closed {
						_, _ = r.stdin.Write(respBytes) // best-effort: the adapter's answer, to a child that may be gone
					}
					r.mu.Unlock()
				}
			}
		}

		if modelName, ok := event.RawData["model_name"].(string); ok && modelName != "" {
			r.mu.Lock()
			r.modelName = modelName
			r.mu.Unlock()
			select {
			case r.modelUpdated <- struct{}{}:
			default:
			}
		}
		if sessionFile, ok := event.RawData["session_file"].(string); ok && sessionFile != "" {
			r.mu.Lock()
			r.sessionFile = sessionFile
			r.mu.Unlock()
		}
	}

	if event.Type == pkgagent.EventTypePersist && len(event.PersistEntries) > 0 {
		r.mu.Lock()
		var turnCost float64
		for _, entry := range event.PersistEntries {
			if entry.ProviderName != "" {
				r.providerName = entry.ProviderName
			}
			turnCost += entry.Cost
		}
		if turnCost > 0 {
			r.sessionCost += turnCost
		}
		r.mu.Unlock()
	}

	r.sendMu.RLock()
	if !r.channelsClosed {
		select {
		case r.eventChan <- event:
		default:
			logging.For(logging.Agent).Infof("event channel full, dropping type=%s", event.Type)
		}
	}
	r.sendMu.RUnlock()
}
