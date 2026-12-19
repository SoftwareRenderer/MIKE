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
// The bytes arrive from the guest and are treated as hostile: every walk is bounded, every field
// is checked before use, and no input may panic the parser.

const (
	dnsPort    = 53
	typeA      = 1
	typeAAAA   = 28
	maxNameLen = 253
	maxAddrs   = 32
	// maxPointerHops bounds compression-pointer chasing: legal names need two or three hops, and a
	// cycle needs only one bad pointer. A frame that needs more is not a name, it is an attack.
	maxPointerHops = 12
)

// ParseDNSResponse reads a DNS response message from its bytes. The payload-level entry points let
// a caller that already walked IP and UDP (the relay) reuse this parser without reparsing frames.
func ParseDNSResponse(payload []byte) (name string, addrs []netip.Addr, ok bool) {
	return parseDNS(payload)
}

// ParseDNSQuery answers the lookup a query message carries: name and transaction id of a clean
// single-question query. Responses and any malformed walk answer "nothing".
func ParseDNSQuery(payload []byte) (name string, txid uint16, ok bool) {
	if len(payload) < 12 || payload[2]&0x80 != 0 {
		return "", 0, false // too short, or a response
	}
	if int(binary.BigEndian.Uint16(payload[4:6])) != 1 {
		return "", 0, false // this relay answers exactly one question per query
	}
	name, next, ok := readName(payload, 12, false)
	if !ok || next+4 > len(payload) || binary.BigEndian.Uint16(payload[next:next+2]) == 0 {
		return "", 0, false
	}
	return name, binary.BigEndian.Uint16(payload[0:2]), true
}

// IsTruncated reports the TC bit of a DNS response message — the signal that the answer needs the
// TCP path.
func IsTruncated(payload []byte) bool {
	if len(payload) < 12 || payload[2]&0x80 == 0 {
		return false
	}
	return payload[2]&0x02 != 0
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
