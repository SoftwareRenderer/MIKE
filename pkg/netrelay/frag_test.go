package netrelay

import (
	"net/netip"
	"testing"
	"time"

	"mike/pkg/netguard"
)

func fragPacket(t *testing.T, off int, mf bool, l4 []byte, id uint16) Packet {
	t.Helper()
	ga, pa := netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2")
	frame, ok := BuildIPv4Reply(ga, pa, ProtoUDP, l4)
	if !ok {
		t.Fatal("BuildIPv4Reply")
	}
	frame[4], frame[5] = byte(id>>8), byte(id)
	frame[6] = 0
	if mf {
		frame[6] |= 0x20
	}
	frame[6] |= byte(off >> 8)
	frame[7] = byte(off)
	p, ok := ParseIPv4(frame)
	if !ok {
		t.Fatal("ParseIPv4 of a relay-built fragment")
	}
	return p
}

func TestFragmentsOutOfOrderComplete(t *testing.T) {
	f := NewFragments()
	body := make([]byte, 24)
	for i := range body {
		body[i] = byte(i)
	}
	head := []byte{0x03, 0xe8, 0x07, 0xd0, 0x00, 0x20, 0x00, 0x00} // a UDP header rides the first fragment only
	head = append(head, body[:8]...)
	tail := body[8:]
	// The tail first, the head second: a hostile network may reorder. The head is 16 bytes (header
	// + body), so the tail starts at 8-byte-unit 2.
	if _, _, ok := f.Feed(fragPacket(t, 2, false, tail, 7)); ok {
		t.Error("a tail alone completed a datagram")
	}
	re, _, ok := f.Feed(fragPacket(t, 0, true, head, 7))
	if !ok {
		t.Fatal("head+tail did not complete")
	}
	if len(re.Payload) != 32 { // header once, body whole
		t.Errorf("reassembled length = %d, want 32", len(re.Payload))
	}
}

func TestFragmentCapsRefuseAndReport(t *testing.T) {
	f := NewFragments()
	for i := range fragMaxSegs + 2 {
		f.Feed(fragPacket(t, i, true, make([]byte, 8), 9))
	}
	if f.Overflow == 0 {
		t.Error("the segment cap refused nothing and reported nothing")
	}
	// Idle assemblies die on the sweep rather than waiting out the container.
	g := NewFragments()
	g.Feed(fragPacket(t, 0, true, append([]byte{0x03, 0xe8, 0x07, 0xd0, 0x00, 0x10, 0x00, 0x00}, make([]byte, 8)...), 11))
	g.Sweep(time.Now().Add(fragIdleExpiry + time.Second))
	if len(g.asms) != 0 {
		t.Errorf("idle assembly survived the sweep: %d left", len(g.asms))
	}
}

func TestFragmentsRejectRepeatedOffset(t *testing.T) {
	f := NewFragments()
	first := fragPacket(t, 0, true, append([]byte{0x03, 0xe8, 0x07, 0xd0, 0x00, 0x10, 0x00, 0x00}, make([]byte, 8)...), 13)
	f.Feed(first)
	repeat := fragPacket(t, 0, true, append([]byte{0x03, 0xe8, 0x07, 0xd0, 0x00, 0x10, 0x00, 0x00}, make([]byte, 9)...), 13)
	f.Feed(repeat)
	asm := f.asms[fragKey{proto: ProtoUDP, src: first.Src, dst: first.Dst, id: 13}]
	if asm == nil || len(asm.segs) != 1 {
		t.Errorf("a repeated offset added state: %+v", asm)
	}
}

// --- netguard parser reuse: the relay must answer from the shared parsers, not its own ---

func TestNetguardQueryTruncationAndResponseParsers(t *testing.T) {
	query := []byte{0x11, 0x22, 0x01, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	query = append(query, 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1)
	name, txid, ok := netguard.ParseDNSQuery(query)
	if !ok || name != "example.com" || txid != 0x1122 {
		t.Fatalf("ParseDNSQuery = %q,%x,%v", name, txid, ok)
	}
	if _, _, ok := netguard.ParseDNSQuery(buildDNSAnswerForGuard(1)); ok {
		t.Error("ParseDNSQuery accepted a response")
	}
	ans := buildDNSAnswerForGuard(1)
	if !netguard.IsTruncated(ans) {
		// buildDNSAnswerForGuard sets TC so this half is a real assertion, not a formality.
		t.Error("IsTruncated missed the TC bit")
	}
	ans[2] &= 0xFD // clear TC
	name, addrs, ok := netguard.ParseDNSResponse(ans)
	if !ok || name != "example.com" || len(addrs) != 1 || addrs[0].String() != "93.184.216.34" {
		t.Fatalf("ParseDNSResponse = %q,%v,%v", name, addrs, ok)
	}
}

func buildDNSAnswerForGuard(txid uint16) []byte {
	msg := []byte{byte(txid >> 8), byte(txid), 0x82, 0x80, 0, 1, 0, 1, 0, 0, 0, 0} // 0x82: QR + TC
	msg = append(msg, 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0)
	msg = append(msg, 0, 1, 0, 1)
	msg = append(msg, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 93, 184, 216, 34)
	return msg
}
