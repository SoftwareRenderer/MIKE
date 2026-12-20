package sandbox

// The sandbox test fixtures: the sweeps that keep a run from inheriting an interrupted one's
// containers and images, the staged fixture image, and the boot every container test shares.

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/testutil/sandboxcheck"
	"mike/pkg/netrelay"
	"mike/pkg/sandboxruntime"
)

// TestMain sweeps stale containers before and after the suite: an interrupted run can leave containers
// whose overlay storage blocks a normal `podman rm -f`, and the next run would inherit them.
//
// The sweep is this package's own, made explicitly. No manager started here sweeps: every
// NewSandboxManager call gets the zero Boot, which declines the host sweep, and that is what keeps
// parallel tests from deleting each other's containers.
func TestMain(m *testing.M) {
	cleanupStaleTestContainers()
	cleanupFixtureImages()
	code := m.Run()
	cleanupStaleTestContainers()
	cleanupFixtureImages()
	os.Exit(code)
}

// cleanupStaleTestContainers removes every kanban-sandbox-* container through the production path,
// so a test run cannot reach a merged directory its own containers do not own.
func cleanupStaleTestContainers() {
	rt := sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{})
	out, err := rt.PodmanExec("ps", "-a",
		"--filter", "name=kanban-sandbox-",
		"--format", "{{.Names}}")
	if err != nil {
		return
	}
	for _, name := range strings.Fields(strings.TrimSpace(string(out))) {
		_ = rt.RemoveContainer(name)
	}
}

// cleanupFixtureImages removes any fixture image an interrupted run left staged. The name is this file's
// own, so removing it asks nothing of the images the product builds and owns.
func cleanupFixtureImages() {
	rt := sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{})
	out, err := rt.PodmanExec("images", "--format", "{{.Repository}}:{{.Tag}}", fixtureImageRef("*"))
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(strings.TrimSpace(string(out))) {
		_, _ = rt.PodmanExec("rmi", "-f", ref)
	}
}

// stageFixtureImage builds an image declaring one hostile shape GVisorCreateArgs exists to neutralise,
// so the claim about that shape needs no pull and the property under test is this file's declaration
// rather than whatever a registry image happened to ship. The base is MIKE's own default, which every
// container test in this package starts from, and the build is told to pull nothing.
func stageFixtureImage(t *testing.T, name, instruction string) string {
	t.Helper()
	sandboxcheck.RequireBuild(t)
	sm := newSandboxForTest(t)
	if !sm.ImageReady(BaseImage) {
		t.Skipf("%s is not in this host's image store, and every container test in this package starts from it", BaseImage)
	}

	ref := fixtureImageRef(name)
	dir := t.TempDir()
	dockerfile := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("FROM "+BaseImage+"\n"+instruction+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := sandboxruntime.PodmanCommandContext(t.Context(), "build", "--pull=false", "-t", ref, "-f", dockerfile, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("stage the fixture image %s: %s", ref, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() { _, _ = sm.podmanExec("rmi", "-f", ref) })
	return ref
}

// fixtureImageRef names a staged fixture outside the families the product names and sweeps. It takes "*"
// to answer the glob a sweep filters by.
func fixtureImageRef(name string) string { return "localhost/mike-sandbox-fixture-" + name + ":1" }

// bootWithBridge is the boot a sandbox test runs under: the bridge override pointed at the committed
// binary, and no claim on the host's container namespace (a unit test must never sweep the host it is
// running on). The override is a Boot field rather than MIKE_AGENT_PATH, so it cannot change underneath
// a manager that was already built.
func bootWithBridge(t *testing.T) sandboxruntime.Boot {
	t.Helper()
	return sandboxruntime.Boot{AgentPath: findAgentBinary(t)}
}

// findAgentBinary locates the committed bridge beside the source tree. It reads no environment: the
// binary a test exercises is the one in this checkout, so a MIKE_AGENT_PATH exported in the shell cannot
// point an integration test at some other build (production takes its override through startup.Config).
func findAgentBinary(t *testing.T) string {
	t.Helper()
	// go test runs from the package directory, so the first candidate is the project root.
	candidates := []string{
		"../../sandbox/sandbox-bridge",
		"../../sandbox-bridge",
		"./sandbox-bridge",
	}
	for _, c := range candidates {
		if abs, err := filepath.Abs(c); err == nil {
			if _, err := os.Stat(abs); err == nil {
				return abs
			}
		}
	}
	t.Fatalf("no sandbox-bridge binary beside this checkout (looked for %s); the committed one is restored by `make bridge`", strings.Join(candidates, ", "))
	return ""
}

// taskWorktreeDir is the fixture every task-container test needs, because `Create` refuses a task
// worktree with no git pointer. A bare `t.TempDir()` is not the shape of one.
func taskWorktreeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writePointer(t, dir, "gitdir: /worktrees/admin/task\n")
	return dir
}

// newSandboxForTest is the container-test manager: the real thing with its relay child replaced by
// an in-process stand-in that binds the proxy socket, accepts the sandbox, and discards frames.
// Tests under it start real containers whose network goes nowhere — none of them dials.
func newSandboxForTest(t *testing.T) *SandboxManager {
	t.Helper()
	sm := NewSandboxManager(bootWithBridge(t))
	sm.relayStart = func(exe, socketPath, policyPath, runscPath string, forwards []netrelay.ForwardSpec) (*exec.Cmd, error) {
		ln, err := netrelay.ListenProxy(socketPath)
		if err != nil {
			return nil, err
		}
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					for {
						if _, _, err := conn.ReadFrame(); err != nil {
							_ = conn.Close()
							return
						}
					}
				}()
			}
		}()
		t.Cleanup(func() { _ = ln.Close() })
		// The stand-in answers the published-port contract the real child owes: it binds each port
		// once to earn a number, then reports it in ready — the frames themselves still go nowhere.
		var mapped []netrelay.MappedPort
		for _, f := range forwards {
			host := f.HostIP
			if host == "" {
				host = "127.0.0.1"
			}
			fl, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
			if err != nil {
				return nil, err
			}
			defer fl.Close()
			mapped = append(mapped, netrelay.MappedPort{HostIP: f.HostIP, HostPort: fl.Addr().(*net.TCPAddr).Port, ContainerPort: f.ContainerPort})
		}
		arg, err := json.Marshal(netrelay.Event{Type: "ready", Mapped: mapped})
		if err != nil {
			return nil, err
		}
		return exec.Command("sh", "-c", "printf '"+string(arg)+"\\n'; sleep 3600"), nil
	}
	return sm
}
