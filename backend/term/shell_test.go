package term

// The container a project shell is started with, as the project's row asks for it.

import (
	"testing"

	"mike/backend/types"
)

// TestTerminalShellOptsCarryTheProjectConfiguration: what a sandboxed shell's container is created with
// is the project's own Sandbox Configuration — image, isolation, mounts, envs. It is not a place an
// install-wide grant gets grafted on: a directory handed to an LSP extension is bound into that
// extension's own sandbox and nowhere else, and a shell that needs the same folder gets it the way a
// task does, from the project's own mount list.
func TestTerminalShellOptsCarryTheProjectConfiguration(t *testing.T) {
	proj := &types.Project{
		ID: "test-proj-shell-opts", Name: "Shell Opts Project", Path: t.TempDir(), SandboxEnabled: true,
		SandboxEnvs:             []types.SandboxEnv{{Key: "GOFLAGS", Value: "-mod=mod"}},
		SandboxMounts:           []types.SandboxMount{{HostPath: "/tmp/data", ContainerPath: "/data", Mode: "ro"}},
		SandboxMemoryLimit:      2048,
		SandboxNetworkIsolation: true,
	}

	tm := NewTerminalManager(nil, nil, nil, nil, dangerZoneForTest)
	got := tm.shellSandboxOpts("localhost/sandbox-example.com", proj, nil)

	if got.BaseImage != "localhost/sandbox-example.com" {
		t.Errorf("BaseImage = %q, want the image the caller passed in", got.BaseImage)
	}
	if !got.NetworkIsolation || got.MemoryLimit != 2048 {
		t.Errorf("isolation/limit = %v/%d, want the project's settings", got.NetworkIsolation, got.MemoryLimit)
	}
	if len(got.SandboxEnvs) != 1 || got.SandboxEnvs[0].Key != "GOFLAGS" {
		t.Errorf("SandboxEnvs = %v, want the project's envs", got.SandboxEnvs)
	}
	if len(got.SandboxMounts) != 1 || got.SandboxMounts[0].ContainerPath != "/data" {
		t.Errorf("SandboxMounts = %+v, want the project's mounts", got.SandboxMounts)
	}
}
