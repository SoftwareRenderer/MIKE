package netrelay

import (
	"bufio"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"mike/pkg/netguard"
)

// The relay is the container's resolver: guest queries on UDP/53 are answered by this code, and
// labels come from the answers it produced — only names the container actually resolved are known.
// Refusals stay at L3, judged when a flow is attempted. DoH on 443 is not interceptable and is
// judged as ordinary traffic: it cannot dodge enforcement, only naming.

const (
	// dnsMaxConcurrent bounds simultaneous upstream queries host-wide and dnsMaxPending bounds
	// queued ones per container: unbounded upstream goroutines or backlog are both refusals to
	// bound the work.
	dnsMaxConcurrent = 32
	dnsMaxPending    = 128
	dnsTimeout       = 5 * time.Second
	// dnsMaxResolvers bounds the upstream list read from the host's resolver configuration. There
	// is no hardcoded third-party default: an air-gapped host dials nothing this relay invents.
	dnsMaxResolvers = 3
	dnsMaxAnswer    = 4096
)

// DNS answers guest queries by forwarding them to the host's own resolvers and injecting the
// answers back with the address the guest asked for as the source, so the resolver the container
// was configured with keeps its identity.
type DNS struct {
	// Servers are the upstream resolvers, in order. Empty means DNS is unavailable and queries are
	// dropped: the guest sees timeouts, as it would on a host without DNS.
	Servers []netip.AddrPort
	// Inject submits one raw IPv4 frame to the guest.
	Inject func(frame []byte) error
	// Table meters answers and takes the labels from them; nil is a pure relay.
	Table *Table
	// DialDNS and DialDNSConn are the upstream seams, injectable for tests.
	DialDNS     func(server netip.AddrPort) (DNSConn, error)
	DialDNSConn func(server netip.AddrPort) (DNSConn, error)

	pending chan struct{}
}

// DNSConn is one upstream exchange: write, read, close.
type DNSConn interface {
	Write(b []byte) (int, error)
	Read(b []byte) (int, error)
	Close() error
	SetDeadline(time.Time) error
}

// Handle answers one guest DNS query. The caller has validated the UDP header and metered the
// frame; query is the DNS message bytes and is copied before any dial.
func (d *DNS) Handle(guestIP netip.Addr, guestPort uint16, resolverIP netip.Addr, query []byte) {
	_, _, ok := netguard.ParseDNSQuery(query)
	if !ok || len(d.Servers) == 0 {
		return // not a clean single-question query, or no resolver: the guest gets silence, as a closed port gives
	}
	q := append([]byte(nil), query...)
	if d.pending == nil {
		d.pending = make(chan struct{}, dnsMaxPending)
	}
	select {
	case d.pending <- struct{}{}:
	default:
		return // queue full: drop the query, never the queue's unbounded growth
	}
	go func() {
		defer func() { <-d.pending }()
		d.exchange(guestIP, guestPort, resolverIP, q)
	}()
}

func (d *DNS) exchange(guestIP netip.Addr, guestPort uint16, resolverIP netip.Addr, query []byte) {
	sem := dnsSem()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-time.After(dnsTimeout):
		return
	}
	for _, server := range d.Servers[:min(dnsMaxResolvers, len(d.Servers))] {
		conn, err := d.dial(server)
		if err != nil {
			continue
		}
		ans, err := d.roundTrip(conn, query)
		conn.Close()
		if err != nil {
			continue
		}
		if netguard.IsTruncated(ans) {
			if tcpAns, ok := d.overTCP(query); ok {
				ans = tcpAns
			}
		}
		d.inject(guestIP, guestPort, resolverIP, ans)
		return
	}
}

func (d *DNS) dial(server netip.AddrPort) (DNSConn, error) {
	if d.DialDNS != nil {
		return d.DialDNS(server)
	}
	return dialUDPDNS(server)
}

func (d *DNS) roundTrip(conn DNSConn, query []byte) ([]byte, error) {
	_ = conn.SetDeadline(time.Now().Add(dnsTimeout))
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, dnsMaxAnswer)
	n, err := conn.Read(buf)
	if err != nil || n < 12 {
		return nil, fmt.Errorf("dns answer: %w", err)
	}
	// The answer must carry the transaction id we asked with: an unrelated datagram arriving on a
	// reused socket would otherwise answer a different question than the one the guest asked.
	if buf[0] != query[0] || buf[1] != query[1] {
		return nil, fmt.Errorf("dns answer txid mismatch")
	}
	return buf[:n], nil
}

// inject rebuilds the answer as the guest expects it — source = the resolver address the guest
// queried, source port 53 — and takes the labels from the same bytes.
func (d *DNS) inject(guestIP netip.Addr, guestPort uint16, resolverIP netip.Addr, ans []byte) {
	if d.Table != nil {
		if name, addrs, ok := netguard.ParseDNSResponse(ans); ok {
			for _, a := range addrs {
				d.Table.SetHost(a, name)
			}
		}
	}
	l4, ok := BuildUDP(53, guestPort, resolverIP, guestIP, ans)
	if !ok {
		return
	}
	frame, ok := BuildIPv4Reply(resolverIP, guestIP, ProtoUDP, l4)
	if !ok {
		return
	}
	if d.Table != nil {
		d.Table.AddRx(FlowKey{Proto: ProtoUDP, LocalIP: guestIP, RemoteIP: resolverIP, RemotePort: 53}, uint64(len(frame)))
	}
	_ = d.Inject(frame)
}

// overTCP retries a truncated query on TCP/53 against the first server; the two-byte length prefix
// is the whole of the TCP DNS framing.
func (d *DNS) overTCP(query []byte) ([]byte, bool) {
	if len(d.Servers) == 0 || d.DialDNSConn == nil {
		return nil, false
	}
	conn, err := d.DialDNSConn(d.Servers[0])
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(dnsTimeout))
	framed := append([]byte{byte(len(query) >> 8), byte(len(query))}, query...)
	if _, err := conn.Write(framed); err != nil {
		return nil, false
	}
	head := make([]byte, 2)
	if _, err := readFull(conn, head); err != nil {
		return nil, false
	}
	body := make([]byte, int(head[0])<<8|int(head[1]))
	if len(body) < 12 || len(body) > dnsMaxAnswer {
		return nil, false
	}
	if _, err := readFull(conn, body); err != nil {
		return nil, false
	}
	return body, true
}

func readFull(c DNSConn, b []byte) (int, error) {
	total := 0
	for total < len(b) {
		n, err := c.Read(b[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// dnsSem is the host-wide upstream concurrency bound.
var dnsSemOnce = func() chan struct{} {
	c := make(chan struct{}, dnsMaxConcurrent)
	return c
}()

func dnsSem() chan struct{} { return dnsSemOnce }

func dialUDPDNS(server netip.AddrPort) (DNSConn, error) {
	return net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(server))
}

// ResolversFromResolvConf reads nameservers from the host's resolver configuration. No file, no
// servers: the caller decides, this invents no default.
func ResolversFromResolvConf(path string) []netip.AddrPort {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []netip.AddrPort
	sc := bufio.NewScanner(f)
	for sc.Scan() && len(out) < dnsMaxResolvers {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "nameserver") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil || !addr.Is4() {
			continue // the relay speaks IPv4 in v1; an IPv6-only resolv.conf answers "no servers"
		}
		out = append(out, netip.AddrPortFrom(addr, 53))
	}
	return out
}
