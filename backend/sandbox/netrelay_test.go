package sandbox

// The relay child's ledger is live; the run's two byte totals are what the store keeps. These
// tests pin the stop-time hand-off — the sibling of the memory-peak sink.

import (
	"fmt"
	"testing"

	"mike/pkg/netrelay"
)

func TestStopNetRelaySinksTheLastLedgerTotals(t *testing.T) {
	sm := newSandboxForTest(t)
	var gotTask string
	var gotRx, gotTx uint64
	var calls int
	sm.SetNetworkTotalsSink(func(taskID string, rx, tx uint64) {
		calls++
		gotTask, gotRx, gotTx = taskID, rx, tx
	})
	done := make(chan struct{})
	close(done)
	sm.mu.Lock()
	if sm.netRelays == nil {
		sm.netRelays = map[string]*netRelayProc{}
	}
	if sm.netSnap == nil {
		sm.netSnap = map[string]netrelay.Event{}
	}
	sm.netRelays["task-totals"] = &netRelayProc{done: done}
	sm.netSnap["task-totals"] = netrelay.Event{RxTotal: 1 << 40, TxTotal: 2048}
	sm.mu.Unlock()

	sm.stopNetRelay("task-totals", "kanban-sandbox-task-totals")

	if calls != 1 || gotTask != "task-totals" || gotRx != 1<<40 || gotTx != 2048 {
		t.Fatalf("sink saw %d calls (%q %d/%d), want one with 1TB/2048", calls, gotTask, gotRx, gotTx)
	}
	sm.mu.Lock()
	_, stillProc := sm.netRelays["task-totals"]
	_, stillSnap := sm.netSnap["task-totals"]
	sm.mu.Unlock()
	if stillProc || stillSnap {
		t.Errorf("stop left the relay or its snapshot registered")
	}
}

// A run that never touched the network must not erase the run before it: no bytes, no write.
func TestStopNetRelayWithoutTrafficSinksNothing(t *testing.T) {
	sm := newSandboxForTest(t)
	var calls int
	sm.SetNetworkTotalsSink(func(string, uint64, uint64) { calls++ })
	done := make(chan struct{})
	close(done)
	sm.mu.Lock()
	if sm.netRelays == nil {
		sm.netRelays = map[string]*netRelayProc{}
	}
	sm.netRelays["task-quiet"] = &netRelayProc{done: done}
	sm.mu.Unlock()

	sm.stopNetRelay("task-quiet", "kanban-sandbox-task-quiet")

	if calls != 0 {
		t.Fatalf("sink fired %d times on a run with no bytes; the previous run's record stands only if nothing wrote", calls)
	}
}

// TestDefaultRelayStartCarriesForwards: the child's whole instruction set is its arguments —
// each published port reaches it as one --netrelay-forward, and nothing else grows.
func TestDefaultRelayStartCarriesForwards(t *testing.T) {
	cmd, err := defaultRelayStart("/usr/bin/mike", "/tmp/mnr/x.sock", "/tmp/mnr/x.json", "/usr/bin/runsc",
		[]netrelay.ForwardSpec{
			{HostIP: "127.0.0.1", HostPort: 41234, ContainerPort: 8080},
			{HostPort: 0, ContainerPort: 3000},
		})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"127.0.0.1:41234:8080", ":0:3000"}
	var got []string
	for i := 0; i+1 < len(cmd.Args); i++ {
		if cmd.Args[i] == "--netrelay-forward" {
			got = append(got, cmd.Args[i+1])
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("forward args = %v, want %v (full args %v)", got, want, cmd.Args)
	}
}
