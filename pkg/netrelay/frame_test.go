package netrelay

import (
	"encoding/binary"
	"math/rand"
	"net/netip"
	"testing"
)

// TestFrameParsesNoPanicForAnyBytes: 4000 pseudorandom byte runs (seeded, so a red reproduces)
// through every parser must answer, never panic. A hostile frame from one sandbox must not take the
// relay — or the meter — down.
func TestFrameParsesNoPanicForAnyBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(20261219))
	for range 4000 {
		b := make([]byte, rng.Intn(300))
		rng.Read(b)
		if rng.Intn(2) == 0 && len(b) > 0 {
			b[0] = 0x45 // half the runs start as a plausible IPv4 header
		}
		p, ok := ParseIPv4(b)
		if !ok {
			continue
		}
		// An accepted parse must agree with its own header.
		if p.HeaderLen < 20 || p.TotalLen < p.HeaderLen || p.TotalLen > len(b) {
			t.Fatalf("accepted a header that contradicts its buffer: %+v", p)
		}
		if p.IsFirstFragment() {
			_, _, _, _ = UDPLike(p.Payload)
			_, _ = ParseTCP(p.Payload)
		}
	}
}

func FuzzParseIPv4(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x45})
	seed := make([]byte, 60)
	seed[0] = 0x45
	binary.BigEndian.PutUint16(seed[2:4], 40)
	f.Add(seed)
	f.Fuzz(func(t *testing.T, b []byte) {
		p, ok := ParseIPv4(b)
		if !ok {
			return
		}
		if len(p.Payload) != p.TotalLen-p.HeaderLen {
			t.Fatalf("payload length %d contradicts total=%d ihl=%d", len(p.Payload), p.TotalLen, p.HeaderLen)
		}
	})
}

// buildIPv4 assembles a well-formed header for the positive cases.
func buildIPv4(t *testing.T, src, dst string, proto byte, payload []byte, mf bool, fragOff int, ihlBytes int) []byte {
	t.Helper()
	if ihlBytes == 0 {
		ihlBytes = 20
	}
	sa, err := netip.ParseAddr(src)
	if err != nil {
		t.Fatal(err)
	}
	da, err := netip.ParseAddr(dst)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, ihlBytes+len(payload))
	b[0] = 0x40 | byte(ihlBytes/4)
	binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
	var flags uint16
	if mf {
		flags |= 0x2000
	}
	flags |= uint16(fragOff & 0x1fff)
	binary.BigEndian.PutUint16(b[6:8], flags)
	b[8] = 64
	b[9] = proto
	s := sa.As4()
	d := da.As4()
	copy(b[12:16], s[:])
	copy(b[16:20], d[:])
	copy(b[ihlBytes:], payload)
	return b
}

func TestParseIPv4AcceptsAndSlices(t *testing.T) {
	udp := []byte{0x12, 0x34, 0x00, 0x50, 0x00, 0x10, 0x00, 0x00, 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h'}
	b := buildIPv4(t, "192.168.1.7", "93.184.216.34", ProtoUDP, udp, false, 0, 0)
	p, ok := ParseIPv4(b)
	if !ok {
		t.Fatal("ParseIPv4 refused a well-formed packet")
	}
	if p.Src.String() != "192.168.1.7" || p.Dst.String() != "93.184.216.34" || p.Protocol != ProtoUDP {
		t.Errorf("fields = %+v", p)
	}
	src, dst, payload, ok := UDPLike(p.Payload)
	if !ok || src != 0x1234 || dst != 80 || string(payload) != "abcdefgh" {
		t.Errorf("UDPLike = %x:%x %q ok=%v", src, dst, payload, ok)
	}
	if p.IsFragment() {
		t.Error("an unfragmented packet reported itself a fragment")
	}
}

func TestParseIPv4Refusals(t *testing.T) {
	for name, b := range map[string][]byte{
		"short of a header": {0x45, 0, 0},
		"not IPv4":          buildIPv4Version6(),
		"ihl below minimum": {0x40 | 4, 0, 0, 0},
		"total below ihl":   {0x45, 0, 0, 19, 0, 0, 0, 0, 64, 17},
		"total beyond buffer": func() []byte {
			b := buildIPv4(t, "1.2.3.4", "5.6.7.8", ProtoUDP, []byte{1}, false, 0, 0)
			binary.BigEndian.PutUint16(b[2:4], 60000)
			return b
		}(),
	} {
		if _, ok := ParseIPv4(b); ok {
			t.Errorf("%s: ParseIPv4 accepted % x", name, b)
		}
	}
}

func buildIPv4Version6() []byte {
	b := make([]byte, 40)
	b[0] = 0x60
	return b
}

func TestFragmentFields(t *testing.T) {
	first := buildIPv4(t, "1.1.1.1", "2.2.2.2", ProtoUDP, []byte("tail"), true, 0, 0)
	p, ok := ParseIPv4(first)
	if !ok || !p.IsFragment() || !p.IsFirstFragment() {
		t.Errorf("first fragment: ok=%v %+v", ok, p)
	}
	later := buildIPv4(t, "1.1.1.1", "2.2.2.2", ProtoUDP, []byte("tail"), false, 5, 0)
	p, ok = ParseIPv4(later)
	if !ok || !p.IsFragment() || p.IsFirstFragment() {
		t.Errorf("later fragment: ok=%v %+v", ok, p)
	}
}

// TestReplyChecksumRoundTrips: every reply the relay builds must answer its own checksum validation —
// the guest netstack validates, and a frame it drops is metered traffic that never lands.
func TestReplyChecksumRoundTrips(t *testing.T) {
	src := netip.MustParseAddr("8.8.8.8")
	dst := netip.MustParseAddr("192.168.1.76")
	l4, ok := BuildUDP(53, 39339, src, dst, []byte("answer"))
	if !ok {
		t.Fatal("BuildUDP refused a small answer")
	}
	frame, ok := BuildIPv4Reply(src, dst, ProtoUDP, l4)
	if !ok {
		t.Fatal("BuildIPv4Reply refused a small frame")
	}
	// A correct header validates to zero with its own checksum field filled — the way the guest
	// netstack will check it.
	if got := Checksum(frame[:20]); got != 0 {
		t.Errorf("IP header fails its own checksum: %04x", got)
	}
	p, ok := ParseIPv4(frame)
	if !ok {
		t.Fatal("the relay cannot parse its own reply")
	}
	s, d, payload, ok := UDPLike(p.Payload)
	if !ok || s != 53 || d != 39339 || string(payload) != "answer" {
		t.Errorf("self-parsed reply = %d->%d %q ok=%v", s, d, payload, ok)
	}
	if got := Checksum(udpPseudoFor(frame, p.Payload)); got != 0 {
		t.Errorf("UDP segment fails its own checksum: %04x", got)
	}
}

func udpPseudoFor(frame, l4 []byte) []byte {
	pseudo := make([]byte, 12+len(l4))
	copy(pseudo[0:4], frame[12:16])
	copy(pseudo[4:8], frame[16:20])
	pseudo[9] = ProtoUDP
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(l4)))
	copy(pseudo[12:], l4)
	return pseudo
}

func TestBuildRefusesOversize(t *testing.T) {
	a := netip.MustParseAddr("1.2.3.4")
	if _, ok := BuildIPv4Reply(a, a, ProtoUDP, make([]byte, 65536-20+1)); ok {
		t.Error("BuildIPv4Reply accepted an over-length datagram")
	}
	if _, ok := BuildUDP(1, 2, a, a, make([]byte, 65536-8+1)); ok {
		t.Error("BuildUDP accepted an over-length payload")
	}
	if _, ok := BuildIPv4Reply(a, netip.MustParseAddr("2001:db8::1"), ProtoUDP, []byte{1}); ok {
		t.Error("BuildIPv4Reply accepted an IPv6 destination: the relay speaks IPv4 in v1")
	}
}

func TestParseTCP(t *testing.T) {
	seg := make([]byte, 24)
	binary.BigEndian.PutUint16(seg[0:2], 40000)
	binary.BigEndian.PutUint16(seg[2:4], 443)
	binary.BigEndian.PutUint32(seg[4:8], 0xdeadbeef)
	binary.BigEndian.PutUint32(seg[8:12], 1)
	seg[12] = 0x60 // data offset 6: four option bytes
	seg[13] = TCPSyn | TCPAck
	binary.BigEndian.PutUint16(seg[14:16], 65535)
	copy(seg[20:], []byte{2, 4, 5, 4})
	seg = append(seg, []byte("body")...)
	tcp, ok := ParseTCP(seg)
	if !ok {
		t.Fatal("ParseTCP refused a well-formed segment")
	}
	if tcp.Src != 40000 || tcp.Dst != 443 || tcp.Seq != 0xdeadbeef || tcp.Ack != 1 {
		t.Errorf("fields = %+v", tcp)
	}
	if tcp.Flags != TCPSyn|TCPAck || tcp.Window != 65535 || tcp.HeaderLen != 24 {
		t.Errorf("fields = %+v", tcp)
	}
	if string(tcp.Options) != string([]byte{2, 4, 5, 4}) || string(tcp.Data) != "body" {
		t.Errorf("options/data = %x / %q", tcp.Options, tcp.Data)
	}
	// Data offset below the minimum or beyond the buffer refuses.
	bad := append([]byte(nil), seg...)
	bad[12] = 0x40
	if _, ok := ParseTCP(bad); ok {
		t.Error("accepted data offset below 20")
	}
	bad2 := append([]byte(nil), seg...)
	bad2[12] = 0xf0
	if _, ok := ParseTCP(bad2); ok {
		t.Error("accepted data offset beyond the buffer")
	}
}
