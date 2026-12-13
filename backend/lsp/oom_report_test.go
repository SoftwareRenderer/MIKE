package lsp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"mike/backend/extensions"
	"mike/backend/sandbox"
	"mike/backend/testutil/sandboxcheck"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

// The memory limit the language server below cannot live inside. Measured against the same path: the
// container needs roughly 20 MB before the allocation below, and the allocation itself holds 64 MB, so 32
// MB is comfortably below both and well above what a container needs to be created.
const tooSmallToRunMB = 32

// The allocation the container dies of: one 64 MB string, held until the container is taken. Doubling a
// string costs twice its target while copying, so this is not tuned close to the cap.
const hog = `x=$(head -c 67108864 /dev/zero | tr '\0' a); sleep 60`

// A container the memory controller killed must be reported as that, not as a closed connection.
func TestAKilledLanguageServerNamesItsMemoryLimitNotAClosedConnection(t *testing.T) {
	sandboxcheck.Require(t, sandbox.BaseImage)

	_, thisFile, _, _ := runtime.Caller(0)
	bridgePath, err := filepath.Abs(filepath.Join(filepath.Dir(thisFile), "..", "..", "sandbox", "sandbox-bridge"))
	if err != nil {
		t.Fatalf("resolve the committed sandbox-bridge: %v", err)
	}
	if _, err := os.Stat(bridgePath); err != nil {
		t.Fatalf("committed sandbox-bridge is missing (%v) — a build has nothing to stage", err)
	}

	const extID = "local-hog-lsp"
	containerName := extensions.ExtensionContainerPrefix + "-" + extID
	t.Cleanup(func() { _ = exec.Command("podman", "rm", "-f", containerName).Run() })

	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "a.go"), []byte("package a\n\nfunc A() int { return 1 }\n"), 0o644); err != nil {
		t.Fatalf("write the workspace file: %v", err)
	}

	db := teststore.StoreIn(t, filepath.Join(t.TempDir(), "oom.db"))
	extStore := extensions.NewExtensionStore(db, nil)
	if err := extStore.InitSchema(); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	// An unregistered workspace is silently left out of the mount allowlist, which would change what this
	// test measures: the server would have nothing to read rather than too little memory.
	if _, err := db.Exec(`INSERT INTO projects (id, name, path, created_at, updated_at) VALUES ('oom-proj', 'oom', ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, workspace); err != nil {
		t.Fatalf("register the project: %v", err)
	}

	if err := extStore.Create(&extensions.Extension{
		ID:            extID,
		Name:          "hog-lsp",
		Author:        "local",
		Version:       "1.0.0",
		Type:          "lsp",
		Config:        map[string]any{},
		InstallSource: "local",
		Enabled:       true,
		ImageRef:      sandbox.BaseImage,
		ContainerConfig: extensions.ContainerConfig{
			Image: sandbox.BaseImage,
		},
		Manifest: extensions.ExtensionManifest{
			Version:     "1.0.0",
			DisplayName: "Hog Language Server",
			Capabilities: &extensions.Capabilities{
				LSP: &extensions.LSPConfig{
					// Not a language server: a process that needs more memory than the container allows.
					// The container's death is what is being reported, not any server's answer.
					Command:  "/bin/sh",
					Args:     []string{"-c", hog},
					Language: "go",
					FileTypes: []extensions.LSPFileType{
						{Extension: "go", LanguageID: "go", Label: "Go"},
					},
				},
			},
		},
		SandboxConfig: extensions.SandboxConfig{
			NetworkIsolation: true,
			MemoryLimit:      tooSmallToRunMB,
		},
	}); err != nil {
		t.Fatalf("create the extension row: %v", err)
	}

	boot := sandboxruntime.Boot{AgentPath: bridgePath}
	sm := extensions.NewExtensionSandboxManager(extensions.NewRegistryClient(), extStore, boot)
	sm.SetWorkspaceDir(filepath.Dir(workspace))
	defer sm.Close()

	m := NewExtensionLSPManager(extStore, sm, oomProjects{workspace}, 0)
	defer m.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	const relFile = "a.go"
	hover := map[string]any{
		"textDocument": map[string]any{"uri": "file://" + filepath.Join(workspace, relFile)},
		"position":     map[string]any{"line": 2, "character": 5},
	}

	_, firstErr := m.LSPRequest(ctx, workspace, relFile, "textDocument/hover", hover)
	if firstErr == nil {
		t.Fatalf("a %d MB container answered a request; the memory limit is not being enforced", tooSmallToRunMB)
	}
	want := "the Hog Language Server exceeded its memory limit. Raise it under Settings → Extensions"
	if firstErr.Error() != want {
		t.Errorf("the operator was told %q, want %q", firstErr, want)
	}

	// The first attempt proved the container dead. A second caller must get a fresh sandbox, not the dead
	// one the five-minute liveness cache still vouches for.
	if _, secondErr := m.LSPRequest(ctx, workspace, relFile, "textDocument/hover", hover); secondErr != nil {
		if strings.Contains(secondErr.Error(), "connection closed") {
			t.Errorf("the second attempt was handed the dead sandbox: %v", secondErr)
		}
	}

	stats := m.SandboxMemory(workspace, filepath.Join(workspace, relFile))
	if !stats.Ended {
		t.Errorf("the route reports no death; the footer would show a bare %q", "not running")
	}
	if !stats.OOMKilled {
		t.Errorf("OOMKilled = false, want the kernel's verdict on a container killed at %d MB", tooSmallToRunMB)
	}
	if stats.LimitMB != tooSmallToRunMB {
		t.Errorf("limit = %d MB, want the configured %d — the cgroup cannot answer", stats.LimitMB, tooSmallToRunMB)
	}

	// The container record itself, over the container this test had killed.
	death, found, err := sandboxruntime.NewRuntimeWithBoot(boot).ContainerDeath(containerName)
	if err != nil || !found {
		t.Fatalf("the container MIKE started was not readable (found=%v err=%v)", found, err)
	}
	if !death.Exited() || !death.OOMKilled || death.ExitCode != 137 {
		t.Errorf("the container record read %+v, want an OOM kill at exit 137", death)
	}
	if death.FinishedAt.IsZero() {
		t.Errorf("the container record carries no finish time")
	}
}

type oomProjects []string

func (p oomProjects) ListProjects() ([]types.Project, error) {
	out := make([]types.Project, 0, len(p))
	for i, path := range p {
		out = append(out, types.Project{ID: fmt.Sprintf("oom-proj-%d", i), Name: "oom", Path: path})
	}
	return out, nil
}
