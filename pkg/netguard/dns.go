//go:build linux

package netguard

import (
	"encoding/binary"
	"net/netip"
	"strings"
)

// The DNS reader answers one question with certainty: which name's lookup answered these
// addresses. Flows are labeled only with what the container itself resolved — there is no guessing
// here (no reverse lookups), and a destination that never went through DNS (a literal address, or
// encrypted DNS on 443) simply keeps its address as its label.
//
// The bytes arrive from the network through pasta and are treated as hostile: every walk is
// bounded, every field is checked before use, and no input may panic the supervisor.

const (
	ethTypeIPv4 = 0x0800
	ethTypeIPv6 = 0x86dd
	protoUDP    = 17
	dnsPort     = 53
	typeA       = 1
	typeAAAA    = 28
	maxNameLen  = 253
	maxAddrs    = 32
	// maxPointerHops bounds compression-pointer chasing: legal names need two or three hops, and a
	// cycle needs only one bad pointer. A frame that needs more is not a name, it is an attack.
	maxPointerHops = 12
)

// ParseDNSResponseFrame takes one frame copied from pasta's writev at its entry — ethernet through
// payload, as the container's resolver sees them — and answers the lookup it completed. ok is false
// for everything that is not a clean DNS response on UDP/53 with at least one addressable answer:
// queries, fragments, truncation, extended headers, and any malformed walk all answer "nothing".
func ParseDNSResponseFrame(b []byte) (name string, addrs []netip.Addr, ok bool) {
	payload, ok := udpPayload(b)
	if !ok {
		return "", nil, false
	}
	return parseDNS(payload)
}

// udpPayload walks ethernet, one IP header and a UDP header whose source is port 53 (a response),
// returning the DNS bytes. Each step's length is checked against the buffer before the next offset
// is trusted.
func udpPayload(b []byte) ([]byte, bool) {
	if len(b) < 14 {
		return nil, false
	}
	var l3 []byte
	switch binary.BigEndian.Uint16(b[12:14]) {
	case ethTypeIPv4:
		l3 = b[14:]
		if len(l3) < 20 || l3[0]&0xf0 != 0x40 {
			return nil, false
		}
		ihl := int(l3[0]&0x0f) * 4
		if ihl < 20 || len(l3) < ihl {
			return nil, false
		}
		if l3[9] != protoUDP || binary.BigEndian.Uint16(l3[6:8])&0x3fff != 0 {
			// A fragmented response is skipped whole: joining fragments to label one flow is
			// more state than the label is worth, and half a label is worse than none.
			return nil, false
		}
		total := int(binary.BigEndian.Uint16(l3[2:4]))
		if total < ihl+8 || total > len(l3) {
			return nil, false
		}
		l3 = l3[ihl:total]
	case ethTypeIPv6:
		l3 = b[14:]
		if len(l3) < 40 || l3[0]&0xf0 != 0x60 || l3[6] != protoUDP {
			// Extension headers are refused for the same reason fragments are.
			return nil, false
		}
		plen := int(binary.BigEndian.Uint16(l3[4:6])) // the field counts the UDP header already
		if plen < 8 || len(l3) < 40+plen {
			return nil, false
		}
		l3 = l3[40 : 40+plen]
	default:
		return nil, false
	}
	if len(l3) < 8 {
		return nil, false
	}
	if binary.BigEndian.Uint16(l3[0:2]) != dnsPort {
		return nil, false
	}
	ulen := int(binary.BigEndian.Uint16(l3[4:6]))
	if ulen < 8 || ulen > len(l3) {
		return nil, false
	}
	return l3[8:ulen], true
}

// parseDNS reads the response header, the question name and the answer RRs. Only A and AAAA
// rdatas are kept; every other RR is skipped by its own length, which the walk trusts for nothing
// except its next offset.
func parseDNS(d []byte) (string, []netip.Addr, bool) {
	if len(d) < 12 {
		return "", nil, false
	}
	if flags := binary.BigEndian.Uint16(d[2:4]); flags&0x8000 == 0 || flags&0x2000 != 0 {
		// Not a response, or a truncated one: a truncated answer set would label a flow with
		// whatever survived the cut, so a truncated response labels nothing.
		return "", nil, false
	}
	qd := int(binary.BigEndian.Uint16(d[4:6]))
	an := int(binary.BigEndian.Uint16(d[6:8]))
	if qd != 1 || an < 1 || an > 64 {
		return "", nil, false
	}
	at := 12
	name, next, ok := readName(d, at, false)
	if !ok {
		return "", nil, false
	}
	at = next
	if at+4 > len(d) || binary.BigEndian.Uint16(d[at:at+2]) == 0 {
		return "", nil, false
	}
	at += 4 // qtype + qclass
	var addrs []netip.Addr
	for i := 0; i < an && at < len(d); i++ {
		_, next, ok := readName(d, at, true)
		if !ok {
			break
		}
		at = next
		if at+10 > len(d) {
			break
		}
		rtype := binary.BigEndian.Uint16(d[at : at+2])
		rdlen := int(binary.BigEndian.Uint16(d[at+8 : at+10]))
		at += 10
		if rdlen > len(d)-at {
			break
		}
		data := d[at : at+rdlen]
		at += rdlen
		switch {
		case rtype == typeA && rdlen == 4:
			if a, ok := netip.AddrFromSlice(data); ok && usableLabelAddr(a) {
				addrs = append(addrs, a)
			}
		case rtype == typeAAAA && rdlen == 16:
			if a, ok := netip.AddrFromSlice(data); ok && usableLabelAddr(a.Unmap()) {
				addrs = append(addrs, a.Unmap())
			}
		}
		if len(addrs) == maxAddrs {
			break
		}
	}
	if len(addrs) == 0 {
		return "", nil, false
	}
	return name, addrs, true
}

// readName reads a wire-format name at off. Pointers (the 0xC0 prefix) are legal in answers and
// illegal in a question; `pointers` allows them, bounded by maxPointerHops so a cycle walks out.
func readName(d []byte, off int, pointers bool) (string, int, bool) {
	var sb strings.Builder
	hops := 0
	consumed := false
	end := -1
	for {
		if off >= len(d) {
			return "", 0, false
		}
		l := int(d[off])
		switch {
		case l == 0:
			if !consumed {
				off++
			}
			if end >= 0 {
				off = end
			}
			if sb.Len() == 0 || sb.Len() > maxNameLen {
				return "", 0, false
			}
			if !validName(sb.String()) {
				return "", 0, false
			}
			return sb.String(), off, true
		case l&0xc0 == 0xc0:
			if !pointers {
				return "", 0, false
			}
			if off+2 > len(d) {
				return "", 0, false
			}
			target := int(binary.BigEndian.Uint16(d[off:off+2]) & 0x3fff)
			if target >= len(d) {
				return "", 0, false
			}
			if !consumed {
				end = off + 2
				consumed = true
			}
			off = target
			hops++
			if hops > maxPointerHops {
				return "", 0, false
			}
		case l <= 63:
			off++
			if off+l > len(d) || l == 0 {
				return "", 0, false
			}
			if sb.Len() > 0 {
				sb.WriteByte('.')
			}
			sb.Write(d[off : off+l])
			off += l
		default:
			return "", 0, false
		}
	}
}

// validName accepts what a resolver may legitimately answer: printable ASCII, no spaces, no
// control characters, no backslash — the label is display text downstream, and an empty label or
// a bare dot is not a name.
func validName(s string) bool {
	if s == "." || strings.HasSuffix(s, ".") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// usableLabelAddr refuses the addresses that carry no identity: unspecified, loopback, and the
// link-local range no resolver should be answering for a site name.
func usableLabelAddr(a netip.Addr) bool {
	return a.IsValid() && !a.IsUnspecified() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && !a.IsMulticast()
}
