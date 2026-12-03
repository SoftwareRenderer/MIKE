package sandboxruntime

// The environment handed to the podman CLI. Rootless podman reads it: storage is keyed off the user,
// temporary volumes live under an XDG directory, and the systemd cgroup manager is reached over D-Bus.
// cmd.Env is never left nil — that would hand the server's own MIKE_ENCRYPTION_KEY to every podman call.
//
// This is the podman CLIENT's environment: nothing here reaches a container (that is containerEnvArgs in
// backend/sandbox), and deleting an entry can break sandboxing in a way that reads like a podman bug.

import (
	"context"
	"os/exec"

	"mike/pkg/subproc"
)

// podmanBinary is the podman CLI. It is a variable so a test can point a subprocess at a stub, the way
// backend/git does.
var podmanBinary = "podman"

// podmanEnvNames is the part of the server's environment the podman CLI is given.
var podmanEnvNames = map[string]bool{
	"PATH":    true, // conmon, runsc and the storage drivers are resolved through it
	"HOME":    true, // rootless storage is keyed off the user (~/.local/share/containers)
	"USER":    true,
	"LOGNAME": true,
	"TERM":    true,
	"LANG":    true,
	"TZ":      true,
	"TMPDIR":  true, // podman builds image-build contexts and overlay mounts under it
	"TMP":     true,
	"TEMP":    true,

	// The rootless trio. XDG_RUNTIME_DIR holds the per-user tmpfs that podman's temporary storage and its
	// D-Bus socket depend on; DBUS_SESSION_BUS_ADDRESS reaches the systemd user manager, the default cgroup
	// manager. Without them podman fails to start a container or silently uses a different store.
	"XDG_RUNTIME_DIR":          true,
	"XDG_CACHE_HOME":           true,
	"XDG_CONFIG_HOME":          true,
	"XDG_DATA_HOME":            true,
	"DBUS_SESSION_BUS_ADDRESS": true,
	"DBUS_SYSTEM_BUS_ADDRESS":  true,
	"XDG_SESSION_TYPE":         true,
	"NOTIFY_SOCKET":            true, // sd_notify, used when podman is socket-activated

	// Registry auth and podman's own config discovery. A pull that cannot find REGISTRY_AUTH_FILE fails on
	// a private image with "authentication required", which reads as user misconfiguration.
	"REGISTRY_AUTH_FILE":       true,
	"CONTAINERS_GRAPHROOTLESS": true,
	"DOCKER_HOST":              true,
	"CONTAINER_HOST":           true,
	"CONTAINER_SSH_URL":        true,

	// TLS trust, so an internal registry signed by a private CA still verifies.
	"SSL_CERT_FILE":        true,
	"SSL_CERT_DIR":         true,
	"NODE_EXTRA_CA_CERTS":  true,
	"SSL_CERT_FILE_PODMAN": true,

	"IN_container":   true, // podman's own "am I inside a container" marker, read on nested runs
	"NO_PROXY_HOSTS": true, // how podman reaches a registry the proxy should not intercept
}

// podmanEnvPrefixes are families allowed in bulk: podman reads its behaviour out of CONTAINERS_*, PODMAN_*
// and DOCKER_*, and enumerating its variables exactly would be wrong. Nothing secret in this deployment is
// named by them.
var podmanEnvPrefixes = []string{"CONTAINERS_", "PODMAN_", "DOCKER_", "LC_"}

// isPodmanSafeEnv reports whether an environment variable name may reach the podman CLI.
var isPodmanSafeEnv = subproc.Allows(podmanEnvNames, podmanEnvPrefixes)

// PodmanEnv answers the environment for a podman subprocess: the allowlisted part of the server's
// environment, then extras. Extras go last, because os/exec keeps the LAST occurrence of a key.
//
// Empty values are dropped rather than passed through: podman treats an empty XDG_RUNTIME_DIR as a fatal
// "cannot find runtime directory" rather than falling back, where an absent one is handled.
func PodmanEnv(extra ...string) []string {
	return append(subproc.Inherit(isPodmanSafeEnv, subproc.DropEmpty), extra...)
}

// PodmanCommand builds the *exec.Cmd for one podman invocation, with the environment allowlist and
// PodmanWaitDelay already set. It is the podman counterpart of git.Command, for the same reason: a spawn
// outside it carries neither, and one call site (`podman pull` in the registry client) had already drifted
// away from the rule that every podman subprocess carries a WaitDelay.
//
// A caller that needs a long-lived process with pipes (the bridge's `podman exec -i`) takes the *exec.Cmd
// and owns the process; the environment is not one of the things it may change.
func PodmanCommand(args ...string) *exec.Cmd {
	return configurePodman(exec.Command(podmanBinary, args...))
}

// PodmanCommandContext is PodmanCommand bounded to a context.
func PodmanCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return configurePodman(exec.CommandContext(ctx, podmanBinary, args...))
}

// configurePodman applies the two invariants every podman subprocess must carry, from both constructors. It
// takes a built *exec.Cmd rather than a context so the context-free form can share it without a nil context.
func configurePodman(c *exec.Cmd) *exec.Cmd {
	return subproc.Bind(c, PodmanEnv(), PodmanWaitDelay)
}
