package netrelay

import (
	"cmp"
	"net/netip"
	"slices"
	"time"
)

// Fragment reassembly for UDP. TCP fragments are counted and dropped instead: a stream proxy has
// nothing to do with a headerless segment tail (docs/sandbox-runtime.md). The state is bounded
// three ways — per-assembly bytes, per-assembly segments, table size — and silent assemblies die
// on the sweep.

const (
	fragMaxBytes   = 256 << 10
	fragMaxSegs    = 64
	fragMaxAsms    = 128
	fragIdleExpiry = 10 * time.Second
)

type fragKey struct {
	proto byte
	src   netip.Addr
	dst   netip.Addr
	id    uint16
}

type fragSeg struct {
	off  int // 8-byte units, from the header
	b    []byte
	last bool
}

type fragAsm struct {
	segs  []fragSeg
	bytes int
	// first keeps the first fragment's header: its ports are the datagram's, and the completed
	// payload starts with its L4 header.
	first    *Packet
	lastSeen time.Time
}

// Fragments holds in-flight reassemblies. It is driven by the dispatcher's goroutine only.
type Fragments struct {
	nowFunc func() time.Time
	// Overflow counts refusals by the caps — reported, never silent.
	Overflow uint64
	asms     map[fragKey]*fragAsm
}

// NewFragments returns an empty reassembler.
func NewFragments() *Fragments {
	return &Fragments{nowFunc: time.Now, asms: map[fragKey]*fragAsm{}}
}

// Feed takes a fragment. When the datagram completes it answers the first fragment (whose Payload
// is replaced by the reassembled L4 bytes) and the summed frame bytes of every fragment that made
// it — the meter counts what the guest sent, not what the reassembly happened to hold.
func (f *Fragments) Feed(p Packet) (*Packet, int, bool) {
	key := fragKey{proto: p.Protocol, src: p.Src, dst: p.Dst, id: p.ID}
	asm := f.asms[key]
	if asm == nil {
		if len(f.asms) >= fragMaxAsms {
			f.Overflow++
			return nil, 0, false
		}
		asm = &fragAsm{lastSeen: f.now()}
		f.asms[key] = asm
	}
	asm.lastSeen = f.now()
	if p.IsFirstFragment() && asm.first == nil {
		cp := p
		asm.first = &cp
	}
	// Repeated overlap from a hostile guest: keep the first copy of each byte run, refuse the rest.
	for _, s := range asm.segs {
		if s.off == p.FragOffset {
			return nil, 0, false
		}
	}
	if asm.bytes+len(p.Payload) > fragMaxBytes || len(asm.segs) >= fragMaxSegs {
		f.Overflow++
		delete(f.asms, key)
		return nil, 0, false
	}
	asm.segs = append(asm.segs, fragSeg{off: p.FragOffset, b: append([]byte(nil), p.Payload...), last: !p.MF})
	asm.bytes += len(p.Payload)

	// Completion: a first fragment at offset 0, a last fragment, and contiguous coverage between.
	if asm.first == nil {
		return nil, 0, false
	}
	slices.SortFunc(asm.segs, func(a, b fragSeg) int { return cmp.Compare(a.off, b.off) })
	var (
		next  int
		total int
		l4    []byte
		got   bool
	)
	for _, s := range asm.segs {
		if s.off != next {
			break
		}
		l4 = append(l4, s.b...)
		total += len(s.b) + asm.first.HeaderLen // each contributing frame carried the header too
		next += len(s.b) / 8
		if len(s.b)%8 != 0 && !s.last {
			break // only the last fragment may end off an 8-byte boundary
		}
		if s.last {
			got = true
			break
		}
	}
	if !got {
		return nil, 0, false
	}
	delete(f.asms, key)
	out := *asm.first
	out.Payload = l4
	out.MF = false
	return &out, total, true
}

// Sweep drops assemblies idle past the expiry; a guest that stops mid-datagram loses its state.
func (f *Fragments) Sweep(now time.Time) {
	for key, asm := range f.asms {
		if now.Sub(asm.lastSeen) > fragIdleExpiry {
			delete(f.asms, key)
		}
	}
}

func (f *Fragments) now() time.Time {
	if f.nowFunc != nil {
		return f.nowFunc()
	}
	return time.Now()
}
