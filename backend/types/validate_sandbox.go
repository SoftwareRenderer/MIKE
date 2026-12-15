package types

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"

	"mike/pkg/sandboxruntime"
)

// NormalizeSandboxHostIP canonicalizes the host address a port is published on. "" means
// every interface, and so do 0.0.0.0 and ::. Anything that is not an IP address is an error.
func NormalizeSandboxHostIP(ip string) (string, error) {
	trimmed := strings.TrimSpace(ip)
	if trimmed == "" {
		return "", nil
	}
	parsed := net.ParseIP(trimmed)
	if parsed == nil {
		return "", fmt.Errorf("host address %q is not an IP address", trimmed)
	}
	if v4 := parsed.To4(); v4 != nil {
		if v4.Equal(net.IPv4zero) {
			return "", nil
		}
		return v4.String(), nil
	}
	if parsed.Equal(net.IPv6zero) {
		return "", nil
	}
	return parsed.String(), nil
}

// ValidateSandboxForwardPorts checks what a project asks to publish: a container port in range,
// and a bind address that is an IP address. Nothing else is judged — the address reaches podman
// as written.
func ValidateSandboxForwardPorts(ports []PortForward) error {
	for _, pf := range ports {
		if pf.ContainerPort < 1 || pf.ContainerPort > 65535 {
			return fmt.Errorf("forward port: container port %d is out of range 1-65535", pf.ContainerPort)
		}
		if _, err := NormalizeSandboxHostIP(pf.HostIP); err != nil {
			return fmt.Errorf("forward port %d: %w", pf.ContainerPort, err)
		}
	}
	return nil
}

// NormalizeSandboxForwardPorts validates a forwarded-port list and returns it with each bind
// address canonicalized, so "0.0.0.0" is never stored where "" says the same thing.
func NormalizeSandboxForwardPorts(ports []PortForward) ([]PortForward, error) {
	if err := ValidateSandboxForwardPorts(ports); err != nil {
		return nil, err
	}
	out := make([]PortForward, len(ports))
	for i, pf := range ports {
		// ValidateSandboxForwardPorts accepted this address above, so no error is left to report here.
		ip, _ := NormalizeSandboxHostIP(pf.HostIP)
		out[i] = PortForward{ContainerPort: pf.ContainerPort, HostIP: ip}
	}
	return out, nil
}

// ValidateSandboxMount checks one project mount before it can reach podman.
//
// The host path is not restricted to an allowlist — "mount this host directory into the project's
// sandbox" is the feature, and a person picks it. What is checked are the two ways a mount becomes
// something else without saying so: a container path carrying ":" or ",", which rewrites the mount
// spec and turns "ro" into "rw", and a host path that is relative (podman resolves it against the
// server's working directory) or walks up.
func ValidateSandboxMount(m SandboxMount) error {
	if err := sandboxruntime.ValidateContainerPath(m.ContainerPath); err != nil {
		return err
	}
	if m.HostPath == "" {
		return errors.New("mount host path is empty")
	}
	if !filepath.IsAbs(m.HostPath) {
		return fmt.Errorf("mount host path %q is not absolute", m.HostPath)
	}
	if sandboxruntime.HasDotDotSegment(m.HostPath) {
		return fmt.Errorf("mount host path %q must not contain '..'", m.HostPath)
	}
	// The host root is refused for the same reason a container path may not be "/": the operator
	// picks which directories the sandbox sees, and "the whole filesystem, read-write" is not a
	// directory choice.
	if cleaned := filepath.Clean(m.HostPath); cleaned == string(filepath.Separator) {
		return fmt.Errorf("mount host path %q must not be the host filesystem root", m.HostPath)
	}
	if m.Mode != "" && m.Mode != "ro" && m.Mode != "rw" {
		return fmt.Errorf("mount mode %q is invalid: must be \"ro\" or \"rw\"", m.Mode)
	}
	return nil
}

// ValidateSandboxAdditions checks the two project settings that widen its container: the mounts
// above, and the capabilities re-added after `--cap-drop ALL`. The capability rules are
// sandboxruntime's, the same ones an extension manifest is measured against.
func ValidateSandboxAdditions(mounts []SandboxMount, capabilities []string) error {
	for i, m := range mounts {
		if err := ValidateSandboxMount(m); err != nil {
			return fmt.Errorf("mount %d: %w", i, err)
		}
	}
	if err := sandboxruntime.ValidateCapabilities(capabilities); err != nil {
		return fmt.Errorf("capabilities: %w", err)
	}
	return nil
}
