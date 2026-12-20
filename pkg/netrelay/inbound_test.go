package netrelay

import (
	"net"
	"net/netip"
	"os"
	"syscall"
	"testing"
	"time"
)

// The inbound plane: a host socket accepted on a published port, re-originated toward the guest
// as a stream proxy. The fake guest is the same SEQPACKET-free one the other planes use — frames
// in through HandleFrame, injections read from the capture ring.

// fakeHostConn stands in for an accepted host socket with the remote identity the plane meters.
type fakeHostConn struct {
	net.Conn
	remote *net.TCPAddr
}

func (f *fakeHostConn) RemoteAddr() net.Addr { return f.remote }

// acceptHost hands the plane one accepted socket and answers the client half the test drives.
// The pair is a real stream socketpair, not net.Pipe: the plane writes from its dispatcher and
// reads from its pump at once, which is exactly the rendezvous semantics a pipe cannot give.
func (h *harness) acceptHost(peer string, peerPort, containerPort int) (net.Conn, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	clientF, serverF := os.NewFile(uintptr(fds[0]), "client"), os.NewFile(uintptr(fds[1]), "server")
	defer clientF.Close()
	defer serverF.Close()
	client, err := net.FileConn(clientF)
	if err != nil {
		return nil, err
	}
	server, err := net.FileConn(serverF)
	if err != nil {
		client.Close()
		return nil, err
	}
	f := &fakeHostConn{Conn: server, remote: &net.TCPAddr{IP: net.ParseIP(peer), Port: peerPort}}
	h.r.Inbound.Accept(f, containerPort)
	return client, nil
}

// deliverTCP feeds HandleFrame one TCP frame between src and dst.
func (h *harness) deliverTCP(src, dst netip.Addr, srcPort, dstPort uint16, seq, ack uint32, flags byte, window uint16, payload []byte) {
	l4, ok := BuildTCP(srcPort, dstPort, src, dst, seq, ack, flags, window, payload)
	if !ok {
		h.t.Fatal("BuildTCP")
	}
	frame, ok := BuildIPv4Reply(src, dst, ProtoTCP, l4)
	if !ok {
		h.t.Fatal("BuildIPv4Reply")
	}
	h.r.HandleFrame(frame)
}

// deliverFromGuest is the guest answering an inbound connection: src is the guest, dst the
// relay's peer address.
func (h *harness) deliverFromGuest(srcPort, dstPort uint16, seq, ack uint32, flags byte, window uint16, payload []byte) {
	h.deliverTCP(netip.MustParseAddr(guestIP), RelayPeerAddr, srcPort, dstPort, seq, ack, flags, window, payload)
}

// waitForFrames blocks until the ring holds at least n frames.
func (h *harness) waitForFrames(n int) [][]byte {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.nFrames() < n {
		if time.Now().After(deadline) {
			h.t.Fatalf("only %d of %d frames reached the guest", h.nFrames(), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
	return h.frames()
}

func mustTCPPacket(t *testing.T, frame []byte) (Packet, TCPHeader) {
	t.Helper()
	p, ok := ParseIPv4(frame)
	if !ok {
		t.Fatalf("injected frame is not IPv4: %v", frame)
	}
	tcp, ok := ParseTCP(p.Payload)
	if !ok {
		t.Fatalf("injected frame carries no TCP: %v", frame)
	}
	return p, tcp
}

// readWithin reads from a test client socket with a real-time bound.
func readWithin(t *testing.T, c net.Conn, n int) ([]byte, error) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, n)
	got := 0
	for got < n {
		m, err := c.Read(buf[got:])
		got += m
		if err != nil {
			return buf[:got], err
		}
	}
	return buf[:got], nil
}

const (
	inPort      = 8080
	inPeerPort  = 51999
	inGuestISNG = 9000
)

// TestInboundProxiesOneConnection: the full honest exchange — SYN to the guest's listening port,
// the guest's SYN/ACK acknowledged, bytes both ways, FIN from the host answered, the guest's FIN
// finished — with the allow-list denying everything: publishing is the operator's grant, and
// Decide judges only where the container reaches. The ledger row names the real peer, not the
// relay's synthetic one.
func TestInboundProxiesOneConnection(t *testing.T) {
	h := newHarness(t, nil)
	h.decide = func(netip.Addr, uint16) bool { return false }

	client, _ := h.acceptHost(peerHost, inPeerPort, inPort)
	f := h.waitForFrames(1)
	p, syn := mustTCPPacket(t, f[0])
	if syn.Flags != TCPSyn {
		t.Fatalf("first frame flags = %02x, want SYN", syn.Flags)
	}
	if p.Src != RelayPeerAddr || p.Dst != netip.MustParseAddr(guestIP) {
		t.Errorf("SYN addressed %s→%s, want %s→%s", p.Src, p.Dst, RelayPeerAddr, guestIP)
	}
	if syn.Dst != inPort || syn.Src != inPeerPort {
		t.Errorf("SYN ports %d→%d, want %d→%d (peer keeps the client's ephemeral)", syn.Src, syn.Dst, inPeerPort, inPort)
	}

	h.deliverFromGuest(inPort, inPeerPort, inGuestISNG, syn.Seq+1, TCPSyn|TCPAck, 64240, nil)
	f = h.waitForFrames(2)
	_, ack := mustTCPPacket(t, f[1])
	if ack.Flags != TCPAck || ack.Ack != inGuestISNG+1 {
		t.Fatalf("handshake answer flags=%02x ack=%d, want ACK of the guest's ISN+1", ack.Flags, ack.Ack)
	}

	// Host → guest.
	if _, err := client.Write([]byte("GET / ")); err != nil {
		t.Fatal(err)
	}
	f = h.waitForFrames(3)
	_, data := mustTCPPacket(t, f[2])
	if string(data.Data) != "GET / " || data.Seq != syn.Seq+1 {
		t.Fatalf("injected data %q seq %d, want \"GET / \" at the SYN's seq+1", data.Data, data.Seq)
	}

	// The ledger row while the connection is live: guest tuple, real peer, both directions.
	open, _, _, _, _, _ := h.r.Table.Snapshot()
	var row *Flow
	for i := range open {
		if open[i].Key.LocalPort == inPort {
			row = &open[i]
		}
	}
	if row == nil {
		t.Fatal("no ledger row for the published port")
	}
	if row.Key.RemoteIP != netip.MustParseAddr(peerHost) || row.Key.RemotePort != inPeerPort {
		t.Errorf("row peer = %s:%d, want the real client %s:%d", row.Key.RemoteIP, row.Key.RemotePort, peerHost, inPeerPort)
	}
	if row.RxBytes == 0 {
		t.Error("row counts no host→guest bytes")
	}

	// Guest → host: the guest's own sequence space, acknowledging our request.
	h.deliverFromGuest(inPort, inPeerPort, inGuestISNG+1, syn.Seq+1+6, TCPAck|TCPPsh, 64240, []byte("200 OK"))
	body, err := readWithin(t, client, 6)
	if err != nil || string(body) != "200 OK" {
		t.Fatalf("host read %q err %v, want \"200 OK\"", body, err)
	}

	// Host hangs up; the guest finishes. (Frame 3 is the ack of the guest's data; the FIN is next.)
	client.Close()
	f = h.waitForFrames(5)
	_, fin := mustTCPPacket(t, f[4])
	if fin.Flags != TCPFin|TCPAck {
		t.Fatalf("host EOF became flags %02x, want FIN|ACK", fin.Flags)
	}
	h.deliverFromGuest(inPort, inPeerPort, inGuestISNG+1+6, fin.Seq+1, TCPFin|TCPAck, 64240, nil)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, _, _, _, inbound, _ := h.r.Counters(); inbound == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the finished connection is still held")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestInboundGuestRSTClosesTheHostSocket: nobody is listening in the container, and the client
// finds out the same way it would from a refused connect — not by timing out.
func TestInboundGuestRSTClosesTheHostSocket(t *testing.T) {
	h := newHarness(t, nil)
	client, _ := h.acceptHost(peerHost, inPeerPort, inPort)
	f := h.waitForFrames(1)
	_, syn := mustTCPPacket(t, f[0])

	h.deliverFromGuest(inPort, inPeerPort, 0, syn.Seq+1, TCPRst|TCPAck, 0, nil)

	_, err := readWithin(t, client, 1)
	if err == nil {
		t.Fatal("the refused connection still reads")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, _, _, _, inbound, _ := h.r.Counters(); inbound == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the refused connection is still held")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestInboundSynTimeoutGivesUp: a guest that never answers the SYN does not pin state or a host
// socket forever — the retries are bounded and the client is then closed.
func TestInboundSynTimeoutGivesUp(t *testing.T) {
	h := newHarness(t, nil)
	client, _ := h.acceptHost(peerHost, inPeerPort, inPort)
	h.waitForFrames(1)

	for i := 0; i <= tcpSynMaxRetries+1; i++ {
		h.advance(time.Second)
		h.r.Sweep(h.getNow())
	}
	if _, _, _, _, _, inbound, _ := h.r.Counters(); inbound != 0 {
		t.Fatalf("the plane still holds %d connections after the SYN retries ran out", inbound)
	}
	if _, err := readWithin(t, client, 1); err == nil {
		t.Error("the abandoned client socket was never closed")
	}
}

// TestInboundCapRefusesAndReports: the bound bites, and the refusal counts itself.
func TestInboundCapRefusesAndReports(t *testing.T) {
	h := newHarness(t, nil)
	var clients []net.Conn
	for i := 0; i <= inboundConnCap; i++ {
		c, _ := h.acceptHost(peerHost, 40000+i, inPort)
		clients = append(clients, c)
	}
	if _, _, _, _, _, inbound, overflow := h.r.Counters(); inbound != inboundConnCap {
		t.Fatalf("live inbound = %d, want the cap %d", inbound, inboundConnCap)
	} else if overflow != 1 {
		t.Errorf("overflow = %d, want the one refused socket counted", overflow)
	}
	// The refused socket is closed, and its client learns it.
	if _, err := clients[len(clients)-1].Write([]byte("x")); err == nil {
		_, err = readWithin(t, clients[len(clients)-1], 1)
		if err == nil {
			t.Error("the over-cap socket stayed open")
		}
	}
}

// TestInboundPeerPortCollisionIsSubstituted: two clients sharing an ephemeral port must not share
// one guest-side tuple — the second connection's SYN comes from a different peer port.
func TestInboundPeerPortCollisionIsSubstituted(t *testing.T) {
	h := newHarness(t, nil)
	c1, _ := h.acceptHost("127.0.0.1", inPeerPort, inPort)
	_ = c1
	f := h.waitForFrames(1)
	_, syn1 := mustTCPPacket(t, f[0])

	c2, _ := h.acceptHost("127.0.0.2", inPeerPort, inPort)
	_ = c2
	f = h.waitForFrames(2)
	_, syn2 := mustTCPPacket(t, f[1])
	if syn2.Src == syn1.Src {
		t.Fatalf("both connections speak as peer port %d — the guest would merge them", syn2.Src)
	}
}

// TestInboundDialsTheAddressTheGuestSpokeFrom: the known constant is only the default; once the
// guest has named itself, later connections are dialled there.
func TestInboundDialsTheAddressTheGuestSpokeFrom(t *testing.T) {
	h := newHarness(t, nil)
	other := netip.MustParseAddr("10.0.0.5")
	h.deliverTCP(other, netip.MustParseAddr("93.184.216.34"), 443, 443, 1, 1, TCPAck, 100, nil)
	if got := h.r.GuestAddr(); got != other {
		t.Fatalf("GuestAddr = %s, want the observed %s", got, other)
	}
	c, _ := h.acceptHost(peerHost, inPeerPort, inPort)
	_ = c
	f := h.waitForFrames(1)
	p, _ := mustTCPPacket(t, f[0])
	if p.Dst != other {
		t.Errorf("SYN dialled %s, want the observed guest address %s", p.Dst, other)
	}
}

// TestInboundSilentGuestIsForcedDown: a guest that took the connection and then answered nothing
// — no window, no acks — does not pin state or a host socket past the idle bound.
func TestInboundSilentGuestIsForcedDown(t *testing.T) {
	h := newHarness(t, nil)
	client, _ := h.acceptHost(peerHost, inPeerPort, inPort)
	f := h.waitForFrames(1)
	_, syn := mustTCPPacket(t, f[0])
	h.deliverFromGuest(inPort, inPeerPort, inGuestISNG, syn.Seq+1, TCPSyn|TCPAck, 0, nil)
	h.waitForFrames(2)

	go func() {
		_, _ = client.Write([]byte("hang up"))
	}()
	time.Sleep(100 * time.Millisecond) // let the pump take the bytes into its queue

	h.advance(tcpIdleCap + time.Second)
	h.r.Sweep(h.getNow())
	if _, _, _, _, _, inbound, _ := h.r.Counters(); inbound != 0 {
		t.Fatalf("the plane still holds %d connections after the idle bound", inbound)
	}
	sawRST := false
	for _, frame := range h.frames() {
		if _, tcp := mustTCPPacket(t, frame); tcp.Flags&TCPRst != 0 {
			sawRST = true
		}
	}
	if !sawRST {
		t.Error("the forced-down connection never told the guest")
	}
}

// TestInboundUnknownSegmentIsRST: a guest half that keeps talking about a forgotten connection is
// told to stop, so its retransmits do not run forever.
func TestInboundUnknownSegmentIsRST(t *testing.T) {
	h := newHarness(t, nil)
	h.deliverFromGuest(inPort, 44444, 12345, 0, TCPAck|TCPPsh, 100, []byte("late"))
	f := h.waitForFrames(1)
	_, tcp := mustTCPPacket(t, f[0])
	if tcp.Flags&TCPRst == 0 {
		t.Fatalf("flags = %02x, want the unknown connection answered with RST", tcp.Flags)
	}
}

// TestForwardSpecGrammar: the child's argument is the whole instruction; malformed ones are
// refused by name, and an IPv6 host address keeps its own colons.
func TestForwardSpecGrammar(t *testing.T) {
	ok := []struct {
		in   string
		want ForwardSpec
	}{
		{":3000:8080", ForwardSpec{HostPort: 3000, ContainerPort: 8080}},
		{"127.0.0.1:0:80", ForwardSpec{HostIP: "127.0.0.1", HostPort: 0, ContainerPort: 80}},
		{"fd00::5:41234:80", ForwardSpec{HostIP: "fd00::5", HostPort: 41234, ContainerPort: 80}},
	}
	for _, tc := range ok {
		got, err := ParseForwardSpec(tc.in)
		if err != nil {
			t.Errorf("ParseForwardSpec(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseForwardSpec(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
	bad := []string{"", ":1", "8080", "1.2.3.4:80", "host.example:80:8080", ":0:0", ":70000:80", ":80:70000"}
	for _, in := range bad {
		if _, err := ParseForwardSpec(in); err == nil {
			t.Errorf("ParseForwardSpec(%q) accepted, want a refusal naming the argument", in)
		}
	}
}
