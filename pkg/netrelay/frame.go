// Package netrelay is MIKE's chokepoint for a sandboxed container's network: one userspace L3 relay
// per container, attached to the gVisor sandbox through runsc's --network-proxy-path — a SOCK_SEQPACKET
// Unix socket over which the sandbox's primary interface exchanges raw IP packets. Every packet the
// container sends or receives passes through this package, so enforcement (the project's Network
// Allow-list) and metering (the task view's flow table) read the same bytes at the same instant: there
// is no poll interval to slip between and no host socket table to attribute.
//
// The link is L3: frames are IPv4 packets with no Ethernet header, and the sandbox does no ARP (docs/
// sandbox-runtime.md). Hostile-by-default rules apply to every byte: a frame is validated before any
// field is trusted, and nothing read from a guest may panic the relay.
package netrelay

import (
	"encoding/binary"
	"net/netip"
)

// Protocol numbers the relay answers for. Everything else is counted and dropped.
const (
	ProtoICMP = 1
	ProtoTCP  = 6
	ProtoUDP  = 17
)

// Packet is a validated IPv4 header with its payload sliced. The zero value is never produced by
// ParseIPv4; a false ok means "drop this frame", never "the fields are usable".
type Packet struct {
	Src      netip.Addr
	Dst      netip.Addr
	Protocol byte
	TTL      byte
	ID       uint16
	// DF and MF are the don't-fragment and more-fragments flags; FragOffset is in 8-byte units.
	DF, MF     bool
	FragOffset int
	TotalLen   int
	// Payload is the L4 bytes: the whole datagram when MF is false and this is the first fragment,
	// otherwise whatever tail this frame carries (fragments after the first hold no L4 header).
	Payload []byte
	// HeaderLen is the validated IHL in bytes.
	HeaderLen int
}

// ParseIPv4 validates an IPv4 header and slices its payload. Every field read is checked against
// the buffer before use: this must not panic for any input, which the fuzz test holds.
func ParseIPv4(b []byte) (Packet, bool) {
	if len(b) < 20 {
		return Packet{}, false
	}
	if b[0]>>4 != 4 {
		return Packet{}, false
	}
	ihl := int(b[0]&0x0f) * 4
	if ihl < 20 || len(b) < ihl {
		return Packet{}, false
	}
	total := int(binary.BigEndian.Uint16(b[2:4]))
	// total is the header's own claim, trusted only against the buffer: a shorter claim than the
	// frame is the guest's problem (truncated bytes are the guest's own loss), a longer one is a lie.
	if total < ihl || total > len(b) {
		return Packet{}, false
	}
	var p Packet
	var ok bool
	if p.Src, ok = addrFrom(b[12:16]); !ok {
		return Packet{}, false
	}
	if p.Dst, ok = addrFrom(b[16:20]); !ok {
		return Packet{}, false
	}
	flags := binary.BigEndian.Uint16(b[6:8])
	p.Protocol = b[9]
	p.TTL = b[8]
	p.ID = binary.BigEndian.Uint16(b[4:6])
	p.DF = flags&0x4000 != 0
	p.MF = flags&0x2000 != 0
	p.FragOffset = int(flags & 0x1fff)
	p.TotalLen = total
	p.HeaderLen = ihl
	p.Payload = b[ihl:total]
	return p, true
}

// IsFragment reports whether this frame carries a fragment rather than a complete L4 datagram: any
// frame after the first, or the first fragment of a split datagram.
func (p Packet) IsFragment() bool { return p.MF || p.FragOffset != 0 }

// IsFirstFragment reports whether L4 fields may be read from Payload: the first fragment holds the
// L4 header, and an unfragmented packet is its own first fragment.
func (p Packet) IsFirstFragment() bool { return p.FragOffset == 0 }

func addrFrom(b []byte) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(b)
	if !ok {
		return netip.Addr{}, false
	}
	return a, true
}

// UDPLike parses a complete (unfragmented) UDP header and payload out of an L4 slice.
func UDPLike(l4 []byte) (src, dst uint16, payload []byte, ok bool) {
	if len(l4) < 8 {
		return 0, 0, nil, false
	}
	ulen := int(binary.BigEndian.Uint16(l4[4:6]))
	// ulen 0 is the "unset" encoding legal in UDP-lite; treat it as absent. Anything shorter than
	// the header or longer than the frame is a lie.
	if ulen < 8 || ulen > len(l4) {
		return 0, 0, nil, false
	}
	return binary.BigEndian.Uint16(l4[0:2]), binary.BigEndian.Uint16(l4[2:4]), l4[8:ulen], true
}

// TCPHeader parses the fixed TCP header and slices the segment's data. Options between the minimum
// header and the data offset are kept in Options for the relay's own MSS reading.
type TCPHeader struct {
	Src, Dst  uint16
	Seq, Ack  uint32
	Flags     byte
	Window    uint16
	HeaderLen int
	Options   []byte
	Data      []byte
}

// TCP header flags the relay reads.
const (
	TCPFin = 0x01
	TCPSyn = 0x02
	TCPRst = 0x04
	TCPPsh = 0x08
	TCPAck = 0x10
)

func ParseTCP(l4 []byte) (t TCPHeader, ok bool) {
	if len(l4) < 20 {
		return t, false
	}
	hlen := int(l4[12]>>4) * 4
	if hlen < 20 || hlen > len(l4) {
		return t, false
	}
	t.Src = binary.BigEndian.Uint16(l4[0:2])
	t.Dst = binary.BigEndian.Uint16(l4[2:4])
	t.Seq = binary.BigEndian.Uint32(l4[4:8])
	t.Ack = binary.BigEndian.Uint32(l4[8:12])
	t.Flags = l4[13]
	t.Window = binary.BigEndian.Uint16(l4[14:16])
	t.HeaderLen = hlen
	t.Options = l4[20:hlen]
	t.Data = l4[hlen:]
	return t, true
}

// Checksum computes the ones'-complement checksum over b (pairwise, tail zero-padded).
func Checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return uint16(^sum)
}

// BuildIPv4Reply assembles a raw IPv4 frame (no L2 header: the proxy link is L3) carrying an L4
// payload from srcAddr to dstAddr. The caller assembled l4 (ports, length, checksum); this owns
// the IP header and its checksum. An oversized payload is refused, not fragmented: the guest's
// link MTU is large enough for every reply this relay builds.
func BuildIPv4Reply(srcAddr, dstAddr netip.Addr, protocol byte, l4 []byte) ([]byte, bool) {
	if srcAddr.Is4In6() {
		srcAddr = srcAddr.Unmap()
	}
	if dstAddr.Is4In6() {
		dstAddr = dstAddr.Unmap()
	}
	if !srcAddr.Is4() || !dstAddr.Is4() {
		return nil, false
	}
	const hlen = 20
	if len(l4) > 65535-hlen || len(l4) == 0 {
		return nil, false
	}
	pkt := make([]byte, hlen+len(l4))
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(hlen+len(l4)))
	binary.BigEndian.PutUint16(pkt[6:8], 0x4000) // DF: this relay does not emit fragments
	pkt[8] = 64
	pkt[9] = protocol
	sa := srcAddr.As4()
	da := dstAddr.As4()
	copy(pkt[12:16], sa[:])
	copy(pkt[16:20], da[:])
	binary.BigEndian.PutUint16(pkt[10:12], Checksum(pkt[:hlen]))
	copy(pkt[hlen:], l4)
	return pkt, true
}

// BuildTCP builds a 20-byte TCP header (the relay advertises no options) with the pseudo-header
// checksum over payload, from srcPort/srcAddr toward dstPort/dstAddr.
func BuildTCP(srcPort, dstPort uint16, srcAddr, dstAddr netip.Addr, seq, ack uint32, flags byte, window uint16, payload []byte) ([]byte, bool) {
	if srcAddr.Is4In6() {
		srcAddr = srcAddr.Unmap()
	}
	if dstAddr.Is4In6() {
		dstAddr = dstAddr.Unmap()
	}
	if !srcAddr.Is4() || !dstAddr.Is4() || len(payload) > 65535-20 {
		return nil, false
	}
	hdr := make([]byte, 20+len(payload))
	binary.BigEndian.PutUint16(hdr[0:2], srcPort)
	binary.BigEndian.PutUint16(hdr[2:4], dstPort)
	binary.BigEndian.PutUint32(hdr[4:8], seq)
	binary.BigEndian.PutUint32(hdr[8:12], ack)
	hdr[12] = 0x50 // data offset: 20 bytes
	hdr[13] = flags
	binary.BigEndian.PutUint16(hdr[14:16], window)
	binary.BigEndian.PutUint16(hdr[16:18], 65535) // the relay always has buffer for what the guest sends
	copy(hdr[20:], payload)
	sa := srcAddr.As4()
	da := dstAddr.As4()
	pseudo := make([]byte, 12+len(hdr))
	copy(pseudo[0:4], sa[:])
	copy(pseudo[4:8], da[:])
	pseudo[9] = ProtoTCP
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(hdr)))
	copy(pseudo[12:], hdr)
	binary.BigEndian.PutUint16(hdr[16:18], Checksum(pseudo))
	return hdr, true
}

// BuildUDP builds a complete UDP header (length + pseudo-header checksum) over payload.
func BuildUDP(srcPort, dstPort uint16, srcAddr, dstAddr netip.Addr, payload []byte) ([]byte, bool) {
	if len(payload) > 65535-8 {
		return nil, false
	}
	hdr := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint16(hdr[0:2], srcPort)
	binary.BigEndian.PutUint16(hdr[2:4], dstPort)
	binary.BigEndian.PutUint16(hdr[4:6], uint16(8+len(payload)))
	copy(hdr[8:], payload)
	// Pseudo-header checksum: src, dst, zero, proto, udp length, datagram.
	pseudo := make([]byte, 12+8+len(payload))
	sa := srcAddr.As4()
	da := dstAddr.As4()
	copy(pseudo[0:4], sa[:])
	copy(pseudo[4:8], da[:])
	pseudo[8] = 0
	pseudo[9] = ProtoUDP
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(8+len(payload)))
	copy(pseudo[12:], hdr)
	if csum := Checksum(pseudo); csum != 0 {
		binary.BigEndian.PutUint16(hdr[6:8], csum)
	}
	return hdr, true
}
