package netrelay

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The inbound plane is the relay's accept-and-map: the host side of a published port is accepted
// here and re-originated toward the guest as a stream proxy — the mirror of tcp.go, which
// terminates the guest's connection and dials the host. The guest always answers
// (GuestAddr, ContainerPort); the relay always appears to it as RelayPeerAddr, so the guest never
// sees the real client on the wire and never dials the synthetic address back. The real client
// address is what the ledger row names, because the row is the operator's record, not the wire.
//
// Inbound is not judged by Decide: the allow-list governs where the container reaches, and a
// published port is the operator's own grant, carried in the project's Forward ports. UDP has no
// inbound plane; a published UDP port would be a door with no doorkeeper.

var (
	// GuestAddr is the address the pinned runsc gives the container's primary NIC on the proxy
	// link; the guest's own resolver is configured beside it (169.254.1.1). The relay learns the
	// address from the guest's first frame and dials that instead, so a runtime that ever stops
	// sharing this constant costs late connections a re-dial, never a silent drop.
	GuestAddr = netip.MustParseAddr("192.168.1.76")
	// RelayPeerAddr is the single address every inbound connection appears from toward the
	// guest. It sits beside the resolver in link-local space, which the container's own stack has
	// no reason to dial, so a guest-initiated flow can never collide with an inbound tuple.
	RelayPeerAddr = netip.MustParseAddr("169.254.1.2")
	// GuestResolverAddr is the nameserver the pinned runsc hands the guest; the relay's DNS
	// service answers it. Excluded from the guest-address observation so a frame wearing the
	// resolver's address — the relay's own, or a forgery — never becomes the dial target.
	GuestResolverAddr = netip.MustParseAddr("169.254.1.1")
)

const (
	// inboundConnCap bounds simultaneous proxied inbound connections per container.
	inboundConnCap = 128
	// tcpSynMaxRetries is how often the SYN is re-injected before the host socket is given up
	// on: ten RTOs cover the container's boot, during which the kernel backlog holds the client.
	tcpSynMaxRetries = 10
	// inboundEphemeral is where substituted wire-peer ports start cycling.
	inboundEphemeral = 49152
)

// ForwardSpec is one published port: a host bind address and port mapped to a container port, all
// TCP. HostPort 0 means "bind any free port" and the child reports the answer in its ready event.
type ForwardSpec struct {
	HostIP        string `json:"host_ip,omitempty"`
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port"`
}

// ParseForwardSpec reads `hostIP:hostPort:containerPort`; an empty hostIP binds every interface.
// The split scans from the right so an IPv6 hostIP keeps its own colons.
func ParseForwardSpec(s string) (ForwardSpec, error) {
	i := strings.LastIndex(s, ":")
	if i <= 0 || i == len(s)-1 {
		return ForwardSpec{}, fmt.Errorf("forward %q: want hostIP:hostPort:containerPort", s)
	}
	rest, container := s[:i], s[i+1:]
	j := strings.LastIndex(rest, ":")
	if j < 0 {
		return ForwardSpec{}, fmt.Errorf("forward %q: want hostIP:hostPort:containerPort", s)
	}
	hostIP, host := rest[:j], rest[j+1:]
	cp, err := strconv.Atoi(container)
	if err != nil || cp < 1 || cp > 65535 {
		return ForwardSpec{}, fmt.Errorf("forward %q: container port %q is out of range", s, container)
	}
	// hostPort 0 is the bind-an-ephemeral answer.
	hp, err := strconv.Atoi(host)
	if err != nil || hp < 0 || hp > 65535 {
		return ForwardSpec{}, fmt.Errorf("forward %q: host port %q is out of range", s, host)
	}
	if hostIP != "" {
		a, err := netip.ParseAddr(hostIP)
		if err != nil || a.Zone() != "" {
			return ForwardSpec{}, fmt.Errorf("forward %q: host address %q is not an IP address", s, hostIP)
		}
		hostIP = a.String()
	}
	return ForwardSpec{HostIP: hostIP, HostPort: hp, ContainerPort: cp}, nil
}

func (f ForwardSpec) String() string {
	return fmt.Sprintf("%s:%d:%d", f.HostIP, f.HostPort, f.ContainerPort)
}

// InboundTCPRelay carries every published port's host side into the guest.
type InboundTCPRelay struct {
	// Inject submits one raw IPv4 frame to the guest.
	Inject func(frame []byte) error
	// Table is the flow ledger; nil is a pure relay.
	Table *Table
	// Target answers the address to dial toward the guest (the observed one once the guest has
	// spoken, GuestAddr until then). Nil dials GuestAddr.
	Target func() netip.Addr

	conns   map[FlowKey]*inboundConn
	used    map[uint16]bool
	next    uint16
	nowFunc func() time.Time
	// overflowInbound counts accepted sockets refused at the connection cap — a refused preview
	// must report itself.
	overflowInbound uint64
	// mu guards the conns map and every inboundConn field. Its takers are the dispatcher
	// (HandleGuest, Sweep), the accept path, and the per-connection pumps.
	mu sync.Mutex
}

// inboundConn is one proxied inbound connection; every field is guarded by InboundTCPRelay.mu.
type inboundConn struct {
	tcpCore
	key           FlowKey // the ledger row: guest tuple, real host peer
	guest         netip.Addr
	peerPort      uint16 // the wire-peer port beside RelayPeerAddr
	containerPort uint16
	host          net.Conn
	synTries      int
}

// NewInboundTCPRelay returns an empty plane.
func NewInboundTCPRelay() *InboundTCPRelay {
	return &InboundTCPRelay{
		conns:   map[FlowKey]*inboundConn{},
		used:    map[uint16]bool{},
		next:    inboundEphemeral,
		nowFunc: time.Now,
	}
}

func (r *InboundTCPRelay) now() time.Time {
	if r.nowFunc != nil {
		return r.nowFunc()
	}
	return time.Now()
}

func (r *InboundTCPRelay) target() netip.Addr {
	if r.Target != nil {
		if a := r.Target(); a.IsValid() {
			return a
		}
	}
	return GuestAddr
}

// Accept adopts one host socket accepted on a published port and active-opens the guest half.
// host is closed by the plane from here on.
func (r *InboundTCPRelay) Accept(host net.Conn, containerPort int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.conns) >= inboundConnCap {
		r.overflowInbound++
		_ = host.Close()
		return
	}
	ta, ok := host.RemoteAddr().(*net.TCPAddr)
	if !ok {
		_ = host.Close()
		return
	}
	peerAddr, ok := netip.AddrFromSlice(ta.IP)
	if !ok {
		_ = host.Close()
		return
	}
	peerAddr = peerAddr.Unmap()
	if !peerAddr.Is4() {
		// v1 carries IPv4 on the link; an IPv6 client has no guest-side tuple to speak as.
		_ = host.Close()
		return
	}
	real := netip.AddrPortFrom(peerAddr, uint16(ta.Port))
	c := &inboundConn{
		nowFunc: r.nowFunc,
		state:   stateSynth,
		isn:     nextISN(),
		mss:     tcpDefaultMSS,
		window:  65535,
		lastAny: r.now(),
		key: FlowKey{
			Proto: ProtoTCP, LocalIP: r.target(), LocalPort: uint16(containerPort),
			RemoteIP: real.Addr(), RemotePort: real.Port(),
		},
		guest:         r.target(),
		containerPort: uint16(containerPort),
		host:          host,
	}
	c.sndNxt = c.isn
	c.peerPort = r.takePeerPort(real.Port())
	if c.peerPort == 0 {
		// Every wire-peer port is live: refuse the socket rather than share a tuple with a
		// connection the guest would merge into one.
		r.overflowInbound++
		_ = host.Close()
		return
	}
	r.conns[r.wireKey(c)] = c
	r.injectConn(c, TCPSyn, c.sndNxt, 0, 65535, nil)
	c.sndNxt++ // the SYN consumes one sequence number
	go r.pump(r.wireKey(c), c)
}

// wireKey is the tuple the guest half speaks; the ledger key beside it names the real peer.
func (r *InboundTCPRelay) wireKey(c *inboundConn) FlowKey {
	return FlowKey{Proto: ProtoTCP, LocalIP: c.guest, LocalPort: c.containerPort, RemoteIP: RelayPeerAddr, RemotePort: c.peerPort}
}

// takePeerPort keeps live inbound tuples distinct on the guest's stack: the real client's
// ephemeral port is the natural wire-peer port, and a collision against a live connection gets a
// substituted one — two different clients can share an ephemeral port.
func (r *InboundTCPRelay) takePeerPort(want uint16) uint16 {
	if want != 0 && !r.used[want] {
		r.used[want] = true
		return want
	}
	for range 1 << 13 {
		p := r.next
		r.next++
		if r.next == 0 {
			r.next = inboundEphemeral
		}
		if !r.used[p] {
			r.used[p] = true
			return p
		}
	}
	return 0 // every port in the range is live; the cap makes this unreachable in practice
}

// HandleGuest takes one validated IPv4 packet whose source is RelayPeerAddr — the dispatcher
// routes guest↔host segments here so the outbound plane never sees (and never RSTs) a proxied
// handshake. A hostile guest can forge that source address; the worst it reaches is a byte stream
// into one of the operator's own preview sockets, which the task's server could have written anyway.
func (r *InboundTCPRelay) HandleGuest(p Packet, frameLen int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tcp, ok := ParseTCP(p.Payload)
	if !ok {
		return
	}
	// The flow key names the guest side local, the same convention the outbound plane's keys use —
	// from either direction the frame is read with the guest as Local.
	key := FlowKey{Proto: ProtoTCP, LocalIP: p.Src, LocalPort: tcp.Src, RemoteIP: p.Dst, RemotePort: tcp.Dst}
	c := r.conns[key]
	if c == nil {
		if tcp.Flags&TCPRst == 0 {
			// Answer the guest side with RST so its stack stops. Whichever end of this frame is
			// the guest, it is the one still talking about a connection the plane forgot.
			guest, guestPort, peerPort := p.Src, tcp.Src, tcp.Dst
			if p.Src == RelayPeerAddr {
				guest, guestPort, peerPort = p.Dst, tcp.Dst, tcp.Src
			}
			r.injectTo(guest, guestPort, peerPort, tcp.Seq+1, tcp.Ack, TCPRst|TCPAck, 0, nil, nil)
		}
		return
	}
	c.lastAny = r.now()
	inj := r.seg(c)

	if tcp.Flags&TCPRst != 0 {
		r.close(c, false) // the guest's half is gone; the host socket just closes
		return
	}
	if c.state == stateSynth {
		if tcp.Flags&(TCPSyn|TCPAck) != TCPSyn|TCPAck {
			return // anything but a SYN/ACK: the retransmit timer keeps trying
		}
		c.rcvNxt = tcp.Seq + 1
		c.scale = scaleFromOptions(tcp.Options)
		c.window = uint32(tcp.Window) << c.scale
		c.state = stateOpen
		c.ack(inj)
		c.flush(inj)
		return
	}

	c.window = uint32(tcp.Window) << c.scale
	if len(tcp.Data) > 0 && r.Table != nil {
		r.Table.AddTx(c.key, uint64(frameLen))
	}
	if tcp.Flags&TCPAck != 0 {
		finComplete := c.ackUnacked(tcp.Ack)
		if c.state == stateFinSent && tcp.Ack == c.sndNxt {
			r.close(c, false)
			return
		}
		if finComplete {
			r.close(c, false)
			return
		}
	}
	switch {
	case len(tcp.Data) > 0 && tcp.Seq == c.rcvNxt:
		if _, err := c.host.Write(tcp.Data); err != nil {
			r.close(c, true)
			return
		}
		c.rcvNxt += uint32(len(tcp.Data))
		c.ack(inj)
	case len(tcp.Data) > 0:
		c.ack(inj)
	case tcp.Flags&TCPFin != 0:
		if tcp.Seq == c.rcvNxt {
			c.rcvNxt++
		}
		if hw, ok := c.host.(interface{ CloseWrite() error }); ok {
			_ = hw.CloseWrite()
		}
		c.flush(inj)
		c.sendFIN(inj)
	}
	if tcp.Window > 0 && len(c.pending) > 0 {
		c.flush(inj)
	}
}

// seg binds the core's inject seam to this connection's wire tuple.
func (r *InboundTCPRelay) seg(c *inboundConn) injectFunc {
	return func(flags byte, seq, ack uint32, window uint16, payload []byte) {
		r.injectConn(c, flags, seq, ack, window, payload)
	}
}

// pump drains the host socket into the guest, mirroring the outbound plane's pump and its caps.
func (r *InboundTCPRelay) pump(key FlowKey, c *inboundConn) {
	buf := make([]byte, 16<<10)
	for {
		r.mu.Lock()
		busy := len(c.pending) >= tcpPendingCap/2
		r.mu.Unlock()
		if busy {
			time.Sleep(pumpThrottle)
			continue
		}
		if d, ok := c.host.(interface{ SetDeadline(time.Time) error }); ok {
			_ = d.SetDeadline(time.Now().Add(30 * time.Second))
		}
		n, err := c.host.Read(buf)
		r.mu.Lock()
		if r.conns[key] != c || c.closed {
			r.mu.Unlock()
			return
		}
		if n > 0 {
			if len(c.pending)+n > tcpPendingCap {
				r.close(c, true)
				r.mu.Unlock()
				return
			}
			c.pending = append(c.pending, buf[:n]...)
			c.flush(r.seg(c))
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.flush(r.seg(c))
				c.sendFIN(r.seg(c))
				r.mu.Unlock()
				return
			}
			r.close(c, true)
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
}

// Sweep drives the plane's timers: the SYN retransmits that cover the container's boot, the
// data retransmits and window flushes shared with the outbound plane, and the idle cap.
func (r *InboundTCPRelay) Sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns {
		if c.closed {
			continue
		}
		if now.Sub(c.lastAny) > tcpIdleCap {
			r.close(c, true)
			continue
		}
		if c.state == stateSynth {
			if c.synTries >= tcpSynMaxRetries {
				// Nobody in the guest is answering: the client gets its socket closed, which
				// reads as a refused connection, and the plane stops holding the tuple.
				r.close(c, false)
				continue
			}
			c.synTries++
			r.injectConn(c, TCPSyn, c.isn, 0, 65535, nil)
			continue
		}
		c.retransmit(r.seg(c), now)
	}
}

// close tears an inbound connection down in both directions. reset sends RST to the guest; a
// guest that already reset or a finished FIN exchange just stops.
func (r *InboundTCPRelay) close(c *inboundConn, reset bool) {
	if c.closed {
		return
	}
	c.closed = true
	_ = c.host.Close()
	if reset {
		r.injectConn(c, TCPRst|TCPAck, c.sndNxt, c.rcvNxt, 0, nil)
	}
	delete(r.conns, r.wireKey(c))
	delete(r.used, c.peerPort)
	if r.Table != nil {
		r.Table.Close(c.key)
	}
}

// injectConn builds and submits one IPv4/TCP frame toward the guest's listening port.
func (r *InboundTCPRelay) injectConn(c *inboundConn, flags byte, seq, ack uint32, window uint16, payload []byte) {
	r.injectTo(c.guest, c.containerPort, c.peerPort, seq, ack, flags, window, payload, &c.key)
}

// injectTo builds and submits one frame from the relay's peer address to the guest's port. The
// meter key is the ledger row of the connection this segment belongs to; nil meters nothing — the
// only nil caller is the RST that stops a half the plane has already forgotten.
func (r *InboundTCPRelay) injectTo(guest netip.Addr, guestPort, peerPort uint16, seq, ack uint32, flags byte, window uint16, payload []byte, key *FlowKey) {
	l4, ok := BuildTCP(peerPort, guestPort, RelayPeerAddr, guest, seq, ack, flags, window, payload)
	if !ok {
		return
	}
	frame, ok := BuildIPv4Reply(RelayPeerAddr, guest, ProtoTCP, l4)
	if !ok {
		return
	}
	if r.Table != nil && key != nil && len(payload) > 0 && flags&TCPRst == 0 {
		r.Table.AddRx(*key, uint64(len(frame)))
	}
	_ = r.Inject(frame)
}

// Count reports the plane's live connections and its cap refusals for the child's ledger push.
func (r *InboundTCPRelay) Count() (conns, overflow uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return uint64(len(r.conns)), r.overflowInbound
}

// ListenForward binds one published port; kept here so the child's bind and the spec's grammar
// have one owner. HostPort 0 binds an ephemeral, which the caller reads back from the listener.
func ListenForward(f ForwardSpec) (net.Listener, error) {
	addr := net.JoinHostPort(f.HostIP, strconv.Itoa(f.HostPort))
	return net.Listen("tcp", addr)
}
