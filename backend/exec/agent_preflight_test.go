package exec

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"mike/backend/agent"
	"mike/backend/extensions"
	pkgagent "mike/pkg/agent"
)

// otherAgentBinary is a name neither the extension nor its binary carries: an agent whose binary has some
// other name is the only case that tells the two names apart.
const otherAgentBinary = "codelint-cli"

// stubAdapter is the adapter an agent extension ships. The field that matters is the binary its
// SubprocessConfig names — the only place in the product that name exists. panicInConfig makes the run die
// inside the adapter, which is how a test reaches the executor's own recover. encodes is whether the adapter
// encodes a command at all, and every command it was asked about stays in commands.
type stubAdapter struct {
	binary        string
	closed        bool
	panicInConfig bool
	encodes       bool

	mu       sync.Mutex
	commands []string
}

var _ pkgagent.AgentAdapter = (*stubAdapter)(nil)

func (s *stubAdapter) Init(context.Context, []byte) error { return nil }
func (s *stubAdapter) SubprocessConfig(context.Context) pkgagent.SubprocessConfig {
	if s.panicInConfig {
		panic("runtime error: index out of range [0] with length 0")
	}
	return pkgagent.SubprocessConfig{Binary: s.binary}
}
func (s *stubAdapter) EncodeCommand(_ context.Context, cmd string, _ []byte) []byte {
	s.mu.Lock()
	s.commands = append(s.commands, cmd)
	s.mu.Unlock()
	if !s.encodes {
		return nil
	}
	return []byte(`{"type":"` + cmd + "}\n")
}
func (s *stubAdapter) ParseOutput(context.Context, []byte) []pkgagent.Event   { return nil }
func (s *stubAdapter) HandleUIRequest(context.Context, string, string) []byte { return nil }
func (s *stubAdapter) ListModels(context.Context) []pkgagent.AgentModel       { return nil }
func (s *stubAdapter) Close()                                                 { s.closed = true }

// encodedCommands is every command the run asked this adapter to encode, in the order it asked.
func (s *stubAdapter) encodedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// recordingProber answers the container question and keeps every name it was asked about.
type recordingProber struct {
	available bool
	probed    []string
}

func (p *recordingProber) BinaryAvailable(taskID, binary string) bool {
	p.probed = append(p.probed, binary)
	return p.available
}

// registerStubAgent wires an extension name to an adapter naming its own binary, and hands both back so a
// test can address that extension and see whether its adapter was released.
//
// The name belongs to the caller because backend/agent's adapter registry is process-wide and these tests
// run in parallel: two of them under one name receive one adapter and close each other's.
func registerStubAgent(t *testing.T) (string, *stubAdapter) {
	t.Helper()
	return registerAgentAdapter(t, &stubAdapter{binary: otherAgentBinary})
}

func registerAgentAdapter(t *testing.T, adapter *stubAdapter) (string, *stubAdapter) {
	t.Helper()
	name := "codelint-" + strings.ToLower(t.Name())
	agent.RegisterAdapterFactory(name, func() pkgagent.AgentAdapter { return adapter })
	return name, adapter
}

// TestPrepareAgentProbesAndRefusesTheAdaptersOwnBinary asks the container about the binary the adapter
// named, not about the extension's name — the two differ for any adapter whose CLI is not called what the
// registry calls it — and the refusal names both, because the operator is the one who has to install it.
func TestPrepareAgentProbesAndRefusesTheAdaptersOwnBinary(t *testing.T) {
	t.Parallel()
	extName, _ := registerStubAgent(t)
	prober := &recordingProber{available: false}
	te := newBareTestExecutor(t)
	te.agentBinaries = prober

	prepared, err := te.prepareAgent(t.Context(), &extensions.Extension{Name: extName},
		"task-1", t.TempDir(), "kanban-task-1", true)

	if prepared != nil {
		prepared.Close()
		t.Fatal("prepareAgent returned a prepared agent for a container that does not have its binary")
	}
	if !errors.Is(err, errAgentBinaryNotAvailable) {
		t.Fatalf("err = %v, want errAgentBinaryNotAvailable", err)
	}
	if len(prober.probed) != 1 || prober.probed[0] != otherAgentBinary {
		t.Errorf("container was asked about %v, want exactly [%s] - the binary the adapter named",
			prober.probed, otherAgentBinary)
	}
	for _, want := range []string{extName, otherAgentBinary} {
		if !containsString(err.Error(), want) {
			t.Errorf("err = %q, want it to name %q", err, want)
		}
	}
}

func TestPrepareAgentWithBinaryPresentStartsNothingEarly(t *testing.T) {
	t.Parallel()
	extName, adapter := registerStubAgent(t)
	prober := &recordingProber{available: true}
	te := newBareTestExecutor(t)
	te.agentBinaries = prober

	prepared, err := te.prepareAgent(t.Context(), &extensions.Extension{Name: extName},
		"task-1", t.TempDir(), "kanban-task-1", true)
	if err != nil {
		t.Fatalf("prepareAgent: %v", err)
	}
	defer prepared.Close()

	if prepared.Binary() != otherAgentBinary {
		t.Errorf("Binary() = %q, want %q", prepared.Binary(), otherAgentBinary)
	}
	if len(prober.probed) != 1 || prober.probed[0] != otherAgentBinary {
		t.Errorf("container was asked about %v, want exactly [%s]", prober.probed, otherAgentBinary)
	}
	if adapter.closed {
		t.Error("adapter was closed although the task may still start")
	}
}

// TestPrepareAgentHostModeAsksTheContainerNothing: the pre-flight is a container question, and an
// unsandboxed project has no container to ask.
func TestPrepareAgentHostModeAsksTheContainerNothing(t *testing.T) {
	t.Parallel()
	extName, _ := registerStubAgent(t)
	prober := &recordingProber{available: false}
	te := newBareTestExecutor(t)
	te.agentBinaries = prober

	prepared, err := te.prepareAgent(t.Context(), &extensions.Extension{Name: extName},
		"task-1", t.TempDir(), "kanban-task-1", false)
	if err != nil {
		t.Fatalf("prepareAgent: %v", err)
	}
	prepared.Close()

	if len(prober.probed) != 0 {
		t.Errorf("host-mode start probed the container for %v, want no probe at all", prober.probed)
	}
}

// TestPrepareAgentWithoutContainerRefuses: a sandboxed task with no sandbox manager is an outage,
// never a silent pass and never a nil dereference.
func TestPrepareAgentWithoutContainerRefuses(t *testing.T) {
	t.Parallel()
	extName, _ := registerStubAgent(t)
	te := newBareTestExecutor(t)

	prepared, err := te.prepareAgent(t.Context(), &extensions.Extension{Name: extName},
		"task-1", t.TempDir(), "kanban-task-1", true)
	if prepared != nil {
		prepared.Close()
		t.Fatal("prepareAgent returned a prepared agent with no sandbox manager to start it in")
	}
	if err == nil {
		t.Fatal("expected a refusal")
	}
}

func TestAgentStartErrorCode(t *testing.T) {
	t.Parallel()
	if got := agentStartErrorCode(errAgentBinaryNotAvailable); got != "agent_not_available" {
		t.Errorf("agentStartErrorCode(missing binary) = %q, want agent_not_available", got)
	}
	wrapped := errors.New("start agent in container: no such file or directory")
	if got := agentStartErrorCode(wrapped); got != "agent_start_failed" {
		t.Errorf("agentStartErrorCode(other failure) = %q, want agent_start_failed", got)
	}
}
