package extensions

import (
	"errors"
	"testing"
	"time"

	"mike/pkg/sandboxruntime"
)

// DeathCause is what the operator is told about a language server whose container the memory controller
// took. Which containers the kernel killed is not a fact a unit test can produce, so the reading is
// probed — the same seam imageProbe states for image tags.
func TestDeathCauseReportsAnOOMKillWithItsLimit(t *testing.T) {
	sm, extID := managerWithSandbox(t, "kanban-ext-local-gopls-x", 2048)
	finished := time.Date(2026, 12, 13, 12, 43, 29, 0, time.UTC)
	sm.deathProbe = func(name string) (sandboxruntime.ContainerDeath, bool, error) {
		if name != "kanban-ext-local-gopls-x" {
			t.Errorf("probe asked about %q, want the extension's own container", name)
		}
		return sandboxruntime.ContainerDeath{Status: "exited", OOMKilled: true, ExitCode: 137, FinishedAt: finished}, true, nil
	}

	death, found := sm.DeathCause(extID)
	if !found {
		t.Fatalf("DeathCause found nothing, want the OOM reported")
	}
	if !death.OOMKilled {
		t.Error("OOMKilled = false, want true")
	}
	if death.ExitCode != 137 {
		t.Errorf("ExitCode = %d, want 137", death.ExitCode)
	}
	if death.LimitMB != 2048 {
		t.Errorf("LimitMB = %d, want the configured 2048", death.LimitMB)
	}
	if death.ContainerName != "kanban-ext-local-gopls-x" {
		t.Errorf("ContainerName = %q", death.ContainerName)
	}
	if death.ExtensionName != "Go Language Server (local copy)" {
		t.Errorf("ExtensionName = %q, want the name Settings shows", death.ExtensionName)
	}
	if !death.FinishedAt.Equal(finished) {
		t.Errorf("FinishedAt = %v, want %v", death.FinishedAt, finished)
	}
}

func TestDeathCauseStaysSilentUnlessTheContainerIsGone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		death sandboxruntime.ContainerDeath
		found bool
		err   error
	}{
		{"running", sandboxruntime.ContainerDeath{Status: "running"}, true, nil},
		{"never started", sandboxruntime.ContainerDeath{Status: "created"}, true, nil},
		{"no such container", sandboxruntime.ContainerDeath{}, false, nil},
		{"podman refused", sandboxruntime.ContainerDeath{}, false, errors.New("podman is unhappy")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, extID := managerWithSandbox(t, "kanban-ext-local-gopls-x", 2048)
			sm.deathProbe = func(string) (sandboxruntime.ContainerDeath, bool, error) {
				return tc.death, tc.found, tc.err
			}
			if _, found := sm.DeathCause(extID); found {
				t.Errorf("DeathCause reported a cause for a container that is %s", tc.name)
			}
		})
	}
}

func TestDeathCauseWithoutASandboxNeverAsksPodman(t *testing.T) {
	sm, _ := managerWithSandbox(t, "kanban-ext-local-gopls-x", 2048)
	asked := false
	sm.deathProbe = func(string) (sandboxruntime.ContainerDeath, bool, error) {
		asked = true
		return sandboxruntime.ContainerDeath{Status: "exited", OOMKilled: true}, true, nil
	}

	if _, found := sm.DeathCause("ext-without-a-container"); found || asked {
		t.Errorf("an extension with no sandbox reported a cause (asked podman: %v)", asked)
	}

}

// managerWithSandbox returns a manager holding one extension with a recorded container and no runtime,
// so the only way a reading happens is through deathProbe.
func managerWithSandbox(t *testing.T, containerName string, limitMB int) (*ExtensionSandboxManager, string) {
	t.Helper()
	store := newTestStore(t, nil)
	extID := "local-gopls-x"
	if err := store.Create(&Extension{
		ID:            extID,
		Name:          "gopls-x",
		Type:          "lsp",
		InstallSource: "local",
		Enabled:       true,
		SandboxConfig: SandboxConfig{MemoryLimit: limitMB},
		Manifest:      ExtensionManifest{DisplayName: "Go Language Server (local copy)"},
	}); err != nil {
		t.Fatalf("create extension: %v", err)
	}
	sm := NewExtensionSandboxManager(NewRegistryClient(), store, sandboxruntime.Boot{})
	sm.states[extID] = &extensionSandboxState{containerName: containerName}
	// No Close: this manager owns nothing but a map entry, and stopping a container that
	// was never created would drag podman into a unit test.
	return sm, extID
}
