package netrelay

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeGuest is the sandbox side of the link: a SOCK_SEQPACKET client that speaks raw frames.
func fakeGuest(t *testing.T, path string) int {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Connect(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		syscall.Close(fd)
		t.Fatalf("guest connect: %v", err)
	}
	return fd
}

// TestChildRelaysOneAttachedSandbox walks the child's honest path: bind, ready, attach, verify,
// relay a UDP exchange, and report the ledger to the server while it runs.
func TestChildRelaysOneAttachedSandbox(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sbx.sock")
	policy := writeObservePolicy(t, dir)

	echo := startUDPEcho(t)
	events := make(chan Event, 32)
	done := make(chan error, 1)
	go func() {
		done <- RunChild(ChildConfig{
			SocketPath: sock,
			PolicyPath: policy,
			ResolvConf: "/nonexistent-resolv-conf",
			Expect:     ExpectedPeer{UID: os.Getuid(), SocketPath: sock, RunscPath: "/usr/bin/runsc"},
			Emit:       func(ev Event) error { events <- ev; return nil },
			Now:        time.Now,
		})
	}()

	waitEvent(t, events, "ready", 5*time.Second)

	// The peer's identity comes from the /proc read seam — the stub must be in place before the
	// connect: verification runs the instant the child accepts.
	restore := stubCmdline(t, []string{"/usr/bin/runsc", "--root", "/tmp/x", "create",
		"--network-proxy-path=" + sock, "containerid"})
	guest := fakeGuest(t, sock)
	defer syscall.Close(guest)

	// A datagram from the guest toward the echo server, and the answer back.
	ga, pa := netip.MustParseAddr(guestIP), netip.MustParseAddr(peerHost)
	l4, _ := BuildUDP(51000, uint16(echo.Port), ga, pa, []byte("child-probe"))
	frame, _ := BuildIPv4Reply(ga, pa, ProtoUDP, l4)
	if err := syscall.Sendto(guest, frame, 0, nil); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, proxyMaxFrame)
	n, _, _, _, err := syscall.Recvmsg(guest, buf, nil, 0)
	if err != nil {
		t.Fatalf("no answer reached the guest: %v", err)
	}
	p, ok := ParseIPv4(buf[:n])
	if !ok {
		t.Fatal("guest answer is not IPv4")
	}
	_, _, payload, _ := UDPLike(p.Payload)
	if string(payload) != "child-probe" {
		t.Errorf("guest got %q", payload)
	}
	restore()

	// The ledger must reach the server as a snapshot with the exchange in it.
	deadline := time.After(6 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type == "snapshot" && ev.TxTotal > 0 && len(ev.Flows) > 0 {
				syscall.Close(guest) // the sandbox ended its link: the child must now end
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("child ended with %v", err)
					}
					return
				case <-time.After(3 * time.Second):
					t.Fatal("child never ended after its link closed")
				}
			}
		case <-deadline:
			t.Fatal("no whole-flow snapshot reached the server")
		}
	}
}

func TestChildRefusesAnImpostorPeer(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sbx.sock")
	policy := writeObservePolicy(t, dir)
	events := make(chan Event, 16)
	done := make(chan error, 1)
	go func() {
		done <- RunChild(ChildConfig{
			SocketPath: sock,
			PolicyPath: policy,
			ResolvConf: "/nonexistent-resolv-conf",
			Expect:     ExpectedPeer{UID: os.Getuid(), SocketPath: sock, RunscPath: "/usr/bin/runsc"},
			Emit:       func(ev Event) error { events <- ev; return nil },
		})
	}()
	waitEvent(t, events, "ready", 5*time.Second)
	restore := stubCmdline(t, []string{"/usr/sbin/somebody-else", "x"})
	defer restore()
	guest := fakeGuest(t, sock)
	defer syscall.Close(guest)

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "pinned runtime") {
			t.Fatalf("child accepted an impostor: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child never judged the impostor")
	}
	seen := false
	for len(events) > 0 {
		if ev := <-events; ev.Type == "dead" {
			seen = true
		}
	}
	if !seen {
		t.Error("the refusal never reached the server as a dead event")
	}
}

func TestChildAttachTimeout(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sbx.sock")
	events := make(chan Event, 8)
	err := RunChild(ChildConfig{
		SocketPath: sock, PolicyPath: writeObservePolicy(t, dir),
		ResolvConf: "/nonexistent", AttachTimeout: 200 * time.Millisecond,
		Emit: func(ev Event) error { events <- ev; return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "no sandbox attached") {
		t.Fatalf("err = %v, want the attach timeout", err)
	}
}

func waitEvent(t *testing.T, events chan Event, typ string, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case ev := <-events:
			if ev.Type == typ {
				return
			}
		case <-deadline:
			t.Fatalf("no %q event in time", typ)
		}
	}
}

func writeObservePolicy(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path, []byte(`{"observe":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func stubCmdline(t *testing.T, args []string) func() {
	t.Helper()
	stub := func(pid int) ([]byte, error) {
		return []byte(strings.Join(args, "\x00") + "\x00"), nil
	}
	cmdlineOverride.Store(&stub)
	return func() { cmdlineOverride.Store(nil) }
}
