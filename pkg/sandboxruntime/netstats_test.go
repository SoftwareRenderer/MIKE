package sandboxruntime

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// writeProc lays out a fake /proc: each pid gets a stat line (with the given ppid), optional fd socket
// links, and optional comm/cmdline files.
func writeProc(t *testing.T, root string, pid, ppid int, inodes []uint32, comm, cmdline string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "task", "1", "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	stat := strconv.Itoa(pid) + " (prog) S " + strconv.Itoa(ppid) + " 0 0 0 0\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	for i, ino := range inodes {
		link := filepath.Join(dir, "task", "1", "fd", strconv.Itoa(i))
		if err := os.Symlink("socket:["+strconv.Itoa(int(ino))+"]", link); err != nil {
			t.Fatal(err)
		}
	}
	if comm != "" {
		if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if cmdline != "" {
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNetTrackerAttribution(t *testing.T) {
	root := t.TempDir()
	// fox: sandbox 100, child 101, pasta 900. owl: sandbox 200 only.
	writeProc(t, root, 100, 50, []uint32{11}, "runsc", "")
	writeProc(t, root, 101, 100, []uint32{12}, "helper", "")
	writeProc(t, root, 900, 1, []uint32{13}, "pasta.avx2", "/usr/bin/pasta\x00--netns\x00/proc/50/ns/net/foxkey\x00")
	writeProc(t, root, 200, 60, []uint32{21}, "runsc", "")
	writeProc(t, root, 1, 0, nil, "systemd", "")

	flows := []NetFlow{
		{Inode: 11, RemoteIP: "10.0.0.1", RemotePort: 443, RxBytes: 100, TxBytes: 10, State: 1},
		{Inode: 12, RemoteIP: "10.0.0.2", RemotePort: 80, RxBytes: 200, TxBytes: 20, State: 1},
		{Inode: 13, RemoteIP: "10.0.0.1", RemotePort: 443, RxBytes: 300, TxBytes: 30, State: 1},
		{Inode: 21, RemoteIP: "10.0.0.9", RemotePort: 22, RxBytes: 7, TxBytes: 8, State: 1},
		{Inode: 31, RemoteIP: "10.0.0.8", RemotePort: 9999, RxBytes: 999, TxBytes: 999, State: 1}, // host's own
	}
	tracker := &NetTracker{
		procRoot: root,
		resolve: func(name string) (netContainerID, error) {
			switch name {
			case "fox":
				return netContainerID{Pid: 100, SandboxKey: "foxkey"}, nil
			case "owl":
				return netContainerID{Pid: 200, SandboxKey: "owlkey"}, nil
			}
			return netContainerID{}, errors.New("no such container")
		},
		readFlows: func() ([]NetFlow, error) { return flows, nil },
	}

	fox := tracker.Usage("fox")
	if !fox.Running || len(fox.Flows) != 3 {
		t.Fatalf("fox usage = %+v, want 3 flows", fox)
	}
	if fox.RxTotal != 600 || fox.TxTotal != 60 {
		t.Fatalf("fox totals = %d/%d, want 600/60", fox.RxTotal, fox.TxTotal)
	}
	owl := tracker.Usage("owl")
	if !owl.Running || len(owl.Flows) != 1 || owl.Flows[0].Inode != 21 {
		t.Fatalf("owl usage = %+v, want only inode 21", owl)
	}
	for _, f := range append(fox.Flows, owl.Flows...) {
		if f.Inode == 31 {
			t.Fatal("host socket attributed to a container")
		}
	}
}

func TestNetTrackerUnresolvable(t *testing.T) {
	tracker := &NetTracker{
		procRoot: "/nonexistent",
		resolve:  func(string) (netContainerID, error) { return netContainerID{}, errors.New("gone") },
		readFlows: func() ([]NetFlow, error) {
			t.Fatal("flows must not be read for an unresolvable container")
			return nil, nil
		},
	}
	if u := tracker.Usage("ghost"); u.Running || len(u.Flows) != 0 {
		t.Fatalf("unresolvable container = %+v, want zero", u)
	}
}

func TestNetTrackerStoppedContainer(t *testing.T) {
	// Podman reports pid 0 for a created-but-not-started container.
	tracker := &NetTracker{
		procRoot:  "/nonexistent",
		resolve:   func(string) (netContainerID, error) { return netContainerID{Pid: 0}, nil },
		readFlows: func() ([]NetFlow, error) { return nil, nil },
	}
	if u := tracker.Usage("idle"); u.Running {
		t.Fatalf("stopped container = %+v, want not running", u)
	}
}

func TestTCPStateName(t *testing.T) {
	if got := TCPStateName(1); got != "established" {
		t.Fatalf("state 1 = %q", got)
	}
	if got := TCPStateName(8); got != "close-wait" {
		t.Fatalf("state 8 = %q", got)
	}
	if got := TCPStateName(77); got != "state-77" {
		t.Fatalf("unknown state = %q", got)
	}
}
