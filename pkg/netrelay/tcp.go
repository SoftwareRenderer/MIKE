package netrelay

import (
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// The TCP plane terminates the guest's connection as its server and re-originates toward the host
// as its client — a stream proxy, not a per-packet forwarder. The relay assigns what it injects
// (its own ISN), re-sends what the guest has not acknowledged, owns its unacked buffer, and closes
// loudly rather than going quiet.

const (
	// tcpConnCap bounds simultaneous proxied connections per container.
	tcpConnCap = 512
	// tcpPendingCap bounds host-to-guest bytes held per connection. The pump throttles below it
	// so a stalled guest back-pressures the host through TCP's own flow control; the cap is the
	// last bound, and a connection that still reaches it is reset rather than grown.
	tcpPendingCap = 512 << 10
	// tcpRTO is the retransmit interval for injected data the guest has not acknowledged. The
	// SEQPACKET write is lossless toward the guest, but runsc's own backlog can drop a frame.
	tcpRTO = time.Second
	// tcpInflightCap bounds the unacknowledged injected bytes per connection. gVisor advertises
	// a scaled window (65535<<7) larger than its proxy link admits; flooding past that drops
	// segments with no duplicate ack and no SACK, recovering only on the retransmit timeout.
	// 256 KB sits above the guest's real receive buffer and below its silent-drop point.
	tcpInflightCap = 256 << 10
	// pumpThrottle is how long the host reader sleeps while its inject queue is above half the
	// pending cap.
	pumpThrottle = 250 * time.Microsecond
	// tcpIdleCap forces a silent connection down: no progress in either direction for this long
	// and the relay stops holding its state.
	tcpIdleCap    = 5 * time.Minute
	tcpDefaultMSS = 1440
)

// HostStreamConn is the host-side stream seam.
type HostStreamConn interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

// TCPRelay proxies guest TCP connections through the policy.
type TCPRelay struct {
	// Decide answers whether (ip, port) may be dialled; called before the host connect().
	Decide func(ip netip.Addr, port uint16) bool
	// Inject submits one raw IPv4 frame to the guest.
	Inject func(frame []byte) error
	// Table is the flow ledger; nil is a pure relay.
	Table *Table
	// DialTCP opens the host-side stream; injectable for tests.
	DialTCP func(addr netip.AddrPort) (HostStreamConn, error)

	conns   map[FlowKey]*tcpConn
	nowFunc func() time.Time
	// mu guards the conns map and every tcpConn field. Its takers are the dispatcher (HandleGuest,
	// Sweep), the dial goroutines and the per-connection pumps.
	mu sync.Mutex
}

// tcpConn is one proxied connection; every field is guarded by TCPRelay.mu.
type tcpConn struct {
	key      FlowKey
	host     HostStreamConn
	state    string
	isn      uint32 // our sequence space toward the guest
	sndNxt   uint32
	rcvNxt   uint32
	unacked  []byte // injected data awaiting guest acknowledgement, oldest first
	pending  []byte // host data awaiting injection
	preDial  []byte // guest data that arrived while the host dial was still in flight
	base     uint32 // sequence of unacked[0]
	window   uint32 // the guest's last advertised window, window scale applied
	scale    uint8  // the window scale option from the guest's SYN
	mss      int
	lastSend time.Time
	lastAny  time.Time
	closed   bool
}

const (
	stateSynth   = "synth" // host dial in flight
	stateOpen    = "open"
	stateFinSent = "finsent" // our FIN injected, awaiting its ack
)

// NewTCPRelay returns an empty plane.
func NewTCPRelay() *TCPRelay {
	return &TCPRelay{conns: map[FlowKey]*tcpConn{}, nowFunc: time.Now}
}

func (r *TCPRelay) now() time.Time {
	if r.nowFunc != nil {
		return r.nowFunc()
	}
	return time.Now()
}

// HandleGuest takes one validated IPv4 packet carrying TCP, non-fragment, and its frame length.
func (r *TCPRelay) HandleGuest(p Packet, frameLen int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tcp, ok := ParseTCP(p.Payload)
	if !ok {
		return
	}
	key := FlowKey{Proto: ProtoTCP, LocalIP: p.Src, LocalPort: tcp.Src, RemoteIP: p.Dst, RemotePort: tcp.Dst}
	c := r.conns[key]

	switch {
	case tcp.Flags&TCPSyn != 0 && c == nil:
		r.open(key, p, tcp)
		return
	case c == nil:
		// A segment for a connection that does not exist (late FIN after a reset, or a guest
		// reusing a tuple we already dropped): answer RST so the guest's stack stops.
		if tcp.Flags&TCPRst == 0 {
			r.injectTCP(key, tcp.Seq+1, tcp.Ack, TCPRst|TCPAck, 0, nil)
		}
		return
	}

	now := r.now()
	c.lastAny = now
	// The 16-bit window field is a mantissa; without the SYN's scale option applied, a real
	// guest's 512 KB receive buffer reads as 2.8 KB.
	c.window = uint32(tcp.Window) << c.scale
	// Payload bytes are counted once, whatever the state.
	if len(tcp.Data) > 0 && r.Table != nil {
		r.Table.AddTx(key, uint64(frameLen))
	}

	if tcp.Flags&TCPRst != 0 {
		r.close(c, true)
		return
	}
	if tcp.Flags&TCPSyn != 0 {
		return // duplicate SYN on a live connection: ignored; the guest's retransmit hits the same path
	}

	// In-order data, or a retransmission we already consumed: either way the guest must see our
	// ack, and only in-order bytes reach the host.
	if tcp.Flags&TCPAck != 0 {
		r.ackUnacked(c, tcp.Ack)
		if c.state == stateFinSent && tcp.Ack == c.sndNxt {
			r.close(c, false) // our FIN is acknowledged: the connection is finished
			return
		}
	}
	switch {
	case len(tcp.Data) > 0 && tcp.Seq == c.rcvNxt:
		if c.host != nil {
			if _, err := c.host.Write(tcp.Data); err != nil {
				r.close(c, true)
				return
			}
		} else {
			// The host dial has not answered. These bytes are already acknowledged, so the guest
			// will not resend them; dial() hands them over when the socket lands.
			if len(c.preDial)+len(tcp.Data) > tcpPendingCap {
				r.close(c, true)
				return
			}
			c.preDial = append(c.preDial, tcp.Data...)
		}
		c.rcvNxt += uint32(len(tcp.Data))
		r.ackFrom(c)
	case len(tcp.Data) > 0:
		// Out of order or a duplicate: re-assert our rcvNxt so the guest retransmits correctly.
		r.ackFrom(c)
	case tcp.Flags&TCPFin != 0:
		if tcp.Seq == c.rcvNxt {
			c.rcvNxt++
		}
		if hw, ok := c.host.(interface{ CloseWrite() error }); ok {
			_ = hw.CloseWrite()
		}
		r.flushPending(c)
		r.sendFIN(c)
	}
	// A window opening with data waiting gets one flush attempt.
	if tcp.Window > 0 && len(c.pending) > 0 {
		r.flushPending(c)
	}
}

// open judges the SYN, starts the host dial, and holds the connection until the dial answers. The
// guest's SYN is never forwarded — this side's SYN/ACK is the relay's own.
func (r *TCPRelay) open(key FlowKey, p Packet, tcp TCPHeader) {
	if r.Decide != nil && !r.Decide(p.Dst, tcp.Dst) {
		if r.Table != nil {
			r.Table.Block(p.Dst, tcp.Dst)
		}
		r.injectTCP(key, tcp.Seq+1, tcp.Ack, TCPRst|TCPAck, 0, nil)
		return
	}
	if len(r.conns) >= tcpConnCap {
		r.injectTCP(key, tcp.Seq+1, tcp.Ack, TCPRst|TCPAck, 0, nil)
		return
	}
	c := &tcpConn{
		key: key, state: stateSynth,
		isn:     nextISN(),
		mss:     mssFromOptions(tcp.Options),
		scale:   scaleFromOptions(tcp.Options),
		lastAny: r.now(),
	}
	c.window = uint32(tcp.Window) << c.scale // the window field is scaled on every segment, the SYN included
	c.sndNxt = c.isn
	c.rcvNxt = tcp.Seq + 1
	r.conns[key] = c
	go r.dial(key, c)
}

func (r *TCPRelay) dial(key FlowKey, c *tcpConn) {
	dial := r.DialTCP
	if dial == nil {
		dial = dialTCPDefault
	}
	host, err := dial(netip.AddrPortFrom(c.key.RemoteIP, c.key.RemotePort))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conns[key] != c || c.closed {
		return // superseded or torn down while dialling
	}
	if err != nil {
		delete(r.conns, key)
		r.injectTCP(key, c.rcvNxt, c.sndNxt, TCPRst|TCPAck, 0, nil)
		return
	}
	c.host = host
	// Guest bytes that raced the dial go first, in the order the guest sent them. The write is
	// bounded by tcpPendingCap on a fresh socket, so holding the lock across it is accepted.
	if len(c.preDial) > 0 {
		if _, werr := host.Write(c.preDial); werr != nil {
			delete(r.conns, key)
			host.Close()
			r.injectTCP(key, c.rcvNxt, c.sndNxt, TCPRst|TCPAck, 0, nil)
			return
		}
		c.preDial = nil
	}
	c.state = stateOpen
	r.injectTCP(key, c.rcvNxt, c.sndNxt, TCPSyn|TCPAck, 65535, nil)
	c.sndNxt++ // the SYN/ACK consumes one sequence number
	go r.pump(key, c)
}

// pump drains the host socket into the guest. pending is appended only by the pump and drained
// only by flushPending, which the pump calls after appending and the dispatcher after window
// updates and acks — never both at once for the same bytes.
func (r *TCPRelay) pump(key FlowKey, c *tcpConn) {
	buf := make([]byte, 16<<10)
	for {
		r.mu.Lock()
		busy := len(c.pending) >= tcpPendingCap/2
		r.mu.Unlock()
		if busy {
			// Reading more would only push the queue toward the cap; pausing lets TCP's own flow
			// control back-pressure the host instead.
			time.Sleep(pumpThrottle)
			continue
		}
		_ = c.host.SetDeadline(time.Now().Add(30 * time.Second))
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
			r.flushPending(c)
		}
		if err != nil {
			if err == io.EOF {
				r.flushPending(c)
				r.sendFIN(c)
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

// flushPending injects up to the guest's advertised window of queued host data.
func (r *TCPRelay) flushPending(c *tcpConn) {
	for len(c.pending) > 0 && c.state == stateOpen {
		inflight := uint32(len(c.unacked))
		allowed := int(c.window) - int(inflight)
		if room := tcpInflightCap - int(inflight); room < allowed {
			allowed = room
		}
		if allowed <= 0 {
			return // the guest asked us to stop; retransmit timers keep the data alive
		}
		n := min(allowed, c.mss, len(c.pending))
		seg := append([]byte(nil), c.pending[:n]...)
		c.pending = c.pending[n:]
		r.injectTCP(c.key, c.rcvNxt, c.sndNxt, TCPAck|TCPPsh, advertise(c.window), seg)
		c.unacked = append(c.unacked, seg...)
		c.sndNxt += uint32(n)
		if len(c.unacked) == n {
			// base is the sequence of unacked[0], set after the increment: the segment carries
			// the number this side just consumed.
			c.base = c.sndNxt - uint32(n)
		}
		c.lastSend = r.now()
	}
}

// ackUnacked drops acknowledged bytes from the retransmit buffer.
func (r *TCPRelay) ackUnacked(c *tcpConn, ack uint32) {
	if c.base == 0 || len(c.unacked) == 0 {
		return
	}
	acked := int(ack - c.base)
	if acked <= 0 || acked > len(c.unacked) {
		return // an ack ahead of our data is a guest error; the buffer stays
	}
	c.unacked = c.unacked[acked:]
	if len(c.unacked) == 0 {
		c.base = 0
	} else {
		c.base += uint32(acked)
	}
	if c.state == stateFinSent && len(c.unacked) == 0 {
		r.close(c, false)
	}
}

func (r *TCPRelay) ackFrom(c *tcpConn) {
	r.injectTCP(c.key, c.rcvNxt, c.sndNxt, TCPAck, advertise(c.window), nil)
}

func (r *TCPRelay) sendFIN(c *tcpConn) {
	if c.state == stateFinSent {
		return
	}
	r.injectTCP(c.key, c.rcvNxt, c.sndNxt, TCPFin|TCPAck, advertise(c.window), nil)
	c.sndNxt++ // the FIN consumes a sequence number
	c.state = stateFinSent
	c.lastSend = r.now()
}

// Sweep runs the plane's timers: retransmit unacked data older than the RTO, and force idle
// connections down. The server tick calls it beside the UDP sweep.
func (r *TCPRelay) Sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, c := range r.conns {
		if c.closed {
			continue
		}
		if now.Sub(c.lastAny) > tcpIdleCap {
			r.close(c, true)
			continue
		}
		if len(c.unacked) > 0 && now.Sub(c.lastSend) > tcpRTO {
			// Resend the unacked run in MSS segments; the guest's stack deduplicates by sequence.
			data := append([]byte(nil), c.unacked...)
			base := c.base
			for len(data) > 0 {
				n := min(c.mss, len(data))
				r.injectTCP(key, c.rcvNxt, base, TCPAck|TCPPsh, advertise(c.window), data[:n])
				base += uint32(n)
				data = data[n:]
			}
			c.lastSend = now
		} else if len(c.pending) > 0 {
			r.flushPending(c)
		}
	}
}

// close tears the connection down. reset sends RST to the guest; a clean close has already sent
// its FIN and simply stops.
func (r *TCPRelay) close(c *tcpConn, reset bool) {
	if c.closed {
		return
	}
	c.closed = true
	if c.host != nil {
		_ = c.host.Close()
	}
	if reset {
		r.injectTCP(c.key, c.rcvNxt, c.sndNxt, TCPRst|TCPAck, 0, nil)
	}
	delete(r.conns, c.key)
	if r.Table != nil {
		r.Table.Close(c.key)
	}
}

// injectTCP builds and submits one IPv4/TCP frame toward the guest. Ports and addresses are read
// back from the flow key, whose guest side is the destination and host side the source.
func (r *TCPRelay) injectTCP(key FlowKey, ack, seq uint32, flags byte, window uint16, payload []byte) {
	l4, ok := BuildTCP(key.RemotePort, key.LocalPort, key.RemoteIP, key.LocalIP, seq, ack, flags, window, payload)
	if !ok {
		return
	}
	frame, ok := BuildIPv4Reply(key.RemoteIP, key.LocalIP, ProtoTCP, l4)
	if !ok {
		return
	}
	if r.Table != nil && len(payload) > 0 && flags&TCPRst == 0 {
		r.Table.AddRx(key, uint64(len(frame)))
	}
	_ = r.Inject(frame)
}

func dialTCPDefault(addr netip.AddrPort) (HostStreamConn, error) {
	return net.DialTCP("tcp", nil, net.TCPAddrFromAddrPort(addr))
}

// advertise clamps an advertised window into the 16-bit field; a scaled guest window beyond the
// field's reach is sent as the maximum the wire can carry.
func advertise(w uint32) uint16 {
	if w > 65535 {
		return 65535
	}
	return uint16(w)
}

// scaleFromOptions reads the window scale option (kind 3) from a guest SYN, clamped to the
// protocol's maximum of 14.
func scaleFromOptions(opts []byte) uint8 {
	for len(opts) > 0 {
		switch opts[0] {
		case 0:
			return 0
		case 1:
			opts = opts[1:]
			continue
		}
		if len(opts) < 2 {
			return 0
		}
		if opts[0] == 3 && opts[1] == 3 && len(opts) >= 3 {
			return min(opts[2], 14)
		}
		opts = opts[int(opts[1]):]
	}
	return 0
}

// nextISN draws a per-connection initial sequence number; a time- and counter-derived value keeps
// tuple reuse from replaying old segments.
func nextISN() uint32 {
	return uint32(time.Now().UnixNano()>>8) ^ uint32(isnCounter.Add(1))
}

var isnCounter atomic.Uint64

// mssFromOptions reads the MSS option (kind 2) from a guest SYN's options, or the default. The
// relay advertises none: its own segments are bounded by this value, the guest's by its own stack.
func mssFromOptions(opts []byte) int {
	for i := 0; i+4 <= len(opts); {
		switch opts[i] {
		case 0: // End of options
			return tcpDefaultMSS
		case 1: // No-op
			i++
		case 2: // MSS
			if opts[i+1] == 4 {
				m := int(opts[i+2])<<8 | int(opts[i+3])
				if m >= 88 {
					return m
				}
			}
			i += int(opts[i+1])
		default:
			if opts[i+1] < 2 {
				return tcpDefaultMSS
			}
			i += int(opts[i+1])
		}
	}
	return tcpDefaultMSS
}
