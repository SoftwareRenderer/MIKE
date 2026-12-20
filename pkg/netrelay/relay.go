package netrelay

import (
	"net/netip"
	"sync"
	"time"
)

// Relay is one container's chokepoint: frames enter through HandleFrame as the sandbox sends them,
// leave through Out as the relay injects them, and every byte that crosses is judged and counted
// here. One Relay belongs to one container; the child process (mike --netrelay) owns the SEQPACKET
// link and the tick that drives Sweep.

// Config wires a Relay. Out is required — a relay that cannot answer is worse than no relay.
type Config struct {
	// Decide answers whether the container may reach (ip, port). Port 53 is allowed by the
	// caller's policy: DNS is answered by the relay itself.
	Decide func(ip netip.Addr, port uint16) bool
	// Out submits one raw IPv4 frame to the guest. A returned error means the link is gone; the
	// child treats it as fatal.
	Out func(frame []byte) error
	// DNS servers for the relay's resolver role; empty disables DNS.
	DNSServers []netip.AddrPort
	// Test seams, all optional.
	Now         func() time.Time
	Dial        func(raddr netip.AddrPort) (HostPacketConn, error)
	DialTCP     func(addr netip.AddrPort) (HostStreamConn, error)
	DialDNS     func(server netip.AddrPort) (DNSConn, error)
	DialDNSConn func(server netip.AddrPort) (DNSConn, error)
}

// Relay carries the planes and the ledger.
type Relay struct {
	Table   *Table
	UDP     *UDPRelay
	TCP     *TCPRelay
	DNS     *DNS
	Frag    *Fragments
	Inbound *InboundTCPRelay

	// Frames counted, refused, dropped-malformed — the visible bound counters.
	frames, droppedMalformed uint64

	out     func(frame []byte) error
	nowFunc func() time.Time
	// dispMu serialises HandleFrame and Sweep: fragment reassembly and the frame counters are
	// dispatcher-only state (the planes carry their own locks for their goroutine-side writers).
	dispMu sync.Mutex
	// guestMu guards the address observed from the guest's own frames, read by the inbound
	// plane's goroutines.
	guestMu   sync.Mutex
	guestAddr netip.Addr
}

// New builds a relay around its outbound link.
func New(cfg Config) *Relay {
	r := &Relay{Table: NewTable(), nowFunc: cfg.Now}
	if r.nowFunc == nil {
		r.nowFunc = time.Now
	}
	out := cfg.Out
	if out == nil {
		out = func([]byte) error { return nil }
	}
	r.out = out
	r.Frag = NewFragments()
	r.Frag.nowFunc = r.nowFunc
	r.DNS = &DNS{Servers: cfg.DNSServers, Inject: out, Table: r.Table, DialDNS: cfg.DialDNS, DialDNSConn: cfg.DialDNSConn}
	r.UDP = NewUDPRelay()
	r.UDP.Decide, r.UDP.Inject, r.UDP.Table, r.UDP.Dial, r.UDP.DNS = cfg.Decide, out, r.Table, cfg.Dial, r.DNS
	r.TCP = NewTCPRelay()
	r.TCP.Decide, r.TCP.Inject, r.TCP.Table, r.TCP.DialTCP = cfg.Decide, out, r.Table, cfg.DialTCP
	r.TCP.nowFunc = r.nowFunc
	r.Inbound = NewInboundTCPRelay()
	r.Inbound.Inject, r.Inbound.Table, r.Inbound.nowFunc = out, r.Table, r.nowFunc
	r.Inbound.Target = r.GuestAddr
	return r
}

// GuestAddr answers the address to dial toward the guest: the source the guest itself used in its
// last frame, or the address the pinned runtime is known to assign until the guest has spoken.
func (r *Relay) GuestAddr() netip.Addr {
	r.guestMu.Lock()
	defer r.guestMu.Unlock()
	if r.guestAddr.IsValid() {
		return r.guestAddr
	}
	return GuestAddr
}

// HandleFrame takes one frame as it arrived from the sandbox's primary interface: a raw IPv4
// packet, no Ethernet header. Every refusal is a drop plus a counter — the relay never panics on
// guest bytes, and a malformed frame never reaches a plane.
func (r *Relay) HandleFrame(frame []byte) {
	r.dispMu.Lock()
	defer r.dispMu.Unlock()
	r.frames++
	p, ok := ParseIPv4(frame)
	if !ok {
		r.droppedMalformed++
		return
	}
	// The relay speaks IPv4 on this link in v1; anything else is counted as malformed, never
	// forwarded.
	if p.Src.Is6() || p.Dst.Is6() {
		r.droppedMalformed++
		return
	}
	// The guest names itself on every frame it starts with; the inbound plane dials that address
	// once known. Frames bearing the relay's own peer or resolver addresses are its own traffic
	// or forgery, never the guest's self-report.
	if p.Src.IsValid() && p.Src.Is4() && p.Src != RelayPeerAddr && p.Src != GuestResolverAddr && p.Src != netip.AddrFrom4([4]byte{}) {
		r.guestMu.Lock()
		r.guestAddr = p.Src
		r.guestMu.Unlock()
	}
	if p.IsFragment() {
		switch p.Protocol {
		case ProtoUDP:
			if re, total, ok := r.Frag.Feed(p); ok {
				r.UDP.HandleGuest(*re, total, r.now())
			}
		default:
			// TCP fragments and fourth protocols: counted and dropped. A stream proxy cannot use
			// a headerless segment tail.
			r.droppedMalformed++
		}
		return
	}
	switch p.Protocol {
	case ProtoTCP:
		// Anything touching the relay's own peer address belongs to the inbound plane — both the
		// segments it injects (answered by the guest) and the guest's replies. The outbound plane
		// must not answer them with its unknown-connection RST.
		if p.Src == RelayPeerAddr || p.Dst == RelayPeerAddr {
			r.Inbound.HandleGuest(p, len(frame))
		} else {
			r.TCP.HandleGuest(p, len(frame))
		}
	case ProtoUDP:
		r.UDP.HandleGuest(p, len(frame), r.now())
	case ProtoICMP:
		HandleICMP(p, len(frame), r.out, r.Table)
	default:
		r.droppedMalformed++
	}
}

// Sweep drives every plane's timers from the child's tick.
func (r *Relay) Sweep(now time.Time) {
	r.dispMu.Lock()
	defer r.dispMu.Unlock()
	r.UDP.Sweep(now, udpIdleClose)
	r.TCP.Sweep(now)
	r.Inbound.Sweep(now)
	r.Frag.Sweep(now)
	r.Table.CloseIdle(udpIdleClose)
}

// Counters reports the relay's own bound counters for the child's debug lines.
func (r *Relay) Counters() (frames, malformed, fragOverflow, tcpConns, udpOverflow, inboundConns, inboundOverflow uint64) {
	r.TCP.mu.Lock()
	tcpConns = uint64(len(r.TCP.conns))
	r.TCP.mu.Unlock()
	inboundConns, inboundOverflow = r.Inbound.Count()
	r.dispMu.Lock()
	frames, malformed, fragOverflow = r.frames, r.droppedMalformed, r.Frag.Overflow
	r.dispMu.Unlock()
	r.UDP.mu.Lock()
	udpOverflow = r.UDP.overflowSessions
	r.UDP.mu.Unlock()
	return frames, malformed, fragOverflow, tcpConns, udpOverflow, inboundConns, inboundOverflow
}

func (r *Relay) now() time.Time { return r.nowFunc() }
