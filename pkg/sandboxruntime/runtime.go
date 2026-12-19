// Package sandboxruntime discovers and drives the container runtime the sandboxes need:
// rootless podman with gVisor's runsc, where the sandbox-bridge binary is, and the startup
// sweep that removes containers a previous process left behind.
// Availability comes from one probe, so a task sandbox and an extension sandbox cannot
// disagree about whether this host can run gVisor.
package sandboxruntime

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mike/pkg/logging"
	"mike/pkg/subproc"
)

// ValidateProjectName rejects a project name that would break a container image name, a mount path, or a
// shell command: empty, a leading dash (flag injection), a control character, a ".." segment, a name that
// names no directory (both move the mount, /home/sandbox/<name>), or anything outside letters, digits,
// spaces and -_./.
//
// Names flow into ProjectImageName() and into mount paths, so this is the earliest point to reject them;
// downstream callers validate again.
func ValidateProjectName(name string) error {
	if name == "" {
		return errors.New("project name must not be empty")
	}
	if len(name) > 256 {
		return errors.New("project name must not exceed 256 characters")
	}
	for _, r := range name {
		if r < ' ' || r == '\x7f' {
			return errors.New("project name must not contain control characters")
		}
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == ' ' || r == '-' || r == '_' || r == '.' || r == '/') {
			return fmt.Errorf("project name contains invalid character %q", string(r))
		}
	}
	if name[0] == '-' {
		return errors.New("project name must not start with a dash")
	}
	// The name is interpolated into the container mount path (/home/sandbox/<name>), so a ".." segment
	// would relocate the mount — and with it the read-write worktree bind — elsewhere in the container.
	// Dots inside a segment ("my..project") stay fine; only whole segments count.
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return errors.New("project name must not contain '..' path segments")
		}
	}
	// MountPath is Join(mountRoot, name), so a name that cleans to nothing makes this project's mount the
	// shared root instead of a directory below it. A "." segment inside a longer name is collapsed by Join
	// and stays allowed.
	switch filepath.Clean(name) {
	case ".", "/":
		return fmt.Errorf("project name %q names no directory of its own", name)
	}
	return nil
}

// Boot answers how the process started, as far as the container runtime is concerned. Every field is
// decided once at startup (backend/startup) and passed down, because each one controls something a
// per-call re-read gets wrong: whether this process may delete the host's leftover sandbox containers,
// where the bridge binary is found, and which runsc binary the containers run on.
type Boot struct {
	// SweepStaleContainersAtBoot claims the host's container namespace: it lets the boot sweep delete every
	// stale kanban-* container family. That is a host-wide delete, so the zero value declines it. A test
	// binary or an ad-hoc caller that swept would take a live server's language servers with it.
	SweepStaleContainersAtBoot bool
	// AgentPath overrides where the sandbox-bridge binary is looked for. Empty searches beside the
	// executable, which is where `make bridge` puts it.
	AgentPath string
	// RunscPath pins the runsc binary the containers run on. Empty searches PATH once at construction.
	// Passing it as a decision is the fix for the stale-install class: podman's own `--runtime runsc`
	// lookup can land on a different, older binary than the one this process probed, and it did on a
	// real host. Startup refuses a configured path that is not executable.
	RunscPath string
	// BuildRunscPath is the runsc binary the image-build lane runs on, for a host where one release
	// carries task sandboxes and a different one carries buildah under runsc: the current release
	// refuses buildah's guest-side userns writes that an older one allowed. Empty runs the build
	// lane on RunscPath. The build probe measures this binary; the relay's peer verification never
	// sees it.
	BuildRunscPath string
	// RelayExePath names the binary that carries the internal --netrelay mode. Empty means this
	// process's own executable — the product answer, since the relay is a mode of the server.
	// A server compiled into a test binary has no main flags, and its tests point this at the built
	// ./mike.
	RelayExePath string
}

// Runtime holds the low-level podman and gVisor operations the sandbox managers use. It is built with a
// Boot, so the decisions about the host are made once, where the process started.
type Runtime struct {
	boot Boot
	// runscPath resolves the runsc binary once per Runtime: the Boot decision when one was configured,
	// else a single PATH search. Every `--runtime` argument, the version probe and the relay capability
	// probe read this one answer, so no caller ever asks podman (or PATH) to pick a runtime on its own.
	runscPath func() string
	// runscVersion caches the host's runsc release. The probe runs once per Runtime: a host's runsc does
	// not change while the server runs, and the availability check and the About row must read one answer.
	runscVersion func() (string, error)
	// networkProxy caches one probe of the relay attach flag, measured on the same binary the containers
	// run on.
	networkProxy func() networkProxyAnswer
}

// NewRuntimeWithBoot creates a Runtime with the boot decisions this process was started with.
func NewRuntimeWithBoot(boot Boot) *Runtime {
	r := &Runtime{boot: boot}
	pathOnce := sync.OnceValues(func() (string, error) { return resolveRunscPath(boot.RunscPath), nil })
	r.runscPath = func() string { p, _ := pathOnce(); return p }
	r.runscVersion = sync.OnceValues(func() (string, error) { return probeRunscVersionAt(r.RunscPath()) })
	proxyOnce := sync.OnceValues(func() (networkProxyAnswer, error) { return r.probeNetworkProxy(), nil })
	r.networkProxy = func() networkProxyAnswer { a, _ := proxyOnce(); return a }
	return r
}

// RunscPath returns the runsc binary this process drives, as resolved once from Boot. It is the only
// value any `--runtime` argument takes.
func (r *Runtime) RunscPath() string { return r.runscPath() }

// BuildRunscPath returns the runsc binary the image-build lane drives: the Boot override when the
// host names one, the task runtime otherwise.
func (r *Runtime) BuildRunscPath() string {
	if r.boot.BuildRunscPath != "" {
		return r.boot.BuildRunscPath
	}
	return r.runscPath()
}

// BuildRunscVersion answers the release of the binary the build lane drives — its own probe when
// the lane is a different binary than the tasks run on, the cached task answer otherwise.
func (r *Runtime) BuildRunscVersion() (string, error) {
	if r.boot.BuildRunscPath == "" || r.boot.BuildRunscPath == r.runscPath() {
		return r.runscVersion()
	}
	return probeRunscVersionAt(r.boot.BuildRunscPath)
}

// resolveRunscPath answers the binary name for a Boot decision: the configured path verbatim, else a
// PATH search, else the bare name — which keeps today's behaviour on a host where runsc sits in no PATH
// at all, and lets the version probe refuse it by name.
func resolveRunscPath(configured string) string {
	if configured != "" {
		return configured
	}
	if p, err := exec.LookPath("runsc"); err == nil {
		return p
	}
	return "runsc"
}

// Boot returns the decisions this Runtime was built with. A consumer receives the value at
// construction and never asks again, so this is how the zero-value refusal of the host sweep stays
// pinned by TestBootDeclinesTheHostSweepByDefault.
func (r *Runtime) Boot() Boot { return r.boot }

// PodmanWaitDelay bounds how long a podman subprocess may hold its output pipes after it exits or
// its context is cancelled. cmd.Wait waits for the pipes, not only the process, so a container that
// stops answering hangs it forever - and a cancelled context does not help, because Wait keeps
// waiting on the pipes after the kill. Ten seconds is well past any healthy drain and well inside
// the 15 s shutdown budget.
const PodmanWaitDelay = 10 * time.Second

// PodmanExec runs one podman command and returns its combined output.
//
// The watch is the only bound on the calls here: most of them have no caller worth cancelling (stop a
// container, remove one, inspect one — they must finish whatever the browser asked for), so a context
// would bound the wrong thing. What a wedged rootless podman needs is a line naming what is still running.
func (r *Runtime) PodmanExec(args ...string) ([]byte, error) {
	cmd := PodmanCommand(args...)
	stop := subproc.Watch(podmanLabel(args), subproc.SlowWait, podmanSlowLog)
	out, err := cmd.CombinedOutput()
	stop()
	return out, err
}

// PodmanExecContext is PodmanExec bounded to the context's deadline. It is for the best-effort calls,
// such as the startup sweep, where a wedged podman must not block the caller indefinitely.
func (r *Runtime) PodmanExecContext(ctx context.Context, args ...string) ([]byte, error) {
	cmd := PodmanCommandContext(ctx, args...)
	stop := subproc.Watch(podmanLabel(args), subproc.SlowWait, podmanSlowLog)
	out, err := cmd.CombinedOutput()
	stop()
	return out, err
}

// podmanSlowLog is the logger a slow podman child reports through. Warn, not Error: the run is still
// going and nothing has failed, so an operator reading "podman inspect has been running for 30s" knows
// where to look before concluding the server is hung.
func podmanSlowLog(format string, args ...any) {
	logging.For(logging.Sandbox).Warnf(format, args...)
}

// podmanLabel names a podman operation for the log: the verb and the first operand, which is the
// container or image an operator needs to see ("podman inspect kanban-sandbox-frost-amber"). Flags are
// skipped, so `rm -f <name>` keeps its name. The cost is that a flag value can occupy the second slot
// (`create --runtime runsc` labels as "podman create runsc"), which is accepted rather than resolved by a
// table of which podman flags take values: a wrong table would hide the operand.
func podmanLabel(args []string) string {
	verbs := make([]string, 0, 2)
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		verbs = append(verbs, a)
		if len(verbs) == 2 {
			break
		}
	}
	return strings.TrimSpace("podman " + strings.Join(verbs, " "))
}

// staleCleanupTimeout bounds the startup sweep for containers left behind by a
// previous run. A wedged podman must never block server startup.
const staleCleanupTimeout = 15 * time.Second

// staleContainerNames keeps the containers a startup sweep may reclaim: everything not running.
//
// The sweep matches a whole name family by prefix, so removing a running container takes a working
// sandbox away from the server still talking to it; an unreadable state stays in the sweep, which
// is what a half-dead name-holder looks like.
func staleContainerNames(names []string, isRunning func(string) (bool, error)) []string {
	var stale []string
	for _, name := range names {
		if running, err := isRunning(name); err == nil && running {
			continue
		}
		stale = append(stale, name)
	}
	return stale
}

// CleanupStaleContainers force-removes every non-running container whose name matches podman's
// nameFilter (a regex, so a bare prefix matches the whole family), best-effort and time-bounded.
// Both sandbox managers need it on startup, so the loop exists once here; running containers stay,
// per staleContainerNames.
func (r *Runtime) CleanupStaleContainers(logTag, nameFilter string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), staleCleanupTimeout)
	defer cancel()

	out, err := r.PodmanExecContext(ctx, "ps", "-a", "--filter", "name="+nameFilter, "--format", "{{.Names}}")
	if err != nil {
		logging.For(logging.Runtime).Warnf("startup: failed to list stale containers (probe %s): %v", logTag, err)
		return nil
	}
	var removed []string
	for _, name := range staleContainerNames(strings.Fields(strings.TrimSpace(string(out))), r.IsRunning) {
		if rmErr := r.RemoveContainer(name); rmErr != nil {
			logging.For(logging.Runtime).Warnf("startup: failed to remove stale %s container %s: %v", logTag, name, rmErr)
			continue
		}
		logging.For(logging.Runtime).Infof("startup: removed stale %s container %s", logTag, name)
		removed = append(removed, name)
	}
	return removed
}

// ContainerExists reports whether a container with this name exists.
func (r *Runtime) ContainerExists(name string) (bool, error) {
	_, err := r.PodmanExec("inspect", "-t", "container", name)
	if err != nil {
		return false, nil
	}
	return true, nil
}

// IsRunning reports whether the container is running in podman.
func (r *Runtime) IsRunning(name string) (bool, error) {
	out, err := r.PodmanExec("inspect", "-f", "{{.State.Running}}", name)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// ContainerMountSource answers the host source path of the bind mount whose destination (the path
// inside the container) equals dest. No matching mount answers the empty string, and only an unreadable
// container is an error. It is how a stale container is detected: its worktree bind mount does not
// match the project's current path.
func (r *Runtime) ContainerMountSource(name, dest string) (string, error) {
	out, err := r.PodmanExec("inspect", "-f", "{{json .Mounts}}", name)
	if err != nil {
		return "", err
	}
	var mounts []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	}
	if err := json.Unmarshal(out, &mounts); err != nil {
		return "", fmt.Errorf("parse container mounts: %w", err)
	}
	cleanDest := filepath.Clean(dest)
	for _, m := range mounts {
		if m.Type == "bind" && filepath.Clean(m.Destination) == cleanDest {
			return m.Source, nil
		}
	}
	return "", nil
}

// AgentBinaryPath resolves the path to the sandbox-bridge binary: the path this Runtime was built
// with (startup.Config.AgentPath, for a host where the bridge is not beside the executable), then the
// locations relative to the executable.
func (r *Runtime) AgentBinaryPath() (string, error) {
	if p := r.boot.AgentPath; p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	for _, name := range []string{"sandbox-bridge", "sandbox/sandbox-bridge"} {
		candidate := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	for _, name := range []string{"sandbox-bridge", "sandbox/sandbox-bridge"} {
		if _, err := os.Stat(name); err == nil {
			return name, nil
		}
	}
	return "", errors.New("sandbox-bridge binary not found")
}

// SanitizeID rewrites id into a valid podman container name, or refuses when nothing valid is left.
func (r *Runtime) SanitizeID(id string) (string, error) {
	var result strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			result.WriteRune(r)
		} else {
			result.WriteRune('-')
		}
	}
	s := result.String()
	s = strings.Trim(s, "-_.")
	for len(s) > 0 && !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		s = s[1:]
	}
	if s == "" {
		return "", fmt.Errorf("%q contains no valid container name characters", id)
	}
	return s, nil
}
