package sandbox

// The container's whole network runs through here. Every networked task container gets one
// netrelay child: the same binary this server runs as, in a mode that owns that container's
// proxy socket — runsc's --network-proxy-path attaches the sandbox's primary interface to it, so
// every packet the container sends or receives passes through the child, which judges it against
// the project's Network Allow-list and meters it into the panel's flow table. There is no second
// path to dodge: with the socket unfilled or the child dead, runsc has no network to run, and a
// relay that cannot run is a container that is not created. The refusals, the flows, and the
// run's totals arrive as ledger snapshots on the child's stdout; the server stores the newest
// snapshot and persists run-scoped ledgers; it never reads a host table. docs/sandbox-runtime.md.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/netrelay"
	"mike/pkg/subproc"
)

// netRelayProc is one container's relay: the child, its post-mortem file, and whether the server
// is stopping it.
type netRelayProc struct {
	cmd        *exec.Cmd
	stderrPath string
	done       chan struct{} // closed once the child has been waited for
	readDone   chan struct{} // closed once stdout has been drained
	runID      int64
	ending     bool // the server is stopping this relay, so its exit is the expected answer
	// snap belongs to this process, not just the task's current relay. It lets stopNetRelay
	// persist the right ledger if a new run has already replaced the task's map entry.
	snap      netrelay.Event
	hasSnap   bool
	finalized bool
}

// relayDir holds each container's policy file, proxy socket, and post-mortem. 0700: the sockets
// in here are the network boundary of every sandbox on this host.
func relayDir() string { return filepath.Join(os.TempDir(), "mike-netrelay") }

// relaySocketPath names one container's proxy socket. Container names are MIKE-built and short;
// the path stays far under the Unix socket limit the relay checks at bind.
func relaySocketPath(containerName string) string {
	return filepath.Join(relayDir(), containerName+".sock")
}

// startNetRelay writes the policy, starts the child, and returns only once the child has bound
// the container's proxy socket and every published port and announced ready — the create path may
// start the container no earlier, because runsc dials the socket during start and a missing
// socket is a start failure, and an operator never sees a published port that was never listening.
// The child's ready carries the ports it actually bound (an ephemeral request is its answer to
// bind 0), and they are returned as the container's port table: on the networked lane the relay,
// not podman, is what listens. Every failure is the create path's refusal: a networked task never
// runs without its relay, with or without the enforce switch (the switch judges destinations; it
// has never licensed *no* network).
func (sm *SandboxManager) startNetRelay(taskID, containerName string, runID int64, rules []types.SandboxNetworkRule, enforce bool, forwards []netrelay.ForwardSpec) ([]types.AssignedPort, error) {
	policyJSON, err := buildNetGuardPolicy(rules, enforce)
	if err != nil {
		return nil, err
	}
	dir := relayDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare relay directory: %w", err)
	}
	policyPath := filepath.Join(dir, containerName+".json")
	if err := os.WriteFile(policyPath, policyJSON, 0o600); err != nil {
		return nil, fmt.Errorf("write relay policy: %w", err)
	}
	stderrPath := filepath.Join(dir, containerName+".relay.err")
	cmd, err := sm.relayStart(sm.relayExe(), relaySocketPath(containerName), policyPath, sm.rt.RunscPath(), forwards)
	if err != nil {
		return nil, fmt.Errorf("build relay command: %w", err)
	}
	if f, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
		cmd.Stderr = f
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("relay stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start relay: %w", err)
	}

	proc := &netRelayProc{cmd: cmd, stderrPath: stderrPath, done: make(chan struct{}), readDone: make(chan struct{}), runID: runID}
	// Create holds sm.mu across the whole start, so registering here must not take it; the Wait
	// goroutine below takes it asynchronously, which is why it still can.
	if sm.netRelays == nil {
		sm.netRelays = map[string]*netRelayProc{}
	}
	sm.netRelays[taskID] = proc
	// Keep earlier durable runs; only the live map entry belongs to this run.
	if sm.netSnap == nil {
		sm.netSnap = map[string]netrelay.Event{}
	}
	delete(sm.netSnap, taskID)

	ready := make(chan struct{})
	var readyOnce sync.Once
	var mapped []netrelay.MappedPort
	go func() {
		defer close(proc.readDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 4<<20) // a full snapshot row set is one long line
		for sc.Scan() {
			var ev netrelay.Event
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				continue // a line that is not a JSON event is ignored
			}
			switch ev.Type {
			case "ready":
				readyOnce.Do(func() {
					mapped = ev.Mapped // written before close; the reader below synchronises on ready
					close(ready)
				})
			case "snapshot":
				sm.mu.Lock()
				proc.snap, proc.hasSnap = ev, true
				if sm.netRelays[taskID] == proc {
					if sm.netSnap == nil {
						sm.netSnap = map[string]netrelay.Event{}
					}
					sm.netSnap[taskID] = ev
				}
				sm.mu.Unlock()
				sm.persistNetworkSnapshot(taskID, proc.runID, ev)
			case "dead":
				// The child's last word carries the full ledger; it supersedes the last tick's
				// snapshot, which is up to one interval stale. Persist it here as well as at stop:
				// an unexpected exit must not depend on a later Stop winning the race.
				sm.mu.Lock()
				proc.snap, proc.hasSnap = ev, true
				if sm.netRelays[taskID] == proc {
					if sm.netSnap == nil {
						sm.netSnap = map[string]netrelay.Event{}
					}
					sm.netSnap[taskID] = ev
				}
				sm.mu.Unlock()
				sm.persistNetworkSnapshot(taskID, proc.runID, ev)
				logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("network relay reported its end: %s", ev.Reason)
			}
		}
	}()

	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	select {
	case <-ready:
	case err := <-waited:
		close(proc.done)
		sm.forgetRelay(taskID, proc)
		return nil, fmt.Errorf("the network relay ended before it was ready: %v%s", err, relayPostmortem(stderrPath))
	case <-time.After(20 * time.Second):
		terminateRelay(cmd, waited)
		close(proc.done)
		sm.forgetRelay(taskID, proc)
		return nil, fmt.Errorf("the network relay did not bind %s within its deadline", relaySocketPath(containerName))
	}

	var ports []types.AssignedPort
	for _, m := range mapped {
		ports = append(ports, types.AssignedPort{HostPort: m.HostPort, ContainerPort: m.ContainerPort, HostIP: m.HostIP})
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("relay publishing %s:%d for container port %d", m.HostIP, m.HostPort, m.ContainerPort)
	}

	go func() {
		waitErr := <-waited
		close(proc.done)
		<-proc.readDone
		sm.mu.Lock()
		stillOurs := sm.netRelays[taskID] == proc
		ending := proc.ending
		// Leave an unexpected relay registered so Stop can persist its final snapshot.
		sm.mu.Unlock()
		if ending || !stillOurs {
			return
		}
		// The relay died on its own. There is no path around it: the sandbox's interface is the
		// socket it holds, so the container is already offline and the task would only hang
		// believing otherwise. The operator's answer is a stopped task with a reason.
		reason := ""
		if raw, err := os.ReadFile(proc.stderrPath); err == nil && len(raw) > 0 {
			reason = ": " + strings.TrimSpace(string(raw))
		}
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Errorf("network relay exited (%v)%s; stopping the container it carries", waitErr, reason)
		_ = sm.Stop(taskID)
	}()
	return ports, nil
}

// forgetRelay drops the manager's reference to a relay that never became ready. Callers hold
// sm.mu (it runs only on the create path).
func (sm *SandboxManager) forgetRelay(taskID string, proc *netRelayProc) {
	if sm.netRelays[taskID] == proc {
		delete(sm.netRelays, taskID)
	}
}

// stopNetRelay ends one container's relay and sweeps its files. It runs before the container is
// removed: runsc reads the socket only while the sandbox lives.
func (sm *SandboxManager) stopNetRelay(taskID, containerName string) {
	sm.mu.Lock()
	proc := sm.netRelays[taskID]
	if proc != nil {
		proc.ending = true
	}
	snap, hasSnapshot := sm.netSnap[taskID]
	runID := sm.netRunID[taskID]
	if proc != nil && proc.runID != 0 {
		runID = proc.runID
	}
	sm.mu.Unlock()

	if proc != nil && proc.cmd != nil && proc.cmd.Process != nil {
		_ = proc.cmd.Process.Signal(syscall.SIGTERM)
		if proc.done != nil {
			select {
			case <-proc.done:
			case <-time.After(3 * time.Second):
				_ = proc.cmd.Process.Kill()
				<-proc.done
			}
		}
	}
	if proc != nil && proc.readDone != nil {
		select {
		case <-proc.readDone:
		case <-time.After(3 * time.Second):
		}
	}

	sm.mu.Lock()
	alreadyFinalized := proc != nil && proc.finalized
	if proc != nil {
		proc.finalized = true
	}
	current := sm.netRelays[taskID]
	ownsLedger := current == proc
	if proc != nil && proc.hasSnap {
		// Use this process's snapshot even if a new run replaced the task's map entry.
		snap, hasSnapshot = proc.snap, true
	} else if ownsLedger {
		snap, hasSnapshot = sm.netSnap[taskID]
	} else if proc != nil {
		// Do not mistake a replacement run's snapshot for this process's final ledger.
		snap, hasSnapshot = netrelay.Event{}, false
	}
	if ownsLedger {
		delete(sm.netRelays, taskID)
		delete(sm.netSnap, taskID)
	}
	totalsSink := sm.netTotalsSink
	if alreadyFinalized {
		hasSnapshot = false
		totalsSink = nil
		snap = netrelay.Event{}
	}
	sm.mu.Unlock()

	if hasSnapshot {
		sm.persistNetworkSnapshot(taskID, runID, snap)
	}
	if totalsSink != nil && (hasSnapshot || (proc != nil && proc.cmd != nil)) {
		// Refresh after a quiet run too; zero totals preserve earlier history.
		var rxTotal, txTotal uint64
		if hasSnapshot {
			rxTotal, txTotal = snap.RxTotal, snap.TxTotal
		}
		totalsSink(taskID, rxTotal, txTotal)
	}
	// The last ledger's cap counters outlive the panel: a container whose flows hit a cap left the
	// host short of connections without any row saying so, so the stop names them.
	if snap.OverflowFlows|snap.OverflowFrag|snap.OverflowSess|snap.OpenTCP|snap.Malformed|snap.OverflowInbound != 0 {
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof(
			"relay stopped after refusing: %d flow-table overflows, %d fragment overflows, %d session overflows, %d TCP opens over the pending bound, %d malformed frames, %d inbound connections over the cap, %d frames carried",
			snap.OverflowFlows, snap.OverflowFrag, snap.OverflowSess, snap.OpenTCP, snap.Malformed, snap.OverflowInbound, snap.Frames)
	}
	dir := relayDir()
	for _, ext := range []string{".sock", ".json", ".relay.err"} {
		_ = os.Remove(filepath.Join(dir, containerName+ext))
	}
}

// persistNetworkSnapshot writes a ledger without holding sm.mu.
func (sm *SandboxManager) persistNetworkSnapshot(taskID string, runID int64, ev netrelay.Event) {
	if runID == 0 {
		return
	}
	stats := networkStatsFromEvent(runID, ev)
	if networkSnapshotEmpty(stats) {
		return
	}
	sm.mu.Lock()
	sink := sm.netSnapshotSink
	sm.mu.Unlock()
	if sink != nil {
		sink(taskID, stats)
	}
}

// relayPostmortem quotes the child's stderr for a create-time refusal, when there is one to quote.
func relayPostmortem(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return ""
	}
	return " (" + strings.TrimSpace(string(raw)) + ")"
}

// terminateRelay ends an unready relay: SIGTERM first so it can unlink its socket, SIGKILL if it
// ignores the request.
func terminateRelay(cmd *exec.Cmd, waited chan error) {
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

// relayWaitDelay bounds the relay's Wait after its end: the child holds a stdout pipe, so a wedged
// write must not hold the manager's goroutine forever.
const relayWaitDelay = 5 * time.Second

// SetNetworkTotalsSink registers the cumulative fallback writer for stopped runs.
func (sm *SandboxManager) SetNetworkTotalsSink(sink func(taskID string, rxTotal, txTotal uint64)) {
	sm.mu.Lock()
	sm.netTotalsSink = sink
	sm.mu.Unlock()
}

// relayExe answers the binary carrying the --netrelay mode: the boot decision when one was made
// (a server compiled into a test binary has no main flags), this executable otherwise — the relay
// is a mode of the server.
func (sm *SandboxManager) relayExe() string {
	if p := sm.rt.Boot().RelayExePath; p != "" {
		return p
	}
	return sm.exePath
}

// defaultRelayStart launches this binary's own netrelay mode. The child receives no environment
// beyond the debug switch: its whole instruction set is its arguments, one --netrelay-forward per
// published port.
func defaultRelayStart(exe, socketPath, policyPath, runscPath string, forwards []netrelay.ForwardSpec) (*exec.Cmd, error) {
	if exe == "" {
		return nil, fmt.Errorf("the server does not know which binary it runs as")
	}
	if runscPath == "" {
		return nil, fmt.Errorf("the relay cannot verify a runtime the server has not pinned")
	}
	args := []string{
		"--netrelay",
		"--netrelay-socket", socketPath,
		"--netrelay-policy", policyPath,
		"--netrelay-runsc", runscPath,
	}
	for _, f := range forwards {
		args = append(args, "--netrelay-forward", f.String())
	}
	cmd := exec.Command(exe, args...)
	return subproc.Bind(cmd, subproc.Inherit(func(name string) bool { return name == "MIKE_NETRELAY_DEBUG" }, subproc.KeepEmpty), relayWaitDelay), nil
}

// --- the stored allow-list's compiled form (written for the child, judged by pkg/netguard) ---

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
