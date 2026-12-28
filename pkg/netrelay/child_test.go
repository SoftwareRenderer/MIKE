package netrelay

import (
	"fmt"
	"io"
	"net"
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

func TestChildStopEmitsTheFinalLedger(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sbx.sock")
	policy := writeObservePolicy(t, dir)
	events := make(chan Event, 16)
	done := make(chan error, 1)
	stop := make(chan struct{})
	go func() {
		done <- RunChild(ChildConfig{
			SocketPath: sock, PolicyPath: policy,
			ResolvConf: "/nonexistent-resolv-conf", AttachTimeout: 5 * time.Second,
			Expect: ExpectedPeer{UID: os.Getuid(), SocketPath: sock, RunscPath: "/usr/bin/runsc"},
			Emit:   func(ev Event) error { events <- ev; return nil },
			Stop:   stop,
		})
	}()
	waitEvent(t, events, "ready", 5*time.Second)

	restore := stubCmdline(t, []string{"/usr/bin/runsc", "--network-proxy-path=" + sock, "create", "containerid"})
	defer restore()
	guest := fakeGuest(t, sock)
	defer syscall.Close(guest)
	// A snapshot is emitted only after the peer is verified and the relay's read loop is running.
	// Closing Stop before that point would leave the test racing the attachment handshake.
	waitEvent(t, events, "snapshot", 6*time.Second)
	close(stop)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("child stopped with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child did not stop when Stop closed")
	}
	for {
		select {
		case ev := <-events:
			if ev.Type == "dead" {
				return
			}
		case <-time.After(time.Second):
			t.Fatal("child did not emit its final dead ledger")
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

// TestChildReadyCarriesTheBoundPorts: a published port is bound before ready, and ready names the
// port the child actually took — an ephemeral request is answered, and the answer is real.
func TestChildReadyCarriesTheBoundPorts(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sbx.sock")
	events := make(chan Event, 8)
	done := make(chan error, 1)
	go func() {
		done <- RunChild(ChildConfig{
			SocketPath: sock, PolicyPath: writeObservePolicy(t, dir),
			ResolvConf: "/nonexistent", AttachTimeout: 2 * time.Second,
			Forwards: []ForwardSpec{{HostIP: "127.0.0.1", HostPort: 0, ContainerPort: 8080}},
			Expect:   ExpectedPeer{UID: os.Getuid(), SocketPath: sock, RunscPath: "/usr/bin/runsc"},
			Emit:     func(ev Event) error { events <- ev; return nil },
		})
	}()

	var ready Event
	deadline := time.After(5 * time.Second)
	for ready.Type != "ready" {
		select {
		case ev := <-events:
			if ev.Type == "ready" {
				ready = ev
			}
		case <-deadline:
			t.Fatal("no ready event")
		}
	}
	if len(ready.Mapped) != 1 || ready.Mapped[0].ContainerPort != 8080 || ready.Mapped[0].HostPort < 1 {
		t.Fatalf("ready mapped = %+v, want one real host port for container port 8080", ready.Mapped)
	}
	// The answer is honest: the reported port accepts a connection right now.
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ready.Mapped[0].HostIP, fmt.Sprint(ready.Mapped[0].HostPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("the port ready reported is not listening: %v", err)
	}
	conn.Close()
	if err := <-done; err == nil {
		t.Fatal("the child outlived its attach deadline")
	}
}

// TestChildRefusesAPortTakenByAnother: a listener that cannot bind is the create's refusal, loudly
// and before ready — an operator never sees a published port that was never listening.
func TestChildRefusesAPortTakenByAnother(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port

	sock := filepath.Join(dir, "sbx.sock")
	events := make(chan Event, 8)
	err2 := RunChild(ChildConfig{
		SocketPath: sock, PolicyPath: writeObservePolicy(t, dir),
		ResolvConf: "/nonexistent", AttachTimeout: time.Second,
		Forwards: []ForwardSpec{{HostIP: "127.0.0.1", HostPort: port, ContainerPort: 8080}},
		Expect:   ExpectedPeer{UID: os.Getuid(), SocketPath: sock, RunscPath: "/usr/bin/runsc"},
		Emit:     func(ev Event) error { events <- ev; return nil },
	})
	if err2 == nil || !strings.Contains(err2.Error(), "cannot publish container port 8080") {
		t.Fatalf("err = %v, want the bind refusal to name the container port", err2)
	}
	sawDead, sawReady := false, false
	for len(events) > 0 {
		switch ev := <-events; ev.Type {
		case "dead":
			sawDead = true
		case "ready":
			sawReady = true
		}
	}
	if !sawDead {
		t.Error("the refusal never reached the server as a dead event")
	}
	if sawReady {
		t.Error("the child announced ready without its published ports")
	}
}

// TestChildProxiesAPublishedPortEndToEnd walks the whole inbound path through the child: a real
// host client connects to the mapped port, the plane active-opens the guest, the scripted guest
// answers, and bytes flow both ways over the SEQPACKET link.
func TestChildProxiesAPublishedPortEndToEnd(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "sbx.sock")
	events := make(chan Event, 16)
	done := make(chan error, 1)
	go func() {
		done <- RunChild(ChildConfig{
			SocketPath: sock, PolicyPath: writeObservePolicy(t, dir),
			ResolvConf: "/nonexistent",
			Forwards:   []ForwardSpec{{HostIP: "127.0.0.1", HostPort: 0, ContainerPort: 8080}},
			Expect:     ExpectedPeer{UID: os.Getuid(), SocketPath: sock, RunscPath: "/usr/bin/runsc"},
			Emit:       func(ev Event) error { events <- ev; return nil },
		})
	}()

	var ready Event
	deadline := time.After(5 * time.Second)
	for ready.Type != "ready" {
		select {
		case ev := <-events:
			if ev.Type == "ready" {
				ready = ev
			}
		case <-deadline:
			t.Fatal("no ready event")
		}
	}

	restore := stubCmdline(t, []string{"/usr/bin/runsc", "--network-proxy-path=" + sock, "create", "containerid"})
	defer restore()
	guest := fakeGuest(t, sock)
	defer syscall.Close(guest)

	client, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(ready.Mapped[0].HostPort)), 3*time.Second)
	if err != nil {
		t.Fatalf("dial the published port: %v", err)
	}
	defer client.Close()

	guestFD := int(guest)
	recv := func() []byte {
		t.Helper()
		tv := syscall.Timeval{Sec: 5}
		if err := syscall.SetsockoptTimeval(guestFD, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, proxyMaxFrame)
		n, _, err := syscall.Recvfrom(guestFD, buf, 0)
		if err != nil {
			t.Fatalf("guest recv: %v", err)
		}
		return buf[:n]
	}
	send := func(frame []byte) {
		t.Helper()
		if err := syscall.Sendto(guestFD, frame, 0, nil); err != nil {
			t.Fatal(err)
		}
	}

	// The plane opens toward the guest; the scripted guest answers.
	frame := recv()
	p, syn := mustTCPPacket(t, frame)
	if syn.Flags != TCPSyn || syn.Dst != 8080 || p.Dst != netip.MustParseAddr(guestIP) {
		t.Fatalf("first guest-bound frame flags=%02x ports→%d dst %s, want a SYN to the container port", syn.Flags, syn.Dst, p.Dst)
	}
	l4, _ := BuildTCP(8080, syn.Src, netip.MustParseAddr(guestIP), RelayPeerAddr, 4242, syn.Seq+1, TCPSyn|TCPAck, 64240, nil)
	reply, _ := BuildIPv4Reply(netip.MustParseAddr(guestIP), RelayPeerAddr, ProtoTCP, l4)
	send(reply)

	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	for {
		frame = recv()
		p, tcp := mustTCPPacket(t, frame)
		if p.Dst != netip.MustParseAddr(guestIP) {
			continue
		}
		if string(tcp.Data) == "ping" {
			break
		}
	}
	l4, _ = BuildTCP(8080, syn.Src, netip.MustParseAddr(guestIP), RelayPeerAddr, 4243, syn.Seq+5, TCPAck|TCPPsh, 64240, []byte("pong"))
	reply, _ = BuildIPv4Reply(netip.MustParseAddr(guestIP), RelayPeerAddr, ProtoTCP, l4)
	send(reply)

	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("host read: %v", err)
	}
	if string(buf) != "pong" {
		t.Fatalf("host read %q, want \"pong\"", buf)
	}

	syscall.Close(guest) // the sandbox ended its link: the child ends, listeners and all
	if err := <-done; err != nil {
		t.Fatalf("child ended with %v", err)
	}
	// And the published port went with it: the relay owns the listener's whole life.
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(ready.Mapped[0].HostPort)), time.Second); err == nil {
		c.Close()
		t.Error("the published port outlived its relay")
	}
}

func TestRowOfOmitsPortForPortlessProtocols(t *testing.T) {
	row := rowOf(Flow{Key: FlowKey{Proto: ProtoICMP, LocalIP: netip.MustParseAddr("192.168.1.76"), RemoteIP: netip.MustParseAddr("169.254.1.1")}, State: "closed"})
	if row.Local != "192.168.1.76" || row.Remote != "169.254.1.1" {
		t.Errorf("ICMP row = local %q remote %q, want bare addresses", row.Local, row.Remote)
	}
	row = rowOf(Flow{Key: FlowKey{Proto: ProtoTCP, LocalIP: netip.MustParseAddr("192.168.1.76"), LocalPort: 40000, RemoteIP: netip.MustParseAddr("203.0.113.9"), RemotePort: 443}, State: "open"})
	if row.Local != "192.168.1.76:40000" || row.Remote != "203.0.113.9:443" {
		t.Errorf("TCP row = local %q remote %q, want host:port", row.Local, row.Remote)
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
