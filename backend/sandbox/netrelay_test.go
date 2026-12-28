package sandbox

// The relay child's ledger is live; the run's two byte totals are what the store keeps. These
// tests pin the stop-time hand-off — the sibling of the memory-peak sink.

import (
	"fmt"
	"sync"
	"testing"

	"mike/backend/types"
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

func TestStopNetRelayPersistsTheFinalLedger(t *testing.T) {
	sm := newSandboxForTest(t)
	done := make(chan struct{})
	readDone := make(chan struct{})
	close(done)
	close(readDone)
	sm.mu.Lock()
	if sm.netRelays == nil {
		sm.netRelays = map[string]*netRelayProc{}
	}
	if sm.netSnap == nil {
		sm.netSnap = map[string]netrelay.Event{}
	}
	sm.netRelays["task-final"] = &netRelayProc{done: done, readDone: readDone, runID: 7}
	sm.netRunID["task-final"] = 7
	sm.netSnap["task-final"] = netrelay.Event{
		Flows:   []netrelay.FlowRow{{Proto: 6, State: "open", Remote: "192.0.2.1:443", Rx: 12, Tx: 3}},
		RxTotal: 12,
		TxTotal: 3,
	}
	sm.mu.Unlock()

	var got types.SandboxNetworkStats
	var gotTask string
	sm.SetNetworkSnapshotSink(func(taskID string, stats types.SandboxNetworkStats) {
		gotTask, got = taskID, stats
	})
	var gotRx, gotTx uint64
	sm.SetNetworkTotalsSink(func(_ string, rx, tx uint64) { gotRx, gotTx = rx, tx })

	sm.stopNetRelay("task-final", "kanban-sandbox-task-final")
	if gotTask != "task-final" || got.RunID != 7 || len(got.Flows) != 1 || got.RxTotal != 12 || got.TxTotal != 3 {
		t.Fatalf("persisted snapshot = %q %+v, want the final run ledger", gotTask, got)
	}
	if gotRx != 12 || gotTx != 3 {
		t.Errorf("totals sink = %d/%d, want 12/3", gotRx, gotTx)
	}
	sm.mu.Lock()
	_, stillProc := sm.netRelays["task-final"]
	_, stillSnap := sm.netSnap["task-final"]
	sm.mu.Unlock()
	if stillProc || stillSnap {
		t.Error("stop left the final relay or snapshot registered")
	}
}

func TestStopNetRelayFinalizesOneRunOnce(t *testing.T) {
	sm := newSandboxForTest(t)
	done := make(chan struct{})
	readDone := make(chan struct{})
	close(done)
	close(readDone)
	proc := &netRelayProc{done: done, readDone: readDone, runID: 7}
	sm.mu.Lock()
	if sm.netRelays == nil {
		sm.netRelays = map[string]*netRelayProc{}
	}
	if sm.netSnap == nil {
		sm.netSnap = map[string]netrelay.Event{}
	}
	sm.netRelays["task-concurrent"] = proc
	sm.netRunID["task-concurrent"] = 7
	sm.netSnap["task-concurrent"] = netrelay.Event{RxTotal: 12, TxTotal: 3}
	sm.mu.Unlock()

	var mu sync.Mutex
	snapshotCalls, totalsCalls := 0, 0
	sm.SetNetworkSnapshotSink(func(string, types.SandboxNetworkStats) {
		mu.Lock()
		snapshotCalls++
		mu.Unlock()
	})
	sm.SetNetworkTotalsSink(func(string, uint64, uint64) {
		mu.Lock()
		totalsCalls++
		mu.Unlock()
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sm.stopNetRelay("task-concurrent", "kanban-sandbox-task-concurrent")
	}()
	go func() {
		defer wg.Done()
		sm.stopNetRelay("task-concurrent", "kanban-sandbox-task-concurrent")
	}()
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if snapshotCalls != 1 || totalsCalls != 1 {
		t.Fatalf("final sinks = %d snapshots and %d totals calls, want one each", snapshotCalls, totalsCalls)
	}
}

// A relay with no process and no ledger has nothing to finalize.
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
