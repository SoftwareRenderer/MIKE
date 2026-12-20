package sandbox

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"

	"mike/pkg/logging"
	"mike/pkg/sandboxruntime"
)

// podmanExec runs one podman command and returns its combined output.
func (sm *SandboxManager) podmanExec(args ...string) ([]byte, error) {
	if sm.podmanRun != nil {
		return sm.podmanRun(args...)
	}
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

// baseArchiveGzipLevel is the compression a base image is handed in at. The cheapest level is the right one:
// a build's own steps take minutes, so the seconds a higher ratio costs are not worth buying.
const baseArchiveGzipLevel = gzip.BestSpeed

// saveImageArchive writes one image out as a gzipped docker-archive. podman puts the archive on stdout and its
// progress on stderr, and the gzip is this process's own work: piping through a second subprocess would put the
// whole uncompressed archive in memory, or on disk beside the file it exists to shrink. The guest's builder
// imports the result — docs/adr/0002.
func saveImageArchive(ctx context.Context, image, dst string) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create the image archive %s: %w", dst, err)
	}
	gz, err := gzip.NewWriterLevel(f, baseArchiveGzipLevel)
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("compress the image archive %s: %w", dst, err)
	}
	cmd := podmanCommandContext(ctx, "save", "--format", "docker-archive", image)
	cmd.Stdout = gz
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	// The gzip trailer is what makes the file readable at all, so the writer is closed whatever the subprocess
	// answered — and an archive that never finished must not survive to be handed to the guest.
	closeErr := gz.Close()
	if err := f.Close(); closeErr == nil {
		closeErr = err
	}
	if runErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		if runErr != nil {
			return fmt.Errorf("write the image archive for %s: %w: %s", image, runErr, lastLine(stderr.String()))
		}
		return fmt.Errorf("write the image archive for %s: %w", image, closeErr)
	}
	return nil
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
