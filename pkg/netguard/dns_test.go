//go:build linux

package netguard

import (
	"encoding/binary"
	"encoding/hex"
	"math/rand"
	"net/netip"
	"strings"
	"testing"
)

// The fixtures below were captured on the host with a ptrace probe on a live pasta: the query
// frames are what the tap's read exit carries, and the response frame is what pasta's writev
// entry carries back to the container (iovecs joined). They pin the parser to the wire, not to
// anyone's memory of it.
const (
	// A AAAA query from the guest (kernel.org), carried in by read — must answer nothing:
	// labels come from responses only.
	fixtureQueryV4 = "1a109de43733fecaaebd6551080045000038df3b40004011ee85c0a8014ca9fe0101" +
		"bf5100350024eeb3c6a001000001000000000000066b65726e656c036f726700001c0001"
	// The response to it, from writev entry: ethernet + IPv4 + UDP (sport 53) + DNS 8180,
	// qd=1 an=1, AAAA answer for kernel.org, the RR name compressed (c00c).
	fixtureResponseV4 = "722f68aa28011a109de437330800" +
		"4500005400004000ff110ea5a9fe0101c0a8014c" +
		"0035aea70040000057e781800001000100000000066b65726e656c036f726700001c0001" +
		"c00c001c00010000012c001026003c04e00103240000199100080025"
)

func frame(t *testing.T, hexes string) []byte {
	t.Helper()
	b, err := hex.DecodeString(hexes)
	if err != nil {
		t.Fatalf("fixture is not hex: %v", err)
	}
	return b
}

func TestParseDNSResponseFrame_CapturedResponse(t *testing.T) {
	name, addrs, ok := ParseDNSResponseFrame(frame(t, fixtureResponseV4))
	if !ok {
		t.Fatalf("the captured response did not parse")
	}
	if name != "kernel.org" {
		t.Errorf("name = %q, want kernel.org", name)
	}
	want := netip.MustParseAddr("2600:3c04:e001:324:0:1991:8:25")
	if len(addrs) != 1 || addrs[0] != want {
		t.Errorf("addrs = %v, want [%v]", addrs, want)
	}
}

func TestParseDNSResponseFrame_QuestionsLabelNothing(t *testing.T) {
	if _, _, ok := ParseDNSResponseFrame(frame(t, fixtureQueryV4)); ok {
		t.Errorf("a query answered a label; only responses may")
	}
}

// buildResponse assembles an eth/ip/udp DNS response around a caller-written DNS payload, so the
// malformed cases can attack one layer at a time.
func buildResponse(t *testing.T, v6 bool, dns []byte) []byte {
	t.Helper()
	var b []byte
	if !v6 {
		b = append(b, frame(t, "722f68aa28011a109de437330800")...)
		ip := make([]byte, 20)
		ip[0] = 0x45
		binary.BigEndian.PutUint16(ip[2:4], uint16(20+8+len(dns)))
		ip[9] = 17
		binary.BigEndian.PutUint16(ip[10:12], 0xffff) // checksum position: never verified
		b = append(b, ip...)
	} else {
		b = append(b, frame(t, "722f68aa28011a109de4373386dd")...)
		ip := make([]byte, 40)
		ip[0] = 0x60
		binary.BigEndian.PutUint16(ip[4:6], uint16(8+len(dns)))
		ip[6] = 17
		ip[7] = 255
		b = append(b, ip...)
	}
	udp := []byte{0x00, 0x35, 0x22, 0x11, 0x00, 0x00, 0x00, 0x00}
	binary.BigEndian.PutUint16(udp[4:6], uint16(8+len(dns)))
	b = append(b, udp...)
	return append(b, dns...)
}

// responseDNS writes a minimal response header + question + answers for the caller's DNS payload.
func responseDNS(qname string, ancount int, body []byte) []byte {
	var b []byte
	head := make([]byte, 12)
	binary.BigEndian.PutUint16(head[0:2], 0x57e7)
	binary.BigEndian.PutUint16(head[2:4], 0x8180)
	binary.BigEndian.PutUint16(head[4:6], 1)
	binary.BigEndian.PutUint16(head[6:8], uint16(ancount))
	b = append(b, head...)
	for label := range strings.SplitSeq(qname, ".") {
		b = append(b, byte(len(label)))
		b = append(b, label...)
	}
	b = append(b, 0, 0, 1, 0, 1)
	return append(b, body...)
}

func aRecord(t *testing.T, name, ip string) []byte {
	t.Helper()
	var b []byte
	for label := range strings.SplitSeq(name, ".") {
		b = append(b, byte(len(label)))
		b = append(b, label...)
	}
	b = append(b, 0)
	b = append(b, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
	addr := netip.MustParseAddr(ip).As4()
	return append(b, addr[:]...)
}

func TestParseDNSResponseFrame_SynthesizedV6Response(t *testing.T) {
	dns := responseDNS("site.example", 1, aRecord(t, "site.example", "203.0.113.7"))
	name, addrs, ok := ParseDNSResponseFrame(buildResponse(t, true, dns))
	if !ok {
		t.Fatalf("synthesized v6 response did not parse")
	}
	if name != "site.example" || len(addrs) != 1 || addrs[0].String() != "203.0.113.7" {
		t.Errorf("got %q %v", name, addrs)
	}
}

func TestParseDNSResponseFrame_Refusals(t *testing.T) {
	cases := []struct {
		what  string
		frame []byte
	}{
		{"too short for ethernet", []byte{0x01, 0x02}},
		{"arp ethertype", append(frame(t, "722f68aa28011a109de43733" /*type*/ +"0806"), make([]byte, 30)...)},
		{"truncated ip", frame(t, fixtureResponseV4[:28+40])},
		{"truncated udp", frame(t, fixtureResponseV4[:28+40+10])},
		{"dns query bit", buildResponse(t, false, responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))[:12])},
		{"truncated flag", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))
			d[2] |= 0x20 // TC, bit 13
			return buildResponse(t, false, d)
		}()},
		{"zero answers", func() []byte {
			d := responseDNS("a.example", 0, nil)
			return buildResponse(t, false, d)
		}()},
		{"two questions", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))
			binary.BigEndian.PutUint16(d[4:6], 2)
			return buildResponse(t, false, d)
		}()},
		{"answer rdata cut", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))
			return buildResponse(t, false, d[:len(d)-3])
		}()},
		{"pointer cycle", func() []byte {
			// The answer's RNAME is a pointer to its own position: chasing it never terminates,
			// and the hop bound must end the walk, not the walker.
			const qsize = 1 + 1 + 1 + 7 + 1 + 4 // "a.example" wire name plus qtype/qclass
			d := responseDNS("a.example", 1, []byte{0xc0, byte(12 + qsize), 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 1, 2, 3, 4})
			return buildResponse(t, false, d)
		}()},
		{"pointer past end", func() []byte {
			d := responseDNS("a.example", 1, []byte{0xc0, 0xff, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 1, 2, 3, 4})
			return buildResponse(t, false, d)
		}()},
		{"zero rdata A", func() []byte {
			d := responseDNS("a.example", 1, []byte{0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 0})
			return buildResponse(t, false, d)
		}()},
		{"unusable addresses only", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "0.0.0.0"))
			d2 := responseDNS("a.example", 1, aRecord(t, "a.example", "127.0.0.1"))
			return buildResponse(t, false, append(d, d2[12:]...))
		}()},
		{"control byte in name", buildResponse(t, false, responseDNS("a\x00b.example", 1, nil))},
	}
	for _, tc := range cases {
		if name, addrs, ok := ParseDNSResponseFrame(tc.frame); ok {
			t.Errorf("%s: parsed %q %v, want refusal", tc.what, name, addrs)
		}
	}
}

// TestParseDNSResponseFrame_NeverPanicsOnRandomBytes throws shaped garbage at the walker: the
// bytes are guest-supplied, and a panic in the supervisor is a stopped container.
func TestParseDNSResponseFrame_NeverPanicsOnRandomBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for i := range 4000 {
		n := 14 + rng.Intn(220)
		b := make([]byte, n)
		rng.Read(b)
		if n >= 14 {
			switch rng.Intn(3) {
			case 0:
				binary.BigEndian.PutUint16(b[12:14], ethTypeIPv4)
			case 1:
				binary.BigEndian.PutUint16(b[12:14], ethTypeIPv6)
			}
		}
		if rng.Intn(4) == 0 && n > 42 {
			b[14] = 0x45
			b[23] = 17
		}
		if _, _, ok := ParseDNSResponseFrame(b); ok && i == 0 {
			t.Logf("a random frame parsed (harmless, but note it)")
		}
	}
}

// TestParseDNSResponseFrame_FixtureRoundTripsTheCapturedName re-checks the exact name from the
// capture, including that the compressed answer name never leaks into the label.
func TestParseDNSResponseFrame_FixtureRoundTripsTheCapturedName(t *testing.T) {
	name, _, ok := ParseDNSResponseFrame(frame(t, fixtureResponseV4))
	if !ok || name != "kernel.org" {
		t.Fatalf("captured name lost: %q ok=%v", name, ok)
	}
}
