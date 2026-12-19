package sandbox

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestSplitNetRule(t *testing.T) {
	cases := map[string][2]string{
		"example.com":        {"example.com", ""},
		"example.com:443":    {"example.com", "443"},
		"10.0.0.0/8":         {"10.0.0.0/8", ""},
		"10.0.0.1:8000-8099": {"10.0.0.1", "8000-8099"},
		"2001:db8::1":        {"2001:db8::1", ""},
		"[2001:db8::1]:443":  {"2001:db8::1", "443"},
	}
	for in, want := range cases {
		target, ports := splitNetRule(in)
		if target != want[0] || ports != want[1] {
			t.Errorf("splitNetRule(%q) = %q/%q, want %q/%q", in, target, ports, want[0], want[1])
		}
	}
}

func TestBuildNetGuardPolicy(t *testing.T) {
	orig := lookupHost
	defer func() { lookupHost = orig }()
	lookupHost = func(host string) ([]string, error) {
		if host == "api.example.com" {
			return []string{"93.184.216.34", "93.184.216.35"}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host}
	}

	raw, err := buildNetGuardPolicy([]types.SandboxNetworkRule{"api.example.com:443", "10.0.0.0/8", "10.0.0.5:8000-8099"}, true)
	if err != nil {
		t.Fatalf("buildNetGuardPolicy: %v", err)
	}
	var file struct {
		Allow []struct {
			Target string   `json:"target"`
			Ports  [][2]int `json:"ports"`
		} `json:"allow"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Allow) != 4 {
		t.Fatalf("policy = %s, want the resolved pair plus the two address rules", raw)
	}
	if file.Allow[0].Target != "93.184.216.34" || len(file.Allow[0].Ports) != 1 || file.Allow[0].Ports[0] != [2]int{443, 443} {
		t.Errorf("first entry = %+v", file.Allow[0])
	}
	if file.Allow[3].Target != "10.0.0.5" || file.Allow[3].Ports[0] != [2]int{8000, 8099} {
		t.Errorf("range entry = %+v", file.Allow[3])
	}

	if _, err := buildNetGuardPolicy([]types.SandboxNetworkRule{"gone.example.com"}, true); err == nil {
		t.Error("a name that resolves to nothing must refuse the container")
	}
	if _, err := buildNetGuardPolicy([]types.SandboxNetworkRule{"1.2.3.4:notaport"}, true); err == nil {
		t.Error("a broken port must refuse the container")
	}
}

func TestStartNetGuardRefusesWithoutTheNetworkProcess(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	sm := &SandboxManager{
		pastaList:  func(string) []int { return nil },
		guardStart: defaultGuardStart,
		exePath:    "mike",
		netWarm:    func(string) error { return nil },
		netCanary:  func(string, string) error { return nil },
	}
	if err := sm.startNetGuard("t1", "kanban-x", []types.SandboxNetworkRule{"10.0.0.0/8"}, true); err == nil {
		t.Fatal("a container whose pasta cannot be found must not be created")
	}
}

func TestStartNetGuardWritesPolicyAndStopClears(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	var started struct {
		exe, policy, log string
		pid              int
	}
	sm := &SandboxManager{
		pastaList: func(string) []int { return []int{4242} },
		guardStart: func(exe string, pid int, policyPath, logPath string) (*exec.Cmd, error) {
			started.exe, started.pid, started.policy, started.log = exe, pid, policyPath, logPath
			return exec.Command("sleep", "30"), nil
		},
		netWarm:   func(string) error { return nil },
		netCanary: func(string, string) error { return nil },
		exePath:   "/usr/bin/mike",
	}

	if err := sm.startNetGuard("t1", "kanban-guard", []types.SandboxNetworkRule{"10.0.0.0/8"}, true); err != nil {
		t.Fatalf("startNetGuard: %v", err)
	}
	if started.pid != 4242 || started.exe != "/usr/bin/mike" {
		t.Fatalf("guard started as %q pid %d", started.exe, started.pid)
	}
	policy, err := os.ReadFile(started.policy)
	if err != nil || !strings.Contains(string(policy), "10.0.0.0/8") {
		t.Fatalf("policy file %q: %v", policy, err)
	}
	sm.mu.Lock()
	proc := sm.netGuards["t1"]
	sm.mu.Unlock()
	if proc == nil || proc.logPath != started.log {
		t.Fatal("the guard is not tracked for the task")
	}

	// A refusal in the log reads back folded, and stopping sweeps the files.
	if err := os.WriteFile(proc.logPath, []byte(
		`{"ts":1,"verdict":"deny","dest":"1.1.1.1:443"}`+"\n"+
			`{"ts":2,"verdict":"deny","dest":"1.1.1.1:443"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := sm.BlockedAttempts("t1")
	if len(blocked) != 1 || blocked[0].Dest != "1.1.1.1:443" || blocked[0].Count != 2 {
		t.Fatalf("BlockedAttempts = %+v, want the destination folded to two", blocked)
	}

	sm.stopNetGuard("t1", "kanban-guard")
	sm.mu.Lock()
	gone := sm.netGuards["t1"]
	sm.mu.Unlock()
	if gone != nil {
		t.Fatal("the guard stayed tracked after its stop")
	}
	for _, ext := range []string{".json", ".log", ".err"} {
		if _, err := os.Stat(filepath.Join(dir, "mike-netguard", "kanban-guard"+ext)); err == nil {
			t.Errorf("%s survived the stop", ext)
		}
	}
}

// The canary is the proof the guard watches: its refusal must end the create, sweep the guard's
// files, and leave nothing tracked.
func TestStartNetGuardRefusesWhenTheCanaryIsNotSeen(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	var guardCmd *exec.Cmd
	sm := &SandboxManager{
		pastaList: func(string) []int { return []int{4242} },
		guardStart: func(exe string, pid int, policyPath, logPath string) (*exec.Cmd, error) {
			guardCmd = exec.Command("sleep", "30")
			return guardCmd, nil
		},
		netWarm: func(string) error { return nil },
		netCanary: func(string, string) error {
			return fmt.Errorf("the guard saw no verification dial")
		},
		exePath: "/usr/bin/mike",
	}
	if err := sm.startNetGuard("t1", "kanban-canary", []types.SandboxNetworkRule{"10.0.0.0/8"}, true); err == nil {
		t.Fatal("a guard that verifies nothing must refuse the container")
	}
	sm.mu.Lock()
	proc := sm.netGuards["t1"]
	sm.mu.Unlock()
	if proc != nil {
		t.Error("the unverified guard stayed tracked")
	}
	if guardCmd != nil && guardCmd.Process != nil {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", guardCmd.Process.Pid)); err == nil {
			t.Error("the unverified guard child survived the refusal")
		}
	}
	for _, ext := range []string{".json", ".log", ".err"} {
		if _, err := os.Stat(filepath.Join(dir, "mike-netguard", "kanban-canary"+ext)); err == nil {
			t.Errorf("%s survived the refusal", ext)
		}
	}
}

// The verification dial is MIKE's own traffic and never reads back as an operator-visible refusal.
func TestBlockedAttemptsHidesTheProbeDestination(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	sm := &SandboxManager{netGuards: map[string]*netGuardProc{
		"t1": {logPath: filepath.Join(dir, "p.log")},
	}}
	if err := os.WriteFile(filepath.Join(dir, "p.log"), []byte(
		`{"ts":1,"verdict":"deny","dest":"169.254.1.2:9"}`+"\n"+
			`{"ts":2,"verdict":"deny","dest":"192.168.1.76:9"}`+"\n"+
			`{"ts":3,"verdict":"deny","dest":"8.8.8.8:443"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := sm.BlockedAttempts("t1")
	if len(blocked) != 1 || blocked[0].Dest != "8.8.8.8:443" {
		t.Fatalf("BlockedAttempts = %+v, want only the operator's destination", blocked)
	}
}

// TestBuildNetGuardPolicyUnenforcedStagesRules pins the operator's switch: while enforcement is
// off the stored list stages what would be allowed and the file carries only the observe flag —
// an unresolvable staged hostname resolves nothing and refuses nothing.
func TestBuildNetGuardPolicyUnenforcedStagesRules(t *testing.T) {
	orig := lookupHost
	defer func() { lookupHost = orig }()
	lookupHost = func(host string) ([]string, error) {
		t.Errorf("an unenforced list must not resolve %q", host)
		return nil, nil
	}
	raw, err := buildNetGuardPolicy([]types.SandboxNetworkRule{"gone.example", "1.2.3.4:notaport"}, false)
	if err != nil {
		t.Fatalf("staged rules refused the create: %v", err)
	}
	if string(raw) != `{"observe":true}` {
		t.Errorf("unenforced policy file = %s, want the observe flag alone", raw)
	}
}
