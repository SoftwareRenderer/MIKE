package sandboxruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
)

// Which of a container's flows are live on the host, and how much each has moved. runsc implements no
// sock_diag, and gVisor's hostinet passthrough makes every guest TCP connection a real host socket held
// by the container's own network processes (its pasta, or a runsc descendant), so the host's own
// sock_diag, filtered to those processes' socket inodes, is the container's flow table.
// docs/sandbox-runtime.md.

// NetFlow is one host TCP socket attributed to a container, named from the guest's side: RxBytes is what
// the guest received (the host relay read from the server), TxBytes what it sent.
type NetFlow struct {
	State      uint8  // the inet_diag state number, see TCPStateName
	LocalIP    string // the host relay's address, which mirrors the guest's view
	LocalPort  uint16
	RemoteIP   string
	RemotePort uint16
	RxBytes    uint64
	TxBytes    uint64
	Inode      uint32
}

// tcpStateNames is the kernel's TCP state numbering (inet_diag.h), starting at 1.
var tcpStateNames = map[uint8]string{
	1: "established", 2: "syn-sent", 3: "syn-recv", 4: "fin-wait-1", 5: "fin-wait-2",
	6: "time-wait", 7: "closed", 8: "close-wait", 9: "last-ack", 10: "listen", 11: "closing",
}

// TCPStateName renders an inet_diag state number for the operator.
func TCPStateName(state uint8) string {
	if name, ok := tcpStateNames[state]; ok {
		return name
	}
	return fmt.Sprintf("state-%d", state)
}

// ContainerNetUsage is one container's flow snapshot. Totals cover only the flows present; the run's
// lifetime totals are accumulated by the sampler, which also sees flows after they close.
type ContainerNetUsage struct {
	Running bool
	Flows   []NetFlow
	RxTotal uint64
	TxTotal uint64
}

// NetUsage is what the sandbox manager calls. It mirrors MemoryUsage so the manager keeps a fakeable
// seam for tests.
type NetUsage interface {
	Usage(containerName string) ContainerNetUsage
}

type noNet struct{}

func (noNet) Usage(string) ContainerNetUsage { return ContainerNetUsage{} }

// NetOrDefault yields the tracker or a no-op when none was installed.
func NetOrDefault(t NetUsage) NetUsage {
	if t == nil {
		return noNet{}
	}
	return t
}

// netContainerID is the podman answer a family scan needs: the sandbox pid and the netns path that
// identifies the container's pasta.
type netContainerID struct {
	Pid        int
	SandboxKey string
}

// NetTracker resolves a container name to its host flows. It keeps no cache: the owning pid set changes
// with every exec and connection, and a full pass costs one inspect plus one /proc walk.
type NetTracker struct {
	resolve   func(name string) (netContainerID, error)
	readFlows func() ([]NetFlow, error)
	procRoot  string
}

// NewNetTracker builds the tracker over the runtime's podman and the host's sock_diag.
func NewNetTracker(r *Runtime) *NetTracker {
	return &NetTracker{
		resolve:   r.containerNetID,
		readFlows: hostTCPFlows,
		procRoot:  "/proc",
	}
}

// Usage returns the container's current flows. Any resolution failure reads as "no usage": an
// unresolvable container has no visible network, which is also the truthful answer while it starts.
func (t *NetTracker) Usage(containerName string) ContainerNetUsage {
	id, err := t.resolve(containerName)
	if err != nil || id.Pid <= 0 {
		return ContainerNetUsage{}
	}
	inodes := t.socketInodes(id)
	if len(inodes) == 0 {
		// The container exists but holds no host sockets; still "running".
		return ContainerNetUsage{Running: true}
	}
	flows, err := t.readFlows()
	if err != nil {
		return ContainerNetUsage{Running: true}
	}
	usage := ContainerNetUsage{Running: true}
	for _, f := range flows {
		if !inodes[f.Inode] {
			continue
		}
		usage.Flows = append(usage.Flows, f)
		usage.RxTotal += f.RxBytes
		usage.TxTotal += f.TxBytes
	}
	return usage
}

// ContainerPastaPIDs answers every process relaying this container's network, newest first. podman
// keeps a configuration-era pasta beside the serving one, both naming the netns, and the one it
// kills seconds later is not predictable from age or socket count: a single-answer rule therefore
// hands the supervisor a retired pasta whose zombie poisons every later resolution. The caller that
// needs a live target keeps the candidates answering twice across a gap.
func (t *NetTracker) ContainerPastaPIDs(containerName string) []int {
	id, err := t.resolve(containerName)
	if err != nil || id.SandboxKey == "" {
		return nil
	}
	entries, err := os.ReadDir(t.procRoot)
	if err != nil {
		return nil
	}
	type candidate struct {
		pid     int
		started uint64
		sockets int
	}
	var found []candidate
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if !t.isContainerPasta(pid, id.SandboxKey) {
			continue
		}
		// A killed pasta stays in /proc as a zombie until its tracer or parent reaps it, cmdline
		// intact — and a supervisor attached to a zombie watches a dead relay forever.
		if t.isZombie(pid) {
			continue
		}
		found = append(found, candidate{pid: pid, started: t.startTime(pid), sockets: t.socketFDCount(pid)})
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].started != found[j].started {
			return found[i].started > found[j].started
		}
		return found[i].sockets > found[j].sockets
	})
	out := make([]int, 0, len(found))
	for _, c := range found {
		out = append(out, c.pid)
	}
	return out
}

// startTime answers when the process began, in clock ticks since boot — the field that orders the
// configuration-era pasta against the serving one. A read failure answers 0, which loses to any
// readable candidate.
func (t *NetTracker) startTime(pid int) uint64 {
	stat, err := os.ReadFile(filepath.Join(t.procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	close := strings.LastIndexByte(string(stat), ')')
	if close < 0 {
		return 0
	}
	fields := strings.Fields(string(stat)[close+1:])
	// Field 22 of stat is starttime; field 1 was comm, so it is index 20 of the tail.
	if len(fields) < 22 {
		return 0
	}
	v, err := strconv.ParseUint(fields[20], 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// isZombie reports whether the process is a reaped-but-unwaited zombie, by the state field that
// follows the parenthesised comm in /proc/<pid>/stat.
func (t *NetTracker) isZombie(pid int) bool {
	stat, err := os.ReadFile(filepath.Join(t.procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	close := strings.LastIndexByte(string(stat), ')')
	if close < 0 || close+2 >= len(stat) {
		return false
	}
	return stat[close+2] == 'Z'
}

// socketFDCount counts the socket descriptors one process holds. A read failure counts as zero:
// the caller still gets another candidate rather than nothing.
func (t *NetTracker) socketFDCount(pid int) int {
	fds, err := os.ReadDir(filepath.Join(t.procRoot, strconv.Itoa(pid), "fd"))
	if err != nil {
		return 0
	}
	n := 0
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join(t.procRoot, strconv.Itoa(pid), "fd", fd.Name())); err == nil && strings.HasPrefix(target, "socket:[") {
			n++
		}
	}
	return n
}

// containerNetID reads the sandbox pid and netns path podman reports for one container. It is a
// best-effort read on the sampler's hot path, so a wedged podman must not pin the tick.
func (r *Runtime) containerNetID(name string) (netContainerID, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := r.PodmanExecContext(ctx, "inspect", "-f", "{{.State.Pid}} {{.NetworkSettings.SandboxKey}}", name)
	if err != nil {
		return netContainerID{}, err
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) < 1 {
		return netContainerID{}, fmt.Errorf("podman inspect returned no pid for %s", name)
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return netContainerID{}, fmt.Errorf("podman inspect pid %q: %w", fields[0], err)
	}
	id := netContainerID{Pid: pid}
	if len(fields) > 1 {
		id.SandboxKey = fields[1]
	}
	return id, nil
}

// socketInodes collects every socket inode held by the container's process family: the sandbox pid, its
// descendants, and the pasta whose command line names the container's netns.
func (t *NetTracker) socketInodes(id netContainerID) map[uint32]bool {
	pids := t.family(id)
	inodes := make(map[uint32]bool)
	for pid := range pids {
		tasks, err := os.ReadDir(filepath.Join(t.procRoot, strconv.Itoa(pid), "task"))
		if err != nil {
			continue
		}
		for _, task := range tasks {
			fds, err := os.ReadDir(filepath.Join(t.procRoot, strconv.Itoa(pid), "task", task.Name(), "fd"))
			if err != nil {
				continue
			}
			for _, fd := range fds {
				link, err := os.Readlink(filepath.Join(t.procRoot, strconv.Itoa(pid), "task", task.Name(), "fd", fd.Name()))
				if err != nil || !strings.HasPrefix(link, "socket:[") || !strings.HasSuffix(link, "]") {
					continue
				}
				if ino, err := strconv.ParseUint(link[len("socket:["):len(link)-1], 10, 32); err == nil {
					inodes[uint32(ino)] = true
				}
			}
		}
	}
	return inodes
}

// family is the sandbox pid, its descendants (runsc's helper threads' exec'd children), and the pasta
// naming the container's netns. A pid appearing under two containers is impossible in practice: each
// container gets its own sandbox and its own pasta.
func (t *NetTracker) family(id netContainerID) map[int]bool {
	family := map[int]bool{id.Pid: true}
	ppids := make(map[int]int)
	entries, err := os.ReadDir(t.procRoot)
	if err != nil {
		return family
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(t.procRoot, e.Name(), "stat"))
		if err != nil {
			continue
		}
		// The comm field is parenthesised and may hold spaces; the ppid follows the last ')'.
		if close := strings.LastIndexByte(string(stat), ')'); close >= 0 {
			if f := strings.Fields(string(stat)[close+1:]); len(f) >= 2 {
				if ppid, err := strconv.Atoi(f[1]); err == nil {
					ppids[pid] = ppid
				}
			}
		}
	}
	for pid := range ppids {
		if isDescendant(pid, ppids, id.Pid) {
			family[pid] = true
		}
	}
	if id.SandboxKey != "" {
		for pid := range ppids {
			if t.isContainerPasta(pid, id.SandboxKey) {
				family[pid] = true
			}
		}
	}
	return family
}

// isDescendant walks a pid's ancestry to the root, bounded so a malformed proc cannot spin it.
func isDescendant(pid int, ppids map[int]int, root int) bool {
	p := pid
	for i := 0; i < 64; i++ {
		parent, ok := ppids[p]
		if !ok || parent == 0 {
			return false
		}
		if parent == root {
			return true
		}
		p = parent
	}
	return false
}

// isContainerPasta reports whether the pid is a pasta serving this netns.
func (t *NetTracker) isContainerPasta(pid int, sandboxKey string) bool {
	comm, err := os.ReadFile(filepath.Join(t.procRoot, strconv.Itoa(pid), "comm"))
	if err != nil {
		return false
	}
	name := strings.TrimSpace(string(comm))
	if name != "pasta" && !strings.HasPrefix(name, "pasta.") {
		return false
	}
	cmd, err := os.ReadFile(filepath.Join(t.procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return false
	}
	return strings.Contains(string(cmd), sandboxKey)
}

// hostTCPFlows reads every host TCP socket (v4 and v6) from sock_diag. Ports arrive in host order.
func hostTCPFlows() ([]NetFlow, error) {
	var flows []NetFlow
	for _, family := range []uint8{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		resp, err := netlink.SocketDiagTCPInfo(family)
		if err != nil {
			return nil, fmt.Errorf("sock_diag family %d: %w", family, err)
		}
		for _, r := range resp {
			m := r.InetDiagMsg
			if m == nil || r.TCPInfo == nil {
				continue
			}
			flows = append(flows, NetFlow{
				State:      m.State,
				LocalIP:    m.ID.Source.String(),
				LocalPort:  m.ID.SourcePort,
				RemoteIP:   m.ID.Destination.String(),
				RemotePort: m.ID.DestinationPort,
				RxBytes:    r.TCPInfo.Bytes_received,
				TxBytes:    r.TCPInfo.Bytes_acked,
				Inode:      m.INode,
			})
		}
	}
	return flows, nil
}
