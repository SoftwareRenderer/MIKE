package types

import (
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
