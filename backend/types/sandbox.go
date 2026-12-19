package types

import (
	"net"
	"strconv"

	"mike/pkg/sandboxruntime"
)

// AgentSandbox describes mounts and env vars for an agent sandbox container.
type AgentSandbox struct {
	Mounts []SandboxMount `json:"mount"` // bind mounts into the container
	Envs   []SandboxEnv   `json:"env"`   // env vars for the agent process
}

// PortForward specifies a container port to forward. Host port is auto-assigned at runtime.
type PortForward struct {
	ContainerPort int `json:"container_port"`
	// HostIP is the host address to bind. Empty means every interface.
	HostIP string `json:"host_ip,omitempty"`
}

// AssignedPort is a runtime host→container port mapping assigned during sandbox creation.
type AssignedPort struct {
	HostPort      int `json:"host_port"`
	ContainerPort int `json:"container_port"`
	// HostIP is the bound address. Empty means every interface.
	HostIP string `json:"host_ip,omitempty"`
}

// SandboxMemoryStats reports a task's live sandbox memory; LimitMB 0 means no enforced limit.
type SandboxMemoryStats struct {
	Running   bool   `json:"running"`
	CurrentMB int64  `json:"memory_current_mb"`
	LimitMB   int64  `json:"memory_limit_mb"`
	PeakMB    int64  `json:"memory_peak_mb"`
	OOMKills  uint64 `json:"oom_kills"`
}

// NewSandboxMemoryStats is one container's measured usage in the form a client reads. A container
// whose cgroup could not be read is reported as not running.
func NewSandboxMemoryStats(usage sandboxruntime.MemoryUsageMB) *SandboxMemoryStats {
	return &SandboxMemoryStats{
		Running:   usage.Known,
		CurrentMB: usage.Current,
		LimitMB:   usage.Limit,
		PeakMB:    usage.Peak,
		OOMKills:  usage.OOMKills,
	}
}

// SandboxNetworkFlow is one TCP connection of a task's sandbox container, named from the guest's side.
type SandboxNetworkFlow struct {
	State  string `json:"state"`  // "established", "listen", ...
	Local  string `json:"local"`  // host:port of the relay socket
	Remote string `json:"remote"` // host:port of the peer
	// Host is the name the container's own resolver answered this address with — display only,
	// empty when no DNS exchange was seen (a literal address, or encrypted DNS). Matching and
	// verdicts live on the address, never here.
	Host    string `json:"host,omitempty"`
	RxBytes uint64 `json:"rx_bytes"`
	TxBytes uint64 `json:"tx_bytes"`
}

// SandboxNetworkBlocked is one destination the container's supervisor refused, folded to its newest
// attempt.
type SandboxNetworkBlocked struct {
	Dest  string `json:"dest"` // "1.2.3.4:80"
	Host  string `json:"host,omitempty"`
	Time  int64  `json:"ts"`
	Count int    `json:"count"`
}

// SandboxNetworkStats reports a task's live sandbox network. The manager's snapshot fills Running, RunID
// and Flows; the stats sampler fills Closed, RxTotal and TxTotal, which need the run's history and so
// cannot come from one read of the host's socket table. RunID changes with each container run and is how
// the sampler knows to zero that history.
type SandboxNetworkStats struct {
	Running bool                 `json:"running"`
	RunID   int64                `json:"run_id,omitzero"`
	Flows   []SandboxNetworkFlow `json:"flows,omitempty"`
	Closed  []SandboxNetworkFlow `json:"closed,omitempty"`
	// Blocked names what the project's allow-list refused this run. It is filled only for an
	// enforced container, and the sampler keeps it across ticks.
	Blocked []SandboxNetworkBlocked `json:"blocked,omitempty"`
	RxTotal uint64                  `json:"rx_total"`
	TxTotal uint64                  `json:"tx_total"`
}

// NewSandboxNetworkStats turns one host-side flow snapshot into the client form.
func NewSandboxNetworkStats(usage sandboxruntime.ContainerNetUsage) *SandboxNetworkStats {
	stats := &SandboxNetworkStats{Running: usage.Running, RxTotal: usage.RxTotal, TxTotal: usage.TxTotal}
	for _, f := range usage.Flows {
		stats.Flows = append(stats.Flows, SandboxNetworkFlow{
			State:   sandboxruntime.TCPStateName(f.State),
			Local:   net.JoinHostPort(f.LocalIP, strconv.Itoa(int(f.LocalPort))),
			Remote:  net.JoinHostPort(f.RemoteIP, strconv.Itoa(int(f.RemotePort))),
			RxBytes: f.RxBytes,
			TxBytes: f.TxBytes,
		})
	}
	return stats
}

// LSPSandboxMemory is the editor footer's view of the container holding a language server: the cgroup
// numbers while it lives, and how it ended once it has. The second half cannot come from the cgroup, which
// goes away with the container (docs/sandbox-runtime.md), and LimitMB is then the configured limit — the
// only one still knowable.
type LSPSandboxMemory struct {
	SandboxMemoryStats
	Ended         bool   `json:"ended,omitzero"`
	OOMKilled     bool   `json:"oom_killed,omitzero"`
	ExtensionName string `json:"extension_name,omitzero"` // the name Settings shows
}

// MemoryAlertAck is a dismissed alert and the numbers it showed. Counters only rise,
// so numbers replace a timestamp.
type MemoryAlertAck struct {
	PeakMB   int64 `json:"peak_mb"`
	OOMKills int64 `json:"oom_kills"`
	LimitMB  int64 `json:"limit_mb"`
}

// SandboxMount specifies a custom host path bind mount for sandbox containers.
type SandboxMount struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	Mode          string `json:"mode"` // "rw" or "ro"
}

// DefaultSandboxMemoryLimitMB is the cap Store.CreateProject gives a row that arrives without one;
// a stored 0 means no cap. frontend/src/lib/utils/memory-stats.ts mirrors this number.
const DefaultSandboxMemoryLimitMB = 1024
