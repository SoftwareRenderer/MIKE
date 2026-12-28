package netrelay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"time"

	"mike/pkg/netguard"
)

// The child is `mike --netrelay`: one process per networked task container, owning that
// container's proxy link. Its arguments carry the whole instruction set and its environment stays
// clean; the server holds no relay state, so the relay cannot be bypassed through the API and
// cannot take the server down with it. A child death is reported and costs the container.
// docs/sandbox-runtime.md.

// snapshotInterval is how often the child pushes the ledger to the server. It matches the panel's
// current 2 s cadence; the metering itself is at packet time, so this bounds visibility, never
// accuracy.
const snapshotInterval = 2 * time.Second

// Event is one child→server line of JSON on stdout.
type Event struct {
	Type string `json:"type"` // "ready" | "snapshot" | "dead"

	// Ready fields: the ports the child actually bound, read back from the listeners it owns.
	Mapped []MappedPort `json:"mapped,omitzero"`

	// Snapshot fields.
	Flows      []FlowRow  `json:"flows,omitempty"`
	Closed     []FlowRow  `json:"closed,omitempty"`
	Blocked    []BlockRow `json:"blocked,omitempty"`
	DNSServers []string   `json:"dns_servers,omitempty"`
	RxTotal    uint64     `json:"rx_total"`
	TxTotal    uint64     `json:"tx_total"`
	// Bound counters: what the caps refused — a truncated list reports itself.
	Frames          uint64 `json:"frames,omitzero"`
	OverflowFlows   uint64 `json:"overflow_flows,omitzero"`
	OverflowFrag    uint64 `json:"overflow_frag,omitzero"`
	OverflowSess    uint64 `json:"overflow_sessions,omitzero"`
	OpenTCP         uint64 `json:"open_tcp,omitzero"`
	Malformed       uint64 `json:"malformed,omitzero"`
	OverflowInbound uint64 `json:"overflow_inbound,omitzero"`

	// Dead fields.
	Reason string `json:"reason,omitempty"`
}

// MappedPort is one published port as the child bound it: the answer to a ForwardSpec whose
// host port was 0, echoed for one that was not.
type MappedPort struct {
	HostIP        string `json:"host_ip,omitempty"`
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port"`
}

// FlowRow is one ledger row on the wire; ports ride inside the address strings, mirroring the
// NetFlow WS contract the panel already speaks.
type FlowRow struct {
	Proto  byte   `json:"proto"`
	Local  string `json:"local"`
	Remote string `json:"remote"`
	Host   string `json:"host,omitempty"`
	State  string `json:"state"`
	Rx     uint64 `json:"rx"`
	Tx     uint64 `json:"tx"`
}

// BlockRow is one refused destination and protocol with its repeat count.
type BlockRow struct {
	Proto byte   `json:"proto"`
	Dest  string `json:"dest"`
	Host  string `json:"host,omitempty"`
	TS    int64  `json:"ts"`
	Count uint64 `json:"count"`
}

// ChildConfig is the child's whole instruction set, from its arguments.
type ChildConfig struct {
	// SocketPath is the proxy socket to bind (its directory must exist with 0700).
	SocketPath string
	// PolicyPath is the compiled allow-list file, in the pkg/netguard policy format.
	PolicyPath string
	// DNSServers overrides the host resolver configuration; empty means read resolvConf.
	DNSServers []netip.AddrPort
	// ResolvConf is the host file to read when DNSServers is empty.
	ResolvConf string
	// Forwards are the container's published ports; the child binds one listener each, before
	// announcing ready, so a create that reached the operator has every door it advertises.
	Forwards []ForwardSpec
	// Expect is what the attaching runsc must prove.
	Expect ExpectedPeer
	// ListenForward binds one published port; nil binds through net.Listen. Tests inject it.
	ListenForward func(ForwardSpec) (net.Listener, error)
	// Emit receives one event per send; stdout in production, a pipe in tests.
	Emit func(Event) error
	// Stop closes the sandbox link when the server asks the relay to end. RunChild then emits its
	// final dead ledger before returning, so the server does not have to guess at the last counters.
	Stop <-chan struct{}
	// Test seams.
	NewRelay func(cfg Config) *Relay
	Now      func() time.Time
	// AttachTimeout bounds the wait for runsc to connect (a create that never started must not
	// hang the child forever; the server's own deadline has the final word).
	AttachTimeout time.Duration
}

// RunChild is the child's main: bind, announce, attach, judge the peer, then relay until the link
// ends. Any return is a reason the container's network is over; the server's supervision turns it
// into a stopped container.
func RunChild(cfg ChildConfig) error {
	emit := cfg.Emit
	if emit == nil {
		w := bufio.NewWriter(os.Stdout)
		emit = func(ev Event) error {
			b, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			if _, err := w.Write(append(b, '\n')); err != nil {
				return err
			}
			return w.Flush()
		}
	}
	policy, err := netguard.LoadPolicy(cfg.PolicyPath)
	if err != nil {
		_ = emit(Event{Type: "dead", Reason: err.Error()})
		return err
	}
	ln, err := ListenProxy(cfg.SocketPath)
	if err != nil {
		_ = emit(Event{Type: "dead", Reason: err.Error()})
		return err
	}
	defer ln.Close()
	// The published ports are bound before ready: the server starts the container only once the
	// child says it is up, so no operator ever sees a port that was never listening. A bind that
	// fails is the create's refusal, with the child's own reason.
	listenForward := cfg.ListenForward
	if listenForward == nil {
		listenForward = ListenForward
	}
	var forwardListeners []net.Listener
	var mapped []MappedPort
	for _, f := range cfg.Forwards {
		fl, err := listenForward(f)
		if err != nil {
			for _, open := range forwardListeners {
				_ = open.Close()
			}
			err = fmt.Errorf("netrelay: cannot publish container port %d on %s: %w", f.ContainerPort, f.HostIP, err)
			_ = emit(Event{Type: "dead", Reason: err.Error()})
			return err
		}
		forwardListeners = append(forwardListeners, fl)
		hostPort := f.HostPort
		if hostPort == 0 {
			hostPort = fl.Addr().(*net.TCPAddr).Port
		}
		mapped = append(mapped, MappedPort{HostIP: f.HostIP, HostPort: hostPort, ContainerPort: f.ContainerPort})
	}
	defer func() {
		for _, open := range forwardListeners {
			_ = open.Close()
		}
	}()
	if err := emit(Event{Type: "ready", Mapped: mapped}); err != nil {
		return err
	}
	type accepted struct {
		conn *ProxyConn
		err  error
	}
	acc := make(chan accepted, 1)
	go func() {
		c, err := ln.Accept()
		acc <- accepted{c, err}
	}()
	var conn *ProxyConn
	select {
	case a := <-acc:
		if a.err != nil {
			return a.err
		}
		conn = a.conn
	case <-time.After(orDefault(cfg.AttachTimeout, 90*time.Second)):
		err := fmt.Errorf("netrelay: no sandbox attached within the deadline")
		_ = emit(Event{Type: "dead", Reason: err.Error()})
		return err
	}
	defer conn.Close()
	if err := VerifyPeer(conn, cfg.Expect); err != nil {
		_ = emit(Event{Type: "dead", Reason: err.Error()})
		return err
	}

	if cfg.Stop != nil {
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-cfg.Stop:
				_ = conn.Close()
			case <-done:
			}
		}()
	}

	newRelay := cfg.NewRelay
	if newRelay == nil {
		newRelay = New
	}
	r := newRelay(Config{
		Decide:     policy.Allowed,
		Out:        conn.WriteFrame,
		DNSServers: DNSServersOrRead(cfg.DNSServers, cfg.ResolvConf),
		Now:        cfg.Now,
	})

	// The accept loops start with the relay in place: sockets that arrived earlier wait in the
	// kernel backlog, handshakes already complete, bytes already buffered — the plane's SYN
	// retransmits cover the container's boot once they start dialing.
	for i, fl := range forwardListeners {
		go func(ln net.Listener, containerPort int) {
			for {
				host, err := ln.Accept()
				if err != nil {
					return // the deferred Close ends the loop when the relay's own link ends
				}
				r.Inbound.Accept(host, containerPort)
			}
		}(fl, cfg.Forwards[i].ContainerPort)
	}

	stop := make(chan struct{})
	go func() {
		tick := time.NewTicker(snapshotInterval)
		defer tick.Stop()
		sweep := time.NewTicker(time.Second)
		defer sweep.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-sweep.C:
				r.Sweep(now)
			case <-tick.C:
				_ = emit(snapshotEvent(r))
			}
		}
	}()

	for {
		frame, truncated, err := conn.ReadFrame()
		if truncated {
			_ = emit(deadEvent(r, "sandbox frame exceeded the link; the relay cannot trust a truncated packet"))
			return fmt.Errorf("netrelay: truncated frame from the sandbox")
		}
		if err != nil || len(frame) == 0 {
			// A zero-length read is the peer closing a seqpacket socket; an error is the same story
			// told by errno. Either way the sandbox's network is over.
			_ = emit(deadEvent(r, fmt.Sprintf("sandbox link closed: %v", err)))
			close(stop)
			return nil // the sandbox ended its own link: an ordinary end of the container
		}
		r.HandleFrame(frame)
	}
}

// snapshotEvent renders the ledger for one push.
func snapshotEvent(r *Relay) Event {
	ev := ledgerEvent(r)
	ev.Type = "snapshot"
	return ev
}

// deadEvent closes the stream with the ledger as it stands: the child dies with the container, so
// this is the last event the server will ever read, and a run's persisted totals come from it.
func deadEvent(r *Relay, reason string) Event {
	ev := ledgerEvent(r)
	ev.Type = "dead"
	ev.Reason = reason
	return ev
}

func ledgerEvent(r *Relay) Event {
	open, closed, blocked, rx, tx, overflow := r.Table.Snapshot()
	frames, malformed, fragOverflow, tcpConns, sessOverflow, _, inboundOverflow := r.Counters()
	ev := Event{Frames: frames, RxTotal: rx, TxTotal: tx, OverflowFlows: overflow, OverflowFrag: fragOverflow, OverflowSess: sessOverflow, OpenTCP: tcpConns, Malformed: malformed, OverflowInbound: inboundOverflow, DNSServers: dnsServerAddrs(r.DNS)}
	for _, f := range open {
		ev.Flows = append(ev.Flows, rowOf(f))
	}
	for _, f := range closed {
		ev.Closed = append(ev.Closed, rowOf(f))
	}
	for _, b := range blocked {
		ev.Blocked = append(ev.Blocked, BlockRow{Proto: b.Proto, Dest: b.Dest, Host: b.Host, TS: b.TS.Unix(), Count: b.Count})
	}
	return ev
}

func dnsServerAddrs(d *DNS) []string {
	if d == nil {
		return nil
	}
	out := make([]string, 0, len(d.Servers))
	for _, server := range d.Servers {
		out = append(out, server.Addr().String())
	}
	return out
}

// addrPort renders host:port, or the bare host when port is 0 (ICMP has no ports).
func addrPort(addr netip.Addr, port uint16) string {
	if port == 0 {
		return addr.String()
	}
	return netip.AddrPortFrom(addr, port).String()
}

func rowOf(f Flow) FlowRow {
	return FlowRow{
		Proto:  f.Key.Proto,
		Local:  addrPort(f.Key.LocalIP, f.Key.LocalPort),
		Remote: addrPort(f.Key.RemoteIP, f.Key.RemotePort),
		Host:   f.Host,
		State:  f.State,
		Rx:     f.RxBytes,
		Tx:     f.TxBytes,
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}
