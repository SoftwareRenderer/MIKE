package extensions

// The life of one extension container: the sessions holding it, the grace period that follows the
// last one leaving, and the memory and mount facts a reuse is compared against.
import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

func TestApplyMemoryLimit_NotRunningIsNoOp(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{}) // nil store is ok for this test
	// No sandbox was created — applying or clearing a limit is a silent no-op:
	// the next Create applies the persisted limit from scratch.
	if err := sm.ApplyMemoryLimit("no-such-ext", 512); err != nil {
		t.Errorf("ApplyMemoryLimit(512) = %v, want nil (no running sandbox)", err)
	}
	if err := sm.ApplyMemoryLimit("no-such-ext", 0); err != nil {
		t.Errorf("ApplyMemoryLimit(0) = %v, want nil (no running sandbox)", err)
	}
}

// TestApplyMemoryLimit_RunningSandbox verifies against a real gVisor container that the limit
// written at Create can be raised and cleared in place, with no container restart.
func TestApplyMemoryLimit_RunningSandbox(t *testing.T) {
	sandboxcheck.Require(t, "docker.io/library/ubuntu:latest")
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})
	sm.available = true
	_, filename, _, _ := runtime.Caller(0)
	projectRoot := filepath.Join(filepath.Dir(filename), "..", "..")
	withBridge(sm, filepath.Join(projectRoot, "sandbox", "sandbox-bridge"))

	const extID = "test-live-mem"
	containerName := ExtensionContainerPrefix + "-" + extID
	defer func() {
		_ = sm.Stop(extID)
		_ = sm.rt.RemoveContainer(containerName)
	}()

	ext := &Extension{
		ID:              extID,
		ContainerConfig: ContainerConfig{Image: "docker.io/library/ubuntu:latest"},
		SandboxConfig:   SandboxConfig{MemoryLimit: 256},
	}
	if _, err := sm.Create(ext, nil); err != nil {
		t.Fatalf("create sandbox container: %v", err)
	}

	readMax := func() string {
		dir, err := sm.rt.ContainerCgroupDir(containerName)
		if err != nil {
			t.Fatalf("ContainerCgroupDir: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			t.Fatalf("read memory.max: %v", err)
		}
		return strings.TrimSpace(string(data))
	}

	if got, want := readMax(), fmt.Sprintf("%d", 256<<20); got != want {
		t.Fatalf("after Create(256): memory.max = %q, want %s", got, want)
	}

	if err := sm.ApplyMemoryLimit(extID, 512); err != nil {
		t.Fatalf("ApplyMemoryLimit(512) = %v", err)
	}
	if got, want := readMax(), fmt.Sprintf("%d", 512<<20); got != want {
		t.Errorf("after ApplyMemoryLimit(512): memory.max = %q, want %s", got, want)
	}

	// Clear the limit live (0 = no limit).
	if err := sm.ApplyMemoryLimit(extID, 0); err != nil {
		t.Fatalf("ApplyMemoryLimit(0) = %v", err)
	}
	if got := readMax(); got != "max" {
		t.Errorf("after ApplyMemoryLimit(0): memory.max = %q, want max", got)
	}
}

// TestUnknownExtensionIDIsANoOp: nothing was created for this extension, so every question about it
// and every teardown step on it answers from the empty state rather than failing. A deletion path
// that errored on a container already gone would leave the row behind, and the board must never see
// a running sandbox with no state behind it.
func TestUnknownExtensionIDIsANoOp(t *testing.T) {
	sm := NewExtensionSandboxManager(NewRegistryClient(), testStore(t), sandboxruntime.Boot{})

	if running := sm.ListRunning(); running == nil || len(running) != 0 {
		t.Errorf("ListRunning() = %v, want an empty, non-nil list", running)
	}
	if sm.IsRunning("nonexistent") {
		t.Error("IsRunning(nonexistent) = true, want false")
	}
	if err := sm.Stop("nonexistent"); err != nil {
		t.Errorf("Stop(nonexistent) = %v, want nil — a container already gone is not a failed teardown", err)
	}
	if err := sm.Destroy("nonexistent"); err != nil {
		t.Errorf("Destroy(nonexistent) = %v, want nil", err)
	}
}

func TestStartSession_UnknownSandbox(t *testing.T) {
	sm := NewExtensionSandboxManager(NewRegistryClient(), nil, sandboxruntime.Boot{})
	client, err := sm.StartSession("nonexistent")
	if err == nil {
		t.Error("StartSession(nonexistent) = nil, want error — a session needs a container to exec into")
	}
	if client != nil {
		t.Error("StartSession(nonexistent) returned non-nil client")
	}
}

func TestReleaseSession_NotCreated(t *testing.T) {
	sm := NewExtensionSandboxManager(NewRegistryClient(), nil, sandboxruntime.Boot{})
	// Must not panic, and must not credit a hand-back for a sandbox that was never created.
	if sm.ReleaseSession("nonexistent", testBridgeClient(t)) {
		t.Error("ReleaseSession credited a hand-back for a sandbox with no state")
	}
}

func TestGracePeriod_TimerSetOnLastSession(t *testing.T) {
	sm := NewExtensionSandboxManager(NewRegistryClient(), nil, sandboxruntime.Boot{})
	extID := "test-grace-period"
	sm.mu.Lock()
	sm.states[extID] = &extensionSandboxState{containerName: "kanban-ext-test"}
	sm.mu.Unlock()

	client := testBridgeClient(t)
	registerSession(t, sm, extID, client)

	// The last hand-back arms the delayed stop.
	if !sm.ReleaseSession(extID, client) {
		t.Fatal("ReleaseSession refused the session it had registered")
	}
	sm.mu.Lock()
	state := sm.states[extID]
	timer := (*time.Timer)(nil)
	if state != nil {
		timer = state.stopTimer
	}
	sm.mu.Unlock()

	if state == nil {
		t.Fatal("state should still exist during the grace period")
	}
	if timer == nil {
		t.Error("stopTimer should be set once the last session is handed back")
	}
	cancelGrace(t, sm, extID)
}

func TestGracePeriod_CancelledOnReconnect(t *testing.T) {
	sm := NewExtensionSandboxManager(NewRegistryClient(), nil, sandboxruntime.Boot{})
	extID := "test-grace-reconnect"

	sm.mu.Lock()
	sm.states[extID] = &extensionSandboxState{containerName: "kanban-ext-test"}
	sm.mu.Unlock()

	done := make(chan struct{}, 1)
	sm.mu.Lock()
	sm.states[extID].stopTimer = time.AfterFunc(100*time.Millisecond, func() {
		done <- struct{}{}
	})
	// What StartSession does when a connection arrives during the grace period.
	sm.cancelStopLocked(extID, sm.states[extID])
	sm.mu.Unlock()

	select {
	case <-done:
		t.Error("timer should have been cancelled, but it fired")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestCustomMountSnapshot(t *testing.T) {
	if got := customMountSnapshot(nil); got != nil {
		t.Errorf("customMountSnapshot(nil) = %v, want nil", got)
	}

	mounts := []types.SandboxMount{
		{HostPath: "/a", ContainerPath: "/b", Mode: "ro"},
	}
	snap := customMountSnapshot(mounts)
	if len(snap) != 1 || snap[0] != "/a:/b:ro" {
		t.Errorf("customMountSnapshot = %v, want [\"/a:/b:ro\"]", snap)
	}

	// Multiple mounts are sorted.
	mounts2 := []types.SandboxMount{
		{HostPath: "/z", ContainerPath: "/y", Mode: "rw"},
		{HostPath: "/a", ContainerPath: "/b", Mode: "ro"},
	}
	snap2 := customMountSnapshot(mounts2)
	if len(snap2) != 2 || snap2[0] != "/a:/b:ro" || snap2[1] != "/z:/y:rw" {
		t.Errorf("customMountSnapshot = %v, want sorted", snap2)
	}
}

func TestMountsCompatible_CustomMounts(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})

	sm.states["ext1"] = &extensionSandboxState{
		containerName:   "test",
		mountedProjects: []string{"/proj"},
		customMounts:    nil,
	}

	// Same project mounts, no custom mounts -> compatible.
	if ok, reason := sm.MountsCompatible("ext1", map[string]string{"/proj": "/mnt/proj"}, nil, nil); !ok {
		t.Errorf("expected compatible with no custom mounts, got %q", reason)
	}

	// Same project mounts, but new custom mount -> NOT compatible (needs recreation).
	newMounts := []types.SandboxMount{
		{HostPath: "/tmp/node_modules", ContainerPath: "/mnt/proj/frontend/node_modules", Mode: "ro"},
	}
	if ok, reason := sm.MountsCompatible("ext1", map[string]string{"/proj": "/mnt/proj"}, newMounts, nil); ok {
		t.Error("expected incompatible when custom mounts are added")
	} else if reason != "mounts changed" {
		t.Errorf("reason = %q, want %q", reason, "mounts changed")
	}

	// State with custom mounts, same custom mounts -> compatible.
	sm.states["ext2"] = &extensionSandboxState{
		containerName:   "test2",
		mountedProjects: []string{"/proj"},
		customMounts:    customMountSnapshot(newMounts),
	}
	if ok, reason := sm.MountsCompatible("ext2", map[string]string{"/proj": "/mnt/proj"}, newMounts, nil); !ok {
		t.Errorf("expected compatible with same custom mounts, got %q", reason)
	}

	// State with custom mounts, different custom mounts -> NOT compatible.
	diffMounts := []types.SandboxMount{
		{HostPath: "/other/node_modules", ContainerPath: "/mnt/proj/src/node_modules", Mode: "ro"},
	}
	if ok, _ := sm.MountsCompatible("ext2", map[string]string{"/proj": "/mnt/proj"}, diffMounts, nil); ok {
		t.Error("expected incompatible when custom mounts differ")
	}

	// A different project set is its own reason — the container mounts every
	// registered project, so a new project needs a new container.
	if ok, reason := sm.MountsCompatible("ext2", map[string]string{"/proj": "/mnt/proj", "/proj2": "/mnt/proj2"}, newMounts, nil); ok {
		t.Error("expected incompatible when the project set grows")
	} else if reason != "project mounts changed" {
		t.Errorf("reason = %q, want %q", reason, "project mounts changed")
	}
}

// TestMountsCompatible_Envs: a container's environment is fixed at `podman create`,
// so the envs an extension declares (manifest + user config) must recreate the
// sandbox when they change. What a session *detected* at runtime is not in that
// list: one workspace's module cache must never restart another's server.
func TestMountsCompatible_Envs(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})

	envs := []types.SandboxEnv{{Key: "GOCACHE", Value: "/tmp/gocache"}}
	sm.states["ext-env"] = &extensionSandboxState{
		containerName:   "test",
		mountedProjects: []string{"/proj"},
		envs:            envSnapshot(envs),
	}

	if ok, reason := sm.MountsCompatible("ext-env", map[string]string{"/proj": "/mnt/proj"}, nil, envs); !ok {
		t.Errorf("identical envs reported incompatible: %q", reason)
	}

	// Same mounts, different env value -> incompatible, and it says so.
	changed := []types.SandboxEnv{{Key: "GOCACHE", Value: "/somewhere/else"}}
	if ok, reason := sm.MountsCompatible("ext-env", map[string]string{"/proj": "/mnt/proj"}, nil, changed); ok {
		t.Error("expected incompatible when an extension env changes")
	} else if reason != "envs changed" {
		t.Errorf("reason = %q, want %q", reason, "envs changed")
	}

	// Same keys in a different order -> still compatible (order is not a change).
	reordered := []types.SandboxEnv{{Key: "XDG_CACHE_HOME", Value: "/tmp/xdg"}, {Key: "GOCACHE", Value: "/tmp/gocache"}}
	sm.states["ext-env2"] = &extensionSandboxState{
		containerName:   "test",
		mountedProjects: []string{"/proj"},
		envs:            envSnapshot(reordered),
	}
	swapped := []types.SandboxEnv{{Key: "GOCACHE", Value: "/tmp/gocache"}, {Key: "XDG_CACHE_HOME", Value: "/tmp/xdg"}}
	if ok, reason := sm.MountsCompatible("ext-env2", map[string]string{"/proj": "/mnt/proj"}, nil, swapped); !ok {
		t.Errorf("env order must not count as a change: %q", reason)
	}

	// An env that exists only in the desired set (e.g. a detected value the
	// container was never given) must not be compared here.
	if ok, _ := sm.MountsCompatible("ext-none", map[string]string{"/proj": "/mnt/proj"}, nil, envs); ok {
		t.Error("an uncreated sandbox must never report compatible")
	}
}

func TestGetMemoryStats_NotCreated(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})

	stats := sm.GetMemoryStats("no-such-ext")
	if stats == nil {
		t.Fatal("GetMemoryStats() = nil, want zero stats")
	}
	if stats.Running {
		t.Error("Running = true, want false for unknown extension")
	}
	if stats.CurrentMB != 0 || stats.LimitMB != 0 || stats.PeakMB != 0 || stats.OOMKills != 0 {
		t.Errorf("GetMemoryStats() = %+v, want all-zero stats", stats)
	}
}

func TestGetMemoryStats_CreatedButNotRunning(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})
	// State exists but no container (never created / already stopped):
	// ContainerCgroupDir must fail → zero stats, no panic.
	sm.states["ext1"] = &extensionSandboxState{containerName: "kanban-ext-nonexistent"}

	stats := sm.GetMemoryStats("ext1")
	if stats == nil || stats.Running {
		t.Errorf("GetMemoryStats() = %+v, want Running=false", stats)
	}
}
