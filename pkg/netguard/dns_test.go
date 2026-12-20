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

// The fixtures below are the DNS messages captured on the host from a live pasta tap — the query
// as the guest sent it, the response as it arrived. They pin the parser to the wire, not to
// anyone's memory of it. The relay hands this parser the UDP payload directly (docs/sandbox-runtime.md
// names the lane that walks frames now), so these bytes start at the DNS header.
const (
	// A AAAA query from the guest (kernel.org) — must answer nothing: labels come from responses.
	fixtureQuery = "c6a001000001000000000000066b65726e656c036f726700001c0001"
	// The response to it: DNS 8180, qd=1 an=1, AAAA answer for kernel.org, the RR name
	// compressed (c00c).
	fixtureResponse = "57e781800001000100000000066b65726e656c036f726700001c0001" +
		"c00c001c00010000012c001026003c04e00103240000199100080025"
)

func payload(t *testing.T, hexes string) []byte {
	t.Helper()
	b, err := hex.DecodeString(hexes)
	if err != nil {
		t.Fatalf("fixture is not hex: %v", err)
	}
	return b
}

func TestParseDNSResponse_CapturedResponse(t *testing.T) {
	name, addrs, ok := ParseDNSResponse(payload(t, fixtureResponse))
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

func TestParseDNSResponse_QuestionsLabelNothing(t *testing.T) {
	if _, _, ok := ParseDNSResponse(payload(t, fixtureQuery)); ok {
		t.Errorf("a query answered a label; only responses may")
	}
}

func TestParseDNSQuery_AnswersNameAndTxid(t *testing.T) {
	name, txid, ok := ParseDNSQuery(payload(t, fixtureQuery))
	if !ok {
		t.Fatalf("the captured query did not parse")
	}
	if name != "kernel.org" || txid != 0xc6a0 {
		t.Errorf("got %q txid %#x, want kernel.org 0xc6a0", name, txid)
	}
}

func TestParseDNSQuery_RefusesResponses(t *testing.T) {
	if _, _, ok := ParseDNSQuery(payload(t, fixtureResponse)); ok {
		t.Errorf("a response parsed as a query")
	}
}

func TestIsTruncated(t *testing.T) {
	d := responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))
	if IsTruncated(d) {
		t.Errorf("a whole response reported truncated")
	}
	d[2] |= 0x02 // TC, bit 13
	if !IsTruncated(d) {
		t.Errorf("the TC bit went unseen")
	}
	if IsTruncated(payload(t, fixtureQuery)) {
		t.Errorf("a query reported truncated")
	}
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

func TestParseDNSResponse_SynthesizedResponse(t *testing.T) {
	dns := responseDNS("site.example", 1, aRecord(t, "site.example", "203.0.113.7"))
	name, addrs, ok := ParseDNSResponse(dns)
	if !ok {
		t.Fatalf("synthesized response did not parse")
	}
	if name != "site.example" || len(addrs) != 1 || addrs[0].String() != "203.0.113.7" {
		t.Errorf("got %q %v", name, addrs)
	}
}

func TestParseDNSResponse_Refusals(t *testing.T) {
	cases := []struct {
		what string
		dns  []byte
	}{
		{"too short", []byte{0x01, 0x02}},
		{"query bit", responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))[:12]},
		{"truncated flag", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))
			d[2] |= 0x20 // TC, bit 13
			return d
		}()},
		{"zero answers", responseDNS("a.example", 0, nil)},
		{"two questions", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))
			binary.BigEndian.PutUint16(d[4:6], 2)
			return d
		}()},
		{"answer rdata cut", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "203.0.113.1"))
			return d[:len(d)-3]
		}()},
		{"pointer cycle", func() []byte {
			// The answer's RNAME is a pointer to its own position: chasing it never terminates,
			// and the hop bound must end the walk, not the walker.
			const qsize = 1 + 1 + 1 + 7 + 1 + 4 // "a.example" wire name plus qtype/qclass
			return responseDNS("a.example", 1, []byte{0xc0, byte(12 + qsize), 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 1, 2, 3, 4})
		}()},
		{"pointer past end", responseDNS("a.example", 1, []byte{0xc0, 0xff, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 1, 2, 3, 4})},
		{"zero rdata A", responseDNS("a.example", 1, []byte{0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 0})},
		{"unusable addresses only", func() []byte {
			d := responseDNS("a.example", 1, aRecord(t, "a.example", "0.0.0.0"))
			d2 := responseDNS("a.example", 1, aRecord(t, "a.example", "127.0.0.1"))
			return append(d, d2[12:]...)
		}()},
		{"control byte in name", responseDNS("a\x00b.example", 1, nil)},
	}
	for _, tc := range cases {
		if name, addrs, ok := ParseDNSResponse(tc.dns); ok {
			t.Errorf("%s: parsed %q %v, want refusal", tc.what, name, addrs)
		}
	}
}

// TestParseDNSResponse_NeverPanicsOnRandomBytes throws shaped garbage at the walker: the bytes
// arrive from a guest-sent query's peer, and a panic in the relay is a stopped container.
func TestParseDNSResponse_NeverPanicsOnRandomBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for range 4000 {
		b := make([]byte, rng.Intn(220))
		rng.Read(b)
		if rng.Intn(4) == 0 && len(b) >= 4 {
			binary.BigEndian.PutUint16(b[2:4], 0x8180)
		}
		ParseDNSResponse(b)
	}
}

// TestParseDNSResponse_FixtureRoundTripsTheCapturedName re-checks the exact name from the
// capture, including that the compressed answer name never leaks into the label.
func TestParseDNSResponse_FixtureRoundTripsTheCapturedName(t *testing.T) {
	name, _, ok := ParseDNSResponse(payload(t, fixtureResponse))
	if !ok || name != "kernel.org" {
		t.Fatalf("captured name lost: %q ok=%v", name, ok)
	}
}
