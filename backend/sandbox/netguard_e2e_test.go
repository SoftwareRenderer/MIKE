package sandbox

// The one test that runs the whole allow-list path for real: a gVisor container with a guard, a
// guest dial the policy does not name, and the guard's own refusal as the witness. docs/sandbox-runtime.md.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
)

// netguardTestHas reports whether any blocked entry starts with the prefix.
func netguardTestHas(list []types.SandboxNetworkBlocked, prefix string) bool {
	for _, b := range list {
		if strings.HasPrefix(b.Dest, prefix) {
			return true
		}
	}
	return false
}

// TestNetworkAllowlistRefusesUnlistedDestinations dials two TEST-NET addresses from a supervised
// container. The refused one is judged by the guard before its SYN leaves the host, so the refusal
// itself — the guard's folded log — is the observable; the allowed one must never be judged at all.
// Neither destination needs to be reachable.
func TestNetworkAllowlistRefusesUnlistedDestinations(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))
	sandboxcheck.Require(t, BaseImage)
	if raw, err := os.ReadFile("/proc/sys/kernel/yama/ptrace_scope"); err == nil && strings.TrimSpace(string(raw)) != "0" {
		t.Skipf("this host's yama ptrace_scope=%s forbids the guard's attach", strings.TrimSpace(string(raw)))
	}

	dir := taskWorktreeDir(t)
	taskID := "test-netguard-refusal"
	// The guard is a mode of the server binary, and under go test the running executable is the test
	// binary — which knows nothing of --netguard. Build the real one, exactly as the release does.
	mikeBin := filepath.Join(t.TempDir(), "mike")
	if out, err := exec.Command("go", "build", "-trimpath", "-o", mikeBin, "mike").CombinedOutput(); err != nil {
		t.Fatalf("build the server binary the guard runs as: %v (%s)", err, out)
	}
	sm.exePath = mikeBin
	const (
		allowed = "198.51.100.7" // TEST-NET-2: the one address the policy names
		denied  = "203.0.113.9"  // TEST-NET-3: absent from the policy
	)
	opts := SandboxOpts{NetworkAllowlist: []types.SandboxNetworkRule{allowed}, NetworkEnforce: true}
	if _, err := sm.Create(taskID, dir, &types.Project{Name: "test-netguard"}, opts); err != nil {
		t.Fatalf("create a supervised container: %v", err)
	}
	t.Cleanup(func() { _ = sm.Stop(taskID) })

	// The refused dial never completes: the guard spoils pasta's host-side connect, so the guest's SYN
	// is never answered. Its hang is expected; the guard's own log is the witness below.
	_, _ = sm.Exec(taskID, `timeout 3 bash -c 'exec 3<>/dev/tcp/`+denied+`/80' 2>/dev/null; true`)

	var blocked []types.SandboxNetworkBlocked
	deadline := time.Now().Add(5 * time.Second)
	for {
		blocked = sm.BlockedAttempts(taskID)
		if netguardTestHas(blocked, denied+":") || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	var deniedSeen, probeSeen bool
	for _, b := range blocked {
		switch {
		case strings.HasPrefix(b.Dest, denied+":"):
			deniedSeen = true
		case strings.HasSuffix(b.Dest, ":9"):
			probeSeen = true
		}
	}
	if !deniedSeen {
		living := 0
		if pids := sm.pastaList(ContainerNamePrefix + "-" + taskID); len(pids) > 0 {
			living = pids[0]
		}
		t.Errorf("the guard never refused %s; blocked = %+v — an attached-but-blind guard is a container running open (pasta now=%d, container running=%v)", denied, blocked, living, sm.ContainerIsRunning(taskID))
	}
	if probeSeen {
		t.Errorf("MIKE's own verification dial leaked into the operator's refusals: %+v", blocked)
	}
}

// TestNetworkObserveModeNamesResolvedFlows runs the guard with no allow-list at all: it denies
// nothing and catches the container's own DNS answers. A guest that resolves a name and dials it
// must surface as a flow labeled with that exact name — the operator's rule for this feature is
// accuracy, so the assertion is the pair (address, name) the resolver itself answered with.
func TestNetworkObserveModeNamesResolvedFlows(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))
	sandboxcheck.Require(t, BaseImage)
	if raw, err := os.ReadFile("/proc/sys/kernel/yama/ptrace_scope"); err == nil && strings.TrimSpace(string(raw)) != "0" {
		t.Skipf("this host's yama ptrace_scope=%s forbids the guard's attach", strings.TrimSpace(string(raw)))
	}
	mikeBin := filepath.Join(t.TempDir(), "mike")
	if out, err := exec.Command("go", "build", "-trimpath", "-o", mikeBin, "mike").CombinedOutput(); err != nil {
		t.Fatalf("build the server binary the guard runs as: %v (%s)", err, out)
	}
	sm.exePath = mikeBin

	dir := taskWorktreeDir(t)
	taskID := "test-netguard-labels"
	// No allow-list: the guard runs observing. Its only product is the labels below.
	if _, err := sm.Create(taskID, dir, &types.Project{Name: "test-netguard-labels"}, SandboxOpts{}); err != nil {
		t.Fatalf("create a container under label supervision: %v", err)
	}
	t.Cleanup(func() { _ = sm.Stop(taskID) })

	const site = "example.com"
	// The dial holds the connection open while the sampler looks: read -t keeps the fd alive for
	// six seconds without depending on what the site sends back.
	// The dial runs detached: the sampled connection must be alive while the flow table is read,
	// and Exec returns when the guest command does — a foreground dial would be gone by then.
	if out, err := sm.Exec(taskID, `(timeout 12 bash -c 'getent hosts `+site+` >/dev/null && exec 3<>/dev/tcp/`+site+`/80 && read -t 8 <&3; true' >/dev/null 2>&1 &) ; sleep 1`); err != nil {
		t.Logf("guest dial reported: %v (%s)", err, out)
	}

	deadline := time.Now().Add(12 * time.Second)
	var labels map[string]string
	var flows []types.SandboxNetworkFlow
	for {
		labels = sm.DNSLabels(taskID)
		flows = sm.NetworkStats(taskID).Flows
		if netguardLabeledFlowExists(labels, flows) {
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Errorf("no flow of the dial to %s arrived labeled; labels=%v flows=%+v — the name must be the container's own resolver answer, never a guess", site, labels, flows)
}

// netguardLabeledFlowExists answers whether some live flow's peer address carries exactly the
// name the guard captured for it.
func netguardLabeledFlowExists(labels map[string]string, flows []types.SandboxNetworkFlow) bool {
	for _, f := range flows {
		addr := f.Remote
		if i := strings.LastIndex(addr, ":"); i > 0 {
			addr = addr[:i]
		}
		if name, ok := labels[addr]; ok && f.Host == name {
			return true
		}
	}
	return false
}
