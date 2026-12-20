package netrelay

import "time"

// The per-connection sequence core both TCP planes share: one host↔guest stream is tracked the
// same way whether the guest opened it (tcp.go) or the host did (inbound.go). The core owns the
// send/receive sequence spaces, the retransmit buffer, the inject queue, and the flow-control
// window; the owning plane supplies the segment injector (which knows the addresses) and does the
// teardown, which differs per plane.

// injectFunc submits one segment of one connection's stream toward the guest. seq and ack are the
// core's current numbers; the plane turns them into a frame.
type injectFunc func(flags byte, seq, ack uint32, window uint16, payload []byte)

// tcpCore is the sequence-tracking half of one proxied connection. Every field is guarded by the
// owning plane's mutex.
type tcpCore struct {
	nowFunc  func() time.Time
	state    string
	isn      uint32 // our sequence space toward the guest
	sndNxt   uint32
	rcvNxt   uint32
	unacked  []byte // injected data awaiting guest acknowledgement, oldest first
	pending  []byte // host data awaiting injection
	base     uint32 // sequence of unacked[0]
	window   uint32 // the guest's last advertised window, window scale applied
	scale    uint8  // the window scale option from the guest's SYN
	mss      int
	lastSend time.Time
	lastAny  time.Time
	closed   bool
}

// flush injects up to the guest's advertised window of queued host data.
func (c *tcpCore) flush(inject injectFunc) {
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
		inject(TCPAck|TCPPsh, c.sndNxt, c.rcvNxt, advertise(c.window), seg)
		c.unacked = append(c.unacked, seg...)
		c.sndNxt += uint32(n)
		if len(c.unacked) == n {
			// base is the sequence of unacked[0], set after the increment: the segment carries
			// the number this side just consumed.
			c.base = c.sndNxt - uint32(n)
		}
		c.lastSend = c.stamp()
	}
}

// ackUnacked drops acknowledged bytes from the retransmit buffer and reports whether that buffer
// is now empty while our FIN is in flight — the caller owns the close that follows.
func (c *tcpCore) ackUnacked(ack uint32) (finComplete bool) {
	if c.base == 0 || len(c.unacked) == 0 {
		return false
	}
	acked := int(ack - c.base)
	if acked <= 0 || acked > len(c.unacked) {
		return false // an ack ahead of our data is a guest error; the buffer stays
	}
	c.unacked = c.unacked[acked:]
	if len(c.unacked) == 0 {
		c.base = 0
	} else {
		c.base += uint32(acked)
	}
	return c.state == stateFinSent
}

func (c *tcpCore) ack(inject injectFunc) {
	inject(TCPAck, c.sndNxt, c.rcvNxt, advertise(c.window), nil)
}

func (c *tcpCore) sendFIN(inject injectFunc) {
	if c.state == stateFinSent {
		return
	}
	inject(TCPFin|TCPAck, c.sndNxt, c.rcvNxt, advertise(c.window), nil)
	c.sndNxt++ // the FIN consumes a sequence number
	c.state = stateFinSent
	c.lastSend = c.stamp()
}

// retransmit resends the unacked run after the RTO, or flushes what the guest's window had
// blocked. It reports whether it sent anything, so an idle sweep can still force the connection
// down when nothing moved.
func (c *tcpCore) retransmit(inject injectFunc, now time.Time) {
	if len(c.unacked) > 0 && now.Sub(c.lastSend) > tcpRTO {
		// Resend the unacked run in MSS segments; the guest's stack deduplicates by sequence.
		data := append([]byte(nil), c.unacked...)
		base := c.base
		for len(data) > 0 {
			n := min(c.mss, len(data))
			inject(TCPAck|TCPPsh, base, c.rcvNxt, advertise(c.window), data[:n])
			base += uint32(n)
			data = data[n:]
		}
		c.lastSend = now
	} else if len(c.pending) > 0 {
		c.flush(inject)
	}
}

// stamp reads the plane clock. The owning plane sets the clock on the core (nowFunc) so tests hold
// one fake time for both directions.
func (c *tcpCore) stamp() time.Time {
	if c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}
