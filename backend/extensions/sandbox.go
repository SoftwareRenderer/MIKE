package extensions

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"mike/backend/types"
	"mike/pkg/bridge"
	"mike/pkg/logging"
	"mike/pkg/sandboxruntime"
)

const (
	// ExtensionContainerPrefix is the prefix for extension sandbox container names.
	ExtensionContainerPrefix = "kanban-ext"
	// DefaultExtensionMemory bounds an extension sandbox whose manifest declares no limit. The budget charges
	// it as a reservation whether or not the container uses it, and reaching it kills the container instead
	// of slowing it. The value is what gopls needs with a granted dependency directory; a peak measured
	// without one is too low. A negative limit in the manifest means no bound.
	DefaultExtensionMemory = 4096
	// extensionLivenessTTL is the cache duration for liveness check results.
	extensionLivenessTTL = 5 * time.Minute
	// ExtensionStopGracePeriod lets a quick reconnect avoid the cost of restarting the container.
	// backend/lsp's LSPIdleTTL is defined from it, so a connection never outlives the server in it.
	ExtensionStopGracePeriod = 15 * time.Minute
)

// memory implements the tracker call; the nil-tracker rule is sandboxruntime.MemoryOrDefault's.
func (sm *ExtensionSandboxManager) memory() sandboxruntime.MemoryUsage {
	return sandboxruntime.MemoryOrDefault(sm.mem)
}

// ExtensionSandboxManager runs one container per extension and keeps it alive for as long as a bridge
// session holds it. Sessions are counted; the last one out starts a grace period, after which the
// container is stopped. docs/sandbox-runtime.md.
type ExtensionSandboxManager struct {
	mu            sync.Mutex
	rt            *sandboxruntime.Runtime
	refs          map[string]int                    // extID -> active bridge-connection count
	states        map[string]*extensionSandboxState // extID -> runtime state
	mem           sandboxruntime.MemoryUsage        // each container's memory, looked up by containerName
	registry      *RegistryClient
	store         *ExtensionStore
	available     bool
	extensionsDir string
	workspaceDir  string
	// imageProbe answers "is this image built on this host" for a legacy short ref. Production leaves
	// it nil and podman answers; a test states the answer, because which tags happen to sit in this
	// machine's image storage is not a fact a unit test can assert about.
	imageProbe func(string) bool
	// deathProbe answers how one container ended. Production leaves it nil and podman answers; a test states
	// the answer, because a real memory-controller kill is not something a unit test can produce.
	deathProbe func(name string) (sandboxruntime.ContainerDeath, bool, error)
	// extraMountRoots is the resolved MIKE_EXT_MOUNT_ROOTS list, wired once by NewServer. The mount
	// set is fixed when a container is created, so reading the variable per policy would let a later
	// container disagree with an earlier one about what the operator declared.
	extraMountRoots []string
}

// SetExtraMountRoots wires resolved MIKE_EXT_MOUNT_ROOTS; must be called before any sandbox starts.
func (sm *ExtensionSandboxManager) SetExtraMountRoots(roots []string) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.extraMountRoots = append([]string(nil), roots...)
}

// extensionSandboxState tracks the runtime state of an extension sandbox.
type extensionSandboxState struct {
	containerName string
	// sessions are the live bridge connections into this container, each with the `podman exec`
	// behind it. There is no single "the" client: a language server belongs to one workspace, so
	// every consumer gets its own connection and the agent keeps its session on that connection.
	sessions      map[*bridge.Client]*exec.Cmd
	ports         []types.AssignedPort
	lastCheckedAt time.Time
	isAlive       bool
	// stopTimer fires after ExtensionStopGracePeriod when refcount hits 0.
	// Cancelled if a new client connects before it fires.
	stopTimer *time.Timer
	// mountedProjects is the sorted list of host project paths mounted into the container (each
	// at /mnt/<project-dirname>); a change in this set means the container must be recreated.
	mountedProjects []string
	// customMounts is the sorted list of "host:container:mode" strings for the
	// extension's SandboxConfig.Mounts, used to detect when custom mounts
	// (e.g. a node_modules mount) have changed and the container needs recreation.
	customMounts []string
	// envs is the sorted "KEY=VALUE" list the container was created with. The
	// environment is fixed at creation, so an env change needs a recreate — including
	// the granted dependency assignment, so revoking a grant recycles the sandbox.
	envs []string
	// memLimitMB is the limit this container was created with, in MB, or 0 when it is unlimited. It is
	// recorded here because the manifest's own limit can change while the container is running.
	memLimitMB int64
}

// NewExtensionSandboxManager builds the manager; boot decides whether this process may sweep a host
// left by an earlier run.
func NewExtensionSandboxManager(reg *RegistryClient, store *ExtensionStore, boot sandboxruntime.Boot) *ExtensionSandboxManager {
	rt := sandboxruntime.NewRuntimeWithBoot(boot)
	sm := &ExtensionSandboxManager{
		rt:            rt,
		refs:          make(map[string]int),
		states:        make(map[string]*extensionSandboxState),
		mem:           sandboxruntime.NewMemoryTracker(rt),
		registry:      reg,
		store:         store,
		available:     rt.GVisorAvailable("ext-sandbox"),
		extensionsDir: "extensions",
	}
	if sm.available {
		logging.For(logging.Sandbox).Info("gVisor available, extension sandboxing enabled")
	} else {
		logging.For(logging.Sandbox).Info("gVisor not available, extension sandboxing disabled")
	}
	// Clean up stale containers from previous runs — only when this process claimed that authority at
	// startup (the same Boot the task sandbox manager gets), and only when there is a gVisor to sweep
	// for in the first place.
	if sm.available && boot.SweepStaleContainersAtBoot {
		sm.cleanupStaleContainers()
		// The same authority that reclaims a stale container reclaims the temp directory an interrupted
		// install left, which is the other half of what a killed installer leaves behind.
		SweepInterruptedTemp()
	}
	return sm
}

// cleanupStaleContainers removes any kanban-ext-* containers left behind. The list call is
// time-bounded: a wedged podman must not block server startup.
func (sm *ExtensionSandboxManager) cleanupStaleContainers() {
	sm.rt.CleanupStaleContainers("ext-sandbox", ExtensionContainerPrefix+"-")
}

// SetExtensionsDir keeps the previous directory when the value is empty.
func (sm *ExtensionSandboxManager) SetExtensionsDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	sm.extensionsDir = dir
}

// SetWorkspaceDir keeps the previous workspace when the value is empty.
func (sm *ExtensionSandboxManager) SetWorkspaceDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	sm.workspaceDir = dir
}

// MountPolicy returns the host roots an extension sandbox may mount. It is built on demand so a new
// project applies without a restart. A granted dependency directory is excluded; see
// MountPolicyForExtension.
func (sm *ExtensionSandboxManager) MountPolicy() *MountPolicy {
	return sm.mountPolicy("")
}

// MountPolicyForExtension returns MountPolicy plus the granted dependency directory, pinned
// read-only. The pin is unconditional: a granted directory is shared, so one project's turn must
// not be able to change another's dependencies.
func (sm *ExtensionSandboxManager) MountPolicyForExtension(ext *Extension) *MountPolicy {
	var grant string
	if ext != nil {
		grant = ext.SandboxConfig.DependencyGrant()
	}
	return sm.mountPolicy(grant)
}

func (sm *ExtensionSandboxManager) mountPolicy(grantHostPath string) *MountPolicy {
	var (
		workspaceDir  string
		extensionsDir string
		extraRoots    []string
		projectPaths  []string
		projectMounts []string
	)
	if sm != nil {
		workspaceDir = sm.workspaceDir
		extensionsDir = sm.extensionsDir
		// Snapshot of the wired extras under the same lock as the other fields: SetExtraMountRoots writes
		// it under the lock, so reading it outside would be an unsynchronized read.
		extraRoots = append(extraRoots, sm.extraMountRoots...)
		var err error
		if projectPaths, err = sm.store.ListProjectPaths(); err != nil {
			logging.For(logging.Sandbox).Warnf("cannot list project paths for the mount allowlist: %v", err)
			projectPaths = nil
		}
		if projectMounts, err = sm.store.ListProjectSandboxMountPaths(); err != nil {
			logging.For(logging.Sandbox).Warnf("cannot list project sandbox mounts for the mount allowlist: %v", err)
			projectMounts = nil
		}
	}

	roots := append(mountRoots(extensionsDir, workspaceDir, projectPaths, extraRoots), projectMounts...)
	readOnlyRoots := append([]string{workspaceDir}, projectPaths...)
	readOnlyRoots = append(readOnlyRoots, projectMounts...)
	if grantHostPath != "" {
		roots = append(roots, grantHostPath)
		readOnlyRoots = append(readOnlyRoots, grantHostPath)
	}
	return newMountPolicyWithReadOnly(roots, readOnlyRoots)
}

// extensionMemoryLimit returns the configured limit; a negative limit means no bound.
func extensionMemoryLimit(ext *Extension) int {
	if ext.SandboxConfig.MemoryLimit < 0 {
		return 0
	}
	return ext.SandboxConfig.MemoryLimit
}

// DependencyMount is the mount and environment assignment for one granted dependency directory. One
// derivation serves both the compatibility snapshot and the container creation.
type DependencyMount struct {
	Mount  types.SandboxMount
	Env    types.SandboxEnv
	OK     bool
	Reason string // why nothing is bound; empty when there is no grant at all, or when OK
}

// dependencyBind resolves a grant against the extension's policy. A grant that cannot be honoured
// is reported and is not fatal: the extension still starts and reports its own state.
func dependencyBind(ext *Extension, policy *MountPolicy) DependencyMount {
	host := ext.SandboxConfig.DependencyGrant()
	if host == "" {
		return DependencyMount{}
	}
	declared := ext.SandboxConfig.Dependency
	resolved, err := policy.ValidateHostPath(host)
	if err != nil {
		return DependencyMount{Reason: fmt.Sprintf("the granted directory %s cannot be mounted: %v", host, err)}
	}
	// Checked here too, not only when the grant was applied: a directory deleted afterwards would be
	// recreated by podman root-owned at container start, and the task that later fills it could not
	// write to it.
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		if err != nil {
			return DependencyMount{Reason: fmt.Sprintf("the granted directory %s is not there any more: %v", resolved, err)}
		}
		return DependencyMount{Reason: fmt.Sprintf("the granted path %s is not a directory", resolved)}
	}
	return DependencyMount{
		// Read-only, always: the mode is not a manifest's to choose and not this container's to want.
		Mount: types.SandboxMount{HostPath: resolved, ContainerPath: declared.ContainerPath, Mode: "ro"},
		// The container path, not the host path: the host path means nothing in there, and must not reach
		// a process that could report it back. Both halves are fields the manifest already states, so
		// this derives nothing the manifest could invent at runtime; an extension whose dependencies sit
		// in the checkout (node_modules) or in the image declares no cache at all and is answered above
		// with no mount.
		Env: types.SandboxEnv{Key: declared.Env, Value: declared.ContainerPath},
		OK:  true,
	}
}

// DesiredDependencyMount is what a create for ext would bind. A compatibility check needs this, not
// its own guess.
func (sm *ExtensionSandboxManager) DesiredDependencyMount(ext *Extension) DependencyMount {
	if ext == nil {
		return DependencyMount{}
	}
	return dependencyBind(ext, sm.MountPolicyForExtension(ext))
}

// withDependency appends a bound dependency to a copy of a snapshot, so a compatibility check never
// modifies the stored list.
func withDependency[T any](items []T, bind DependencyMount, add T) []T {
	if !bind.OK {
		return items
	}
	return append(append([]T(nil), items...), add)
}

// buildExtensionCreateArgs assembles the `podman create` arguments (always `--network none`) and
// returns the mounted project paths, with mounts and capabilities re-validated.
func buildExtensionCreateArgs(ext *Extension, containerName, image, runscPath string, projectMounts map[string]string, policy *MountPolicy) ([]string, []string) {
	// Container runs sleep infinity; sandbox-bridge is started via podman exec when needed.
	createArgs := append(sandboxruntime.GVisorCreateArgs(containerName, runscPath, ""), "--network", "none")

	// A malformed NAME is skipped individually so one stale entry does not block the others.
	var valid []string
	for _, cap := range ext.SandboxConfig.Capabilities {
		if err := sandboxruntime.ValidateCapability(cap); err != nil {
			logging.For(logging.Sandbox).Infof("ext=%s SKIPPED capability %q: %v", ext.ID, cap, err)
			continue
		}
		valid = append(valid, cap)
	}
	if len(valid) > 0 {
		withCaps, err := sandboxruntime.AppendCapabilities(createArgs, valid)
		if err != nil {
			logging.For(logging.Sandbox).Errorf("ext=%s granted no capabilities (%v): %v", ext.ID, valid, err)
		} else {
			createArgs = withCaps
		}
	}

	// Mount registered projects read-only at /mnt/<project-dirname>. Refused sources are still
	// recorded to maintain a stable comparison for MountsCompatible.
	mountedProjects := make([]string, 0, len(projectMounts))
	for hostPath, containerPath := range projectMounts {
		if policy != nil {
			if _, err := policy.ValidateHostPath(hostPath); err != nil {
				logging.For(logging.Sandbox).Warnf("ext=%s SKIPPED project mount: %v", ext.ID, err)
				mountedProjects = append(mountedProjects, hostPath)
				continue
			}
		}
		createArgs = append(createArgs,
			"-v", sandboxruntime.BindMountSpec(hostPath, containerPath, "ro"),
		)
		mountedProjects = append(mountedProjects, hostPath)
	}
	// Sort for deterministic comparison
	slices.Sort(mountedProjects)

	// Environment variables. Each one goes through types.SandboxEnvArgs, which can only produce `-e
	// KEY=VALUE`: a bare `-e NAME` means "copy NAME out of the podman process's environment" to
	// podman, and that process is the server, so an empty or malformed key must never reach the
	// argument vector. Skipped and logged rather than returned as an error, matching how mounts and
	// capabilities are handled here — and a manifest's envs are validated at install too.
	envArgs, err := types.SandboxEnvArgs([]types.SandboxEnv{{Key: "TERM", Value: "xterm-256color"}})
	if err != nil {
		logging.For(logging.Sandbox).Infof("ext=%s SKIPPED TERM: %v", ext.ID, err)
	}
	createArgs = append(createArgs, envArgs...)
	for _, env := range ext.SandboxConfig.Envs {
		assigned, err := types.SandboxEnvArgs([]types.SandboxEnv{env})
		if err != nil {
			logging.For(logging.Sandbox).Infof("ext=%s SKIPPED env %q: %v", ext.ID, env.Key, err)
			continue
		}
		createArgs = append(createArgs, assigned...)
	}

	// Memory limit (0 = no limit — omit the flag so the container starts unlimited)
	if memLimit := extensionMemoryLimit(ext); memLimit > 0 {
		createArgs = append(createArgs, "--memory", fmt.Sprintf("%dM", memLimit))
	}

	// The granted dependency directory, first among the mounts: where it lands is declared by the
	// extension and cannot be moved, so a borrowed mount that wants the same container path is the one
	// that has to give way (see the collision check below).
	bind := dependencyBind(ext, policy)
	if bind.OK {
		bindEnv, err := types.SandboxEnvArgs([]types.SandboxEnv{bind.Env})
		if err != nil {
			logging.For(logging.Sandbox).Infof("ext=%s SKIPPED dependency-cache env: %v", ext.ID, err)
			bindEnv = nil
		}
		createArgs = append(createArgs,
			"-v", sandboxruntime.BindMountSpec(bind.Mount.HostPath, bind.Mount.ContainerPath, bind.Mount.Mode),
		)
		createArgs = append(createArgs, bindEnv...)
		logging.For(logging.Sandbox).Infof("ext=%s mounted the granted dependency directory %s at %s (%s) and assigned %s=%s", ext.ID, bind.Mount.HostPath, bind.Mount.ContainerPath, bind.Mount.Mode, bind.Env.Key, bind.Env.Value)
	} else if bind.Reason != "" {
		logging.For(logging.Sandbox).Infof("ext=%s SKIPPED dependency directory: %s — the server resolves only what its image contains, and its environment check will say so", ext.ID, bind.Reason)
	}

	// Custom mounts, each re-checked: the container path charset keeps the
	// "<host>:<container>:rprivate,<mode>" spec from being rewritten by the value itself, and the host
	// path must resolve inside one of the app's own roots.
	for _, m := range ext.SandboxConfig.Mounts {
		if bind.OK && m.ContainerPath == bind.Mount.ContainerPath {
			// Two -v specs on one container path make podman fail the whole create, which would
			// look like a broken extension rather than a mount that collides with a declaration.
			logging.For(logging.Sandbox).Infof("ext=%s SKIPPED mount (host %q -> container %q): core mounts the granted dependency directory there", ext.ID, m.HostPath, m.ContainerPath)
			continue
		}
		if err := sandboxruntime.ValidateContainerPath(m.ContainerPath); err != nil {
			logging.For(logging.Sandbox).Infof("ext=%s SKIPPED mount (host %q): %v", ext.ID, m.HostPath, err)
			continue
		}
		resolved, err := policy.ValidateHostPath(m.HostPath)
		if err != nil {
			logging.For(logging.Sandbox).Infof("ext=%s SKIPPED mount (container %q): %v", ext.ID, m.ContainerPath, err)
			continue
		}
		// Read-only unless the caller asked for write access to a path the app owns. A path that only
		// exists because a person configured it for a project stays read-only whatever mode was asked for.
		mode := "ro"
		if m.Mode == "rw" && !policy.ForceReadOnly(resolved) {
			mode = "rw"
		}
		createArgs = append(createArgs,
			"-v", sandboxruntime.BindMountSpec(resolved, m.ContainerPath, mode),
		)
	}

	createArgs = append(createArgs, image,
		"/bin/sh", "-c",
		"chmod +x /sandbox-bridge && sleep infinity",
	)

	return createArgs, mountedProjects
}

// Create brings the extension's container up and starts it, copying the bridge in first. It answers the
// ports the extension's container was given, and replaces a sandbox whose mounts, project set or envs no
// longer match what a create would build.
func (sm *ExtensionSandboxManager) Create(ext *Extension, projectMounts map[string]string) ([]types.AssignedPort, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if !sm.available {
		return nil, errors.New("gVisor not available (runsc not installed)")
	}

	safeID, err := sm.rt.SanitizeID(ext.ID)
	if err != nil {
		return nil, fmt.Errorf("invalid extension ID for sandbox container: %w", err)
	}
	containerName := fmt.Sprintf("%s-%s", ExtensionContainerPrefix, safeID)

	exists, err := sm.rt.ContainerExists(containerName)
	if err != nil {
		return nil, fmt.Errorf("check container: %w", err)
	}
	if exists {
		logging.For(logging.Sandbox).Infof("ext=%s removing stale container %s", ext.ID, containerName)
		if rmErr := sm.rt.RemoveContainer(containerName); rmErr != nil {
			return nil, fmt.Errorf("remove stale container %s: %w", containerName, rmErr)
		}
	}

	agentPath, err := sm.rt.AgentBinaryPath()
	if err != nil {
		return nil, fmt.Errorf("sandbox-bridge binary not found: %w", err)
	}
	agentPath, err = filepath.Abs(agentPath)
	if err != nil {
		return nil, fmt.Errorf("resolve agent path: %w", err)
	}

	// Which image this container runs is a precondition, never a default (see extensionImageSource).
	image, dockerfilePath, err := sm.extensionImageSource(ext)
	if err != nil {
		return nil, err
	}

	if err := sm.ensureExtensionImage(ext, image, dockerfilePath); err != nil {
		return nil, err
	}
	if ext.ContainerConfig.Image == "" {
		sm.persistDerivedImage(ext, image)
	}

	// Per-extension on purpose: this is the one place a granted dependency directory becomes a root,
	// and it is a root for this container only.
	createArgs, mountedProjects := buildExtensionCreateArgs(ext, containerName, image, sm.rt.RunscPath(), projectMounts, sm.MountPolicyForExtension(ext))

	out, err := sm.rt.PodmanExec(createArgs...)
	if err != nil {
		if imgErr := sandboxruntime.ImageAvailabilityError(image, out); imgErr != nil {
			return nil, fmt.Errorf("create container %s: %w", containerName, imgErr)
		}
		return nil, fmt.Errorf("create container %s: %w (output: %s)", containerName, err, string(out))
	}

	cpOut, cpErr := sm.rt.PodmanExec("cp", agentPath, containerName+":"+"/sandbox-bridge")
	if cpErr != nil {
		// Both failure paths below drop the half-built container best-effort: the returned error is the
		// answer, and a leftover is reaped by the boot sweep.
		_ = sm.rt.RemoveContainer(containerName)
		return nil, fmt.Errorf("copy agent to container: %w (%s)", cpErr, cpOut)
	}

	// A bridge session is an exec, and an exec needs a running container.
	startOut, err := sm.rt.PodmanExec("--runtime-flag=overlay2=root:self", "--runtime-flag=ignore-cgroups", "start", containerName)
	if err != nil {
		_ = sm.rt.RemoveContainer(containerName)
		return nil, fmt.Errorf("start container: %w (%s)", err, startOut)
	}

	// Enforce the memory limit in the container's cgroup — runsc does not apply OCI resource
	// limits itself (see sandboxruntime.ApplyMemoryLimit). Fail open, and 0 needs no write.
	if memLimit := extensionMemoryLimit(ext); memLimit > 0 {
		if memErr := sm.rt.ApplyMemoryLimit(containerName, memLimit); memErr != nil {
			logging.For(logging.Sandbox).Warnf("ext=%s memory limit %dMB not enforced (cgroup write failed): %v", ext.ID, memLimit, memErr)
		}
	}

	logging.For(logging.Sandbox).Infof("ext=%s created and started container %s (mounts: %d projects)", ext.ID, containerName, len(projectMounts))

	// Snapshot of the extension's custom mounts and own envs for compatibility checks. The same
	// derivation the create used, so a later check wants what this container actually got — including
	// the dependency directory, if it was bound.
	bind := dependencyBind(ext, sm.MountPolicyForExtension(ext))
	customMounts := customMountSnapshot(withDependency(ext.SandboxConfig.Mounts, bind, bind.Mount))

	sm.states[ext.ID] = &extensionSandboxState{
		containerName:   containerName,
		memLimitMB:      int64(extensionMemoryLimit(ext)),
		lastCheckedAt:   time.Now(),
		isAlive:         true,
		mountedProjects: mountedProjects,
		customMounts:    customMounts,
		envs:            envSnapshot(withDependency(ext.SandboxConfig.Envs, bind, bind.Env)),
	}

	return nil, nil
}

// StartSession opens one bridge connection into the extension's container and takes the reference
// that keeps the sandbox alive. Every consumer of a language server gets its own session.
func (sm *ExtensionSandboxManager) StartSession(extID string) (*bridge.Client, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	state, ok := sm.states[extID]
	if !ok {
		return nil, fmt.Errorf("extension sandbox not created: %s", extID)
	}

	agentCmd, client, err := startBridgeLocked(state.containerName)
	if err != nil {
		return nil, err
	}
	if state.sessions == nil {
		state.sessions = make(map[*bridge.Client]*exec.Cmd)
	}
	state.sessions[client] = agentCmd
	sm.refs[extID]++
	sm.cancelStopLocked(extID, state)

	logging.For(logging.Sandbox).Infof("ext=%s started a bridge session in container %s (%d live)", extID, state.containerName, len(state.sessions))
	return client, nil
}

// startBridgeLocked spawns `podman exec -i <container> /sandbox-bridge` and wraps its pipes in a
// bridge client, recording nothing: the caller owns the process and must reap it.
func startBridgeLocked(containerName string) (*exec.Cmd, *bridge.Client, error) {
	// PodmanCommand, not exec.Command: the environment allowlist and a WaitDelay come with it, so a
	// container that stops answering cannot hold cmd.Wait open past shutdown.
	agentCmd := sandboxruntime.PodmanCommand(
		"--runtime-flag=overlay2=root:self", "--runtime-flag=ignore-cgroups",
		"exec", "-i", containerName,
		"/sandbox-bridge",
	)

	stdin, err := agentCmd.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := agentCmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	// The bridge logs to stderr, which belongs on the server's log.
	agentCmd.Stderr = os.Stderr

	if err := agentCmd.Start(); err != nil {
		stdin.Close()
		return nil, nil, fmt.Errorf("start agent: %w", err)
	}

	return agentCmd, bridge.NewClient(stdin, stdout), nil
}

func (sm *ExtensionSandboxManager) cancelStopLocked(extID string, state *extensionSandboxState) {
	if state == nil || state.stopTimer == nil {
		return
	}
	state.stopTimer.Stop()
	state.stopTimer = nil
	logging.For(logging.Sandbox).Infof("ext=%s grace period cancelled: a bridge session connected", extID)
}

// ReleaseSession closes one bridge connection and hands back the reference that came with it;
// with none left, a grace period starts and the sandbox stops if nothing reconnects.
//
// It reports whether the sandbox still knew this connection — a late hand-back must not decrement
// the count of a sandbox recreated behind the caller's back. The connection is closed either way.
func (sm *ExtensionSandboxManager) ReleaseSession(extID string, client *bridge.Client) bool {
	if client == nil {
		return false
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	state, ok := sm.states[extID]
	if !ok {
		// A client the manager never took a reference for: closing it is the caller's cleanup, and there
		// is no state left to correct.
		_ = client.Close()
		return false
	}
	agentCmd, known := state.sessions[client]
	if !known {
		_ = client.Close()
		return false
	}
	delete(state.sessions, client)
	// The kill and wait that follow are what end the bridge, so a close that reports nothing holds
	// nothing back.
	_ = client.Close()
	if agentCmd != nil && agentCmd.Process != nil {
		_ = agentCmd.Process.Kill()
		_ = agentCmd.Wait()
	}

	sm.refs[extID]--
	if sm.refs[extID] > 0 {
		return true
	}
	// A stop timer from an earlier release must not fire in the middle of this grace period.
	if state.stopTimer != nil {
		state.stopTimer.Stop()
		state.stopTimer = nil
	}
	state.stopTimer = time.AfterFunc(ExtensionStopGracePeriod, func() {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		// Only stop if refcount is still 0 (no reconnect during grace period)
		if sm.refs[extID] <= 0 {
			sm.stopLocked(extID)
		}
	})
	logging.For(logging.Sandbox).Infof("ext=%s entering %v grace period", extID, ExtensionStopGracePeriod)
	return true
}

func (sm *ExtensionSandboxManager) stopLocked(extID string) {
	state := sm.states[extID]
	if state == nil {
		return
	}

	if state.stopTimer != nil {
		state.stopTimer.Stop()
		state.stopTimer = nil
	}

	// End every bridge session. Closing the connection is what reaps the language server: the agent
	// kills its own session when the connection goes.
	for client, agentCmd := range state.sessions {
		_ = client.Close()
		if agentCmd != nil && agentCmd.Process != nil {
			_ = agentCmd.Process.Kill()
			_ = agentCmd.Wait()
		}
	}
	state.sessions = nil

	_, _ = sm.rt.PodmanExec("stop", "-t", "5", state.containerName)

	// Forgotten either way: a state kept for a container that will not stop promises a sandbox no
	// session can reach, and Create would reuse its name.

	delete(sm.refs, extID)
	delete(sm.states, extID)
	sm.memory().Forget(state.containerName)

	logging.For(logging.Sandbox).Infof("ext=%s stopped", extID)
}

// Stop stops one extension's sandbox, whatever its reference count says.
func (sm *ExtensionSandboxManager) Stop(extID string) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stopLocked(extID)
	return nil
}

// Destroy stops the sandbox, removes its container, and removes an image this host built for it.
func (sm *ExtensionSandboxManager) Destroy(extID string) error {
	sm.mu.Lock()
	state := sm.states[extID]
	sm.mu.Unlock()

	if state != nil {
		sm.Stop(extID)

		if err := sm.rt.RemoveContainer(state.containerName); err != nil {
			return fmt.Errorf("remove container: %w", err)
		}
	}

	// An image built locally goes with the extension; a pulled image belongs to the host. A manager
	// without a store has no record to look up; the container above is what Destroy owns either way.
	if sm.store == nil {
		return nil
	}
	if ext, err := sm.store.ExtensionByID(extID); err == nil && ext.IsLocalInstalled() && ext.ImageRef != "" {
		// Best-effort: an image a container elsewhere still references cannot be removed, and a leftover
		// is the host's to reclaim, not a reason to report the extension as still installed.
		if !strings.HasPrefix(ext.ImageRef, "-") {
			_, _ = sm.rt.PodmanExec("rmi", ext.ImageRef)
		}
	}

	logging.For(logging.Sandbox).Infof("ext=%s destroyed", extID)
	return nil
}

// Close stops every container this manager still believes exists.
func (sm *ExtensionSandboxManager) Close() {
	sm.mu.Lock()
	extIDs := make([]string, 0, len(sm.states))
	for extID := range sm.states {
		extIDs = append(extIDs, extID)
	}
	sm.mu.Unlock()

	for _, extID := range extIDs {
		logging.For(logging.Sandbox).Infof("shutdown: stopping ext=%s", extID)
		sm.Stop(extID)
	}
}

// ApplyMemoryLimit writes a limit to a running container; an unknown or stopped one answers nil.
func (sm *ExtensionSandboxManager) ApplyMemoryLimit(extID string, limitMB int) error {
	sm.mu.Lock()
	state, ok := sm.states[extID]
	sm.mu.Unlock()

	if !ok {
		return nil
	}
	running, err := sm.rt.IsRunning(state.containerName)
	if err != nil || !running {
		return nil
	}

	if limitMB <= 0 {
		return sm.rt.ClearMemoryLimit(state.containerName)
	}
	return sm.rt.ApplyMemoryLimit(state.containerName, limitMB)
}

// MemoryAccounting reports the memory the extension containers hold and what they are charged for.
func (sm *ExtensionSandboxManager) MemoryAccounting() (heldMB, chargeMB int64) {
	sm.mu.Lock()
	containers := make([]sandboxruntime.ContainerCharge, 0, len(sm.states))
	for _, state := range sm.states {
		if state != nil {
			containers = append(containers, sandboxruntime.ContainerCharge{Name: state.containerName, CapMB: state.memLimitMB})
		}
	}
	sm.mu.Unlock()

	return sandboxruntime.SumCharge(sm.memory(), containers)
}

// ExtensionDeath is why an extension's container is gone: the extension to open in Settings, and the limit
// it reached.
type ExtensionDeath struct {
	ContainerName string
	ExtensionName string // the name Settings shows for this extension
	OOMKilled     bool
	ExitCode      int
	LimitMB       int // the configured limit; 0 when the extension runs unbounded
	FinishedAt    time.Time
}

// DeathCause reports how this extension's container ended. found is false while the container is up, when
// no sandbox was created, and when podman could not answer. Nothing is cached: a recreated container must
// not inherit the death of the one it replaced.
func (sm *ExtensionSandboxManager) DeathCause(extID string) (ExtensionDeath, bool) {
	sm.mu.Lock()
	state, ok := sm.states[extID]
	var containerName string
	if ok && state != nil {
		containerName = state.containerName
	}
	probe := sm.deathProbe
	rt := sm.rt
	sm.mu.Unlock()

	if containerName == "" {
		return ExtensionDeath{}, false
	}
	var (
		death sandboxruntime.ContainerDeath
		found bool
		err   error
	)
	if probe != nil {
		death, found, err = probe(containerName)
	} else {
		death, found, err = rt.ContainerDeath(containerName)
	}
	if err != nil {
		// The caller is already reporting a failure, so a failure to read the cause is not a second one.
		logging.For(logging.Sandbox).Warnf("ext=%s could not read how container %s ended: %v", extID, containerName, err)
		return ExtensionDeath{}, false
	}
	if !found || !death.Exited() {
		return ExtensionDeath{}, false
	}

	limit := 0
	name := ""
	if ext, err := sm.store.ExtensionByID(extID); err == nil && ext != nil {
		limit = ext.SandboxConfig.MemoryLimit
		name = ext.Manifest.DisplayName
		if name == "" {
			name = ext.Name
		}
	}
	return ExtensionDeath{
		ContainerName: containerName,
		ExtensionName: name,
		OOMKilled:     death.OOMKilled,
		ExitCode:      death.ExitCode,
		LimitMB:       limit,
		FinishedAt:    death.FinishedAt,
	}, true
}

// MemoryStats reads the extension sandbox's cgroup v2 memory controller, returning zero stats
// (Running: false) when it was never created, is not running, or cannot be read.
//
// The resolved cgroup directory is cached per extension and invalidated on a failed read.
func (sm *ExtensionSandboxManager) MemoryStats(extID string) *types.SandboxMemoryStats {
	sm.mu.Lock()
	state, ok := sm.states[extID]
	var containerName string
	if ok {
		containerName = state.containerName
	}
	sm.mu.Unlock()

	if !ok {
		return &types.SandboxMemoryStats{}
	}

	return types.NewSandboxMemoryStats(sm.memory().Usage(containerName))
}

// IsRunning reports whether the extension's container is up, answering from the cached verdict
// inside extensionLivenessTTL.
func (sm *ExtensionSandboxManager) IsRunning(extID string) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	state := sm.states[extID]
	if state == nil {
		return false
	}

	if time.Since(state.lastCheckedAt) < extensionLivenessTTL {
		return state.isAlive
	}

	running, err := sm.rt.IsRunning(state.containerName)
	state.isAlive = running && err == nil
	state.lastCheckedAt = time.Now()
	return state.isAlive
}

// ForgetLiveness drops the cached liveness verdict for one extension so the next caller asks podman again.
// Without it a container the memory controller killed stays a live sandbox to the cache until the TTL
// expires, and every attempt fails on `can only create exec sessions on running containers`.
func (sm *ExtensionSandboxManager) ForgetLiveness(extID string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if state, ok := sm.states[extID]; ok && state != nil {
		state.isAlive = false
		state.lastCheckedAt = time.Time{}
	}
}

func customMountSnapshot(mounts []types.SandboxMount) []string {
	if len(mounts) == 0 {
		return nil
	}
	snap := make([]string, len(mounts))
	for i, m := range mounts {
		snap[i] = m.HostPath + ":" + m.ContainerPath + ":" + m.Mode
	}
	slices.Sort(snap)
	return snap
}

func envSnapshot(envs []types.SandboxEnv) []string {
	if len(envs) == 0 {
		return nil
	}
	snap := make([]string, len(envs))
	for i, e := range envs {
		snap[i] = e.Key + "=" + e.Value
	}
	slices.Sort(snap)
	return snap
}

// MountsCompatible reports whether a live sandbox still matches what the caller would
// create, with a reason when it must be recreated: a different project set, mounts, or
// extension envs (a container's env is fixed at `podman create`).
//
// desiredEnvs is the extension's own env list (manifest + Settings). Per-workspace
// assignments are not part of it: they belong to one connection, and letting them in
// would make one project's dependency root restart every other project's server.
func (sm *ExtensionSandboxManager) MountsCompatible(extID string, desired map[string]string, desiredCustom []types.SandboxMount, desiredEnvs []types.SandboxEnv) (bool, string) {
	sm.mu.Lock()
	state := sm.states[extID]
	sm.mu.Unlock()
	if state == nil {
		return false, "no sandbox"
	}
	// Every comparison is between sorted snapshots, so a reordering never recreates a matching container.
	desiredSorted := make([]string, 0, len(desired))
	for p := range desired {
		desiredSorted = append(desiredSorted, p)
	}
	slices.Sort(desiredSorted)
	if !slices.Equal(desiredSorted, state.mountedProjects) {
		return false, "project mounts changed"
	}
	if !slices.Equal(customMountSnapshot(desiredCustom), state.customMounts) {
		return false, "mounts changed"
	}
	if !slices.Equal(envSnapshot(desiredEnvs), state.envs) {
		return false, "envs changed"
	}
	return true, ""
}

// ListRunning reports which extension sandboxes are up and the ports they hold.
func (sm *ExtensionSandboxManager) ListRunning() map[string]ExtensionRuntimeStatus {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	result := make(map[string]ExtensionRuntimeStatus)
	for extID, state := range sm.states {
		running, _ := sm.rt.IsRunning(state.containerName)
		result[extID] = ExtensionRuntimeStatus{
			Running: running,
			Ports:   state.ports,
		}
	}
	return result
}

// ExtensionRuntimeStatus is what one running extension sandbox holds. It is not a payload:
// toResponse copies these two answers into the extension's own response.
type ExtensionRuntimeStatus struct {
	Running bool                 `json:"running"`
	Ports   []types.AssignedPort `json:"ports,omitempty"`
}

// pullsMissingRemoteImage reports whether a missing extension image has to be pulled to exist. A
// "localhost/…" ref is a build made on this host: it is rebuilt from the extension's Dockerfile or
// reported as missing, never fetched — podman would look for a registry on this machine and fail
// after retries.
func pullsMissingRemoteImage(image string) bool {
	return image != "" && !strings.HasPrefix(image, sandboxruntime.LocalImageRegistry+"/")
}

// extensionImageSource answers two questions together because they must agree: which image an extension's
// sandbox runs, and what builds it when the host lacks it.
//
// There is no default image: an extension that cannot name one is an error, and no container is created.
// A record with no image but a Dockerfile on disk is repaired here, so it heals on its next start.
func (sm *ExtensionSandboxManager) extensionImageSource(ext *Extension) (image, dockerfilePath string, err error) {
	dockerfilePath, dfErr := sm.findLocalDockerfile(ext.Name)
	if dfErr != nil {
		// An unreadable extensions dir does not disqualify an extension that declares its image; it
		// only means a missing local build cannot be rebuilt.
		logging.For(logging.Sandbox).Warnf("ext=%s Dockerfile lookup failed: %v", ext.ID, dfErr)
		dockerfilePath = ""
	}

	if declared := ext.ContainerConfig.Image; declared != "" {
		if err := sandboxruntime.ValidateImageRef(declared); err != nil {
			return "", "", fmt.Errorf("extension %s declares an unusable image: %w", ext.ID, err)
		}
		// An old record may carry a short ref ("kanban-ext-gopls:1.0.0"); resolve it to the local build.
		return sm.resolveImageRef(declared), dockerfilePath, nil
	}
	if dockerfilePath == "" {
		return "", "", fmt.Errorf("extension %s (%s) has no container image and no Dockerfile to build one from, so its sandbox cannot start", ext.ID, ext.Name)
	}
	return ExtensionImageRef(ext.Name, ext.Version), dockerfilePath, nil
}

// resolveImageRef qualifies an image reference the way every podman call needs it. The local-storage
// probe behind a short ref is injected when this manager has one; see imageProbe.
func (sm *ExtensionSandboxManager) resolveImageRef(image string) string {
	if sm.imageProbe != nil {
		return sandboxruntime.ResolveImageRefWith(image, sm.imageProbe)
	}
	return sm.rt.ResolveImageRef(image)
}

// persistDerivedImage saves an image the sandbox had to derive, so it is derived once. Best effort: the
// container is already built, so a failed write means the next start re-derives the same ref and builds
// nothing. The caller's copy is the LSP manager's own and is never written back wholesale.
func (sm *ExtensionSandboxManager) persistDerivedImage(ext *Extension, image string) {
	if sm.store == nil {
		logging.For(logging.Sandbox).Infof("ext=%s image %s derived at start, but with no store it will be derived again next time", ext.ID, image)
		return
	}
	cc := ext.ContainerConfig
	cc.Image = image
	if err := sm.store.SetImageRef(ext.ID, image, cc); err != nil {
		logging.For(logging.Sandbox).Warnf("ext=%s derived image %s could not be recorded: %v", ext.ID, image, err)
		return
	}
	ext.ContainerConfig.Image = image
	ext.ImageRef = image
	logging.For(logging.Sandbox).Infof("ext=%s had no image on record; built %s and recorded it", ext.ID, image)
}

// ensureExtensionImage makes the image exist locally: rebuild it from the extension's Dockerfile,
// pull it if it is a remote ref, or fail. The create uses --pull never, so an image that is not
// here has to be settled now or it fails later with a worse message.
func (sm *ExtensionSandboxManager) ensureExtensionImage(ext *Extension, image, dockerfilePath string) error {
	if sm.registry.ImageExists(image) {
		return nil
	}
	if dockerfilePath != "" {
		data, err := os.ReadFile(dockerfilePath)
		if err != nil {
			return fmt.Errorf("read Dockerfile %s: %w", dockerfilePath, err)
		}
		logging.For(logging.Sandbox).Warnf("ext=%s image %s missing; rebuilding from %s", ext.ID, image, dockerfilePath)
		if err := sm.registry.BuildExtensionImage(string(data), image); err != nil {
			return fmt.Errorf("rebuild image %s from %s: %w", image, dockerfilePath, err)
		}
		return nil
	}
	// Nothing to rebuild from, so the image is remote, and with --pull never on the create this is the
	// only way it arrives.
	if pullsMissingRemoteImage(image) {
		logging.For(logging.Sandbox).Warnf("ext=%s image %s missing; pulling", ext.ID, image)
		if err := sm.registry.PullImage(image); err != nil {
			return fmt.Errorf("pull image %s: %w", image, err)
		}
		return nil
	}
	return fmt.Errorf("extension %s image %s is not on this host and there is no Dockerfile to build it from", ext.ID, image)
}

func (sm *ExtensionSandboxManager) findLocalDockerfile(name string) (string, error) {
	var found string
	err := filepath.WalkDir(sm.extensionsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() || d.Name() != "Dockerfile" {
			return nil
		}
		if filepath.Base(filepath.Dir(path)) == name {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return found, nil
}
