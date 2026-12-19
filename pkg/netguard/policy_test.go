package netguard

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func mustPolicy(t *testing.T, body string) *Policy {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy(path)
	if err != nil {
		t.Fatalf("LoadPolicy(%s): %v", body, err)
	}
	return p
}

func ip(s string) netip.Addr {
	a, err := netip.ParseAddr(s)
	if err != nil {
		panic(s)
	}
	return a
}

func TestPolicyAllowed(t *testing.T) {
	p := mustPolicy(t, `{"allow":[
		{"target":"10.0.0.0/8"},
		{"target":"93.184.216.34","ports":[[443,443],[8000,8099]]}
	]}`)
	cases := []struct {
		dst  string
		port uint16
		want bool
	}{
		{"10.1.2.3", 999, true},
		{"10.1.2.3", 443, true},
		{"11.0.0.1", 443, false},
		{"93.184.216.34", 443, true},
		{"93.184.216.34", 8050, true},
		{"93.184.216.34", 80, false},
		{"93.184.216.34", 8100, false},
		{"127.0.0.1", 6379, true}, // pasta's own plumbing: loopback is never guest traffic
		{"::1", 6379, true},
		{"8.8.8.8", 53, true}, // the resolver is infrastructure, like the guest's own DNS interception
		{"8.8.8.8", 443, false},
	}
	for _, c := range cases {
		if got := p.Allowed(ip(c.dst), c.port); got != c.want {
			t.Errorf("Allowed(%s:%d) = %v, want %v", c.dst, c.port, got, c.want)
		}
	}
	// A v4 destination written as v4-in-v6 is judged as what it is.
	if !p.Allowed(ip("::ffff:10.9.9.9"), 123) {
		t.Error("v4-in-v6 destination inside an allowed network was denied")
	}
}

func TestLoadPolicyRefusesBadInput(t *testing.T) {
	dir := t.TempDir()
	bad := map[string]string{
		"hostname target":  `{"allow":[{"target":"api.example.com"}]}`,
		"reversed port":    `{"allow":[{"target":"1.2.3.4","ports":[[999,80]]}]}`,
		"port zero":        `{"allow":[{"target":"1.2.3.4","ports":[[0,0]]}]}`,
		"port above range": `{"allow":[{"target":"1.2.3.4","ports":[[1,70000]]}]}`,
		"not json":         `nope`,
	}
	for name, body := range bad {
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadPolicy(path); err == nil {
			t.Errorf("%s: accepted, want refusal", name)
		}
	}
	if _, err := LoadPolicy(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
}

func TestParseEventsKeepsDenials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guard.log")
	body := `{"ts":1,"verdict":"deny","dest":"1.1.1.1:443"}
not json at all
{"ts":2,"verdict":"allow","dest":"8.8.8.8:53"}
{"ts":3,"verdict":"deny","dest":"2.2.2.2:80"}
{"ts":4,"verdict":"deny","dest":"3.3.3.3:80"}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ParseEvents(path, 0)
	if len(got) != 3 || got[0].Dest != "1.1.1.1:443" || got[2].Dest != "3.3.3.3:80" {
		t.Fatalf("ParseEvents = %+v", got)
	}
	tail := ParseEvents(path, 2)
	if len(tail) != 2 || tail[0].Dest != "2.2.2.2:80" {
		t.Fatalf("limited ParseEvents = %+v, want the two newest", tail)
	}
	if ParseEvents(path+".nope", 10) != nil {
		t.Error("unreadable log must answer nothing, not panic")
	}
}

func TestParseDNSAnswersKeepsOnlyResolutions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guard.log")
	body := `{"ts":1,"verdict":"deny","dest":"1.1.1.1:443"}
{"ts":2,"dest":"kernel.org","addrs":["2600:3c04:e001:324:0:1991:8:25","172.66.147.243"]}
{"ts":3,"dest":"noaddrs.example"}
{"ts":4,"dest":"site.example","addrs":["203.0.113.7"]}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ParseDNSAnswers(path, 0)
	if len(got) != 2 || got[0].Dest != "kernel.org" || got[1].Dest != "site.example" {
		t.Fatalf("ParseDNSAnswers = %+v", got)
	}
	if len(got[0].Addrs) != 2 {
		t.Errorf("kernel.org answered %v", got[0].Addrs)
	}
	// The denials stay out, and the dns lines stay out of the denials: one reader each.
	if denials := ParseEvents(path, 0); len(denials) != 1 || denials[0].Dest != "1.1.1.1:443" {
		t.Errorf("ParseEvents mixed kinds: %+v", denials)
	}
}

func TestLoadPolicyObserveMode(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		path := filepath.Join(dir, filepath.Base(body[:8]+".json"))
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	p, err := LoadPolicy(write(`{"observe":true}`))
	if err != nil {
		t.Fatalf("observing policy refused: %v", err)
	}
	if !p.Allowed(netip.MustParseAddr("203.0.113.9"), 443) {
		t.Error("an observing policy must allow every connect — it labels, it does not decide")
	}
	if _, err := LoadPolicy(write(`{"observe":true,"allow":[{"target":"1.2.3.4"}]}`)); err == nil {
		t.Error("observe beside rules is a contradiction and must be refused")
	}
}
