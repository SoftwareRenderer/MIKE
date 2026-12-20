package sandbox

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/netrelay"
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

// forwardLaneArgs decides how each of the project's Forward ports is published, per lane. The
// isolated lane (`--network none`, no relay) publishes with podman's `-p`: an ephemeral host port
// is chosen by binding one on the address the project named, which also reports a missing
// interface here, against the port asked for; podman would report it later as a create failure.
// The networked lane hands the mapping to the relay child, which owns the listener and reports the
// port it actually took — podman's `-p` there would publish a port on a NIC the host cannot route
// to, because the relay is the container's only network path. A port that is skipped on one lane
// is skipped on both, with the reason logged.
func forwardLaneArgs(taskID string, opts SandboxOpts) (podmanPublish []string, assigned []types.AssignedPort, forwards []netrelay.ForwardSpec) {
	log := logging.For(logging.Sandbox).With(logging.TaskID, taskID)
	for _, pf := range opts.ForwardPorts {
		if pf.ContainerPort < 1 || pf.ContainerPort > 65535 {
			log.Warnf("skipping invalid container port: %d", pf.ContainerPort)
			continue
		}
		hostIP, err := types.NormalizeSandboxHostIP(pf.HostIP)
		if err != nil {
			log.Infof("skipping port %d: %v", pf.ContainerPort, err)
			continue
		}
		if !opts.NetworkIsolation {
			if ip := net.ParseIP(hostIP); ip != nil && ip.To4() == nil {
				// The link is IPv4; an IPv6 bind on this lane would be a door no client can cross.
				log.Infof("skipping port %d: the relay carries only IPv4, and %q is not it", pf.ContainerPort, hostIP)
				continue
			}
			forwards = append(forwards, netrelay.ForwardSpec{HostIP: hostIP, ContainerPort: pf.ContainerPort})
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(hostIP, "0"))
		if err != nil {
			log.Warnf("failed to assign host port on %q for container port %d: %v", hostIP, pf.ContainerPort, err)
			continue
		}
		hostPort := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		binding := forwardPortSpec(hostIP, hostPort, pf.ContainerPort)
		podmanPublish = append(podmanPublish, "-p", binding)
		assigned = append(assigned, types.AssignedPort{HostPort: hostPort, ContainerPort: pf.ContainerPort, HostIP: hostIP})
		log.Infof("publishing %s for container port %d", binding, pf.ContainerPort)
	}
	return podmanPublish, assigned, forwards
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

// ContainerPorts asks podman for the live port mappings of a container. An untracked container or
// one with no mapping answers with an empty slice.
func (sm *SandboxManager) ContainerPorts(taskID string) ([]types.AssignedPort, error) {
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
