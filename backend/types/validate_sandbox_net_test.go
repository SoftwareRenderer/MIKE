package types

import (
	"fmt"
	"strings"
	"testing"
)

func TestNormalizeSandboxNetworkRuleAccepts(t *testing.T) {
	cases := map[SandboxNetworkRule]SandboxNetworkRule{
		"  Example.COM ":             "example.com",
		"*.Example.com":              "*.example.com",
		"api.example.com:443":        "api.example.com:443",
		"example.com:8000-8099":      "example.com:8000-8099",
		"10.0.0.1":                   "10.0.0.1",
		"10.0.0.1:8080":              "10.0.0.1:8080",
		"192.168.0.0/16":             "192.168.0.0/16",
		"192.168.5.9/16":             "192.168.0.0/16", // stored masked
		"172.16.5.9/20":              "172.16.0.0/20",
		"2001:db8::1":                "2001:db8::1",
		"[2001:db8::1]:443":          "[2001:db8::1]:443",
		"2001:db8::/32":              "2001:db8::/32",
		"::ffff:8.8.8.8":             "8.8.8.8", // IPv4 written as v6 is stored as what it is
		"*.cdn.example.com:443-8443": "*.cdn.example.com:443-8443",
	}
	for in, want := range cases {
		got, err := NormalizeSandboxNetworkRule(in)
		if err != nil {
			t.Errorf("rule %q: unexpected error %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("rule %q normalized to %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeSandboxNetworkRuleRefuses(t *testing.T) {
	// Each refusal is named by a substring of its message, so a regression that changes the reason
	// fails even if the entry stays refused.
	cases := map[SandboxNetworkRule]string{
		"":                    "empty",
		"   ":                 "empty",
		"*":                   "every address",
		"127.0.0.1":           "host or its network plumbing",
		"127.0.0.1:443":       "host or its network plumbing",
		"::1":                 "host or its network plumbing",
		"[::1]:80":            "host or its network plumbing",
		"::ffff:127.0.0.1":    "host or its network plumbing",
		"127.0.0.0/8":         "host or its network plumbing",
		"0.0.0.0":             "host or its network plumbing",
		"0.0.0.0/0":           "host or its network plumbing",
		"169.254.1.2":         "host or its network plumbing",
		"10.0.2.2":            "host or its network plumbing",
		"10.0.2.3":            "host or its network plumbing",
		"10.0.0.0/8":          "host or its network plumbing", // swallows the pasta gateway
		"10.1.2.3/8":          "host or its network plumbing", // the same network with host bits set
		"224.0.0.5":           "host or its network plumbing",
		"ff02::1":             "host or its network plumbing",
		"fe80::/10":           "host or its network plumbing",
		"example.com:0":       "1-65535",
		"example.com:70000":   "1-65535",
		"example.com:900-800": "ends below",
		"exa mple.com":        "not legal",
		"-bad.example.com":    "ending with \"-\"",
		"a..b":                "empty or over-long label",
		"foo.*.com":           "leftmost",
		"example.com/24":      "not a network",
		"[2001:db8::]/32":     "network cannot carry a port",
		"[10.0.0.1":           "unmatched",
		"[10.0.0.1]x":         "text after",
	}
	for in, want := range cases {
		_, err := NormalizeSandboxNetworkRule(in)
		if err == nil {
			t.Errorf("rule %q was accepted, want refusal naming %q", in, want)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("rule %q refused with %q, want it to name %q", in, err.Error(), want)
		}
	}
}

func TestNormalizeSandboxNetworkAllowlistDedupesAndKeepsOrder(t *testing.T) {
	in := []SandboxNetworkRule{"Example.COM", "example.com", "", " 10.0.0.1 ", "api.example.com:443", "10.0.0.1"}
	got, err := NormalizeSandboxNetworkAllowlist(in)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []SandboxNetworkRule{"example.com", "10.0.0.1", "api.example.com:443"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestNormalizeSandboxNetworkAllowlistRefusesTooMany(t *testing.T) {
	rules := make([]SandboxNetworkRule, maxSandboxNetworkRules+1)
	for i := range rules {
		rules[i] = SandboxNetworkRule(fmt.Sprintf("host%d.example.com", i))
	}
	if _, err := NormalizeSandboxNetworkAllowlist(rules); err == nil {
		t.Fatal("an over-long list was accepted")
	}
}
