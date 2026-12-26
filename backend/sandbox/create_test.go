package sandbox

// Creating the container a task runs in: what is refused before anything is allocated, what the
// create line carries, and what a stopped boot costs.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

// TestCreateAndStop: the container a task runs in exists by name after Create and is gone after
// Stop, with the capability grant the project's Sandbox Configuration can carry appended on the way —
// podman has to accept `AppendCapabilities`' output under runsc, or every capability grant becomes a
// refused task rather than a wider sandbox.
func TestCreateAndStop(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-sandbox-task"

	_, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{
		Capabilities: []string{"CAP_NET_RAW", "CAP_CHOWN"},
	})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	exists, err := sm.rt.ContainerExists(ContainerNamePrefix + "-" + taskID)
	if err != nil {
		t.Fatalf("check container: %v", err)
	}
	if !exists {
		t.Error("expected container to exist after Create")
	}

	// The grant did not cost the container its ordinary work.
	output, err := sm.Exec(taskID, "echo hello")
	if err != nil {
		t.Fatalf("exec in the container: %v", err)
	}
	if output != "hello\n" {
		t.Fatalf("unexpected output: %q", output)
	}
}

func TestCreate_OverridesImageEntrypoint(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)

	// GVisorCreateArgs answers `--entrypoint ""`, and only an image that ships one can tell it is
	// there: without it PID 1 is the image's own program with MIKE's keep-alive as its arguments, which
	// exits in milliseconds and takes every exec'd shell with it. The image is staged rather than pulled
	// so the hostile property is the fixture's declaration, not a registry's.
	image := stageFixtureImage(t, "entrypoint", `ENTRYPOINT ["/bin/false"]`)

	dir := taskWorktreeDir(t)
	taskID := "test-entrypoint-task"

	_, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{
		BaseImage: image,
	})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	// Give PID 1 time to crash if the image entrypoint was not cleared.
	time.Sleep(1500 * time.Millisecond)

	running, err := sm.rt.IsRunning(ContainerNamePrefix + "-" + taskID)
	if err != nil {
		t.Fatalf("inspect container state: %v", err)
	}
	if !running {
		t.Error("container is not running after Create from an image that declares an ENTRYPOINT — GVisorCreateArgs stopped clearing it")
	}
}

// TestATaskContainerFromAnImageThatDeclaresAVolumeLeaksNone fails if a task container leaves a podman volume behind:
// leftovers consume podman's fixed table of 2048 volume locks, and once they are gone the host refuses every create.
func TestATaskContainerFromAnImageThatDeclaresAVolumeLeaksNone(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)
	// `VOLUME` is the shape that leaks, and it is the shape GVisorCreateArgs' `--image-volume ignore`
	// exists for, so the image declares one here instead of borrowing a registry image that happens to.
	image := stageFixtureImage(t, "volume", `VOLUME ["/mike-fixture-volume"]`)

	before := volumeCount(t, sm)
	taskID := "test-volume-leak-task"
	if _, err := sm.Create(taskID, taskWorktreeDir(t), &types.Project{Name: "test-proj"}, SandboxOpts{
		BaseImage: image,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if err := sm.Stop(taskID); err != nil {
		t.Logf("stop reported (the volume is the subject here, not the stop): %v", err)
	}
	if after := volumeCount(t, sm); after != before {
		t.Errorf("podman volumes went %d → %d: a task container leaked one, and its lock never comes back", before, after)
	}
}

// volumeCount counts podman's volumes. MIKE never creates one — every mount it asks for is a bind — so a volume
// that appears during this test was left behind by the container it made.
func volumeCount(t *testing.T, sm *SandboxManager) int {
	t.Helper()
	out, err := sm.rt.PodmanExec("volume", "ls", "-q")
	if err != nil {
		t.Fatalf("list podman volumes: %v", err)
	}
	return len(strings.Fields(string(out)))
}

func TestCreateWithoutGVisor(t *testing.T) {
	sm := &SandboxManager{
		active:    make(map[string]string),
		rt:        sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{}),
		available: false,
	}

	_, err := sm.Create("task-1", taskWorktreeDir(t), &types.Project{Name: "test-proj"}, SandboxOpts{})
	if err == nil {
		t.Fatal("expected error when gVisor is unavailable")
	}
	if !strings.Contains(err.Error(), "gVisor not available") {
		t.Fatalf("expected gVisor unavailable error, got: %v", err)
	}
}

// TestCreateChecksTheImageRefBeforeTheRuntime: a ref podman could read as a flag is refused by name,
// and a well-formed one is not. Both refusals land before the availability probe, so a host without
// runsc reports the configuration error instead of hiding it under "gVisor not available".
func TestCreateChecksTheImageRefBeforeTheRuntime(t *testing.T) {
	sm := &SandboxManager{
		active:    make(map[string]string),
		rt:        sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{}),
		available: false,
	}

	for _, tc := range []struct {
		image string
		want  string
	}{
		{"-v", "invalid sandbox image"},
		{"--format=json", "invalid sandbox image"},
		{"-t something", "invalid sandbox image"},
		{"docker.io/library/ubuntu:latest", "gVisor not available"},
	} {
		_, err := sm.Create("test-image-ref", taskWorktreeDir(t), &types.Project{Name: "test-proj"}, SandboxOpts{
			BaseImage: tc.image,
		})
		if err == nil {
			t.Fatalf("Create accepted image ref %q", tc.image)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Create(image %q) error = %v, want it to name %q", tc.image, err, tc.want)
		}
	}
}

// A missing sandbox image is named plainly and fast: qualified refs plus --pull=never mean no retries
// against a guessed registry.
func TestCreate_MissingImageIsActionable(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)

	taskID := "test-missing-image-task"
	missing := "localhost/kanban-does-not-exist-image:1"

	started := time.Now()
	_, err := sm.Create(taskID, taskWorktreeDir(t), &types.Project{Name: "test-proj"}, SandboxOpts{BaseImage: missing})
	elapsed := time.Since(started)
	if err == nil {
		_ = sm.Stop(taskID)
		t.Fatal("expected an error creating a container from a missing image")
	}
	t.Cleanup(func() { _ = sm.Stop(taskID) })

	if msg := err.Error(); !strings.Contains(msg, "is not available locally") {
		t.Fatalf("error must name the condition and say what to do, got: %s", msg)
	}
	if msg := err.Error(); !strings.Contains(msg, missing) {
		t.Fatalf("error must name the image %q, got: %s", missing, msg)
	}
	for _, masked := range []string{"short-name resolution", "cannot prompt", "exit status 125"} {
		if strings.Contains(err.Error(), masked) {
			t.Errorf("error still leaks podman's masked wording (%q): %s", masked, err)
		}
	}
	// --pull=never: a missing image fails at once instead of trying registries.
	if elapsed > 20*time.Second {
		t.Errorf("missing image took %s to fail — that looks like registry retries", elapsed)
	}
}

func TestCreate_CustomMountCreatesHostDir(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)

	baseDir := taskWorktreeDir(t)
	hostPath := filepath.Join(baseDir, "a", "b", "c")
	taskID := "test-mount-createdir-task"

	sandboxMounts := []types.SandboxMount{
		{HostPath: hostPath, ContainerPath: "/mnt/custom", Mode: "rw"},
	}

	if _, err := os.Stat(hostPath); err == nil {
		t.Fatal("host path should not exist before Create")
	}

	_, err := sm.Create(taskID, baseDir, &types.Project{Name: "test-proj"}, SandboxOpts{SandboxMounts: sandboxMounts})
	if err != nil {
		t.Fatalf("create sandbox with custom mount: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	info, err := os.Stat(hostPath)
	if err != nil {
		t.Fatalf("host path was not created: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("expected host path to be a directory")
	}
}

func TestCreate_PlanModeReadonlyMount(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-plan-task"

	_, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{WorktreeReadOnly: true})
	if err != nil {
		t.Fatalf("create sandbox with plan mode: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	// A write from the guest is what proves the mount is read-only.
	out, err := sm.Exec(taskID, "touch /home/sandbox/test-proj/test-file")
	if err == nil {
		t.Fatal("expected write to fail in plan mode (read-only mount)")
	}
	if !strings.Contains(out, "Read-only file system") && !strings.Contains(out, "Read-only") {
		t.Logf("output: %s", out)
		t.Errorf("expected read-only error, got: %v", err)
	}

	testFile := filepath.Join(dir, "existing-file.txt")
	if err := os.WriteFile(testFile, []byte("test content"), 0644); err != nil {
		t.Fatalf("write test file: %v", err)
	}
	out, err = sm.Exec(taskID, "cat /home/sandbox/test-proj/existing-file.txt")
	if err != nil {
		t.Fatalf("read should work in plan mode: %v", err)
	}
	if out != "test content" {
		t.Errorf("expected 'test content', got %q", out)
	}
}

// TestCreate_AcceptsAgentSandboxMount checks the gate refuses only what it is about.
func TestCreate_AcceptsAgentSandboxMount(t *testing.T) {
	sm := &SandboxManager{
		active:    make(map[string]string),
		rt:        sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{}),
		available: false,
	}
	_, err := sm.Create("task-1", taskWorktreeDir(t), &types.Project{Name: "test-proj"}, SandboxOpts{
		AgentSandbox: &types.AgentSandbox{Mounts: []types.SandboxMount{
			{HostPath: t.TempDir(), ContainerPath: "/mnt/agent", Mode: "ro"},
			{},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "gVisor not available") {
		t.Fatalf("Create error = %v, want the unavailable-runtime refusal that follows the gate", err)
	}
}
func TestCleanupStaleContainers(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)

	dir := t.TempDir()

	// The created-only container is what a crashed server leaves behind: a name nobody owns. The
	// running one is a live sandbox, and the sweep must walk past it.
	leftover := ContainerNamePrefix + "-stale-task-alpha"
	running := ContainerNamePrefix + "-stale-task-beta"
	for _, name := range []string{leftover, running} {
		_, _ = sm.podmanExec(append(sandboxruntime.GVisorCreateArgs(name, "runsc", ""),
			"-v", dir+":/home/sandbox/test:rprivate,rw",
			BaseImage,
			"/bin/sh", "-c", "sleep infinity")...)
		t.Cleanup(func() {
			_, _ = sm.podmanExec("rm", "-f", name)
		})
	}
	if _, err := sm.podmanExec(append(sandboxruntime.RuntimeFlagsForExistingContainer(""), "start", running)...); err != nil {
		t.Fatalf("cannot start a container for the sweep to leave alone: %v", err)
	}

	for _, name := range []string{leftover, running} {
		exists, _ := sm.rt.ContainerExists(name)
		if !exists {
			t.Fatalf("expected container %s to exist before cleanup", name)
		}
	}

	sm.cleanupStaleContainers()

	// The leftover is gone; the live one is not.
	if exists, _ := sm.rt.ContainerExists(leftover); exists {
		t.Errorf("expected leftover container %s to be removed after cleanup", leftover)
	}
	if exists, _ := sm.rt.ContainerExists(running); !exists {
		t.Errorf("running container %s was swept: a running sandbox belongs to a live owner, and removing it takes a working container away from them", running)
	}
}

// TestMemoryLimitEnforced holds the sandbox memory limit to a hard cap: a process that allocates past the
// limit is OOM-killed by the kernel cgroup OOM killer (exit 137) while the sandbox container survives.
func TestMemoryLimitEnforced(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-mem-enforced"

	// The smallest cap that kills the process and not the sandbox. The sandbox holds ~23MB idle, and at
	// a 64MB cap the cgroup was measured killing runsc itself instead of the over-allocating guest
	// process (exit 128, `WaitPID failed: EOF`, container gone, 3 runs out of 3). The memhog's 512MB
	// target is never reached: the limit stops it on the way.
	if _, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{MemoryLimit: 128}); err != nil {
		t.Fatalf("create sandbox with memory limit: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	// A variable-doubling loop allocates ~512MB of anonymous memory using
	// only the shell (no extra tools in the base image). If the cgroup limit
	// is enforced, the kernel OOM-kills the process before it finishes.
	const memhog = `x=a; while [ ${#x} -lt 536870912 ]; do x="$x$x"; done; echo MEMHOG-OK`
	out, err := sm.Exec(taskID, memhog)
	if err == nil {
		t.Fatalf("memhog succeeded despite 128MB limit (limit not enforced); output: %q", out)
	}
	if strings.Contains(out, "MEMHOG-OK") {
		t.Error("memhog reported success despite 128MB limit")
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 137 {
		t.Errorf("memhog exit = %v (output %q), want exit 137 (SIGKILL from cgroup OOM)", err, out)
	}

	// The sandbox container must still be running — the OOM kill targets the
	// over-allocating process, not the whole sandbox.
	if !sm.ContainerIsRunning(taskID) {
		t.Error("sandbox container is not running after OOM kill")
	}
}

// A terminal and the executor can race to create the same task container.
func TestCreateReusesActiveRunningContainer(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "podman.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> '@LOG@'
case " $* " in
  *" inspect "*)
    case " $* " in
      *" {{.State.Running}} "*) printf 'true\n' ;;
    esac
    exit 0
    ;;
  *" rm "*) exit 0 ;;
esac
exit 1
`
	script = strings.ReplaceAll(script, "@LOG@", log)
	if err := os.WriteFile(filepath.Join(binDir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	bridgePath := filepath.Join(dir, "sandbox-bridge")
	if err := os.WriteFile(bridgePath, []byte("bridge"), 0o755); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(dir, "worktree")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: /worktrees/admin/task\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const taskID = "task-active"
	containerName := ContainerNamePrefix + "-" + taskID
	rt := sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{AgentPath: bridgePath, RunscPath: "/bin/true"})
	sm := &SandboxManager{
		rt: rt, active: map[string]string{taskID: containerName},
		agents: map[string]*agentConn{taskID: {}}, available: true,
	}
	sm.podmanRun = func(args ...string) ([]byte, error) {
		return nil, errors.New("unexpected create after stale removal")
	}

	if _, err := sm.Create(taskID, worktree, &types.Project{Name: "test-proj"}, SandboxOpts{NetworkIsolation: true}); err != nil {
		t.Fatalf("Create reused the active container: %v", err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "rm -f "+containerName) {
		t.Fatalf("Create removed the active container:\n%s", calls)
	}
}
