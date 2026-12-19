package sandbox

// Enforcement of the project's Network Allow-list. Every networked container gets one netguard
// child: the same binary this server runs as, in a mode that supervises connect() calls on that
// container's pasta. While the project's enforce switch is on the child refuses what the policy
// does not name, before the SYN leaves the host, and a guard that cannot start is a container that
// is not created; with it off the child only observes, and its failures cost labels. The refusals
// land in the guard's log, which the stats lane reads back to the operator.
// docs/sandbox-runtime.md.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/netguard"
	"mike/pkg/subproc"
)

// netGuardProc is one container's supervisor: the child, where its refusals are logged, and whether
// the server asked for its end.
type netGuardProc struct {
	cmd        *exec.Cmd
	logPath    string
	stderrPath string
	done       chan struct{} // closed once the child has been waited for
	ending     bool          // the server is stopping this guard, so its exit is the expected answer
	// observe marks a label-only guard: nothing is refused, and an exit loses labels rather than
	// proving the host cannot supervise the container, so it never stops anything.
	observe bool
}

// netGuardDir holds each supervised container's policy file and refusal log.
func netGuardDir() string { return filepath.Join(os.TempDir(), "mike-netguard") }

// lookupHost is the resolver, a variable for the tests.
var lookupHost = net.LookupHost

// buildNetGuardPolicy turns stored rules into the child's file. Hostnames are resolved here, once,
// while the create is still the operator's click: a name that resolves to nothing refuses the
// container rather than silently allowing less than the list says. Unenforced, the file carries
// only the observe flag — the stored rules stay staged and unresolved, nothing is judged.
func buildNetGuardPolicy(rules []types.SandboxNetworkRule, enforce bool) ([]byte, error) {
	if !enforce {
		return []byte(`{"observe":true}`), nil
	}
	type entry struct {
		Target string   `json:"target"`
		Ports  [][2]int `json:"ports,omitzero"`
	}
	var file struct {
		Allow   []entry `json:"allow"`
		Observe bool    `json:"observe,omitzero"`
	}
	for _, r := range rules {
		target, portSpec := splitNetRule(string(r))
		ports, err := parseNetRulePorts(portSpec)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", r, err)
		}
		if isNetRuleTarget(target) {
			file.Allow = append(file.Allow, entry{Target: target, Ports: ports})
			continue
		}
		ips, err := lookupHost(target)
		if err != nil {
			return nil, fmt.Errorf("rule %q: cannot resolve: %w", r, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("rule %q: resolves to no address", r)
		}
		for _, ip := range ips {
			file.Allow = append(file.Allow, entry{Target: ip, Ports: ports})
		}
	}
	return json.Marshal(file)
}

// splitNetRule peels the optional port part, matching what types.NormalizeSandboxNetworkRule stores.
func splitNetRule(rule string) (target, ports string) {
	if strings.HasPrefix(rule, "[") {
		if end := strings.Index(rule, "]"); end >= 0 {
			return rule[1:end], strings.TrimPrefix(rule[end+1:], ":")
		}
	}
	if strings.Count(rule, ":") == 1 {
		host, port, _ := strings.Cut(rule, ":")
		return host, port
	}
	return rule, ""
}

// isNetRuleTarget reports whether the target is already an address or network.
func isNetRuleTarget(target string) bool {
	if _, err := netip.ParseAddr(target); err == nil {
		return true
	}
	_, err := netip.ParsePrefix(target)
	return err == nil
}

func parseNetRulePorts(spec string) ([][2]int, error) {
	if spec == "" {
		return nil, nil
	}
	lo, hi, found := strings.Cut(spec, "-")
	if !found {
		hi = lo
	}
	start, err := strconv.Atoi(lo)
	if err != nil || start < 1 || start > 65535 {
		return nil, fmt.Errorf("port %q is out of range", spec)
	}
	end, err := strconv.Atoi(hi)
	if err != nil || end < 1 || end > 65535 || end < start {
		return nil, fmt.Errorf("port %q is out of range", spec)
	}
	return [][2]int{{start, end}}, nil
}

// netGuardProbePort marks the warm-up and verification dials. pasta calls connect() only traceably
// after its first relayed TCP flow, so the manager dials the mapped gateway address once before
// attaching and once after: the second dial is the canary that proves the guard actually sees the
// container's connects. Port 9 (discard) is refused quickly, and validation refuses link-local in
// any allow-list, so the canary is always a denial — which is what proves the guard is enforcing.
// The guard sees the host-side destination, where the mapped gateway address becomes the host's own
// address, so the probe is recognised by its port, never by an address.
const netGuardProbePort = ":9"

// isNetGuardProbe reports whether a refusal destination is MIKE's own verification dial.
func isNetGuardProbe(dest string) bool { return strings.HasSuffix(dest, netGuardProbePort) }

// netWarmCommand is the guest-side dial, tried with each interpreter a container image plausibly
// carries. It always exits 0: whether the dial happened is answered by the canary, not by this exit.
const netWarmCommand = `timeout 3 bash -c 'exec 3<>/dev/tcp/169.254.1.2/9' 2>&1 ||` +
	` timeout 3 python3 -c 'import socket;s=socket.socket();s.settimeout(2);s.connect(("169.254.1.2",9))' 2>&1 ||` +
	` timeout 3 nc -w2 169.254.1.2 9; exit 0`

// startNetGuard writes the policy, warms pasta's relay path, finds the container's pasta, starts
// the guard, and proves the guard is watching. With enforce on, every failure is a refusal the
// create path reports: the container must not run unsupervised. With it off the guard observes —
// it labels, denies nothing, and a failure that costs labels only is reported to be logged.
func (sm *SandboxManager) startNetGuard(taskID, containerName string, rules []types.SandboxNetworkRule, enforce bool) error {
	// The operator's switch, not the emptiness of the list, decides whether the rules are judged.
	observe := !enforce
	policyJSON, err := buildNetGuardPolicy(rules, enforce)
	if err != nil {
		return err
	}
	dir := netGuardDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare guard directory: %w", err)
	}
	policyPath := filepath.Join(dir, containerName+".json")
	logPath := filepath.Join(dir, containerName+".log")
	if err := os.WriteFile(policyPath, policyJSON, 0o600); err != nil {
		return fmt.Errorf("write guard policy: %w", err)
	}
	// podman replaces pasta while the netns configuration settles, and under load that replacement
	// can land seconds after the start. Every attempt therefore runs the full honest sequence —
	// warm, stable resolve, attach, canary — and re-checks the pasta pid at the end; a guard that
	// died at once has lost its tracee to a swap, and the next attempt warms and watches the
	// replacement. The budget is a deadline, not a count, and only a canary that fails on a pasta
	// still in place is a real enforcement refusal.
	var cmd *exec.Cmd
	var waited chan error
	deadline := time.Now().Add(20 * time.Second)
	if observe {
		// Nothing is at stake in observe mode beyond labels: a short budget, and the create
		// continues with address-only labels when it runs out.
		deadline = time.Now().Add(4 * time.Second)
	}
	for {
		// The warm-up must precede the attach: a container whose first-ever relayed flow arrives
		// after the trace is attached keeps that flow's connect invisible to the tracer, permanently.
		// Only enforcement needs that — an unobserved name costs a label, never a hole.
		if !observe {
			if err := sm.netWarm(containerName); err != nil {
				return fmt.Errorf("warm the network path: %w", err)
			}
		}
		pastaPID, stable := sm.stablePasta(containerName)
		if pastaPID <= 0 {
			return fmt.Errorf("no network process found for container %s", containerName)
		}
		if !stable {
			return fmt.Errorf("the network process of container %s never settled", containerName)
		}
		// The log restarts with each attempt; the guard's stderr keeps every attempt's post-mortem.
		if err := os.Remove(filepath.Join(dir, containerName+".log")); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("clear guard log: %w", err)
		}
		c, err := sm.guardStart(sm.exePath, pastaPID, policyPath, logPath)
		if err != nil {
			return fmt.Errorf("start guard: %w", err)
		}
		errLog, err := os.OpenFile(filepath.Join(dir, containerName+".err"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			c.Stderr = errLog
		}
		if err := c.Start(); err != nil {
			return fmt.Errorf("start guard: %w", err)
		}
		started := make(chan error, 1)
		go func() { started <- c.Wait() }()
		select {
		case <-started:
			// The guard died on an old pasta: podman is mid-swap. The next attempt starts over.
		case <-time.After(300 * time.Millisecond):
			cmd = c
			waited = started
		}
		if cmd == nil {
			if time.Now().After(deadline) {
				for _, ext := range []string{".json", ".log", ".err"} {
					_ = os.Remove(filepath.Join(dir, containerName+ext))
				}
				return fmt.Errorf("the guard could not attach to %s's network process: it kept being replaced", containerName)
			}
			time.Sleep(300 * time.Millisecond)
			continue
		}
		// The canary dial lands after the attach; its denial in the guard's log is the only proof
		// that this container's connects are really being judged. Without it the guard may sit
		// attached and see nothing, which is a container running open. Observe mode has no verdict
		// to prove, so its proof is simply that the guard still watches a living pasta.
		if observe {
			if sm.pastaAlive(pastaPID, containerName) {
				break
			}
			// A failed proof against pasta that no longer stands is a podman swap: end this guard
			// and watch the replacement next attempt.
			terminateGuard(cmd, waited)
			cmd = nil
		} else if err := sm.netCanary(containerName, logPath); err != nil {
			terminateGuard(cmd, waited)
			cmd = nil
			if sm.pastaAlive(pastaPID, containerName) || time.Now().After(deadline) {
				for _, ext := range []string{".json", ".log", ".err"} {
					_ = os.Remove(filepath.Join(dir, containerName+ext))
				}
				return err
			}
		} else if sm.pastaAlive(pastaPID, containerName) {
			break
		} else {
			terminateGuard(cmd, waited)
			cmd = nil
		}
		time.Sleep(300 * time.Millisecond)
	}

	proc := &netGuardProc{cmd: cmd, logPath: logPath, stderrPath: filepath.Join(dir, containerName+".err"), done: make(chan struct{}), observe: observe}
	// Create holds sm.mu across the whole start, so registering here must not take it. The Wait
	// goroutine below takes it asynchronously, which is why it still can.
	if sm.netGuards == nil {
		sm.netGuards = map[string]*netGuardProc{}
	}
	sm.netGuards[taskID] = proc

	go func() {
		waitErr := <-waited
		close(proc.done)
		sm.mu.Lock()
		cur, stillOurs := sm.netGuards[taskID]
		if stillOurs && cur == proc {
			delete(sm.netGuards, taskID)
		}
		ending := proc.ending
		sm.mu.Unlock()
		if ending || !stillOurs {
			return
		}
		// The guard died on its own: the container would keep networking unwatched, which is the
		// exact state the allow-list exists to prevent. The task pays for the host's malfunction.
		// Observe mode has nothing to prevent: its loss is labels, and labels are not a reason to
		// stop a container.
		reason := ""
		if raw, err := os.ReadFile(proc.stderrPath); err == nil && len(raw) > 0 {
			reason = ": " + strings.TrimSpace(string(raw))
		}
		if proc.observe {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("network label guard exited (%v)%s; flows will be addressed only", waitErr, reason)
			return
		}
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Errorf("network guard exited (%v)%s; stopping the container it watched", waitErr, reason)
		_ = sm.Stop(taskID)
	}()
	return nil
}

// stablePasta answers the container's pasta that answers twice across a settle gap. podman runs a
// configuration-era pasta beside the serving one and kills one of them seconds after the start; a
// single scan cannot tell which is which, so a candidate must survive the gap between two scans.
// The gap must outlive that replacement window: attaching to a pasta mid-configuration freezes it
// at exactly the moment podman is timing the setup, and podman answers a stalled pasta by killing
// it. The newest survivor wins. An answer of zero after the window is "no pasta"; a candidate that
// never survives the gap is "never settled".
func (sm *SandboxManager) stablePasta(containerName string) (int, bool) {
	deadline := time.Now().Add(25 * time.Second)
	for {
		first := sm.pastaList(containerName)
		if len(first) == 0 {
			if time.Now().After(deadline) {
				return 0, false
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		time.Sleep(3 * time.Second)
		second := sm.pastaList(containerName)
		for _, p := range first {
			for _, q := range second {
				if p == q {
					return p, true
				}
			}
		}
		if time.Now().After(deadline) {
			return first[0], false
		}
	}
}

// pastaAlive answers whether one pid is in the container's current relay list.
func (sm *SandboxManager) pastaAlive(pid int, containerName string) bool {
	for _, p := range sm.pastaList(containerName) {
		if p == pid {
			return true
		}
	}
	return false
}

// stopNetGuard ends one container's guard and sweeps its files. It runs before the container is
// removed: a dead tracer detaches, and podman may then have the netns.
func (sm *SandboxManager) stopNetGuard(taskID, containerName string) {
	sm.mu.Lock()
	proc := sm.netGuards[taskID]
	if proc != nil {
		proc.ending = true
		delete(sm.netGuards, taskID)
	}
	sm.mu.Unlock()
	if proc == nil {
		return
	}
	// The guard ends by request, not by force: SIGTERM lets it detach from pasta cleanly, and a
	// SIGKILLed tracer would leave its tracee a pending SIGTRAP — a dead pasta, and a container
	// whose network vanished under a routine Stop. Force is the backstop for a guard that ignores
	// the request.
	if proc.cmd != nil && proc.cmd.Process != nil {
		_ = proc.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-proc.done:
		case <-time.After(3 * time.Second):
			_ = proc.cmd.Process.Kill()
		}
	}
	dir := netGuardDir()
	for _, ext := range []string{".json", ".log", ".err"} {
		_ = os.Remove(filepath.Join(dir, containerName+ext))
	}
}

// BlockedAttempts answers the refusals this task's guard logged, newest last, folded to one entry
// per destination. Unrestricted and isolated tasks answer nothing.
func (sm *SandboxManager) BlockedAttempts(taskID string) []types.SandboxNetworkBlocked {
	sm.mu.Lock()
	proc := sm.netGuards[taskID]
	sm.mu.Unlock()
	if proc == nil {
		return nil
	}
	folded := map[string]*types.SandboxNetworkBlocked{}
	var order []string
	for _, ev := range netguard.ParseEvents(proc.logPath, 200) {
		if isNetGuardProbe(ev.Dest) {
			continue // the verification dial is MIKE's own traffic, never the operator's
		}
		if seen, ok := folded[ev.Dest]; ok {
			seen.Count++
			seen.Time = ev.Time
			continue
		}
		folded[ev.Dest] = &types.SandboxNetworkBlocked{Dest: ev.Dest, Time: ev.Time, Count: 1}
		order = append(order, ev.Dest)
	}
	var out []types.SandboxNetworkBlocked
	for _, dest := range order {
		out = append(out, *folded[dest])
	}
	return out
}

// DNSLabels answers the addresses this task's container resolved during this run, newest answer
// winning. The names come from the container's own DNS responses — display labels, never a match
// key: verdicts, folding and matching all stay on the address (docs/sandbox-runtime.md).
func (sm *SandboxManager) DNSLabels(taskID string) map[string]string {
	sm.mu.Lock()
	proc := sm.netGuards[taskID]
	sm.mu.Unlock()
	if proc == nil {
		return nil
	}
	var labels map[string]string
	for _, ev := range netguard.ParseDNSAnswers(proc.logPath, 400) {
		if labels == nil {
			labels = map[string]string{}
		}
		for _, addr := range ev.Addrs {
			labels[addr] = ev.Dest
		}
	}
	return labels
}

// defaultNetWarm makes the guest dial the probe address and waits for proof pasta relayed it: a
// refused dial is a host-side connect that already happened. Warming is only enough when the flow
// truly precedes the attach — a dial queued while pasta still configures the netns would connect
// after it, which is the blindness this whole sequence exists to dodge.
func (sm *SandboxManager) defaultNetWarm(containerName string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := sm.rt.PodmanExecContext(ctx, "exec", containerName, "sh", "-c", netWarmCommand)
		cancel()
		if err != nil {
			return err
		}
		if strings.Contains(string(out), "refused") {
			return nil
		}
		if time.Now().After(deadline) {
			return nil // the canary after the attach is the real verdict; warming was attempted
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// defaultNetCanary dials again after the attach and waits for the guard's verdict on the probe
// destination (netGuardProbePort says what the dial is and why its denial is the proof).
func (sm *SandboxManager) defaultNetCanary(containerName, logPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := sm.rt.PodmanExecContext(ctx, "exec", containerName, "sh", "-c", netWarmCommand); err != nil {
		return fmt.Errorf("run the verification dial: %w", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		for _, ev := range netguard.ParseEvents(logPath, 50) {
			if isNetGuardProbe(ev.Dest) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the guard saw no verification dial: the container image offers no bash, python3, or nc to warm pasta's relay path, so the allow-list cannot be enforced")
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return fmt.Errorf("the verification dial did not finish: %w", ctx.Err())
		}
	}
}

// terminateGuard ends an attempt's guard: SIGTERM first, so it detaches from pasta cleanly, and
// SIGKILL only if it does not answer. A tracer killed outright leaves its tracee a pending SIGTRAP,
// which is the measured way a container's pasta dies between attempts.
func terminateGuard(cmd *exec.Cmd, waited chan error) {
	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-waited
	}
}

// netGuardWaitDelay bounds the guard's Wait after its end: the child holds no pipes beyond a stderr
// file, so this only stops a wedged fd from holding the manager's goroutine.
const netGuardWaitDelay = 5 * time.Second

// defaultGuardStart launches this binary's own netguard mode. The child receives no environment at
// all: it reads its whole instruction set from its arguments, so the accept-test accepts nothing.
func defaultGuardStart(exe string, pid int, policyPath, logPath string) (*exec.Cmd, error) {
	if exe == "" {
		return nil, fmt.Errorf("the server does not know which binary it runs as")
	}
	cmd := exec.Command(exe, "--netguard", "--netguard-pid", strconv.Itoa(pid), "--netguard-policy", policyPath, "--netguard-log", logPath)
	return subproc.Bind(cmd, subproc.Inherit(func(name string) bool { return name == "MIKE_NETGUARD_DEBUG" }, subproc.KeepEmpty), netGuardWaitDelay), nil
}
