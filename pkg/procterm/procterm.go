// Package procterm ends a spawned command: it kills the whole process group, then flushes what
// the command already wrote without waiting for an EOF that may never arrive. ProcessGone
// is how both runners check that a kill reached a detached grandchild.
//
// Both bash runners need the pair — backend/exec on the host, the sandbox-bridge inside a
// container — and the halves follow one rule. A detached grandchild keeps the output pipe
// open, so killing the group is what ends the stream, and draining is what still delivers the
// output the command had already produced.
package procterm

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	// DrainGrace is how long readers may keep flushing after the command exited.
	DrainGrace = 250 * time.Millisecond

	// DrainCap is the hard stop of that flush.
	DrainCap = 2 * time.Second
)

// KillGroup sends SIGKILL to the process group of the command. Commands run with Setpgid, so the
// group id equals the process id. If the group is gone or the signal is refused, KillGroup falls
// back to the direct child. Killing only the child leaves grandchildren alive with stdout still
// open, so the output never ends.
//
// Stop calling this once the leader has been reaped: its pid, which is the group id, can then be
// recycled onto an unrelated process.
func KillGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil {
		return p.Kill()
	}
	return nil
}

// ProcessGone reports whether pid is no longer running. A killed child is reparented to an init
// that may never reap it, so a zombie counts as gone: signal 0 succeeds against one. Without
// procfs the signal check alone decides, so a caller keeps polling rather than treating an
// unreadable file as gone.
func ProcessGone(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// /proc/pid/stat is "pid (comm) state …" and comm may contain spaces, so anchor on the last ')'.
	stat := string(data)
	idx := strings.LastIndex(stat, ") ")
	if idx < 0 || idx+3 >= len(stat) {
		return false
	}
	switch stat[idx+2] {
	case 'Z', 'X', 'x':
		return true
	}
	return false
}

// Drain waits for every reader to signal on done, one value each, and closes the given read ends at
// the grace deadline and again at the hard stop. That close is what frees a reader stuck on a pipe a
// detached child still holds. Closing twice is an error, ignored here.
func Drain(done <-chan struct{}, readers ...*os.File) {
	drain(done, DrainGrace, DrainCap, readers...)
}

// drain is Drain with its bounds injected, so a test can choose them.
func drain(done <-chan struct{}, grace, hardStop time.Duration, readers ...*os.File) {
	graceTimer := time.NewTimer(grace)
	defer graceTimer.Stop()
	hardStopTimer := time.NewTimer(hardStop)
	defer hardStopTimer.Stop()

	forceEOF := func() {
		for _, r := range readers {
			_ = r.Close()
		}
	}

	drained := 0
loop:
	for drained < len(readers) {
		select {
		case <-done:
			drained++
		case <-graceTimer.C:
			forceEOF()
		case <-hardStopTimer.C:
			forceEOF()
			break loop
		}
	}
}
