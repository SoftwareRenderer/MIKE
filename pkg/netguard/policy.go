// Package netguard enforces a project's network allow-list on the host side of one container's
// network process (its pasta). gVisor hands every guest TCP connection to pasta as a real host
// socket, so a supervisor attached to pasta decides, before the SYN leaves, which destinations the
// container may reach. The rules are judged here; the policy file is written once at container
// creation, and a rule whose hostname no longer resolves is refused there, not here.
// docs/sandbox-runtime.md.
package netguard

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
)

// Policy is the compiled form of one project's allow-list for one run. The server resolves hostnames
// and wildcards to addresses when it writes the file, so this side matches addresses only.
type Policy struct {
	rules   []policyRule
	observe bool
}

type policyRule struct {
	prefix netip.Prefix
	ports  [][2]uint16 // empty means every port; each pair is an inclusive range
}

// policyFile is the wire form the sandbox manager writes. Targets are addresses or CIDRs already
// canonicalized by types.NormalizeSandboxNetworkAllowlist; a name target would be a bug, not input.
type policyFile struct {
	Allow []struct {
		Target string   `json:"target"`
		Ports  [][2]int `json:"ports,omitzero"`
	} `json:"allow"`
	// Observe marks the label-only supervision: the guard watches DNS answers and denies nothing.
	// It is the whole file while the project's enforce switch is off, and it is refused beside
	// rules — an allow-list that also claims to enforce nothing is a bug writing the file, not input.
	Observe bool `json:"observe,omitzero"`
}

// LoadPolicy compiles the file the manager wrote. A target that is not an address is a refusal:
// resolution belongs to the create path, and silence here would open a hole.
func LoadPolicy(path string) (*Policy, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("netguard policy: %w", err)
	}
	var file policyFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("netguard policy: %w", err)
	}
	if file.Observe && len(file.Allow) > 0 {
		return nil, fmt.Errorf("netguard policy: an observing policy carries no rules")
	}
	p := &Policy{observe: file.Observe}
	for _, entry := range file.Allow {
		prefix, err := parseTarget(entry.Target)
		if err != nil {
			return nil, fmt.Errorf("netguard policy: %w", err)
		}
		rule := policyRule{prefix: prefix}
		for _, pair := range entry.Ports {
			if pair[0] < 1 || pair[1] > 65535 || pair[0] > pair[1] {
				return nil, fmt.Errorf("netguard policy: port range %v of %q is not 1-65535 ordered", pair, entry.Target)
			}
			rule.ports = append(rule.ports, [2]uint16{uint16(pair[0]), uint16(pair[1])})
		}
		p.rules = append(p.rules, rule)
	}
	return p, nil
}

// parseTarget accepts a bare address or a CIDR, canonicalized or not.
func parseTarget(target string) (netip.Prefix, error) {
	if prefix, err := netip.ParsePrefix(target); err == nil {
		return prefix.Masked(), nil
	}
	addr, err := netip.ParseAddr(target)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("target %q is not an address or a network", target)
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// Allowed answers whether a host-side connect to dst:port may proceed. The two infrastructure
// allowances are pasta's own plumbing, not guest traffic: loopback is how pasta reaches host
// services, and port 53 is how it answers the guest's resolver — what the container may dial is
// judged by the rules alone.
func (p *Policy) Allowed(dst netip.Addr, port uint16) bool {
	if p.observe {
		return true
	}
	if dst.Is4In6() {
		dst = dst.Unmap()
	}
	if dst.IsLoopback() || port == 53 {
		return true
	}
	for _, rule := range p.rules {
		if !rule.prefix.Contains(dst) {
			continue
		}
		if portsAllow(rule.ports, port) {
			return true
		}
	}
	return false
}

func portsAllow(ports [][2]uint16, port uint16) bool {
	if len(ports) == 0 {
		return true
	}
	for _, pair := range ports {
		if port >= pair[0] && port <= pair[1] {
			return true
		}
	}
	return false
}
