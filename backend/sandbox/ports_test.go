package sandbox

// The published ports of a container: the podman `-p` value of the isolated lane, the relay
// child's forwarded arguments and ready-answer on the networked lane, and the live mappings read
// back from podman.

import (
	"fmt"
	"net"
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

// Publishing is the lane's decision. The relay lane hands each mapping to the relay child, which
// owns the listener and answers with the port it took; podman's `-p` never appears there, because
// the relay is the only network path and a podman-published port would be a door onto nothing. The
// isolated lane — the one lane with no relay — keeps the `-p` behaviour: an ephemeral host port
// from a bind probe, published on the interface the project named (a stored 0.0.0.0 means no
// address).
func TestForwardLaneArgs(t *testing.T) {
	// The relay lane: forwards for the child, never a podman argument, and the same skips — an
	// out-of-range container port and an address that is not an IP are refused on both lanes.
	podmanPublish, assigned, forwards := forwardLaneArgs("t-lane", SandboxOpts{
		ForwardPorts: []types.PortForward{{ContainerPort: 8080}, {ContainerPort: 0}, {ContainerPort: 8081, HostIP: "not-an-ip"}},
	})
	if len(podmanPublish) != 0 {
		t.Errorf("relay lane podman args = %v, want none", podmanPublish)
	}
	if len(assigned) != 0 {
		t.Errorf("relay lane assigned = %v, want empty: the child's ready answers the ports", assigned)
	}
	if len(forwards) != 1 || forwards[0].ContainerPort != 8080 || forwards[0].HostPort != 0 {
		t.Errorf("relay lane forwards = %+v, want one ephemeral mapping for container port 8080", forwards)
	}
	// An IPv6 bind cannot be honoured on the IPv4 link: the relay lane skips it rather than
	// publishing a door no client can cross.
	_, _, v6 := forwardLaneArgs("t-lane", SandboxOpts{
		ForwardPorts: []types.PortForward{{ContainerPort: 8080, HostIP: "fd00::5"}},
	})
	if len(v6) != 0 {
		t.Errorf("relay lane forwards an IPv6 bind: %+v", v6)
	}

	// The isolated lane: the same accepted port publishes through podman, with a real host port.
	podmanPublish, assigned, forwards = forwardLaneArgs("t-lane", SandboxOpts{
		NetworkIsolation: true,
		ForwardPorts:     []types.PortForward{{ContainerPort: 8080}, {ContainerPort: 0}},
	})
	if len(forwards) != 0 {
		t.Errorf("isolated lane forwards = %+v, want none: there is no relay to carry them", forwards)
	}
	if len(podmanPublish) != 2 || podmanPublish[0] != "-p" {
		t.Fatalf("isolated lane podman args = %v, want one -p pair", podmanPublish)
	}
	if len(assigned) != 1 || assigned[0].ContainerPort != 8080 || assigned[0].HostPort < 1 {
		t.Errorf("isolated lane assigned = %+v, want one mapping with an assigned host port", assigned)
	}
}

// The relay lane publishes through its child: the create returns the ports the child reported in
// ready, and the container itself carries no podman mapping. The isolated lane's mapping decision
// is the one TestForwardLaneArgs owns; this is its live half: an isolated container's forwards are
// recorded and published exactly as before, on the interface the project named.
func TestCreate_PublishesOnConfiguredInterface(t *testing.T) {
	sm := newSandboxForTest(t)
	sandboxcheck.Require(t, BaseImage)
	hostIP := firstGlobalIPv4(t)

	// The relay lane first: a networked container with forwards comes back holding the ports the
	// child bound, not an error.
	relayID := "test-sandbox-relay-ports"
	assigned, err := sm.Create(relayID, taskWorktreeDir(t), &types.Project{Name: "test-proj"}, SandboxOpts{
		ForwardPorts: []types.PortForward{{ContainerPort: 8080}},
	})
	if err != nil {
		t.Fatalf("networked publish: %v", err)
	}
	t.Cleanup(func() { _ = sm.Stop(relayID) })
	if len(assigned) != 1 || assigned[0].ContainerPort != 8080 || assigned[0].HostPort < 1 || assigned[0].HostPort > 65535 {
		t.Errorf("relay-lane assigned ports = %+v, want one mapping for container port 8080 with a real host port", assigned)
	}

	// The isolated lane keeps the behaviour: same mapping, same interface rules.
	taskID := "test-sandbox-iface"
	dir := taskWorktreeDir(t)
	assigned, err = sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{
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
