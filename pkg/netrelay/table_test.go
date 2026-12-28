package netrelay

import (
	"fmt"
	"net/netip"
	"testing"
	"time"
)

func key(remote string, proto byte, lp, rp uint16) FlowKey {
	return FlowKey{Proto: proto, LocalIP: netip.MustParseAddr("192.168.1.76"), LocalPort: lp, RemoteIP: netip.MustParseAddr(remote), RemotePort: rp}
}

func fixedClock() (*Table, *time.Time) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	t := NewTable()
	t.Now = func() time.Time { return now }
	return t, &now
}

// TestFlowThatOpensAndClosesInsideOnePushIsStillWhole is dodge 1 closed: bytes are counted when
// they pass, so a flow that never lived across a sample boundary is still in the totals and still
// earns its closed row.
func TestFlowThatOpensAndClosesInsideOnePushIsStillWhole(t *testing.T) {
	tab, now := fixedClock()
	k := key("93.184.216.34", ProtoTCP, 40000, 443)
	tab.AddTx(k, 100)
	*now = now.Add(time.Millisecond)
	tab.AddRx(k, 4000)
	tab.Close(k)

	open, closed, _, rx, tx, overflow := tab.Snapshot()
	if len(open) != 0 {
		t.Errorf("open = %d, want the flow closed", len(open))
	}
	if len(closed) != 1 || closed[0].RxBytes != 4000 || closed[0].TxBytes != 100 {
		t.Errorf("closed = %+v", closed)
	}
	if rx != 4000 || tx != 100 || overflow != 0 {
		t.Errorf("totals rx=%d tx=%d overflow=%d", rx, tx, overflow)
	}
}

// TestListenerProducesNoRow: a socket that merely listens sent and received nothing, so it
// produced no packet and earns no row.
// TestClosedRowsComeNewestFirst is the display contract behind the panel's truncation: closed rows
// arrive last-activity first, so cutting the tail drops the oldest row and never a whole peer's bytes.
func TestClosedRowsComeNewestFirst(t *testing.T) {
	tab, now := fixedClock()
	a := key("93.184.216.34", ProtoTCP, 40000, 443)
	b := key("93.184.216.35", ProtoTCP, 40001, 443)
	tab.AddTx(a, 10)
	tab.Close(a)
	*now = now.Add(time.Minute)
	tab.AddTx(b, 20)
	tab.Close(b)

	_, closed, _, _, _, _ := tab.Snapshot()
	if len(closed) != 2 || closed[0].Key.RemotePort != 443 || closed[0].TxBytes != 20 {
		t.Fatalf("closed = %+v, want b (the newer last activity) first", closed)
	}
	if closed[1].TxBytes != 10 {
		t.Fatalf("closed[1] = %+v, want the older row last", closed[1])
	}
}

func TestListenerProducesNoRow(t *testing.T) {
	tab, _ := fixedClock()
	// Nothing calls Add for a pure listener; an Add of zero is also inert.
	tab.AddTx(key("10.0.0.1", ProtoTCP, 8080, 0), 0)
	open, closed, _, _, _, _ := tab.Snapshot()
	if len(open) != 0 || len(closed) != 0 {
		t.Errorf("a zero-byte flow produced rows: open=%d closed=%d", len(open), len(closed))
	}
}

// TestOpenCapMetersAnyway: the cap bounds rows, never measurement — every byte reaches the totals,
// and the overflow reports itself instead of vanishing.
func TestOpenCapMetersAnyway(t *testing.T) {
	tab, _ := fixedClock()
	for i := range openFlowCap + 10 {
		tab.AddTx(key(fmt.Sprintf("10.9.%d.%d", i/256, i%256), ProtoUDP, uint16(20000+i%1000), 53), 10)
	}
	_, _, _, _, tx, overflow := tab.Snapshot()
	if overflow != 10 {
		t.Errorf("overflow = %d, want 10", overflow)
	}
	if want := uint64((openFlowCap + 10) * 10); tx != want {
		t.Errorf("tx total = %d, want every byte metered (%d)", tx, want)
	}
	open, _, _, _, _, _ := tab.Snapshot()
	if len(open) != openFlowCap {
		t.Errorf("open rows = %d, want the cap (%d)", len(open), openFlowCap)
	}
}

// TestClosedEvictionKeepsTotalsWhole: the closed list is bounded, the totals are not, and the rows
// that leave are the oldest — never a whole peer's bytes.
func TestClosedEvictionKeepsTotalsWhole(t *testing.T) {
	tab, now := fixedClock()
	for i := range closedFlowCap + 20 {
		k := key(fmt.Sprintf("10.10.%d.%d", i/256, i%256), ProtoTCP, uint16(i%60000), 80)
		tab.AddRx(k, uint64(100+i))
		*now = now.Add(time.Second)
		tab.Close(k)
	}
	_, closed, _, rx, _, _ := tab.Snapshot()
	if len(closed) != closedFlowCap {
		t.Fatalf("closed rows = %d, want the cap (%d)", len(closed), closedFlowCap)
	}
	var want uint64
	for i := range closedFlowCap + 20 {
		want += uint64(100 + i)
	}
	if rx != want {
		t.Errorf("rx total = %d, want every closed flow's bytes (%d)", rx, want)
	}
	// The freshest row (i = closedFlowCap+19) leads the list (newest-first display order); the first
	// written must have been evicted from the tail.
	if closed[0].RxBytes != uint64(100+closedFlowCap+19) {
		t.Errorf("newest closed row = %d at the head, want the last written", closed[0].RxBytes)
	}
	if closed[len(closed)-1].RxBytes == 100 {
		t.Errorf("the oldest closed row survived eviction at the tail")
	}
}

func TestReopenSupersedesClosedRow(t *testing.T) {
	tab, _ := fixedClock()
	k := key("93.184.216.34", ProtoTCP, 40000, 443)
	tab.AddTx(k, 10)
	tab.Close(k)
	tab.AddTx(k, 5)
	open, closed, _, _, tx, _ := tab.Snapshot()
	if len(open) != 1 || len(closed) != 0 {
		t.Errorf("reopen: open=%d closed=%d, want 1/0", len(open), len(closed))
	}
	if open[0].TxBytes != 5 || tx != 15 {
		t.Errorf("reopen: fresh row tx=%d, run tx=%d", open[0].TxBytes, tx)
	}
}

func TestBlockFoldsRepeats(t *testing.T) {
	tab, _ := fixedClock()
	dest := netip.MustParseAddr("203.0.113.9")
	tab.Block(ProtoTCP, dest, 443)
	tab.Block(ProtoTCP, dest, 443)
	tab.Block(ProtoTCP, dest, 0)
	_, _, blocked, _, _, _ := tab.Snapshot()
	if len(blocked) != 2 {
		t.Fatalf("blocked rows = %d, want 443-folded and portless", len(blocked))
	}
	for _, b := range blocked {
		if b.Dest == "203.0.113.9:443" && b.Count == 2 {
			return
		}
	}
	t.Errorf("repeat fold wrong: %+v", blocked)
}

func TestHostLabelAttachesToRowsAndLaterFlows(t *testing.T) {
	tab, _ := fixedClock()
	k := key("93.184.216.34", ProtoTCP, 40000, 443)
	tab.AddTx(k, 1)
	tab.SetHost(netip.MustParseAddr("93.184.216.34"), "example.com")
	open, _, _, _, _, _ := tab.Snapshot()
	if len(open) != 1 || open[0].Host != "example.com" {
		t.Fatalf("existing row unlabeled: %+v", open)
	}
	k2 := key("93.184.216.34", ProtoUDP, 50000, 443)
	tab.AddRx(k2, 2)
	open, _, _, _, _, _ = tab.Snapshot()
	for _, f := range open {
		if f.Key.LocalPort == 50000 && f.Host != "example.com" {
			t.Error("later flow to a known address unlabeled")
		}
	}
}

func TestCloseIdleSweepsOnlyStaleFlows(t *testing.T) {
	tab, now := fixedClock()
	stale := key("10.0.0.1", ProtoUDP, 30000, 53)
	fresh := key("10.0.0.2", ProtoUDP, 30001, 53)
	tab.AddTx(stale, 1)
	*now = now.Add(2 * time.Minute)
	tab.AddTx(fresh, 1)
	tab.CloseIdle(time.Minute)
	open, closed, _, _, _, _ := tab.Snapshot()
	if len(open) != 1 || open[0].Key.LocalPort != 30001 {
		t.Errorf("open after sweep = %+v", open)
	}
	if len(closed) != 1 || closed[0].Key.LocalPort != 30000 {
		t.Errorf("closed after sweep = %+v", closed)
	}
}

// TestCloseIsIdempotentUnderRace: the UDP idle sweep and a TCP teardown can both bring the same
// tuple down; the first owns the row, the second is a no-op with no duplicated history.
func TestCloseIsIdempotentUnderRace(t *testing.T) {
	tab, _ := fixedClock()
	k := key("10.0.0.9", ProtoTCP, 22, 22)
	tab.AddTx(k, 7)
	tab.Close(k)
	tab.Close(k)
	_, closed, _, _, tx, _ := tab.Snapshot()
	if len(closed) != 1 || tx != 7 {
		t.Errorf("double close: closed=%d tx=%d", len(closed), tx)
	}
}
