package types

// The sandbox network allow-list: what a task's container may reach when its project restricts it.
// A rule is a hostname ("example.com"), a leftmost-label wildcard ("*.example.com"), an IP address,
// or a CIDR network, each with an optional ":port" or ":first-last" on single addresses. Private
// ranges are allowed — the list is the operator's choice, not a public-internet filter. Addresses
// that name the host itself, or pasta's own plumbing, are refused: the list may widen where the
// container goes, never turn it against the machine that runs it. docs/sandbox-runtime.md.

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// SandboxNetworkRule is one allow-list entry as the operator wrote it, canonicalized by
// NormalizeSandboxNetworkAllowlist before it is stored.
type SandboxNetworkRule string

// maxSandboxNetworkRules bounds one project's list: an allow-list is a configuration a person reads,
// not a routing table.
const maxSandboxNetworkRules = 256

// sandboxRuleInfraAddresses are the addresses the container's own network process (pasta) serves on
// the host — the guest's gateway and resolver. Naming them would send a task's flow into the relay
// instead of out of it.
var sandboxRuleInfraAddresses = []netip.Addr{
	netip.MustParseAddr("10.0.2.2"),
	netip.MustParseAddr("10.0.2.3"),
}

// sandboxRuleRefused reports whether an address may not be named by a rule: the host itself and its
// every-host and group forms, and pasta's own addresses. A prefix is judged by containment so a
// network cannot swallow an address a single host could not name.
func sandboxRuleRefused(prefix netip.Prefix) bool {
	if slices.ContainsFunc(sandboxRuleInfraAddresses, prefix.Contains) {
		return true
	}
	ip := prefix.Addr()
	return ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}

// normalizeSandboxRulePort accepts "", "443", or "8000-8099".
func normalizeSandboxRulePort(port string) error {
	if port == "" {
		return nil
	}
	lo, hi, found := strings.Cut(port, "-")
	if !found {
		hi = lo
	}
	start, err := strconv.Atoi(lo)
	if err != nil || start < 1 || start > 65535 {
		return fmt.Errorf("port %q is not 1-65535", port)
	}
	end, err := strconv.Atoi(hi)
	if err != nil || end < 1 || end > 65535 {
		return fmt.Errorf("port %q is not 1-65535", port)
	}
	if start > end {
		return fmt.Errorf("port range %q ends below its start", port)
	}
	return nil
}

// validateSandboxRuleHostShape rejects the hostnames a resolver could never answer, and the lone
// "*" that would silently allow the whole internet — the enforce switch is what turns the list off.
func validateSandboxRuleHostShape(host string) error {
	if host == "*" {
		return errors.New("rule \"*\" would allow every address; leaving the list empty is that choice")
	}
	labels := strings.Split(host, ".")
	for i, label := range labels {
		if label == "*" && i == 0 {
			continue
		}
		if label == "*" {
			return fmt.Errorf("rule %q: only the leftmost label may be \"*\"", host)
		}
		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("rule %q has an empty or over-long label", host)
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return fmt.Errorf("rule %q has a label beginning or ending with \"-\"", host)
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return fmt.Errorf("rule %q carries %q, which is not legal in a hostname", host, string(r))
			}
		}
	}
	return nil
}

// NormalizeSandboxNetworkRule canonicalizes one entry, or explains it. Hostnames fold to lowercase;
// addresses print canonical; networks are stored masked.
func NormalizeSandboxNetworkRule(entry SandboxNetworkRule) (SandboxNetworkRule, error) {
	e := strings.TrimSpace(string(entry))
	if e == "" {
		return "", errors.New("network allow-list entry is empty")
	}
	if strings.Contains(e, "/") {
		if strings.HasPrefix(e, "[") {
			return "", fmt.Errorf("rule %q: a network cannot carry a port", e)
		}
		prefix, err := netip.ParsePrefix(e)
		if err != nil {
			return "", fmt.Errorf("rule %q is not a network: %w", e, err)
		}
		if sandboxRuleRefused(prefix) {
			return "", fmt.Errorf("rule %q names the host or its network plumbing", e)
		}
		return SandboxNetworkRule(prefix.Masked().String()), nil
	}

	host, port := e, ""
	if strings.HasPrefix(e, "[") { // bracketed IPv6 with an optional port
		end := strings.Index(e, "]")
		if end < 0 {
			return "", fmt.Errorf("rule %q has an unmatched \"[\"", e)
		}
		host = e[1:end]
		rest := e[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", fmt.Errorf("rule %q has text after the closing \"]\"", e)
			}
			port = rest[1:]
		}
	} else if strings.Count(e, ":") == 1 { // host:port — a bare IPv6 carries two colons at least
		host, port, _ = strings.Cut(e, ":")
	}
	if err := normalizeSandboxRulePort(port); err != nil {
		return "", fmt.Errorf("rule %q: %w", e, err)
	}

	suffix := ""
	if port != "" {
		suffix = ":" + port
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Is4In6() { // an IPv4 written as v6 is stored as what it is
			if sandboxRuleRefused(netip.PrefixFrom(addr.Unmap(), 32)) {
				return "", fmt.Errorf("rule %q names the host or its network plumbing", e)
			}
			addr = addr.Unmap()
		} else if sandboxRuleRefused(netip.PrefixFrom(addr, addr.BitLen())) {
			return "", fmt.Errorf("rule %q names the host or its network plumbing", e)
		}
		if port != "" && addr.Is6() {
			return SandboxNetworkRule("[" + addr.String() + "]:" + port), nil // unambiguous against a v6 address
		}
		return SandboxNetworkRule(addr.String() + suffix), nil
	}
	host = strings.ToLower(host)
	if err := validateSandboxRuleHostShape(host); err != nil {
		return "", fmt.Errorf("rule %q: %w", e, err)
	}
	if host == "" {
		return "", fmt.Errorf("rule %q names no host", e)
	}
	return SandboxNetworkRule(host + suffix), nil
}

// NormalizeSandboxNetworkAllowlist canonicalizes a whole list, dropping duplicates and empty
// entries, or explains the first entry that cannot be used. An empty list is legal — what it means
// is the enforce switch's decision — and stays empty rather than nil-plus-an-error.
func NormalizeSandboxNetworkAllowlist(rules []SandboxNetworkRule) ([]SandboxNetworkRule, error) {
	if len(rules) > maxSandboxNetworkRules {
		return nil, fmt.Errorf("network allow-list has %d entries, the limit is %d", len(rules), maxSandboxNetworkRules)
	}
	out := make([]SandboxNetworkRule, 0, len(rules))
	seen := make(map[SandboxNetworkRule]bool, len(rules))
	for _, r := range rules {
		if strings.TrimSpace(string(r)) == "" {
			continue // a blank line in the editor row is nothing typed, not a refusal
		}
		n, err := NormalizeSandboxNetworkRule(r)
		if err != nil {
			return nil, err
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out, nil
}
