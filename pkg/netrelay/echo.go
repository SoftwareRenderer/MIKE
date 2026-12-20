package netrelay

import (
	"encoding/binary"
)

// ICMP policy: count, drop, and answer echo requests as the gateway. The relay answers pings
// itself — a sandboxed container can measure the relay's latency, nothing beyond it — and every
// other type is metered and dropped, including destination-unreachable and TTL-exceeded.

const icmpEchoReply = 0

// HandleICMP takes one validated IPv4 packet carrying ICMP. frameLen is the guest frame's length,
// which is what the meter counts.
func HandleICMP(p Packet, frameLen int, inject func(frame []byte) error, table *Table) {
	if len(p.Payload) < 4 {
		return
	}
	typ, code := p.Payload[0], p.Payload[1]
	if table != nil {
		key := FlowKey{Proto: ProtoICMP, LocalIP: p.Src, RemoteIP: p.Dst}
		table.AddTx(key, uint64(frameLen))
	}
	if typ != 8 || code != 0 {
		return // counted and dropped: the only ICMP the relay answers is a ping
	}
	// Echo reply: mirror id, sequence and data, flip the type, recompute the checksum.
	data := p.Payload
	if len(data) > 65535-20-8 {
		return // a ping whose reply cannot fit one packet is not answered
	}
	reply := append([]byte(nil), data...)
	reply[0] = icmpEchoReply
	binary.BigEndian.PutUint16(reply[2:4], 0)
	binary.BigEndian.PutUint16(reply[2:4], Checksum(reply))
	frame, ok := BuildIPv4Reply(p.Dst, p.Src, ProtoICMP, reply)
	if !ok {
		return
	}
	if table != nil {
		table.AddRx(FlowKey{Proto: ProtoICMP, LocalIP: p.Src, RemoteIP: p.Dst}, uint64(len(frame)))
	}
	_ = inject(frame)
}
