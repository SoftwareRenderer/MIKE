package sandbox

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"

	"mike/pkg/logging"
	"mike/pkg/sandboxruntime"
)

// podmanExec runs one podman command and returns its combined output.
func (sm *SandboxManager) podmanExec(args ...string) ([]byte, error) {
	return sm.rt.PodmanExec(args...)
}

// podmanCommand is how this package starts podman. It delegates to sandboxruntime.PodmanCommand so the
// environment allowlist and WaitDelay are set in one place: cmd.Wait waits for the output pipes, not only
// the process, and a wedged container holds them open.
func podmanCommand(args ...string) *exec.Cmd {
	return sandboxruntime.PodmanCommand(args...)
}

// podmanCommandContext is podmanCommand bounded to a context. WaitDelay bounds only a subprocess's output
// pipes, so a long-running one — an attached `start`, a pull — outlives every other kind of cancellation. Only
// a cancelled context ends the subprocess itself.
func podmanCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return sandboxruntime.PodmanCommandContext(ctx, args...)
}

// streamPodman runs a podman command whose output is worth watching - a pull or a build takes minutes.
// stdout and stderr share one pipe because podman writes progress to stderr, and one interleaved stream
// renders readably. onProgress may be nil; every line is logged under logTag either way. The error names
// op and image so a caller can show it as-is.
func (sm *SandboxManager) streamPodman(cmd *exec.Cmd, op, image, logTag string, onProgress func(line string)) error {
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close() // an io.Pipe close never fails; this only releases the reader
		_ = pr.Close()
		return fmt.Errorf("start %s: %w", op, err)
	}

	// stdout and stderr share one pipe so the two arrive in the order podman wrote them.
	go func() {
		scanner := bufio.NewScanner(pr)
		for scanner.Scan() {
			line := scanner.Text()
			if onProgress != nil {
				onProgress(line)
			}
			logging.For(logging.Sandbox).Infof("%s: %s", logTag, line)
		}
	}()

	waitErr := cmd.Wait()
	_ = pw.Close() // signal EOF to reader goroutine
	if waitErr != nil {
		return fmt.Errorf("%s image %s: %w", op, image, waitErr)
	}
	return nil
}
