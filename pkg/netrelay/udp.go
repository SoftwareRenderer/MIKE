package netrelay

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

// The UDP plane: one host socket per flow the container actually used, answers spliced straight
// back into the guest. A flow exists at its first datagram — a bind that sent nothing never
// appears here — and dies into the ledger's closed history after an idle interval.

const (
	// udpSessionCap bounds simultaneous datagram flows; past it new flows are refused and
	// reported through overflowSessions.
	udpSessionCap = 1024
	// udpIdleClose is how long a silent datagram flow stays open before the sweep closes it. A
	// datagram "flow" has no teardown, so this interval is the flow's definition, not a leak timer.
	udpIdleClose  = 60 * time.Second
	udpMaxPayload = 65535 - 28
)

// UDPRelay forwards guest datagrams to hosts the policy allowed, and injects the answers.
type UDPRelay struct {
	// Decide answers whether (ip, port) may be dialled — the project's Network Allow-list, with
	// port 53 always allowed. A refused datagram never opens a host socket.
	Decide func(ip netip.Addr, port uint16) bool
	// Inject submits one raw IPv4 frame to the guest.
	Inject func(frame []byte) error
	// Table is the flow ledger; nil is a pure relay.
	Table *Table
	// DNS handles port-53 queries when set.
	DNS *DNS
	// Dial opens the host-side socket; injectable for tests.
	Dial func(raddr netip.AddrPort) (HostPacketConn, error)

	sessions         map[FlowKey]*udpSession
	overflowSessions uint64
	// mu guards sessions: the dispatcher (HandleGuest, Sweep) and one splice goroutine per flow
	// take it.
	mu sync.Mutex
}

// HostPacketConn is the host-side datagram seam.
type HostPacketConn interface {
	WriteTo(b []byte, raddr netip.AddrPort) (int, error)
	ReadFrom(b []byte) (int, netip.AddrPort, error)
	Close() error
}

type udpSession struct {
	host     HostPacketConn
	lastSeen time.Time
}

// NewUDPRelay returns an empty plane.
func NewUDPRelay() *UDPRelay {
	return &UDPRelay{sessions: map[FlowKey]*udpSession{}}
}

// HandleGuest takes one validated IPv4 packet carrying UDP and its frame length; metering counts
// whole IP packets, which is what the guest's own device counters count. Fragments never reach
// here: the dispatcher owns reassembly. A refused datagram is blocked, not metered as tx: bytes
// that go nowhere did not leave.
func (r *UDPRelay) HandleGuest(p Packet, frameLen int, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	src, dst, payload, ok := UDPLike(p.Payload)
	if !ok {
		return
	}
	if dst == 53 && r.DNS != nil {
		if r.Table != nil {
			r.Table.AddTx(r.key(p.Src, src, p.Dst, 53), uint64(frameLen))
		}
		r.DNS.Handle(p.Src, src, p.Dst, payload)
		return
	}
	if r.Decide != nil && !r.Decide(p.Dst, dst) {
		if r.Table != nil {
			r.Table.Block(ProtoUDP, p.Dst, dst)
		}
		return
	}
	key := r.key(p.Src, src, p.Dst, dst)
	if r.Table != nil {
		r.Table.AddTx(key, uint64(frameLen))
	}
	sess := r.sessions[key]
	if sess == nil {
		if len(r.sessions) >= udpSessionCap {
			r.overflowSessions++
			return
		}
		conn, err := r.dial(netip.AddrPortFrom(p.Dst, dst))
		if err != nil {
			return
		}
		sess = &udpSession{host: conn}
		r.sessions[key] = sess
		go r.splice(key, sess)
	}
	sess.lastSeen = now
	if _, err := sess.host.WriteTo(payload, netip.AddrPortFrom(p.Dst, dst)); err != nil {
		r.drop(key)
	}
}

func (r *UDPRelay) dial(raddr netip.AddrPort) (HostPacketConn, error) {
	if r.Dial != nil {
		return r.Dial(raddr)
	}
	c, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(raddr))
	if err != nil {
		return nil, err
	}
	return udpHostConn{c}, nil
}

// udpHostConn adapts a connected *net.UDPConn to the plane's seam (net's ReadFrom speaks net.Addr).
type udpHostConn struct{ c *net.UDPConn }

func (u udpHostConn) WriteTo(b []byte, _ netip.AddrPort) (int, error) {
	// The socket is connected — net refuses WriteTo on one, and the connected peer is the only
	// address this flow may speak to anyway.
	return u.c.Write(b)
}

func (u udpHostConn) ReadFrom(b []byte) (int, netip.AddrPort, error) {
	n, a, err := u.c.ReadFrom(b)
	if ua, ok := a.(*net.UDPAddr); ok {
		return n, ua.AddrPort(), err
	}
	return n, netip.AddrPort{}, err
}

func (u udpHostConn) Close() error { return u.c.Close() }

// splice runs one host socket's inbound loop: every answer becomes an injected frame whose source
// is exactly the address the guest sent to, so the guest's own socket accepts it.
func (r *UDPRelay) splice(key FlowKey, sess *udpSession) {
	buf := make([]byte, udpMaxPayload)
	for {
		n, _, err := sess.host.ReadFrom(buf)
		if err != nil {
			r.mu.Lock()
			r.drop(key)
			r.mu.Unlock()
			return
		}
		l4, ok := BuildUDP(key.RemotePort, key.LocalPort, key.RemoteIP, key.LocalIP, buf[:n])
		if !ok {
			continue
		}
		frame, ok := BuildIPv4Reply(key.RemoteIP, key.LocalIP, ProtoUDP, l4)
		if !ok {
			continue
		}
		if r.Table != nil {
			r.Table.AddRx(key, uint64(len(frame)))
		}
		if err := r.Inject(frame); err != nil {
			r.mu.Lock()
			r.drop(key)
			r.mu.Unlock()
			return
		}
	}
}

// Sweep closes sessions silent for longer than idle and drops their host sockets.
func (r *UDPRelay) Sweep(now time.Time, idle time.Duration) {
	if idle <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, sess := range r.sessions {
		if now.Sub(sess.lastSeen) > idle {
			r.drop(key)
			if r.Table != nil {
				r.Table.Close(key)
			}
		}
	}
}

// drop closes and forgets one session. Callers hold r.mu.
func (r *UDPRelay) drop(key FlowKey) {
	if sess := r.sessions[key]; sess != nil {
		_ = sess.host.Close()
		delete(r.sessions, key)
	}
}

func (r *UDPRelay) key(guestIP netip.Addr, guestPort uint16, peer netip.Addr, peerPort uint16) FlowKey {
	return FlowKey{Proto: ProtoUDP, LocalIP: guestIP, LocalPort: guestPort, RemoteIP: peer, RemotePort: peerPort}
}
