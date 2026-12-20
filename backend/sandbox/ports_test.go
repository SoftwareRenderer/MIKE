package sandbox

// The published ports of a container: the `-p` value it is created with, and the live mappings read
// back from podman.

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
)

// The bind address reaches podman as given, since podman derives the forward target from it. The
// every-interface case is spelled with no address at all, and a loopback address maps a port a gVisor guest
// cannot answer — both are the person's choice, not the server's to rewrite. An explicit 0.0.0.0 is the same
// publish as no address, and anything prefixed changes the forward target, so the every-interface spellings
// are folded away before the spec is built.
func TestForwardPortSpec(t *testing.T) {
	tests := []struct {
		name          string
		hostIP        string
		hostPort      int
		containerPort int
		want          string
	}{
		{"no address", "", 41234, 3000, "41234:3000"},
		{"LAN address", "192.168.1.100", 41234, 80, "192.168.1.100:41234:80"},
		{"loopback passed through", "127.0.0.1", 41234, 80, "127.0.0.1:41234:80"},
		{"IPv6 is bracketed", "fd00::5", 41234, 80, "[fd00::5]:41234:80"},
		{"port range edges", "", 1, 65535, "1:65535"},
		{"a stored 0.0.0.0", "0.0.0.0", 41234, 80, "41234:80"},
		{"a stored ::", "::", 41234, 80, "41234:80"},
		{"padded whitespace", " 0.0.0.0 ", 41234, 80, "41234:80"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostIP, err := types.NormalizeSandboxHostIP(tt.hostIP)
			if err != nil {
				t.Fatalf("NormalizeSandboxHostIP(%q): %v", tt.hostIP, err)
			}
			if got := forwardPortSpec(hostIP, tt.hostPort, tt.containerPort); got != tt.want {
				t.Errorf("forwardPortSpec(%q, %d, %d) = %q, want %q", tt.hostIP, tt.hostPort, tt.containerPort, got, tt.want)
			}
		})
	}
}

// firstGlobalIPv4 returns an address of this machine to bind a forwarded port to, or skips
// the test when the machine has none. Loopback is not usable: it publishes a port that no
// connection can reach on a gVisor guest.
func firstGlobalIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("enumerate interfaces: %v", err)
	}
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil && !ipnet.IP.IsLoopback() {
			return ipnet.IP.String()
		}
	}
	t.Skip("no non-loopback IPv4 address on this machine")
	return ""
}

// The relay lane carries only traffic the container starts, so a networked task refuses published
// ports rather than publishing a door the relay never sees through. The mapping machinery stays for
// the one lane that has no relay: an isolated container's forwards are recorded and published
// exactly as before, on the interface the project named (a stored 0.0.0.0 means no address).
func TestCreate_PublishesOnConfiguredInterface(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)
	hostIP := firstGlobalIPv4(t)

	// The refusal, first: a networked container with forwards is a create error naming the relay.
	_, err := sm.Create("test-sandbox-relay-ports", taskWorktreeDir(t), &types.Project{Name: "test-proj"}, SandboxOpts{
		ForwardPorts: []types.PortForward{{ContainerPort: 8080}},
	})
	if err == nil || !strings.Contains(err.Error(), "relay") {
		t.Fatalf("networked publish err = %v, want the relay refusal", err)
	}

	// The isolated lane keeps the behaviour: same mapping, same interface rules.
	taskID := "test-sandbox-iface"
	dir := taskWorktreeDir(t)
	assigned, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{
		NetworkIsolation: true,
		ForwardPorts: []types.PortForward{
			{ContainerPort: 8080},
			{ContainerPort: 8081, HostIP: hostIP},
			{ContainerPort: 8082, HostIP: "0.0.0.0"},
		},
	})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() { _ = sm.Stop(taskID) })

	want := map[int]string{8080: "", 8081: hostIP, 8082: ""}
	got := map[int]string{}
	for _, p := range assigned {
		got[p.ContainerPort] = p.HostIP
		if p.HostPort < 1 || p.HostPort > 65535 {
			t.Errorf("container port %d got host port %d", p.ContainerPort, p.HostPort)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("assigned ports = %v, want %v", got, want)
	}
	// No ContainerPorts read-back here: an isolated container has no netns for podman to have
	// published into, so the live mapping list is legitimately empty — the mapping decision is the
	// one this test owns. Reading live mappings back is the relay lane's phase-2 claim.
}

// Lines as printed by `podman port` on this host, including the unbracketed IPv6 form, which is what a
// last-colon split has to survive.
func TestParsePortBinding(t *testing.T) {
	tests := []struct {
		name  string
		line  string
		want  types.AssignedPort
		valid bool
	}{
		{"wildcard IPv4", "8080/tcp -> 0.0.0.0:18120", types.AssignedPort{HostPort: 18120, ContainerPort: 8080}, true},
		{"star", "3000/tcp -> *:41305", types.AssignedPort{HostPort: 41305, ContainerPort: 3000}, true},
		{"loopback bind", "3000/tcp -> 127.0.0.1:42585", types.AssignedPort{HostPort: 42585, ContainerPort: 3000, HostIP: "127.0.0.1"}, true},
		{"LAN bind", "8080/tcp -> 192.168.1.100:41234", types.AssignedPort{HostPort: 41234, ContainerPort: 8080, HostIP: "192.168.1.100"}, true},
		{"IPv6 bind, unbracketed", "8080/tcp -> fdd4:9b13:e8c4:62bc:6f03:7d15:4b28:c062:18121", types.AssignedPort{HostPort: 18121, ContainerPort: 8080, HostIP: "fdd4:9b13:e8c4:62bc:6f03:7d15:4b28:c062"}, true},
		{"bracketed IPv6 wildcard", "8080/tcp -> [::]:18121", types.AssignedPort{HostPort: 18121, ContainerPort: 8080}, true},
		{"no arrow", "8080/tcp", types.AssignedPort{}, false},
		{"no host port", "8080/tcp -> 192.168.1.100", types.AssignedPort{}, false},
		{"port is not a number", "8080/tcp -> 192.168.1.100:http", types.AssignedPort{}, false},
		{"container port is not a number", "http/tcp -> 0.0.0.0:8080", types.AssignedPort{}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parsePortBinding(tt.line)
			if ok != tt.valid {
				t.Fatalf("parsePortBinding(%q) ok = %v, want %v", tt.line, ok, tt.valid)
			}
			if ok && got != tt.want {
				t.Errorf("parsePortBinding(%q) = %+v, want %+v", tt.line, got, tt.want)
			}
		})
	}
}
