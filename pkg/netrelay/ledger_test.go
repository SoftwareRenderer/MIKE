package netrelay

import (
	"net/netip"
	"slices"
	"testing"
)

func TestLedgerEventCarriesDNSClassification(t *testing.T) {
	r := New(Config{DNSServers: []netip.AddrPort{
		netip.MustParseAddrPort("169.254.1.1:53"),
		netip.MustParseAddrPort("192.168.1.1:53"),
	}})
	guest := netip.MustParseAddr("192.168.1.76")
	peer := netip.MustParseAddr("8.8.8.8")
	r.Table.AddTx(FlowKey{
		Proto: ProtoUDP, LocalIP: guest, LocalPort: 50000, RemoteIP: peer, RemotePort: 53,
	}, 10)
	r.Table.Block(ProtoTCP, peer, 53)

	ev := ledgerEvent(r)
	if want := []string{"169.254.1.1", "192.168.1.1"}; !slices.Equal(ev.DNSServers, want) {
		t.Fatalf("DNS servers = %v, want %v", ev.DNSServers, want)
	}
	if len(ev.Flows) != 1 || ev.Flows[0].Proto != ProtoUDP {
		t.Fatalf("flows = %+v, want one UDP row", ev.Flows)
	}
	if len(ev.Blocked) != 1 || ev.Blocked[0].Proto != ProtoTCP {
		t.Fatalf("blocked = %+v, want one TCP row", ev.Blocked)
	}
}
