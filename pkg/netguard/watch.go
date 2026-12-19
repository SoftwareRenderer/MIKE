//go:build linux

package netguard

// The supervisor body: SEIZE the container's pasta, walk its syscalls with entry/exit parity, and
// decide every connect() against the policy before the SYN leaves the host.
//
// The ptrace recipe here is the one measured against this kernel, and its corners are not the ones
// the manual leads to:
//   - Trace options ride on the PTRACE_SEIZE itself. PTRACE_SETOPTIONS after the fact answers ESRCH
//     against a stopped tracee, and a running seized tracee answers EPERM: there is no working call
//     for it afterwards.
//   - PTRACE_LISTEN is a trap: it ends a group-stop but closes the tracee to every request (arm
//     answers ESRCH), so the supervisor waits forever on a tracee frozen in ptrace_stop.
//   - PTRACE_SYSCALLENTRY/SYSETRSTEP do not exist on this kernel: request 33 steps, 34 answers EIO.
//     The loop therefore walks PTRACE_SYSCALL and keeps parity between the two kinds of stop.
//   - Parity is established by singlestepping the first stop: either kind leaves the tracee between
//     syscalls, so the next armed stop is an entry. A drifted parity corrupts the registers of an
//     unrelated syscall and lets the judged SYN leave anyway.
//   - PTRACE_GET_SYSCALL_INFO answers EIO for this kernel's tracees, so the entry number is read
//     from orig_rax directly.
//
// Ending is a request, not an execution: a SIGKILLed tracer leaves its tracee a pending SIGTRAP,
// and a pasta with a pending SIGTRAP is a dead pasta. SIGTERM only wakes the loop; the deferred
// detach is what ends the supervision.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// syscall numbers the supervisor watches: a connect() is the only way pasta opens an outbound
// path, and a writev() to the container's tap is how a DNS response reaches the guest — the one
// frame that carries both the name asked and the addresses answered.
const (
	syscallConnect = 42
	syscallWritev  = 20
)

// origRaxOffset is offsetof(struct user_regs_struct, orig_rax): the syscall number survives the
// entry-to-exit transition there, and x/sys's PtraceRegs does not carry the field.
const origRaxOffset = 15 * 8

// Event is one line the supervisor leaves in its log. A refusal is a deny; a resolved name is a
// dns line: which label the container's own resolver answered for which addresses. An allow is
// the absence of news, and the byte counters come from sock_diag, not from here.
type Event struct {
	Time    int64    `json:"ts"`
	Verdict string   `json:"verdict"`         // "deny", empty for a dns line
	Dest    string   `json:"dest"`            // "1.2.3.4:80", or the name on a dns line
	Addrs   []string `json:"addrs,omitempty"` // dns lines only
}

// ParseEvents reads the tail of a supervisor log and returns its denials, newest last, at most
// limit of them. A log that cannot be read answers with nothing: the flow table still stands.
func ParseEvents(path string, limit int) []Event {
	return parseEventsAt(path, limit, func(ev Event) bool { return ev.Verdict == "deny" })
}

// ParseDNSAnswers reads the tail of the same log and returns the name answers the container's
// resolver saw, newest last. Labels are display only; verdicts and matching stay on addresses.
func ParseDNSAnswers(path string, limit int) []Event {
	return parseEventsAt(path, limit, func(ev Event) bool { return ev.Verdict == "" && len(ev.Addrs) > 0 })
}

func parseEventsAt(path string, limit int, keep func(Event) bool) []Event {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	// Read the whole file and keep the tail: these logs hold one line per refusal.
	var out []Event
	start := 0
	if len(raw) > 64*1024 {
		start = len(raw) - 64*1024
		for start < len(raw) && raw[start] != '\n' {
			start++
		}
		if start < len(raw) {
			start++
		}
	}
	for line := range bytes.SplitSeq(raw[start:], []byte("\n")) {
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if !keep(ev) {
			continue
		}
		out = append(out, ev)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Watch enforces the policy on the given pid until the tracee dies or stop is closed. It is the
// whole child process: the sandbox manager starts it as a `--netguard` mode of this same binary.
func Watch(pid int, policy *Policy, logPath string, stop <-chan struct{}, debug bool) error {
	// One OS thread for the whole supervision: a ptrace stop is consumed by wait4 on one thread
	// and the resume request that must follow is judged against that same thread's relationship
	// to the tracee; a goroutine that migrated between the two leaves the request hanging or
	// answering ESRCH on a tracee every /proc view shows stopped and ours.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// The attach sequence, every step measured (the header holds the requests that do not work):
	//   - SIGCONT first. A tracee left group-stopped by a supervisor that died holding the stop
	//     keeps a stale stop-pending: it runs (state S) yet answers every request ESRCH. SIGCONT
	//     clears it and does nothing to a healthy pasta.
	//   - INTERRUPT, but its answer is ignored: it ESRCHes when a stop is already pending (pasta
	//     runs a seccomp filter, and a seized tracee often arrives mid-stop), and that pending
	//     stop is exactly what the wait below consumes. Only a tracee with neither an interrupt
	//     nor a pending stop could hang the wait, and the SIGCONT above rules that out.
	//   - Arm PTRACE_SYSCALL only after a stop is in hand — resume requests need a stopped tracee.
	//   - The singlestep below settles the parity: whichever kind the first stop was, the step
	//     leaves the tracee between syscalls, so the armed alternation opens at an entry.
	// The Go runtime reaps SIGCHLD with wait4(-1, __WALL), and a tracer's tracees count for such a
	// wait: unhandled, that reaper steals tracee stops and the supervisor then faces ESRCH on a
	// tracee it can see stopped. A ptracing Go program must own SIGCHLD, and this process waits for
	// nothing else — ignoring it is the documented answer.
	signal.Ignore(syscall.SIGCHLD)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigs)

	_ = unix.Kill(pid, unix.SIGCONT)
	if err := ptraceSeizeOptions(pid, unix.PTRACE_O_TRACESYSGOOD); err != nil {
		return fmt.Errorf("netguard: seizing pasta %d: %w", pid, err)
	}
	defer func() { _ = unix.PtraceDetach(pid) }()
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("netguard: opening log: %w", err)
	}
	defer logFile.Close()

	// Swallow whatever stop the tracee already has pending before booting. pasta quits the whole
	// process on a SIGHUP, and a stop for such a signal can be queued by the time the supervisor
	// attaches; consuming it here and resuming with signal 0 suppresses the delivery, so neither a
	// stale supervisor's death nor the operator's terminal can take the container's network down.
	if err := drainStops(pid, sigs, stop); err != nil {
		return err
	}
	_ = unix.PtraceInterrupt(pid)
	if _, err := waitStopped(pid, sigs, stop, debug); err != nil {
		return err
	}
	if err := unix.PtraceSyscall(pid, 0); err != nil {
		return fmt.Errorf("netguard: first syscall resume of %d: %w", pid, err)
	}
	if _, err := waitStopped(pid, sigs, stop, debug); err != nil {
		return err
	}
	if err := unix.PtraceSingleStep(pid); err != nil {
		return fmt.Errorf("netguard: parity singlestep on %d: %w", pid, err)
	}
	if _, err := waitStopped(pid, sigs, stop, debug); err != nil {
		return err
	}
	if err := unix.PtraceSyscall(pid, 0); err != nil {
		return fmt.Errorf("netguard: loop arm of %d: %w", pid, err)
	}

	expectEntry := true
	pendingDenyExit := false
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		ws, err := waitStopped(pid, sigs, stop, debug)
		if err != nil {
			return nil // the supervisor was asked to end; detach runs below
		}
		if ws.Exited() || ws.Signaled() {
			if debug {
				fmt.Fprintf(os.Stderr, "netguard: tracee ended ws=%#x\n", uint32(ws))
			}
			return nil
		}
		if debug {
			fmt.Fprintf(os.Stderr, "netguard: stop ws=%#x entry=%v\n", uint32(ws), expectEntry)
		}
		// The TRACESYSGOOD bit sits in the stop signal's high byte; WaitStatus.StopSig masks it
		// off. Anything without it — a group-stop, an injected signal, a trace-wide event — is not
		// one of the two kinds: re-ask for the same kind, and flip no parity.
		if ws>>8&0x80 == 0 || ws>>16 != 0 {
			if err := unix.PtraceSyscall(pid, 0); err != nil {
				fmt.Fprintf(os.Stderr, "netguard: resume on %d: %v\n", pid, err)
				return nil
			}
			continue
		}

		nr, err := peekOrigRax(pid)
		if err == nil && expectEntry && nr == syscallWritev {
			captureWritev(pid, logFile)
		}
		if err == nil && expectEntry && nr == syscallConnect {
			if dest, ok := connectTarget(pid); ok && !policy.Allowed(dest.Addr(), dest.Port()) {
				deny(pid, logFile, dest)
				pendingDenyExit = true
			}
		}
		if !expectEntry && pendingDenyExit {
			regs, err := getRegs(pid)
			if err == nil {
				ebadf := uint64(unix.EBADF)
				regs.Rax = 0 - ebadf
				_ = unix.PtraceSetRegs(pid, regs)
			}
			pendingDenyExit = false
		}
		expectEntry = !expectEntry
		if err := unix.PtraceSyscall(pid, 0); err != nil {
			fmt.Fprintf(os.Stderr, "netguard: resume on %d: %v\n", pid, err)
			return nil // the tracee is gone; the run ended
		}
	}
}

// ptraceSeizeOptions attaches as a seizing tracer and installs the trace options in the same call:
// the only way options land on this kernel's tracees. golang.org/x/sys's PtraceSeize takes no
// options argument.
func ptraceSeizeOptions(pid int, options uintptr) error {
	// Four arguments for this request: x86-64 passes the fourth in R10, which unix.Syscall leaves
	// alone — garbage there reads as invalid options and the seize answers EIO.
	_, _, errno := unix.RawSyscall6(unix.SYS_PTRACE, uintptr(unix.PTRACE_SEIZE), uintptr(pid), 0, options, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// waitStopped takes the next tracee event, without blocking the supervisor forever inside wait4:
// the poll is what lets a termination request end the watch while the tracee sits idle in a
// ptrace_stop for minutes. A handled signal makes wait4 return EINTR against a ptraced process
// that is still stopped, so an error other than that, or a zero pid, is re-asked, not obeyed.
func waitStopped(pid int, sigs <-chan os.Signal, stop <-chan struct{}, debug bool) (unix.WaitStatus, error) {
	for {
		select {
		case <-stop:
			return 0, errStopped
		case sg := <-sigs:
			fmt.Fprintf(os.Stderr, "netguard: ending on %v\n", sg)
			return 0, errStopped
		default:
		}
		var ws unix.WaitStatus
		wpid, err := unix.Wait4(pid, &ws, unix.WNOHANG, nil)
		if err != nil || wpid != pid {
			time.Sleep(200 * time.Microsecond)
			continue
		}
		if debug {
			fmt.Fprintf(os.Stderr, "netguard: took stop ws=%#x stopped=%v exited=%v signaled=%v\n",
				uint32(ws), ws.Stopped(), ws.Exited(), ws.Signaled())
		}
		if ws.Exited() || ws.Signaled() {
			return 0, errStopped
		}
		return ws, nil
	}
}

// drainStops consumes every stop the tracee already has queued, suppressing any signal they carry,
// and leaves the tracee running under syscall-trace. It ends when a full settle passes with nothing
// pending. A resume request against a tracee whose stop was just consumed is what discards the
// queued signal (data 0), which is why each consumed stop is followed by one here.
func drainStops(pid int, sigs <-chan os.Signal, stop <-chan struct{}) error {
	deadline := time.Now().Add(50 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case <-stop:
			return errStopped
		case sg := <-sigs:
			fmt.Fprintf(os.Stderr, "netguard: ending on %v\n", sg)
			return errStopped
		default:
		}
		var ws unix.WaitStatus
		wpid, err := unix.Wait4(pid, &ws, unix.WNOHANG, nil)
		if err != nil || wpid != pid {
			time.Sleep(200 * time.Microsecond)
			continue
		}
		if ws.Exited() || ws.Signaled() {
			return errStopped
		}
		deadline = time.Now().Add(50 * time.Millisecond)
		if err := unix.PtraceSyscall(pid, 0); err != nil {
			return fmt.Errorf("netguard: draining stops of %d: %w", pid, err)
		}
	}
	return nil
}

var errStopped = errors.New("netguard: supervisor ending")

func getRegs(pid int) (*unix.PtraceRegs, error) {
	regs := &unix.PtraceRegs{}
	if err := unix.PtraceGetRegs(pid, regs); err != nil {
		return nil, fmt.Errorf("netguard: registers of %d: %w", pid, err)
	}
	return regs, nil
}

func peekOrigRax(pid int) (uint64, error) {
	var word [8]byte
	n, err := unix.PtracePeekUser(pid, origRaxOffset, word[:])
	if err != nil || n != 8 {
		return 0, fmt.Errorf("netguard: reading the syscall number of %d: %w", pid, err)
	}
	return binary.LittleEndian.Uint64(word[:]), nil
}

// connectTarget reads the destination of a connect() entry. A unix-socket or unknown-family connect
// answers "not judged": the list governs where the container goes on the network, and pasta's own
// local plumbing is not that.
func connectTarget(pid int) (netip.AddrPort, bool) {
	regs, err := getRegs(pid)
	if err != nil {
		return netip.AddrPort{}, false
	}
	var buf [28]byte
	local := []unix.Iovec{{Base: &buf[0], Len: uint64(len(buf))}}
	remote := []unix.RemoteIovec{{Base: uintptr(regs.Rsi), Len: len(buf)}}
	n, err := unix.ProcessVMReadv(pid, local, remote, 0)
	if err != nil || n < 16 {
		return netip.AddrPort{}, false
	}
	family := uint16(buf[0]) | uint16(buf[1])<<8
	switch family {
	case unix.AF_INET:
		port := uint16(buf[2])<<8 | uint16(buf[3])
		addr, ok := netip.AddrFromSlice([]byte{buf[4], buf[5], buf[6], buf[7]})
		if !ok {
			return netip.AddrPort{}, false
		}
		return netip.AddrPortFrom(addr, port), true
	case unix.AF_INET6:
		if n < 28 {
			return netip.AddrPort{}, false
		}
		port := uint16(buf[2])<<8 | uint16(buf[3])
		var b [16]byte
		copy(b[:], buf[8:24])
		addr, ok := netip.AddrFromSlice(b[:])
		if !ok {
			return netip.AddrPort{}, false
		}
		return netip.AddrPortFrom(addr.Unmap(), port), true
	default:
		return netip.AddrPort{}, false
	}
}

// captureWritev reads one writev buffer at its entry — the point measured to be reliable for
// pasta's frames, where the kernel has not touched the msghdr yet — and logs the DNS response it
// may carry. Every failure is silence: a missing label costs nothing, and the capture must never
// disturb the flows or the verdicts.
func captureWritev(pid int, logFile *os.File) {
	regs, err := getRegs(pid)
	if err != nil {
		return
	}
	const maxIovecs = 8
	count := regs.Rdx
	if count == 0 || count > maxIovecs {
		return
	}
	var raw [maxIovecs * 16]byte
	local := []unix.Iovec{{Base: &raw[0], Len: count * 16}}
	remote := []unix.RemoteIovec{{Base: uintptr(regs.Rsi), Len: int(count * 16)}}
	if n, err := unix.ProcessVMReadv(pid, local, remote, 0); err != nil || n < 16 {
		return
	}
	var frame []byte
	for i := range count {
		base := binary.LittleEndian.Uint64(raw[i*16 : i*16+8])
		ln := binary.LittleEndian.Uint64(raw[i*16+8 : i*16+16])
		if ln == 0 {
			continue // an empty iovec is legal and carries nothing; pasta leaves one in front
		}
		if ln > 65536 || int64(len(frame))+int64(ln) > 9000 {
			return
		}
		part := make([]byte, ln)
		local2 := []unix.Iovec{{Base: &part[0], Len: ln}}
		remote2 := []unix.RemoteIovec{{Base: uintptr(base), Len: int(ln)}}
		n, err := unix.ProcessVMReadv(pid, local2, remote2, 0)
		if err != nil || n <= 0 {
			return
		}
		frame = append(frame, part[:n]...)
	}
	name, addrs, ok := ParseDNSResponseFrame(frame)
	if !ok {
		return
	}
	strs := make([]string, 0, len(addrs))
	for _, a := range addrs {
		strs = append(strs, a.String())
	}
	line, err := json.Marshal(Event{Time: time.Now().Unix(), Dest: name, Addrs: strs})
	if err != nil {
		return
	}
	_, _ = logFile.Write(append(line, '\n'))
}

func deny(pid int, logFile *os.File, dest netip.AddrPort) {
	// Poison the fd argument: connect() answers EBADF, pasta drops the flow, and the guest never
	// sees a SYN that should not have left.
	regs, err := getRegs(pid)
	if err != nil {
		return
	}
	regs.Rdi = 0x7fffffff
	if err := unix.PtraceSetRegs(pid, regs); err != nil {
		return
	}
	line, err := json.Marshal(Event{Time: time.Now().Unix(), Verdict: "deny", Dest: dest.String()})
	if err != nil {
		return
	}
	_, _ = logFile.Write(append(line, '\n'))
}
