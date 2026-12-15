package sandbox

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"mike/backend/types"
	"mike/pkg/logging"
)

// forwardPortSpec renders the podman `-p` value publishing hostPort on hostIP as a container port.
// An empty hostIP binds every interface, which podman spells as no address.
//
// The bind address also sets where pasta sends the connection, and a gVisor container owns only the
// namespace's public address: a loopback bind maps a port nothing answers.
func forwardPortSpec(hostIP string, hostPort, containerPort int) string {
	if hostIP == "" {
		return fmt.Sprintf("%d:%d", hostPort, containerPort)
	}
	// podman needs an IPv6 address bracketed.
	return net.JoinHostPort(hostIP, strconv.Itoa(hostPort)) + ":" + strconv.Itoa(containerPort)
}

// parsePortBinding reads one `podman port` line. IPv6 addresses are printed unbracketed
// ("fd00::5:18121"), so the host port is whatever follows the last colon.
func parsePortBinding(line string) (types.AssignedPort, bool) {
	left, right, ok := strings.Cut(line, " -> ")
	if !ok {
		return types.AssignedPort{}, false
	}
	containerPort, err := strconv.Atoi(strings.Split(left, "/")[0])
	if err != nil {
		return types.AssignedPort{}, false
	}
	hostText, hostPortText, hasPort := strings.CutLast(right, ":")
	if !hasPort {
		return types.AssignedPort{}, false
	}
	hostPort, err := strconv.Atoi(hostPortText)
	if err != nil {
		return types.AssignedPort{}, false
	}
	// A wildcard address, and "*" where podman prints it, mean every interface: "".
	host, err := types.NormalizeSandboxHostIP(hostText)
	if err != nil {
		host = ""
	}
	return types.AssignedPort{HostPort: hostPort, ContainerPort: containerPort, HostIP: host}, true
}

// GetContainerPorts asks podman for the live port mappings of a container. An untracked container or
// one with no mapping answers with an empty slice.
func (sm *SandboxManager) GetContainerPorts(taskID string) ([]types.AssignedPort, error) {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	sm.mu.Unlock()
	if !ok {
		return nil, nil
	}
	out, err := sm.podmanExec("port", containerName)
	if err != nil {
		return nil, fmt.Errorf("podman port: %w", err)
	}
	var ports []types.AssignedPort
	seen := make(map[types.AssignedPort]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		port, ok := parsePortBinding(line)
		if !ok {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("ignoring unreadable port line %q", line)
			continue
		}
		// One container port bound on both families reads as the same mapping twice.
		if seen[port] {
			continue
		}
		seen[port] = true
		ports = append(ports, port)
	}
	return ports, nil
}
