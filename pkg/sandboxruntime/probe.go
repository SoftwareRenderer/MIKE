package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"mike/pkg/logging"
	"mike/pkg/subproc"
)

// The container probe. Runtime.GVisorAvailable() answers "is runsc installed"; this answers "did a gVisor
// container run", and a host can pass the first and fail the second. Boot keeps using the presence probe,
// so nothing here starts a container on the way up — see
// `docs/sandbox-runtime.md → Two availability probes, one sweep`.

const (
	// ProbeTimeout bounds one probe. It sits well above a healthy create+start, because the first probe
	// on a fresh host may still be unpacking layers.
	ProbeTimeout = 90 * time.Second

	// probeContainerPrefix keeps this container out of the `kanban-sandbox-` family, which the startup
	// sweep and the e2e teardown delete by name.
	probeContainerPrefix = "mike-sandbox-probe"

	// probeCommand exits on its own, so `start -a` returns once the guest has run something.
	probeCommand = "/bin/true"

	// probeReasonMax caps the podman output that reaches a caller's message.
	probeReasonMax = 240
)

// ProbeSandbox starts one throwaway gVisor container of image and returns why this host cannot run
// one, or nil when it ran. Only the runtime and the storage layer are under test: the container mounts
// nothing and gets no capability or network.
//
// A missing image counts as usable — the store answered, so the sandbox works and the absent image is
// the caller's to report.
func (r *Runtime) ProbeSandbox(ctx context.Context, image string) error {
	if !r.GVisorAvailable("container") {
		return errors.New("runsc or podman is not installed or does not answer; the runtime log names which")
	}
	if err := ValidateImageRef(image); err != nil {
		return err
	}

	name := fmt.Sprintf("%s-%d", probeContainerPrefix, os.Getpid())
	var created bool
	defer func() {
		if created {
			if err := r.RemoveContainer(name); err != nil {
				logging.For(logging.Runtime).Warnf("probe container %s survived the probe: %v", name, err)
			}
		}
	}()

	createArgs := append(GVisorCreateArgs(name), "--network", "none", image, probeCommand)
	out, err := r.PodmanExecContext(ctx, createArgs...)
	if err != nil {
		if imgErr := ImageAvailabilityError(image, out); imgErr != nil {
			logging.For(logging.Runtime).Infof("sandbox probe: %v (the store answered, so the sandbox is usable)", imgErr)
			return nil
		}
		return fmt.Errorf("create probe container: %w (%s)", err, probeReason(out))
	}
	created = true

	// ignore-cgroups is a podman global option, so it precedes the verb.
	out, err = r.PodmanExecContext(ctx, "--runtime-flag", "ignore-cgroups=true", "start", "-a", name)
	if err != nil {
		return fmt.Errorf("start probe container: %w (%s)", err, probeReason(out))
	}
	return nil
}

// probeReason picks the line worth reading: podman prints a structured `level=error` line and then the
// bare error, and the bare error names the cause.
func probeReason(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fallback := ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "time=") {
			return clip(line, probeReasonMax)
		}
		if fallback == "" {
			fallback = line
		}
	}
	if fallback == "" {
		return "no output"
	}
	return clip(fallback, probeReasonMax)
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// RunscVersion returns the installed runsc release, such as "release-20261109.0". It returns "" when no
// runsc on PATH answers `--version`, or answers without a version line.
//
// It reports presence only. runsc prints its version even when its gvisor-bin/ sidecars are missing.
// Runtime.ProbeSandbox() answers whether a container runs.
func (r *Runtime) RunscVersion() string {
	version, err := r.runscVersion()
	if err != nil {
		return ""
	}
	return version
}

// probeRunscVersion runs `runsc --version` once. The error names the failure that left no answer: no
// binary on PATH, or a binary that did not print. GVisorAvailable logs it.
func probeRunscVersion() (string, error) {
	runscPath, err := exec.LookPath("runsc")
	if err != nil {
		return "", fmt.Errorf("runsc not found in PATH: %w", err)
	}
	runscCmd := exec.Command(runscPath, "--version")
	// Not PodmanCommand: that constructor pins the binary to podman, and this probe must run runsc
	// (a host with podman but no runsc is the exact case being detected). The environment is the same
	// allowlist — it is the container-runtime CLI environment, and runsc needs none of it — and it
	// carries the WaitDelay through the same helper, so the pairing is not hand-copied here.
	subproc.Bind(runscCmd, PodmanEnv(), PodmanWaitDelay)
	out, err := runscCmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("runsc version check failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return parseRunscVersion(string(out)), nil
}

// runscVersionMaxBytes bounds the release token. The answer reaches the browser as a System Info row, so
// the bound applies while parsing.
const runscVersionMaxBytes = 64

// parseRunscVersion returns the release token from `runsc --version`, which answers two lines:
//
//	runsc version release-20261109.0
//	spec: 1.2.1
//
// It drops the `spec:` line: no decision here reads the OCI version runsc speaks. Any other first line
// returns "", so subprocess output that is not a version line never becomes a version.
func parseRunscVersion(out string) string {
	const prefix = "runsc version "
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if !strings.HasPrefix(line, prefix) {
		return ""
	}
	version := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	if version == "" || len(version) > runscVersionMaxBytes {
		return ""
	}
	// A release is one token: no whitespace, no control character.
	for _, r := range version {
		if r <= ' ' || r == '\x7f' {
			return ""
		}
	}
	return version
}

// GVisorAvailable reports whether gVisor (runsc) and podman are both usable, and logs what it found
// under logTag.
//
// It is the only gVisor availability probe: the task sandbox manager and the extension sandbox manager
// both call here, so they cannot disagree about whether this host can run a gVisor container at all, and
// both fail closed the same way.
func (r *Runtime) GVisorAvailable(logTag string) bool {
	version, err := r.runscVersion()
	if err != nil {
		logging.For(logging.Runtime).Warnf("gVisor is not usable (probe %s): %v", logTag, err)
		return false
	}
	logging.For(logging.Runtime).Infof("runsc version (probe %s): %s", logTag, version)
	if _, err := exec.LookPath("podman"); err != nil {
		logging.For(logging.Runtime).Infof("podman not found in PATH (probe %s): %v", logTag, err)
		return false
	}
	return true
}
