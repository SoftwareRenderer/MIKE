package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"mike/pkg/bridge/protocol"
	"mike/pkg/logging"
	"mike/pkg/procterm"
)

const (
	bashStreamStdout = 0
	bashStreamStderr = 1

	defaultBashTimeout = 5 * time.Second
	maxBashTimeout     = 300 * time.Second
)

// handleBash runs a shell command, streams its output as Chunk frames and sends a Result frame
// with the exit code when it completes. The process stays registered in h.bashProcs so bash_cancel
// can kill it.
//
// Ordering contract: every Chunk frame precedes the Result frame. The client stops reading chunks
// at the Result frame, so a later chunk is lost output.
func handleBash(h *handler, out io.Writer, req *protocol.Request) error {
	var p protocol.BashParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return fmt.Errorf("parse bash params: %w", err)
	}
	if p.Command == "" {
		return errors.New("command is required")
	}

	timeout := time.Duration(p.Timeout) * time.Second
	if timeout == 0 {
		timeout = defaultBashTimeout
	}
	if timeout > maxBashTimeout {
		timeout = maxBashTimeout
	}

	// The command runs under bash when the image provides it, and under /bin/sh otherwise. Some
	// images ship only sh.
	shellCmd := "/bin/sh"
	if _, err := exec.LookPath("bash"); err == nil {
		shellCmd = "bash"
	}
	cmd := exec.Command(shellCmd, "-c", p.Command)

	// Own pipe ends: cmd.Wait() closes a StdoutPipe under the reader, which races the copiers
	// below and can drop output.
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	defer stdoutR.Close()
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdoutW.Close()
		return fmt.Errorf("stderr pipe: %w", err)
	}
	defer stderrR.Close()
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	// A process group of its own: a timeout or a cancel kills the tree, not only the shell.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// handleBash registers the process before Start, so a bash_cancel arriving during Start finds
	// this entry.
	bp := &bashProc{cmd: cmd, done: make(chan struct{})}
	h.mu.Lock()
	h.bashProcs[req.MsgID] = bp
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.bashProcs, req.MsgID)
		h.mu.Unlock()
		bp.kill() // no-op unless we returned early with the process still alive
	}()

	started := time.Now()
	// Start writes cmd.Process; holding mu keeps a bash_cancel that already found this entry from
	// reading a half-written Process.
	bp.mu.Lock()
	startErr := cmd.Start()
	bp.mu.Unlock()
	if startErr != nil {
		stdoutW.Close()
		stderrW.Close()
		return fmt.Errorf("start command: %w", startErr)
	}
	// The parent closes its write ends here, or the readers never see EOF.
	stdoutW.Close()
	stderrW.Close()

	readersDone := make(chan struct{}, 2)
	streamOutput := func(reader *os.File, stream uint8) {
		defer func() { readersDone <- struct{}{} }()
		buf := make([]byte, 32*1024) // 32KB chunks
		for {
			n, readErr := reader.Read(buf)
			if n > 0 {
				h.writeBashChunk(out, bp, req.MsgID, stream, buf[:n])
			}
			if readErr != nil {
				return
			}
		}
	}

	go streamOutput(stdoutR, bashStreamStdout)
	go streamOutput(stderrR, bashStreamStderr)

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	waitDone := make(chan int32, 1)
	go func() {
		err := cmd.Wait()
		// Reaped: the pid, which is the group id, may be recycled, so kill() must stop signalling
		// this group from here on.
		bp.reaped.Store(true)
		exitCode := int32(0)
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				exitCode = int32(exitErr.ExitCode())
			} else {
				exitCode = 1
			}
		}
		waitDone <- exitCode
	}()

	var exitCode int32
	var cancelled bool
	select {
	case <-timer.C:
		bp.kill()
		<-waitDone     // reap
		exitCode = 124 // standard timeout exit code
	case exitCode = <-waitDone:
	case <-bp.done:
		// bash_cancel closed done; this handler kills the whole tree.
		cancelled = true
		bp.kill()
		exitCode = <-waitDone // reap
		// 137 is 128 + 9 (SIGKILL), the code reported for a command killed by a signal.
		if exitCode != 137 {
			exitCode = 137
		}
	}

	// handleBash flushes the output the command already wrote before the Result frame closes the
	// chunk stream of the client. procterm.Drain() bounds the flush; pkg/procterm says why a plain
	// wait on the readers is not enough.
	procterm.Drain(readersDone, stdoutR, stderrR)

	meta, _ := json.Marshal(map[string]any{
		"duration_ms": time.Since(started).Milliseconds(),
		"cancelled":   cancelled,
	})
	payload := protocol.NewBashResult(exitCode, meta)
	return h.writeBashResult(out, bp, req.MsgID, payload)
}

// writeBashChunk sends one output chunk, unless the Result frame already went out; a chunk after
// it would be dropped by the client.
func (h *handler) writeBashChunk(out io.Writer, bp *bashProc, msgID uint32, stream uint8, data []byte) {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.finished {
		return
	}
	_ = h.writeFrame(out, protocol.NewChunk(msgID, protocol.NewBashChunk(stream, data)))
}

// writeBashResult sends the Result frame and refuses every later chunk.
func (h *handler) writeBashResult(out io.Writer, bp *bashProc, msgID uint32, payload []byte) error {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	bp.finished = true
	return h.writeFrame(out, protocol.NewResult(msgID, payload))
}

// bashProc tracks a running bash command so bash_cancel can kill it.
type bashProc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when the process exits (normal, killed, or cancelled)

	// reaped is set once cmd.Wait() has returned. Signalling the process group is safe only while
	// the leader is alive: after the reap its pid, which is the group id, can be recycled by an
	// unrelated process.
	reaped atomic.Bool

	// mu guards cmd, because cmd.Start() writes cmd.Process while a bash_cancel may be reading it,
	// and, together with finished, orders the output frames: no Chunk may follow the Result frame,
	// because the client drops it.
	mu       sync.Mutex
	finished bool
}

// kill stops the whole process group of the command. The reaped guard is the business of this
// caller; procterm.KillGroup() holds why. Its error is dropped because the decision is already made:
// KillGroup falls back to the direct child, and procterm.Drain bounds the output whether the signal
// landed or not.
func (bp *bashProc) kill() {
	if bp.cmd == nil {
		return
	}
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.reaped.Load() {
		return
	}
	_ = procterm.KillGroup(bp.cmd.Process)
}

// pid returns the pid of the command, or 0 before it started.
func (bp *bashProc) pid() int {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.cmd == nil || bp.cmd.Process == nil {
		return 0
	}
	return bp.cmd.Process.Pid
}

// handleBashCancel kills a running bash command by its message ID. No response frame is sent.
func (h *handler) handleBashCancel(frame *protocol.Frame) {
	params, err := protocol.ParseBashCancelParams(frame)
	if err != nil {
		logging.For(logging.Bridge).Warnf("agent: bash_cancel parse error: %v", err)
		return
	}

	h.mu.Lock()
	bp, ok := h.bashProcs[params.TargetMsgID]
	if ok {
		delete(h.bashProcs, params.TargetMsgID)
	}
	h.mu.Unlock()

	if !ok {
		logging.For(logging.Bridge).Infof("agent: bash_cancel MsgID=%d not found (already completed)", params.TargetMsgID)
		return
	}

	if pid := bp.pid(); pid > 0 {
		logging.For(logging.Bridge).Infof("agent: bash_cancel MsgID=%d killing process group pgid=%d", params.TargetMsgID, pid)
	}
	bp.kill()
	// Closing done releases the handleBash goroutine that waits on it.
	select {
	case <-bp.done:
		// handleBash closed it already
	default:
		close(bp.done)
	}
}
