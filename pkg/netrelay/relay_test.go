package netrelay

import (
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/pkg/netguard"
)

const (
	guestIP   = "192.168.1.76"
	resolver  = "169.254.1.1"
	peerHost  = "127.0.0.1" // loopback stands in for the outside; the relay cannot tell, which is the point
	guestPort = 40000
)

// harness drives a Relay with a capture ring for injected frames.
type harness struct {
	t        *testing.T
	r        *Relay
	mu       sync.Mutex // guards injected: Inject runs on the plane pump goroutines
	injected [][]byte
	decide   func(netip.Addr, uint16) bool
	now      time.Time
}

func (h *harness) capture(frame []byte) error {
	h.mu.Lock()
	h.injected = append(h.injected, frame)
	h.mu.Unlock()
	return nil
}

func (h *harness) frames() [][]byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]byte(nil), h.injected...)
}

func (h *harness) nFrames() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.injected)
}

// The fake clock is read by the plane goroutines' timers and written by the test's advance.
func (h *harness) getNow() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = h.now.Add(d)
}

func newHarness(t *testing.T, dnsServers []netip.AddrPort) *harness {
	h := &harness{t: t, now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	h.decide = func(netip.Addr, uint16) bool { return true }
	h.r = New(Config{
		Decide:     func(ip netip.Addr, port uint16) bool { return h.decide(ip, port) },
		Out:        h.capture,
		DNSServers: dnsServers,
		Now:        h.getNow,
	})
	h.r.TCP.nowFunc = h.getNow
	h.r.Frag.nowFunc = h.getNow
	return h
}

func (h *harness) guestUDP(dst, src uint16, peer string, payload []byte) {
	ga := netip.MustParseAddr(guestIP)
	pa := netip.MustParseAddr(peer)
	l4, ok := BuildUDP(src, dst, ga, pa, payload)
	if !ok {
		h.t.Fatal("BuildUDP")
	}
	frame, ok := BuildIPv4Reply(ga, pa, ProtoUDP, l4)
	if !ok {
		h.t.Fatal("BuildIPv4Reply")
	}
	h.r.HandleFrame(frame)
}

func (h *harness) guestTCP(dst uint16, seq, ack uint32, flags byte, window uint16, payload []byte, src uint16) {
	h.guestTCPopts(dst, seq, ack, flags, window, nil, payload, src)
}

// guestTCPopts is guestTCP with room for TCP options on the header — the window scale and MSS
// live there, and the relay's flow-control decisions read them from the SYN.
func (h *harness) guestTCPopts(dst uint16, seq, ack uint32, flags byte, window uint16, options, payload []byte, src uint16) {
	ga := netip.MustParseAddr(guestIP)
	pa := netip.MustParseAddr(peerHost)
	seg := make([]byte, 20+len(options)+len(payload))
	seg[0], seg[1] = byte(src>>8), byte(src)
	seg[2], seg[3] = byte(dst>>8), byte(dst)
	seg[4], seg[5], seg[6], seg[7] = byte(seq>>24), byte(seq>>16), byte(seq>>8), byte(seq)
	seg[8], seg[9], seg[10], seg[11] = byte(ack>>24), byte(ack>>16), byte(ack>>8), byte(ack)
	seg[12] = byte((20 + len(options)) / 4 << 4)
	seg[13] = flags
	seg[14], seg[15] = byte(window>>8), byte(window)
	copy(seg[20:], options)
	copy(seg[20+len(options):], payload)
	pseudo := make([]byte, 12+len(seg))
	copy(pseudo[0:4], ga.AsSlice())
	copy(pseudo[4:8], pa.AsSlice())
	pseudo[9] = ProtoTCP
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(seg)))
	copy(pseudo[12:], seg)
	ck := Checksum(pseudo)
	seg[16], seg[17] = byte(ck>>8), byte(ck)
	frame, ok := BuildIPv4Reply(ga, pa, ProtoTCP, seg)
	if !ok {
		h.t.Fatal("BuildIPv4Reply")
	}
	h.r.HandleFrame(frame)
}

// lastInjected parses the most recent injected frame into its IP packet + TCP header.
func (h *harness) lastTCP() (Packet, TCPHeader) {
	h.t.Helper()
	f := h.frames()
	if len(f) == 0 {
		h.t.Fatal("no injected frame")
	}
	p, ok := ParseIPv4(f[len(f)-1])
	if !ok || p.Protocol != ProtoTCP {
		h.t.Fatalf("last injection is not TCP: %x", f[len(f)-1][:min(20, len(f[len(f)-1]))])
	}
	tcp, ok := ParseTCP(p.Payload)
	if !ok {
		h.t.Fatal("injected TCP unparsable")
	}
	return p, tcp
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition never held: %s", what)
}

// --- UDP ---

func TestUDPRoundTripMetersBothSides(t *testing.T) {
	echo := startUDPEcho(t)
	h := newHarness(t, nil)
	h.guestUDP(uint16(echo.Port), guestPort, peerHost, []byte("ping"))
	eventually(t, "answer injected", func() bool { return h.nFrames() > 0 })
	p, ok := ParseIPv4(h.frames()[0])
	if !ok || p.Protocol != ProtoUDP {
		t.Fatalf("injection is not UDP: %+v", p)
	}
	if p.Dst.String() != guestIP {
		t.Errorf("answer addressed to %s, want the guest", p.Dst)
	}
	_, _, payload, ok := UDPLike(p.Payload)
	if !ok || string(payload) != "ping" {
		t.Errorf("answer payload = %q", payload)
	}
	eventually(t, "flow whole", func() bool {
		open, _, _, rx, tx, _ := h.r.Table.Snapshot()
		return len(open) == 1 && tx > 0 && rx > 0 && open[0].TxBytes == uint64(tx) && open[0].RxBytes == uint64(rx)
	})
}

func TestUDPRefusedNeverDialsAndBlocksInstead(t *testing.T) {
	h := newHarness(t, nil)
	h.decide = func(netip.Addr, uint16) bool { return false }
	h.guestUDP(9999, guestPort, "203.0.113.5", []byte("nope"))
	_, _, blocked, _, tx, _ := h.r.Table.Snapshot()
	if len(blocked) != 1 || blocked[0].Dest != "203.0.113.5:9999" {
		t.Fatalf("blocked = %+v", blocked)
	}
	if h.nFrames() != 0 {
		t.Errorf("a refused datagram injected %d frames", h.nFrames())
	}
	if tx != 0 {
		t.Errorf("refused bytes counted as traffic: tx=%d", tx)
	}
}

func TestUDPSweepClosesIdleFlows(t *testing.T) {
	echo := startUDPEcho(t)
	h := newHarness(t, nil)
	h.guestUDP(uint16(echo.Port), guestPort, peerHost, []byte("x"))
	eventually(t, "flow open", func() bool {
		open, _, _, _, _, _ := h.r.Table.Snapshot()
		return len(open) >= 1
	})
	h.advance(udpIdleClose + time.Second)
	h.r.Sweep(h.getNow())
	open, closed, _, _, _, _ := h.r.Table.Snapshot()
	if len(open) != 0 || len(closed) == 0 {
		t.Errorf("after sweep open=%d closed=%d, want all closed", len(open), len(closed))
	}
}

type udpEcho struct{ Port int }

func startUDPEcho(t *testing.T) *udpEcho {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 65536)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if _, err := pc.WriteTo(buf[:n], from); err != nil {
				return
			}
		}
	}()
	return &udpEcho{Port: pc.LocalAddr().(*net.UDPAddr).Port}
}

// --- TCP ---

type tcpEcho struct{ Port int }

func startTCPEcho(t *testing.T) *tcpEcho {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 32<<10)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return &tcpEcho{Port: ln.Addr().(*net.TCPAddr).Port}
}

// TestTCPProxyOpensCarriesDataAndCloses walks the full life of one proxied connection: the guest
// sees the relay's own SYN/ACK, bytes cross in both directions, and the ledger closes with them.
func TestTCPProxyOpensCarriesDataAndCloses(t *testing.T) {
	echo := startTCPEcho(t)
	h := newHarness(t, nil)
	const isn = 0x1000

	h.guestTCP(uint16(echo.Port), isn, 0, TCPSyn, 65535, nil, guestPort)
	eventually(t, "SYN/ACK injected", func() bool { return h.nFrames() > 0 })
	p, syn := h.lastTCP()
	if syn.Flags != TCPSyn|TCPAck {
		t.Fatalf("first injected flags = %02x, want SYN|ACK", syn.Flags)
	}
	if syn.Ack != isn+1 {
		t.Errorf("SYN/ACK ack = %d, want %d", syn.Ack, isn+1)
	}
	ourISN := syn.Seq

	h.guestTCP(uint16(echo.Port), isn+1, ourISN+1, TCPAck, 65535, nil, guestPort)
	h.guestTCP(uint16(echo.Port), isn+1, ourISN+1, TCPAck, 65535, []byte("hello"), guestPort)

	// The echo comes back as relay-originated data on the relay's sequence space.
	eventually(t, "echoed data injected", func() bool {
		for _, f := range h.frames()[1:] {
			p, ok := ParseIPv4(f)
			if !ok {
				continue
			}
			tcp, ok := ParseTCP(p.Payload)
			if ok && string(tcp.Data) == "hello" {
				return true
			}
		}
		return false
	})
	// The SYN consumed one sequence number, so the first data byte sits at SYN/ACK's seq+1: a
	// real guest stack drops an overlap, and the guest's first byte would silently vanish.
	for _, f := range h.frames()[1:] {
		p, ok := ParseIPv4(f)
		if !ok {
			continue
		}
		if tcp, ok := ParseTCP(p.Payload); ok && len(tcp.Data) > 0 {
			if tcp.Seq != ourISN+1 {
				t.Errorf("first data segment seq = %d, want %d (the SYN consumed one number)", tcp.Seq, ourISN+1)
			}
			break
		}
	}
	_ = p

	// Guest acknowledges the echo, then closes.
	var echoed uint32
	for _, f := range h.frames() {
		pp, ok := ParseIPv4(f)
		if !ok {
			continue
		}
		tcp, ok := ParseTCP(pp.Payload)
		if ok && string(tcp.Data) == "hello" {
			echoed = tcp.Seq + uint32(len(tcp.Data))
		}
	}
	h.guestTCP(uint16(echo.Port), isn+6, echoed, TCPAck, 65535, nil, guestPort)
	// The ack drained the retransmit buffer: a sweep past the RTO must re-send nothing.
	quiescent := h.nFrames()
	h.advance(tcpRTO + time.Second)
	h.r.Sweep(h.getNow())
	if h.nFrames() != quiescent {
		t.Errorf("%d frames injected after the acknowledged data, want none", h.nFrames()-quiescent)
	}
	h.guestTCP(uint16(echo.Port), isn+6, echoed, TCPAck|TCPFin, 65535, nil, guestPort)
	// Acknowledge the relay's FIN to complete the close.
	eventually(t, "relay FIN injected", func() bool {
		_, last := h.lastTCP()
		return last.Flags&TCPFin != 0
	})
	_, fin := h.lastTCP()
	h.guestTCP(uint16(echo.Port), isn+7, fin.Seq+1, TCPAck, 65535, nil, guestPort)

	eventually(t, "flow closed whole", func() bool {
		_, closed, _, rx, tx, _ := h.r.Table.Snapshot()
		return len(closed) == 1 && closed[0].TxBytes > 0 && closed[0].RxBytes > 0 && rx > 0 && tx > 0
	})
}

func TestTCPRefusedSYNGetsRSTAndBlock(t *testing.T) {
	h := newHarness(t, nil)
	h.decide = func(netip.Addr, uint16) bool { return false }
	h.guestTCP(9999, 1000, 0, TCPSyn, 65535, nil, guestPort)
	if h.nFrames() != 1 {
		t.Fatalf("injections = %d, want one RST", h.nFrames())
	}
	_, rst := h.lastTCP()
	if rst.Flags&TCPRst == 0 {
		t.Errorf("injected flags = %02x, want RST", rst.Flags)
	}
	if rst.Ack != 1001 {
		t.Errorf("RST ack = %d, want the SYN's seq+1", rst.Ack)
	}
	_, _, blocked, _, _, _ := h.r.Table.Snapshot()
	if len(blocked) != 1 || blocked[0].Dest != "127.0.0.1:9999" {
		t.Errorf("blocked = %+v", blocked)
	}
}

func TestTCPDialFailureResetsTheGuest(t *testing.T) {
	h := newHarness(t, nil)
	// Port 1 on loopback refuses instantly.
	h.guestTCP(1, 5000, 0, TCPSyn, 65535, nil, guestPort)
	eventually(t, "RST after failed dial", func() bool {
		if h.nFrames() == 0 {
			return false
		}
		_, last := h.lastTCP()
		return last.Flags&TCPRst != 0
	})
}

// TestTCPPreDialDataReachesTheHost: bytes the guest sends while the host dial is still in flight
// are already acknowledged when the SYN/ACK lands, so the guest will never resend them — dial()
// must hand them to the host itself or they are lost.
func TestTCPPreDialDataReachesTheHost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	release := make(chan struct{})
	h := newHarness(t, nil)
	h.r.TCP.DialTCP = func(addr netip.AddrPort) (HostStreamConn, error) {
		<-release
		return net.Dial("tcp", addr.String())
	}

	const isn = 0x2000
	h.guestTCP(uint16(port), isn, 0, TCPSyn, 65535, nil, guestPort)
	h.guestTCP(uint16(port), isn+1, 0, TCPAck, 65535, []byte("early-write"), guestPort)
	close(release)

	type read struct {
		b   []byte
		err error
	}
	srv := make(chan read, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			srv <- read{err: err}
			return
		}
		defer c.Close()
		buf := make([]byte, 32)
		n, err := c.Read(buf)
		srv <- read{b: buf[:n], err: err}
	}()
	got := <-srv
	if got.err != nil || string(got.b) != "early-write" {
		t.Errorf("host received %q err %v, want the pre-dial bytes", string(got.b), got.err)
	}
}

// TestTCPRetransmitsUnackedData: an injected frame runsc never acknowledged must be re-sent —
// silence toward the guest is the failure mode this plane is forbidden to have.
func TestTCPRetransmitsUnackedData(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 32)
		if n, err := c.Read(buf); err == nil && n > 0 {
			_, _ = c.Write(buf[:n]) // reply, then hold: the guest will never ack
		}
		select {} // keep the conn alive so the reply is not RST'd
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	h := newHarness(t, nil)
	const isn = 2000
	h.guestTCP(uint16(port), isn, 0, TCPSyn, 65535, nil, guestPort)
	eventually(t, "SYN/ACK", func() bool { return h.nFrames() > 0 })
	_, syn := h.lastTCP()
	ourISN := syn.Seq
	h.guestTCP(uint16(port), isn+1, ourISN+1, TCPAck, 65535, []byte("req"), guestPort)
	eventually(t, "reply injected", func() bool {
		for _, f := range h.frames() {
			p, _ := ParseIPv4(f)
			if tcp, ok := ParseTCP(p.Payload); ok && string(tcp.Data) == "req" && tcp.Seq != isn+1 {
				return true
			}
		}
		return false
	})
	before := h.nFrames()
	h.advance(tcpRTO + time.Second)
	h.r.Sweep(h.getNow())
	if h.nFrames() <= before {
		t.Errorf("Sweep re-sent nothing of the unacked data (%d frames both times)", before)
	}
}

// TestTCPAcknowledgedDataIsNotRetransmitted: the guest's ack must drain the retransmit buffer, or
// the retransmit timer resets a live connection the moment a transfer outruns the guest's reading.
func TestTCPAcknowledgedDataIsNotRetransmitted(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 32)
		if n, err := c.Read(buf); err == nil && n > 0 {
			_, _ = c.Write(buf[:n])
		}
		select {}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	h := newHarness(t, nil)
	const isn = 3000
	h.guestTCP(uint16(port), isn, 0, TCPSyn, 65535, nil, guestPort)
	eventually(t, "SYN/ACK", func() bool { return h.nFrames() > 0 })
	_, syn := h.lastTCP()
	ourISN := syn.Seq
	h.guestTCP(uint16(port), isn+1, ourISN+1, TCPAck, 65535, []byte("req"), guestPort)
	eventually(t, "reply injected", func() bool {
		for _, f := range h.frames() {
			p, _ := ParseIPv4(f)
			if tcp, ok := ParseTCP(p.Payload); ok && string(tcp.Data) == "req" && tcp.Seq != isn+1 {
				return true
			}
		}
		return false
	})
	var dataSeq, dataLen uint32
	for _, f := range h.frames() {
		if p, ok := ParseIPv4(f); ok {
			if tcp, ok := ParseTCP(p.Payload); ok && string(tcp.Data) == "req" {
				dataSeq, dataLen = tcp.Seq, uint32(len(tcp.Data))
			}
		}
	}
	h.guestTCP(uint16(port), isn+6, dataSeq+dataLen, TCPAck, 65535, nil, guestPort) // the ack lands
	before := h.nFrames()
	h.advance(tcpRTO + time.Second)
	h.r.Sweep(h.getNow())
	if h.nFrames() != before {
		t.Errorf("Sweep re-sent %d frames after the data was acknowledged, want 0", h.nFrames()-before)
	}
}

func TestTCPZeroWindowStallsThenFlushes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 32)
		_, _ = c.Read(buf)
		_, _ = c.Write([]byte("delayed-data"))
		select {}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	h := newHarness(t, nil)
	const isn = 3000
	h.guestTCP(uint16(port), isn, 0, TCPSyn, 0, nil, guestPort) // window 0 from the start
	eventually(t, "SYN/ACK", func() bool { return h.nFrames() > 0 })
	_, syn := h.lastTCP()
	ourISN := syn.Seq
	h.guestTCP(uint16(port), isn+1, ourISN+1, TCPAck, 0, []byte("q"), guestPort) // window 0 from the start
	eventually(t, "host data queued", func() bool {
		h.r.TCP.mu.Lock()
		defer h.r.TCP.mu.Unlock()
		for _, c := range h.r.TCP.conns {
			if len(c.pending) > 0 {
				return true
			}
		}
		return false
	})
	// With the window shut, no data frames may have been injected beyond the handshake/acks.
	for _, f := range h.frames() {
		p, _ := ParseIPv4(f)
		if tcp, ok := ParseTCP(p.Payload); ok && len(tcp.Data) > 0 {
			t.Fatalf("data injected while the guest window was 0: %q", tcp.Data)
		}
	}
	// The guest opens its window: the queued bytes go out on the next tick.
	h.guestTCP(uint16(port), isn+1, ourISN+1, TCPAck, 4096, nil, guestPort)
	h.r.Sweep(h.getNow())
	eventually(t, "queued data flushed", func() bool {
		for _, f := range h.frames() {
			p, _ := ParseIPv4(f)
			if tcp, ok := ParseTCP(p.Payload); ok && string(tcp.Data) == "delayed-data" {
				return true
			}
		}
		return false
	})
}

// --- DNS ---

// buildDNSAnswer makes a response for example.com A 93.184.216.34 with the given txid.
func buildDNSAnswer(txid uint16) []byte {
	name := []byte{7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0}
	msg := []byte{byte(txid >> 8), byte(txid), 0x80, 0x81, 0, 1, 0, 1, 0, 0, 0, 0}
	msg = append(msg, name...)
	msg = append(msg, 0, 1, 0, 1) // qtype A, qclass IN
	msg = append(msg, 0xc0, 0x0c) // name pointer to the question
	msg = append(msg, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 93, 184, 216, 34)
	return msg
}

type fakeDNSConn struct {
	in  []byte
	out []byte
}

func (f *fakeDNSConn) Write(b []byte) (int, error) {
	f.in = append([]byte(nil), b...)
	return len(b), nil
}
func (f *fakeDNSConn) SetDeadline(time.Time) error { return nil }
func (f *fakeDNSConn) Close() error                { return nil }
func (f *fakeDNSConn) Read(b []byte) (int, error)  { copy(b, f.out); return len(f.out), nil }

func TestDNSAnswerInjectsAndLabels(t *testing.T) {
	txid := uint16(0x4242)
	query := []byte{byte(txid >> 8), byte(txid), 0x01, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	query = append(query, 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1)
	h := newHarness(t, []netip.AddrPort{netip.MustParseAddrPort("127.0.0.53:53")})
	h.r.DNS.DialDNS = func(netip.AddrPort) (DNSConn, error) {
		return &fakeDNSConn{out: buildDNSAnswer(txid)}, nil
	}
	h.guestUDP(53, 39339, resolver, query)
	eventually(t, "answer injected", func() bool { return h.nFrames() > 0 })
	p, ok := ParseIPv4(h.frames()[0])
	if !ok || p.Protocol != ProtoUDP {
		t.Fatal("DNS answer not injected as UDP")
	}
	if p.Src.String() != resolver || p.Dst.String() != guestIP {
		t.Errorf("answer came from %s to %s, want %s → guest", p.Src, p.Dst, resolver)
	}
	_, _, payload, _ := UDPLike(p.Payload)
	name, addrs, ok := netguard.ParseDNSResponse(payload)
	if !ok || name != "example.com" || len(addrs) != 1 || addrs[0].String() != "93.184.216.34" {
		t.Fatalf("injected answer unparsable: %q", payload)
	}
	// The naming rule: the guest dials the address it resolved, and the flow is born with the
	// name the relay's own answer produced.
	h.guestUDP(80, 40001, "93.184.216.34", []byte("get"))
	eventually(t, "label attached", func() bool {
		open, _, _, _, _, _ := h.r.Table.Snapshot()
		for _, f := range open {
			if f.Key.RemoteIP.String() == "93.184.216.34" && f.Host == "example.com" {
				return true
			}
		}
		return false
	})
	_ = addrs
}

// TestDNSTCTruncatedRetriesOverTCP: an answer too big for UDP is re-asked on TCP/53 and the
// truncated reply never reaches the guest.
func TestDNSTCTruncatedRetriesOverTCP(t *testing.T) {
	txid := uint16(0x4343)
	query := []byte{byte(txid >> 8), byte(txid), 0x01, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	query = append(query, 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1)
	h := newHarness(t, []netip.AddrPort{netip.MustParseAddrPort("127.0.0.53:53")})
	truncated := buildDNSAnswer(txid)
	truncated[2] |= 0x02 // set TC
	h.r.DNS.DialDNS = func(netip.AddrPort) (DNSConn, error) {
		return &fakeDNSConn{out: truncated}, nil
	}
	h.r.DNS.DialDNSConn = func(netip.AddrPort) (DNSConn, error) {
		full := buildDNSAnswer(txid)
		framed := append([]byte{byte(len(full) >> 8), byte(len(full))}, full...)
		return &fakeTCPDNSConn{data: framed}, nil
	}
	h.guestUDP(53, 39339, resolver, query)
	eventually(t, "full answer from the TCP retry", func() bool {
		for _, f := range h.frames() {
			p, ok := ParseIPv4(f)
			if !ok {
				continue
			}
			_, _, payload, ok := UDPLike(p.Payload)
			if !ok {
				continue
			}
			if netguard.IsTruncated(payload) {
				t.Fatalf("the truncated answer was injected anyway")
			}
			if _, addrs, ok := netguard.ParseDNSResponse(payload); ok && len(addrs) == 1 {
				return true
			}
		}
		return false
	})
}

type fakeTCPDNSConn struct {
	data []byte
	pos  int
}

func (f *fakeTCPDNSConn) Write(b []byte) (int, error) { return len(b), nil }
func (f *fakeTCPDNSConn) SetDeadline(time.Time) error { return nil }
func (f *fakeTCPDNSConn) Close() error                { return nil }
func (f *fakeTCPDNSConn) Read(b []byte) (int, error) {
	if f.pos >= len(f.data) {
		return 0, io.EOF
	}
	n := copy(b, f.data[f.pos:])
	f.pos += n
	return n, nil
}

// TestTCPRefusingGuestStallsThenIdleResets: a guest whose window never opens is flow-controlled,
// not reset — the host's writes complete into kernel and relay buffers, the connection stays
// open, and only the silent-connection cap takes it down.
func TestTCPRefusingGuestStallsThenIdleResets(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	written := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		blob := make([]byte, tcpPendingCap+64<<10)
		total := 0
		for len(blob) > 0 {
			n, werr := c.Write(blob)
			if werr != nil {
				return
			}
			total += n
			blob = blob[n:]
		}
		written <- total
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	h := newHarness(t, nil)
	h.guestTCP(uint16(port), 100, 0, TCPSyn, 0, nil, guestPort) // window 0 and it stays 0
	select {
	case <-written: // the host's whole blob lands in kernel and relay buffers
	case <-time.After(10 * time.Second):
		t.Fatal("the host writer never completed: the relay is not back-pressuring with TCP's own flow control")
	}
	for _, f := range h.frames() {
		if p, _ := ParseIPv4(f); true {
			if tcp, ok := ParseTCP(p.Payload); ok && tcp.Flags&TCPRst != 0 {
				t.Fatalf("a stalled guest was reset instead of stalled: %02x", tcp.Flags)
			}
		}
	}
	// A window-0 guest has no metered bytes, so the ledger holds no row: the connection itself
	// is the live thing the idle cap must take down.
	if _, _, _, conns, _, _, _ := h.r.Counters(); conns != 1 {
		t.Fatalf("open conns = %d, want the stalled connection still live", conns)
	}
	h.advance(tcpIdleCap + time.Second)
	h.r.Sweep(h.getNow())
	if _, _, _, conns, _, _, _ := h.r.Counters(); conns != 0 {
		t.Errorf("open conns = %d after the idle cap, want the stalled connection forced down", conns)
	}
}

// TestTCPConnCapResetsNewSYNs: the cap bounds state and says so through the reset it sends.
// TestTCPScaledWindowSizesTheSegments: the window the guest advertises is a mantissa times the
// SYN's scale, and the relay must apply both — segments are bounded by the scaled number, not
// the raw 16-bit field.
func TestTCPScaledWindowSizesTheSegments(t *testing.T) {
	echo := startTCPEcho(t)
	h := newHarness(t, nil)
	h.guestTCPopts(uint16(echo.Port), 5000, 0, TCPSyn, 2, []byte{3, 3, 7, 1}, nil, guestPort) // 2<<7 = 256, NOP-padded to a 4-byte header
	eventually(t, "SYN/ACK", func() bool { return h.nFrames() > 0 })
	h.guestTCP(uint16(echo.Port), 5001, 0, TCPAck, 2, []byte(strings.Repeat("x", 1200)), guestPort)
	eventually(t, "data injected", func() bool {
		for _, f := range h.frames() {
			if p, ok := ParseIPv4(f); ok {
				if tcp, ok := ParseTCP(p.Payload); ok && len(tcp.Data) > 2 {
					return true
				}
			}
		}
		return false
	}) // a segment over 2 bytes proves the scale widened the raw window field
	for _, f := range h.frames() {
		p, ok := ParseIPv4(f)
		if !ok {
			continue
		}
		if tcp, ok := ParseTCP(p.Payload); ok && len(tcp.Data) > 256 {
			t.Fatalf("injected segment carries %d bytes, want at most the scaled window 256", len(tcp.Data))
		}
	}
}

// TestTCPInflightCapHoldsBelowTheScaledWindow: gVisor advertises 65535<<7 = 8.4 MB from a proxy
// link that silently drops far less than that. Flooding the advertisement costs a retransmit
// timeout; the relay must cap what it queues unacknowledged.
func TestTCPInflightCapHoldsBelowTheScaledWindow(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		blob := make([]byte, 1<<20)
		for len(blob) > 0 {
			n, werr := c.Write(blob)
			if werr != nil {
				return
			}
			blob = blob[n:]
		}
		select {}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	h := newHarness(t, nil)
	h.guestTCPopts(uint16(port), 6000, 0, TCPSyn, 65535, []byte{3, 3, 7, 1}, nil, guestPort) // 8.4 MB advertised
	eventually(t, "SYN/ACK", func() bool { return h.nFrames() > 1 })
	// The guest never acknowledges: the injected total must stop at the cap, not the window.
	eventually(t, "data injected", func() bool {
		for _, f := range h.frames() {
			if p, ok := ParseIPv4(f); ok {
				if tcp, ok := ParseTCP(p.Payload); ok && len(tcp.Data) > 0 {
					return true
				}
			}
		}
		return false
	})
	time.Sleep(500 * time.Millisecond) // let the pump finish: it reads 1 MB, injects only the cap
	var injected int
	for _, f := range h.frames() {
		if p, ok := ParseIPv4(f); ok {
			if tcp, ok := ParseTCP(p.Payload); ok {
				injected += len(tcp.Data)
			}
		}
	}
	if injected > tcpInflightCap+4096 {
		t.Errorf("injected %d unacknowledged bytes, want at most the %d-byte inflight cap", injected, tcpInflightCap)
	}
	if injected < tcpInflightCap/2 {
		t.Errorf("injected %d bytes, want the cap to actually be usable", injected)
	}
}

func TestTCPConnCapResetsNewSYNs(t *testing.T) {
	h := newHarness(t, nil)
	h.r.TCP.mu.Lock()
	for i := range tcpConnCap {
		k := FlowKey{Proto: ProtoTCP, LocalIP: netip.MustParseAddr(guestIP), LocalPort: uint16(i + 1), RemoteIP: netip.MustParseAddr(peerHost), RemotePort: 80}
		h.r.TCP.conns[k] = &tcpConn{key: k, state: stateOpen, mss: tcpDefaultMSS}
	}
	h.r.TCP.mu.Unlock()
	h.guestTCP(80, 1, 0, TCPSyn, 65535, nil, 60000)
	_, rst := h.lastTCP()
	if rst.Flags&TCPRst == 0 {
		t.Errorf("at-cap SYN got flags %02x, want RST", rst.Flags)
	}
}

func TestDNSMismatchedTxidIsIgnored(t *testing.T) {
	query := []byte{0x11, 0x22, 0x01, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	query = append(query, 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1)
	h := newHarness(t, []netip.AddrPort{netip.MustParseAddrPort("127.0.0.53:53")})
	h.r.DNS.DialDNS = func(netip.AddrPort) (DNSConn, error) {
		return &fakeDNSConn{out: buildDNSAnswer(0x9999)}, nil // wrong txid
	}
	h.guestUDP(53, 39339, resolver, query)
	time.Sleep(50 * time.Millisecond)
	if h.nFrames() != 0 {
		t.Errorf("an answer for another transaction was injected: %d frames", h.nFrames())
	}
}

// --- fragments ---

func TestUDPFragmentsReassembleAndMeter(t *testing.T) {
	echo := startUDPEcho(t)
	h := newHarness(t, nil)
	ga := netip.MustParseAddr(guestIP)
	pa := netip.MustParseAddr(peerHost)
	body := make([]byte, 1600)
	for i := range body {
		body[i] = byte(i)
	}
	// Split the L4 datagram: header+first chunk (MF), remainder (last).
	l4, _ := BuildUDP(guestPort, uint16(echo.Port), ga, pa, body)
	first, last := l4[:1000], l4[1000:]
	f1, ok := BuildIPv4Reply(ga, pa, ProtoUDP, first)
	if !ok {
		t.Fatal("BuildIPv4Reply first")
	}
	f1[6] |= 0x20 // MF on the first
	f2, ok := BuildIPv4Reply(ga, pa, ProtoUDP, last)
	if !ok {
		t.Fatal("BuildIPv4Reply last")
	}
	binaryFlags := (len(first) / 8) & 0x1fff
	f2[6] = byte(binaryFlags >> 8)
	f2[7] = byte(binaryFlags)
	f2[6] |= 0 // MF clear: last fragment
	binaryBigEndianPutID(f1, 4242)
	binaryBigEndianPutID(f2, 4242)

	h.r.HandleFrame(f1)
	h.r.HandleFrame(f2)
	eventually(t, "reassembled datagram echoed", func() bool {
		for _, f := range h.frames() {
			p, _ := ParseIPv4(f)
			if _, _, payload, ok := UDPLike(p.Payload); ok && len(payload) == len(body) {
				return true
			}
		}
		return false
	})
	eventually(t, "both fragment frames metered", func() bool {
		_, _, _, _, tx, _ := h.r.Table.Snapshot()
		return tx == uint64(len(f1)+len(f2))
	})
}

func TestTCPFragmentsDropped(t *testing.T) {
	h := newHarness(t, nil)
	ga := netip.MustParseAddr(guestIP)
	pa := netip.MustParseAddr(peerHost)
	l4, _ := BuildTCP(guestPort, 80, ga, pa, 1, 0, TCPSyn, 65535, make([]byte, 100))
	f, _ := BuildIPv4Reply(ga, pa, ProtoTCP, l4)
	f[6] |= 0x20 // MF: a fragmented SYN is refused whole
	h.r.HandleFrame(f)
	if h.nFrames() != 0 {
		t.Errorf("a fragmented SYN produced injections")
	}
}

// --- ICMP ---

func TestICMPEchoAnsweredAsGateway(t *testing.T) {
	h := newHarness(t, nil)
	ga, pa := netip.MustParseAddr(guestIP), netip.MustParseAddr("203.0.113.9")
	req := []byte{8, 0, 0, 0, 0, 7, 0, 1, 'p', 'i', 'n', 'g'}
	req[2], req[3] = 0, 0
	frame, ok := BuildIPv4Reply(ga, pa, ProtoICMP, req)
	if !ok {
		t.Fatal("BuildIPv4Reply")
	}
	h.r.HandleFrame(frame)
	if h.nFrames() != 1 {
		t.Fatalf("injections = %d, want the echo reply", h.nFrames())
	}
	p, _ := ParseIPv4(h.frames()[0])
	if p.Payload[0] != 0 {
		t.Errorf("reply type = %d, want echo reply", p.Payload[0])
	}
	if string(p.Payload[8:]) != "ping" {
		t.Errorf("reply data = %q", p.Payload[8:])
	}
	_, _, _, rx, tx, _ := h.r.Table.Snapshot()
	if rx == 0 || tx == 0 {
		t.Errorf("echo not metered: rx=%d tx=%d", rx, tx)
	}
}

func TestICMPOtherTypesCountedDropped(t *testing.T) {
	h := newHarness(t, nil)
	ga, pa := netip.MustParseAddr(guestIP), netip.MustParseAddr("203.0.113.9")
	tracerouteish := []byte{11, 0, 0, 0, 0, 0, 0, 0}
	frame, _ := BuildIPv4Reply(ga, pa, ProtoICMP, tracerouteish)
	h.r.HandleFrame(frame)
	if h.nFrames() != 0 {
		t.Error("a TTL-exceeded request got an answer")
	}
	_, _, _, _, tx, _ := h.r.Table.Snapshot()
	if tx == 0 {
		t.Error("a counted ICMP was not metered")
	}
}

// --- hostile frames ---

func TestMalformedFramesCountedNeverPanicked(t *testing.T) {
	h := newHarness(t, nil)
	for i := range 500 {
		b := make([]byte, (i*7)%200)
		for j := range b {
			b[j] = byte(i*j + j)
		}
		if i%3 == 0 && len(b) > 0 {
			b[0] = 0x45
		}
		h.r.HandleFrame(b)
	}
	_, malformed, _, _, _, _, _ := h.r.Counters()
	if malformed == 0 {
		t.Error("garbage produced no malformed count — nothing was judged")
	}
}

func TestIPv6RefusedNotForwarded(t *testing.T) {
	h := newHarness(t, nil)
	v6 := make([]byte, 40)
	v6[0] = 0x60
	h.r.HandleFrame(v6)
	if h.nFrames() != 0 {
		t.Error("an IPv6 frame was forwarded: v1 speaks IPv4 only")
	}
}

func binaryBigEndianPutID(b []byte, id uint16) { b[4], b[5] = byte(id>>8), byte(id) }
