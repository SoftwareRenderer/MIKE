package netrelay

import (
	"net/netip"
	"slices"
	"sync"
	"time"
)

// The ledger behind the panel. Every packet the relay passes increments exactly one flow record and
// the run totals at the same instant, so a flow that opens, transfers and closes between two pushes
// is still whole in the totals. Direction is named from the guest: Rx is what the guest received
// (the NetFlow contract, docs/sandbox-runtime.md).
const (
	// openFlowCap bounds live flows; past it new flows are still metered into the totals but only
	// counted in overflowOpen, which the panel push reports as its own bound.
	openFlowCap = 2048
	// closedFlowCap bounds the closed history; the oldest closed flows leave the list, never the
	// totals, so truncation drops the stalest rows rather than a whole peer's bytes.
	closedFlowCap = 256
)

// FlowKey identifies one flow. A listener that sends and receives nothing never appears: keys are
// created on the first byte, never on a bind.
type FlowKey struct {
	Proto      byte
	LocalIP    netip.Addr
	LocalPort  uint16
	RemoteIP   netip.Addr
	RemotePort uint16
}

// Flow is the panel-visible record of one flow.
type Flow struct {
	Key       FlowKey
	State     string // "open" or "closed"
	Host      string // the name the guest resolved this address to, display-only
	RxBytes   uint64
	TxBytes   uint64
	FirstSeen time.Time
	LastSeen  time.Time
}

// Blocked is one refused destination and protocol with its repeat count.
type Blocked struct {
	Proto byte
	Dest  string
	Host  string
	TS    time.Time
	Count uint64
}

type blockedKey struct {
	proto byte
	dest  string
}

// Table is the container's whole flow ledger: open flows, closed history, refusals, and the totals
// that outlive every cap. It is safe for concurrent use; the relay's planes and the push goroutine
// are its only two writers/readers.
type Table struct {
	// Now is injectable so tests hold the clock; nil means time.Now.
	Now func() time.Time

	open      map[FlowKey]*Flow
	closed    []*Flow
	closedIdx map[FlowKey]*Flow
	blocked   map[blockedKey]*Blocked
	// labels maps a remote address to the name the container's resolver saw, from the relay's own
	// DNS path.
	labels map[netip.Addr]string

	rxTotal, txTotal uint64
	overflowOpen     uint64

	// mu guards every field above: the dispatcher writes flows, the plane goroutines meter
	// answers, and the child's push reads the snapshot.
	mu sync.Mutex
}

// NewTable returns an empty ledger.
func NewTable() *Table {
	return &Table{
		open:      map[FlowKey]*Flow{},
		closedIdx: map[FlowKey]*Flow{},
		blocked:   map[blockedKey]*Blocked{},
		labels:    map[netip.Addr]string{},
	}
}

func (t *Table) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// AddTx counts n bytes the guest sent toward key's peer; AddRx counts n bytes the guest received
// from it. Both create the flow on first use — a flow exists when bytes move, not when a socket is
// born — and refresh LastSeen. An open-flow table at its cap meters the bytes into the totals and
// reports the entry overflow rather than losing the measurement.
func (t *Table) AddTx(key FlowKey, n uint64) { t.add(key, n, false) }
func (t *Table) AddRx(key FlowKey, n uint64) { t.add(key, n, true) }

func (t *Table) add(key FlowKey, n uint64, rx bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n == 0 {
		return
	}
	now := t.now()
	if rx {
		t.rxTotal += n
	} else {
		t.txTotal += n
	}
	f := t.open[key]
	if f == nil {
		if t.closedIdx[key] != nil {
			// The same peer resumed after closing: the closed row is superseded by a fresh open
			// row rather than being edited — the panel shows each life of a tuple separately.
			delete(t.closedIdx, key)
			t.closed = removeFlow(t.closed, key)
		}
		if len(t.open) >= openFlowCap {
			t.overflowOpen++
			return
		}
		f = &Flow{Key: key, State: "open", FirstSeen: now}
		// A flow to an address the resolver already named is born with its name.
		f.Host = t.labels[key.RemoteIP]
		t.open[key] = f
	}
	f.LastSeen = now
	if rx {
		f.RxBytes += n
	} else {
		f.TxBytes += n
	}
}

// SetHost attaches the relay's DNS label to a flow's remote address; later flows to the same
// address inherit it. The container's own resolver is the only naming source; there are no reverse
// lookups.
func (t *Table) SetHost(addr netip.Addr, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if name == "" {
		return
	}
	if _, known := t.labels[addr]; !known && len(t.labels) >= hostLabelCap {
		return // the label is display text; the cap refuses growth, never the bytes
	}
	t.labels[addr] = name
	for k, f := range t.open {
		if k.RemoteIP == addr && f.Host == "" {
			f.Host = name
		}
	}
	for _, f := range t.closed {
		if f.Key.RemoteIP == addr && f.Host == "" {
			f.Host = name
		}
	}
}

// Close moves an open flow into the closed history with its final counters. Closing a flow that is
// not open is a no-op: the UDP idle sweep and the TCP teardown can race, and the first to arrive
// owns the row.
func (t *Table) Close(key FlowKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeLocked(key)
}

func (t *Table) closeLocked(key FlowKey) {
	f := t.open[key]
	if f == nil {
		return
	}
	delete(t.open, key)
	f.State = "closed"
	// Oldest-first eviction keeps the freshest rows; the totals already contain the evicted bytes.
	t.closed = append(t.closed, f)
	t.closedIdx[key] = f
	for len(t.closed) > closedFlowCap {
		oldest := t.closed[0]
		t.closed = t.closed[1:]
		if t.closedIdx[oldest.Key] == oldest {
			delete(t.closedIdx, oldest.Key)
		}
	}
}

// CloseIdle closes open flows untouched for older than idle. The UDP lane calls it on its sweep;
// the TCP lane tracks its own state and needs no idle rule beyond its timeouts.
func (t *Table) CloseIdle(idle time.Duration) {
	if idle <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cutoff := t.now().Add(-idle)
	for key, f := range t.open {
		if f.LastSeen.Before(cutoff) {
			t.closeLocked(key)
		}
	}
}

// Block records one refusal and folds repeats by destination and protocol.
func (t *Table) Block(proto byte, dest netip.Addr, port uint16) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := dest.String()
	if port != 0 {
		key = netip.AddrPortFrom(dest, port).String()
	}
	id := blockedKey{proto: proto, dest: key}
	now := t.now()
	b := t.blocked[id]
	if b == nil {
		b = &Blocked{Proto: proto, Dest: key, Host: t.labels[dest], TS: now}
		t.blocked[id] = b
	}
	b.Count++
	b.TS = now
}

// Snapshot renders the ledger for one push. Open rows come first-seen first; closed rows come
// last-activity first, newest at the head, so a display that truncates the tail drops the oldest
// closed row and never a whole peer's bytes.
func (t *Table) Snapshot() (open []Flow, closed []Flow, blocked []Blocked, rxTotal, txTotal, overflowOpen uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rxTotal, txTotal, overflowOpen = t.rxTotal, t.txTotal, t.overflowOpen
	for _, f := range t.open {
		cp := *f
		open = append(open, cp)
	}
	slices.SortFunc(open, func(a, b Flow) int { return a.FirstSeen.Compare(b.FirstSeen) })
	closed = make([]Flow, 0, len(t.closed))
	for _, f := range t.closed {
		cp := *f
		closed = append(closed, cp)
	}
	slices.SortStableFunc(closed, func(a, b Flow) int { return b.LastSeen.Compare(a.LastSeen) })
	for _, b := range t.blocked {
		blocked = append(blocked, *b)
	}
	slices.SortFunc(blocked, func(a, b Blocked) int { return a.TS.Compare(b.TS) })
	return open, closed, blocked, rxTotal, txTotal, overflowOpen
}

// hostLabelCap bounds the label map, enforced in SetHost: a per-container run is short, and the
// cap refusing growth is the bound that matters.
const hostLabelCap = 512

// removeFlow drops the closed row with key, preserving order.
func removeFlow(list []*Flow, key FlowKey) []*Flow {
	out := list[:0]
	for _, f := range list {
		if f.Key != key {
			out = append(out, f)
		}
	}
	return out
}
