// Package sandbox owns the containers a task runs in: podman with the gVisor runsc runtime, the
// container environment, host-bound port forwarding, interactive shells, and the sandbox-bridge
// client.
//
// The bridge has no listener and no port: one connection is one podman exec, and its lifetime is
// its consumer's. A sandbox is created only where gVisor is verified, with no fallback to the host.
package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"

	"mike/backend/fsutil"
	"mike/backend/prompts"
	"mike/backend/toolresult"
	"mike/backend/types"
	"mike/pkg/bridge"
	"mike/pkg/logging"
	"mike/pkg/sandboxruntime"
)

const (
	// ContainerNamePrefix is the prefix for sandbox container names.
	ContainerNamePrefix = "kanban-sandbox"
	// ProjectImagePrefix is the prefix of the name a project's own build is tagged with.
	ProjectImagePrefix = "sandbox"
	// BaseImage is the image a project with no image of its own runs on.
	BaseImage = "docker.io/library/ubuntu:latest"
	// SkillsMount is where the prompts/skills/ directory is bind-mounted read-only.
	SkillsMount = "/mnt/skills"
	// ProjectSkillsMount is where one project's .agents/skills/ directory is bind-mounted read-only.
	// Nothing else mounts that directory, so the paths the prompt names are unreadable in the container
	// without this bind.
	ProjectSkillsMount = "/mnt/project-skills"
	// defaultMountRoot is where a project's worktree is bind-mounted inside its container. Ask with
	// MountRootPath(); nothing else reads this one, because the bind that creates the mount and the fs
	// API's containment check that judges a request against it must be given one answer.
	defaultMountRoot = "/home/sandbox"
	// livenessTTL is how long a confirmed container liveness answer is reused. One entry spares every
	// FS operation a podman inspect.
	livenessTTL = 5 * time.Minute
)

// projectKeyPrefix marks the container and terminal session a project owns directly, which has no
// task to be keyed by.
const projectKeyPrefix = "proj:"

// ProjectKey is the key a project's own container and its project terminal are held under, because
// neither has a task ID. A key of any other shape is a task's.
func ProjectKey(projectID string) string { return projectKeyPrefix + projectID }

// IsProjectKey reports whether a key names a project's own container or terminal rather than a task's.
func IsProjectKey(key string) bool { return strings.HasPrefix(key, projectKeyPrefix) }

// mountRoot holds an injected mount root, empty in every build but a test's. main never sets it, so the
// root a person's file request is judged against is the one createContainerArgs mounted.
var mountRoot string

// MountRootPath is the root a project's worktree is mounted at inside its container. MountPath() builds
// a path under it; this is what a caller comparing a request's spelling against the mount asks.
func MountRootPath() string {
	if mountRoot != "" {
		return mountRoot
	}
	return defaultMountRoot
}

// SetMountRoot aims the mount at root for this process and answers the function that puts it back.
// Only a test sets it: a test that needs a checkout at the path its own container mounts at — the
// collision docs/confinement.md names — cannot stage one under a directory a test user does not own.
// Production reads no such value from anywhere.
func SetMountRoot(root string) func() {
	previous := mountRoot
	mountRoot = strings.TrimSpace(root)
	return func() { mountRoot = previous }
}

// MountPath is the in-container path of projectName's worktree. The result is
// cleaned, so a project name stored before ValidateProjectName rejected ".."
// segments cannot move the mount outside MountRootPath().
func MountPath(projectName string) string {
	return filepath.Join(MountRootPath(), projectName)
}

// TrimMountPrefix maps a container path under the project's mount to the same
// path relative to the mount ("." for the mount root itself). ok is false when
// p is not under that mount.
func TrimMountPrefix(projectName, p string) (rel string, ok bool) {
	mount := MountPath(projectName)
	clean := filepath.Clean(p)
	switch {
	case clean == mount:
		return ".", true
	case strings.HasPrefix(clean, mount+string(filepath.Separator)):
		return clean[len(mount)+1:], true
	default:
		return "", false
	}
}

// ContainerToHost translates a path inside the project's sandbox mount to the
// matching host path under worktreePath. ok is false when p is not under the
// mount, i.e. the caller already holds a host path.
func ContainerToHost(worktreePath, projectName, p string) (string, bool) {
	rel, ok := TrimMountPrefix(projectName, p)
	if !ok {
		return "", false
	}
	if rel == "." {
		return filepath.Clean(worktreePath), true
	}
	return filepath.Join(worktreePath, rel), true
}

// HostToContainer translates a host path under worktreePath to where the same file sits under the
// project's sandbox mount, and reports false when p is not under worktreePath. fsutil.RelInsideRoot()
// decides, because filepath.Rel() between two trees steps out with ".." rather than failing.
func HostToContainer(worktreePath, projectName, p string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(worktreePath), filepath.Clean(p))
	if err != nil || !fsutil.RelInsideRoot(rel) {
		return "", false
	}
	return filepath.Join(MountPath(projectName), rel), true
}

// SandboxOpts holds the configuration for sandbox container creation and execution.
//
// A dependency directory granted to an LSP extension is deliberately not representable here. What a
// task container may see on the host is decided per project, in its Sandbox Configuration mounts, and
// a setting made once for the whole install would both hand that directory read-write to every
// project's sandbox and cover the project image's own toolchain cache at the same container path. The
// one container that binds a grant is the extension's own sandbox, read-only — see
// SandboxConfig.DependencyGrant in backend/extensions.
type SandboxOpts struct {
	BaseImage        string
	NetworkIsolation bool
	MemoryLimit      int
	ForwardPorts     []types.PortForward
	AgentSandbox     *types.AgentSandbox // mounts and envs for agent sandbox
	SkillsDir        string
	ProjectSkillsDir string
	SandboxMounts    []types.SandboxMount
	SandboxEnvs      []types.SandboxEnv
	Capabilities     []string
	// WorktreeReadOnly mounts the task's worktree read-only in the container. Plan mode is the
	// only operating mode that asks for it; explore writes, like act.
	WorktreeReadOnly bool
	// Submodules are the workspace-relative submodule paths the task's commit names, as the worktree was
	// populated for them. Each costs a read-only pin on its git pointer and a pin on every directory above
	// it; see sandboxruntime.SubmoduleMounts.
	Submodules []string
}

// ProjectOpts is the container configuration a project's own row asks for. What a caller decides
// rather than the project — the image it settled on, the folders an agent extension was granted, and
// whether the worktree mounts read-only — is set on the result, so a new project column reaches
// every container a project gets.
func ProjectOpts(project *types.Project) SandboxOpts {
	return SandboxOpts{
		NetworkIsolation: project.SandboxNetworkIsolation,
		MemoryLimit:      project.SandboxMemoryLimit,
		ForwardPorts:     project.ForwardPorts,
		SkillsDir:        prompts.SkillsDir(),
		ProjectSkillsDir: prompts.ProjectSkillsDir(project.Path),
		SandboxMounts:    project.SandboxMounts,
		SandboxEnvs:      project.SandboxEnvs,
		Capabilities:     project.SandboxCapabilities,
	}
}

// shellTERM is what an attached terminal reports to the program it runs. It belongs to the terminal
// session, not to the sandbox, so the shell's own exec carries it.
const shellTERM = "xterm-256color"

// containerEnvArgs returns the -e flags for a sandbox container: the variables configured for it and
// nothing else, lowest priority first (podman takes the last -e). Nothing is invented here: -e overrides
// the image's ENV, so a hardcoded PATH or TERM would silently replace what the image sets.
//
// It returns an error and Create refuses to start the container on one, because emitting what parsed and
// dropping the rest produces a container with an environment nobody configured. types.SandboxEnvArgs
// assembles the list and cannot produce a bare `-e NAME`, which podman reads as "copy NAME out of the
// server's own environment".
func containerEnvArgs(taskID string, opts SandboxOpts) ([]string, error) {
	var args []string
	// The agent's declared environment first, so the project's own configuration wins a clash on the
	// same name (podman takes the last -e): an install-wide default loses to a project that named the
	// variable itself.
	if opts.AgentSandbox != nil {
		agentArgs, err := types.SandboxEnvArgs(opts.AgentSandbox.Envs)
		if err != nil {
			return nil, fmt.Errorf("agent extension env: %w", err)
		}
		args = append(args, agentArgs...)
		// Values are never logged — they are routinely API keys and tokens.
		for _, e := range opts.AgentSandbox.Envs {
			if e.Key != "" {
				logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("setting agent env %s", e.Key)
			}
		}
	}
	projectArgs, err := types.SandboxEnvArgs(opts.SandboxEnvs)
	if err != nil {
		return nil, fmt.Errorf("project sandbox configuration: %w", err)
	}
	args = append(args, projectArgs...)
	for _, e := range opts.SandboxEnvs {
		if e.Key != "" {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("setting sandbox env %s", e.Key)
		}
	}
	return args, nil
}

// shellExecArgs builds the podman arguments for an interactive shell. TERM is set
// here, on the session holding the TTY; the container itself carries only what
// was configured for it.
func shellExecArgs(containerName, mountPath, shell string) []string {
	return []string{
		"exec", "-it",
		"-e", "TERM=" + shellTERM,
		"-w", mountPath,
		containerName,
		shell,
	}
}

// execCommandArgs builds the `podman exec` argv for one shell command. Every flag comes before the
// container name: podman stops parsing flags at the first positional, so an `-e` after it is taken as
// the program to run.
func execCommandArgs(stdin bool, mountPath, containerName, command string) []string {
	args := []string{"exec"}
	if stdin {
		args = append(args, "-i")
	}
	return append(args, "-w", mountPath, containerName, "sh", "-c", command)
}

// agentConn holds the pipes to a running agent process.
type agentConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

// memory answers the tracker to call; the nil-tracker rule is sandboxruntime.MemoryOrDefault's.
func (sm *SandboxManager) memory() sandboxruntime.MemoryUsage {
	return sandboxruntime.MemoryOrDefault(sm.mem)
}

// SandboxManager manages gVisor sandbox containers for tasks.
type SandboxManager struct {
	mu            sync.Mutex
	rt            *sandboxruntime.Runtime
	active        map[string]string          // taskID -> containerName
	mountPaths    map[string]string          // taskID -> mount path inside container
	agents        map[string]*agentConn      // taskID -> agent pipes + process
	clients       map[string]*bridge.Client  // taskID -> agent client (cached)
	livenessCache map[string]time.Time       // taskID -> last time running was confirmed
	mem           sandboxruntime.MemoryUsage // taskID -> container memory, via containerName
	// capsMB is each live container's limit in MB as it was created, or 0 when it is unlimited. It is
	// recorded here because the project's configured limit can change while the container is running.
	capsMB map[string]int64
	// Set under mu; never called with mu held — the sink writes to SQLite.
	peakSink func(taskID string, peakMB int64, oomKills int64)
	// imageOps holds in-flight image builds/pulls by image ref, so concurrent sandbox starts share
	// one build. imageOpsMu is separate from mu: a build runs for minutes and must not block the
	// container maps.
	imageOpsMu sync.Mutex
	imageOps   map[string]*imageOp
	available  bool
	// gvisorVersion is the runsc release the availability probe read, recorded with `available` so the
	// About row and the sandboxing decision come from one probe.
	gvisorVersion string
}

// NewSandboxManager builds a manager and asks the shared probe whether this host runs gVisor.
func NewSandboxManager(boot sandboxruntime.Boot) *SandboxManager {
	rt := sandboxruntime.NewRuntimeWithBoot(boot)
	sm := &SandboxManager{
		rt:            rt,
		active:        make(map[string]string),
		mountPaths:    make(map[string]string),
		agents:        make(map[string]*agentConn),
		clients:       make(map[string]*bridge.Client),
		livenessCache: make(map[string]time.Time),
		mem:           sandboxruntime.NewMemoryTracker(rt),
		imageOps:      make(map[string]*imageOp),
	}
	sm.available = sm.checkAvailable()
	sm.gvisorVersion = sm.rt.RunscVersion()
	if sm.available {
		logging.For(logging.Sandbox).Info("gVisor available, sandboxing enabled")
		// The sweep is a host-wide delete, so it happens only when this process claimed that
		// authority at startup (server.NewServer does; a test binary's zero Boot does not).
		if boot.SweepStaleContainersAtBoot {
			sm.cleanupStaleContainers()
		}
	} else {
		logging.For(logging.Sandbox).Info("gVisor not available (runsc not found), sandboxing disabled")
	}
	return sm
}

// SetMemoryPeakSink registers the receiver of a container's final memory record.
func (sm *SandboxManager) SetMemoryPeakSink(sink func(taskID string, peakMB int64, oomKills int64)) {
	sm.mu.Lock()
	sm.peakSink = sink
	sm.mu.Unlock()
}

// cleanupStaleContainers removes the containers this manager's own name families left behind: a task or
// project sandbox, and a one-shot image build. Running containers stay (see staleContainerNames), so a
// second server cannot pull a live sandbox out from under the first.
func (sm *SandboxManager) cleanupStaleContainers() {
	sm.rt.CleanupStaleContainers("sandbox", ContainerNamePrefix+"-")
	sm.rt.CleanupStaleContainers("build", sandboxruntime.StaleBuildFilter)
}

// IsAvailable reports whether this host can run a gVisor container, as the one shared probe answered
// when this manager was built.
func (sm *SandboxManager) IsAvailable() bool {
	return sm.available
}

// GVisorVersion returns the installed runsc release, or "" when this host has none that answers. See
// sandboxruntime.Runtime.RunscVersion().
func (sm *SandboxManager) GVisorVersion() string {
	return sm.gvisorVersion
}

// checkAvailable asks the one gVisor probe. The extension sandbox manager calls the same probe, so
// the two cannot disagree about this host — see sandboxruntime.Runtime.GVisorAvailable().
func (sm *SandboxManager) checkAvailable() bool {
	return sm.rt.GVisorAvailable("sandbox")
}

// podmanExec runs one podman command and returns its combined output.
func (sm *SandboxManager) podmanExec(args ...string) ([]byte, error) {
	return sm.rt.PodmanExec(args...)
}

// GetClient answers the bridge client for a task, built over the agent's pipes when no live client
// is cached. The client speaks to the bridge over those pipes and opens no socket.
func (sm *SandboxManager) GetClient(taskID string) (*bridge.Client, error) {
	sm.mu.Lock()
	if c, ok := sm.clients[taskID]; ok {
		if c.IsAlive() {
			sm.mu.Unlock()
			return c, nil
		}
		delete(sm.clients, taskID)
	}
	ac, ok := sm.agents[taskID]
	sm.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("no agent process for task %s", taskID)
	}

	client := bridge.NewClient(ac.stdin, ac.stdout)

	sm.mu.Lock()
	sm.clients[taskID] = client
	sm.mu.Unlock()
	return client, nil
}

// forwardPortSpec renders the podman `-p` value publishing hostPort on hostIP as a container port.
// An empty hostIP binds every interface, which podman spells as no address.
//
// The bind address also sets where pasta sends the connection, and a gVisor container owns only the
// namespace's public address: a loopback bind maps a port nothing answers.
func forwardPortSpec(hostIP string, hostPort, containerPort int) string {
	if hostIP == "" {
		return fmt.Sprintf("%d:%d", hostPort, containerPort)
	}
	// podman needs an IPv6 address bracketed.
	return net.JoinHostPort(hostIP, strconv.Itoa(hostPort)) + ":" + strconv.Itoa(containerPort)
}

// createContainerArgs is the task sandbox's head of the create: the shared gVisor posture, plus
// the one task-only flag.
func createContainerArgs(containerName, mountPath string) []string {
	return append(sandboxruntime.GVisorCreateArgs(containerName), "--workdir", mountPath)
}

// gitPointerMountArgs pins a task worktree's git pointer and that of every submodule the task was given, and
// refuses the container when a pin cannot be established or a pointer names a gitdir outside this project.
//
// A project container gets no pin: its worktree is the checkout itself, and the shell around it is a
// person's own.
func gitPointerMountArgs(taskID, worktreePath, mountPath, projectPath, worktreeMode string, submodules []string) ([]string, error) {
	if IsProjectKey(taskID) {
		return nil, nil
	}
	// The expectation only exists for a project that keeps its git data in a directory; the pin
	// applies either way.
	if projectPath != "" {
		gitDir := filepath.Join(projectPath, sandboxruntime.GitPointerFile)
		if info, err := os.Stat(gitDir); err == nil && info.IsDir() {
			if err := sandboxruntime.VerifyWorktreeGitPointer(worktreePath, gitDir); err != nil {
				return nil, err
			}
			for _, sub := range submodules {
				if err := sandboxruntime.VerifySubmoduleGitPointer(worktreePath, sub, gitDir); err != nil {
					return nil, err
				}
			}
		}
	}
	args, err := sandboxruntime.WorktreeGitPointerMount(worktreePath, mountPath)
	if err != nil {
		return nil, err
	}
	// The submodule pins follow the worktree pointer's, each destination inside the mount the layer above
	// it names.
	subArgs, err := sandboxruntime.SubmoduleMounts(worktreePath, mountPath, submodules, worktreeMode)
	if err != nil {
		return nil, err
	}
	return append(args, subArgs...), nil
}

// mountMode answers the mode to mount with. A blank or unknown mode means fallback.
func mountMode(mode, fallback string) string {
	if mode != "ro" && mode != "rw" {
		return fallback
	}
	return mode
}

// bindMountArg resolves one host directory and returns its `-v` argument, creating the directory when it
// is missing. A mount that cannot be honored is reported and returns nil, so the container still starts.
func bindMountArg(taskID, what, hostPath, containerPath, mode string) []string {
	if hostPath == "" || containerPath == "" {
		return nil
	}
	absHost, err := filepath.Abs(hostPath)
	if err != nil {
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("skipping %s mount: invalid host path %s: %v", what, hostPath, err)
		return nil
	}
	if _, err := os.Stat(absHost); err != nil {
		if mkErr := os.MkdirAll(absHost, 0o755); mkErr != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("skipping %s mount %s -> %s: cannot create the directory: %v", what, absHost, containerPath, mkErr)
			return nil
		}
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("created %s directory %s", what, absHost)
	}
	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("mounting %s: %s -> %s (%s)", what, absHost, containerPath, mode)
	return []string{"-v", sandboxruntime.BindMountSpec(absHost, containerPath, mode)}
}

// A missing hostDir binds nothing: an optional skill folder must not refuse the container.
func readOnlyBindArg(taskID, what, hostDir, containerPath string) []string {
	if hostDir == "" {
		return nil
	}
	absDir, err := filepath.Abs(hostDir)
	if err != nil {
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("skipping %s mount: invalid path %s: %v", what, hostDir, err)
		return nil
	}
	if _, err := os.Stat(absDir); err != nil {
		return nil
	}
	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("mounting %s read-only: %s -> %s", what, absDir, containerPath)
	return []string{"-v", sandboxruntime.BindMountSpec(absDir, containerPath, "ro")}
}

// Create creates a gVisor sandbox container for a task.
//
// Mounts: the worktree at /home/sandbox/<project.Name> (read-only in plan mode) with its git
// pointer pinned read-only over it for a task container (see gitPointerMountArgs);
// project.Path/.git read-only at its own absolute path, so git can resolve refs and
// worktree metadata; opts.AgentSandbox mounts and envs; skillsDir read-only at SkillsMount
// and opts.ProjectSkillsDir read-only at ProjectSkillsMount, each when non-empty and present;
// opts.SandboxMounts appended last.
//
// Configuration: opts.BaseImage or the BaseImage constant; --network none when
// networkIsolation; --memory=<limit>M when memoryLimit > 0; environment limited to what was
// configured (see containerEnvArgs). Each opts.ForwardPorts entry gets an ephemeral host port;
// the returned slice lists those mappings, nil on failure.
func (sm *SandboxManager) Create(taskID, worktreePath string, project *types.Project, opts SandboxOpts) ([]types.AssignedPort, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	projectName, projectPath := project.Name, project.Path

	// The image ref is checked before any resource is allocated: a leading dash would otherwise reach
	// podman as a flag.
	image := opts.BaseImage
	if image == "" {
		image = BaseImage
	}
	if err := sandboxruntime.ValidateImageRef(image); err != nil {
		return nil, fmt.Errorf("invalid sandbox image: %w", err)
	}
	// A generated name is qualified already; this covers a value stored while short names were
	// accepted. See pkg/sandboxruntime/image_ref.go for why podman must never see a short name.
	image = sm.rt.ResolveImageRef(image)

	// Capabilities and mounts reach podman as written, so they are checked here as well as by the API
	// that stores them: a project row can predate the rule. These are the rules in
	// pkg/sandboxruntime, the same ones an extension sandbox is refused under.
	//
	// They are checked before the availability check: an unsafe configuration is a configuration error,
	// and reporting "runsc is missing" instead would hide it.
	if err := sandboxruntime.ValidateCapabilities(opts.Capabilities); err != nil {
		return nil, fmt.Errorf("sandbox capability for project %s: %w", projectName, err)
	}
	for i, m := range opts.SandboxMounts {
		if err := types.ValidateSandboxMount(m); err != nil {
			return nil, fmt.Errorf("sandbox mount %d for project %s: %w", i, projectName, err)
		}
	}
	// An agent extension's folders are ones a person approved for that extension, not ones this project
	// chose, so each gets the same shape check as the project's own mounts.
	if opts.AgentSandbox != nil {
		for i, m := range opts.AgentSandbox.Mounts {
			if m.HostPath == "" || m.ContainerPath == "" {
				continue
			}
			if err := types.ValidateSandboxMount(m); err != nil {
				return nil, fmt.Errorf("agent sandbox mount %d for project %s: %w", i, projectName, err)
			}
		}
	}

	if !sm.available {
		return nil, fmt.Errorf("gVisor not available (runsc not installed)")
	}

	// A podman container name must match [a-zA-Z0-9][a-zA-Z0-9_.-]*
	safeID, err := sm.rt.SanitizeID(taskID)
	if err != nil {
		return nil, fmt.Errorf("invalid task ID for sandbox container: %w", err)
	}
	containerName := fmt.Sprintf("%s-%s", ContainerNamePrefix, safeID)

	exists, err := sm.rt.ContainerExists(containerName)
	if err != nil {
		return nil, fmt.Errorf("check container: %w", err)
	}
	if exists {
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("removing stale container %s", containerName)
		if rmErr := sm.rt.RemoveContainer(containerName); rmErr != nil {
			return nil, fmt.Errorf("remove stale container %s: %w", containerName, rmErr)
		}
	}

	absWorktree, err := filepath.Abs(worktreePath)
	if err != nil {
		return nil, fmt.Errorf("resolve worktree path: %w", err)
	}
	mountPath := MountPath(projectName)

	agentPath, err := sm.rt.GetAgentBinaryPath()
	if err != nil {
		return nil, fmt.Errorf("sandbox-bridge binary not found: %w", err)
	}

	createArgs := createContainerArgs(containerName, mountPath)
	// AppendCapabilities is the only path to a --cap-add; it refuses the whole grant if this
	// command line stopped isolating as the grant assumes.
	if len(opts.Capabilities) > 0 {
		createArgs, err = sandboxruntime.AppendCapabilities(createArgs, opts.Capabilities)
		if err != nil {
			return nil, fmt.Errorf("cannot grant sandbox capabilities to project %s: %w", projectName, err)
		}
	}
	worktreeMode := "rw"
	if opts.WorktreeReadOnly {
		worktreeMode = "ro"
	}
	// No -e here: the container's environment comes from containerEnvArgs below.
	createArgs = append(createArgs,
		"-v", sandboxruntime.BindMountSpec(absWorktree, mountPath, worktreeMode),
	)
	// The pin is appended after the worktree mount its destination sits inside, and a task container
	// is never created without it.
	gitPointerArgs, err := gitPointerMountArgs(taskID, absWorktree, mountPath, projectPath, worktreeMode, opts.Submodules)
	if err != nil {
		return nil, fmt.Errorf("cannot pin the git pointer for %s: %w", taskID, err)
	}
	createArgs = append(createArgs, gitPointerArgs...)
	if opts.NetworkIsolation {
		createArgs = append(createArgs, "--network", "none")
	}
	// A container port gets an ephemeral host port, chosen by binding one on the address the project
	// named. That bind reports a missing interface here, against the port the project asked for; podman
	// would report it later as a create failure.
	var assignedPorts []types.AssignedPort
	for _, pf := range opts.ForwardPorts {
		if pf.ContainerPort < 1 || pf.ContainerPort > 65535 {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("skipping invalid container port: %d", pf.ContainerPort)
			continue
		}
		hostIP, err := types.NormalizeSandboxHostIP(pf.HostIP)
		if err != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("skipping port %d: %v", pf.ContainerPort, err)
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(hostIP, "0"))
		if err != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("failed to assign host port on %q for container port %d: %v", hostIP, pf.ContainerPort, err)
			continue
		}
		hostPort := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		binding := forwardPortSpec(hostIP, hostPort, pf.ContainerPort)
		createArgs = append(createArgs, "-p", binding)
		assignedPorts = append(assignedPorts, types.AssignedPort{HostPort: hostPort, ContainerPort: pf.ContainerPort, HostIP: hostIP})
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("publishing %s for container port %d", binding, pf.ContainerPort)
	}
	if opts.MemoryLimit > 0 {
		createArgs = append(createArgs, "--memory", fmt.Sprintf("%dM", opts.MemoryLimit))
	}
	// The project's .git directory is mounted read-only at its own absolute path, so git inside the
	// container resolves refs, objects and worktree metadata from the worktree's pointer.
	if projectPath != "" {
		gitDir := filepath.Join(projectPath, ".git")
		if _, err := os.Stat(gitDir); err == nil {
			createArgs = append(createArgs,
				"-v", sandboxruntime.BindMountSpec(gitDir, gitDir, "ro"),
			)
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("mounting .git read-only: %s", gitDir)
		}
	}

	// A folder a manifest suggests is mounted only when a person approved it. A missing folder is
	// created here, which is what makes a read-write approval writable inside the container.
	if opts.AgentSandbox != nil {
		for _, m := range opts.AgentSandbox.Mounts {
			createArgs = append(createArgs,
				bindMountArg(taskID, "agent sandbox", m.HostPath, m.ContainerPath, mountMode(m.Mode, "ro"))...)
		}
	}

	createArgs = append(createArgs, readOnlyBindArg(taskID, "skills", opts.SkillsDir, SkillsMount)...)
	createArgs = append(createArgs, readOnlyBindArg(taskID, "project skills", opts.ProjectSkillsDir, ProjectSkillsMount)...)

	for _, m := range opts.SandboxMounts {
		createArgs = append(createArgs,
			bindMountArg(taskID, "custom", m.HostPath, m.ContainerPath, mountMode(m.Mode, "rw"))...)
	}

	// Environment: exactly what was configured for this sandbox, and nothing else. It is built here, at
	// the point of use, which is still before the container exists — `podman run` below is the create,
	// and everything above it is read-only — so a malformed configuration row refuses the create rather
	// than starting a container with a partial environment. A dependency cache granted to an LSP
	// extension is deliberately not among it: see SandboxOpts.
	envArgs, err := containerEnvArgs(taskID, opts)
	if err != nil {
		return nil, fmt.Errorf("task %s: sandbox environment rejected: %w", taskID, err)
	}
	createArgs = append(createArgs, envArgs...)

	// The container's only work is to stay up; the bridge is started by `podman exec` below.
	createArgs = append(createArgs, image,
		"/bin/sh", "-c",
		"chmod +x /sandbox-bridge && sleep infinity",
	)

	out, err := sm.podmanExec(createArgs...)
	if err != nil {
		// "image not known" is the case a person can act on, and podman prints it among other output.
		if imgErr := sandboxruntime.ImageAvailabilityError(image, out); imgErr != nil {
			return nil, fmt.Errorf("create container: %w", imgErr)
		}
		return nil, fmt.Errorf("create container: %w (%s)", err, out)
	}

	cpOut, cpErr := sm.podmanExec("cp", agentPath, containerName+":"+"/sandbox-bridge")
	if cpErr != nil {
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("copy agent to container: %w (%s)", cpErr, cpOut)
	}

	// ignore-cgroups is a podman global option, so it precedes the subcommand; the create path spells
	// it --runtime-flag=ignore-cgroups, which is equivalent.
	startOut, err := sm.podmanExec("--runtime-flag", "ignore-cgroups=true", "start", containerName)
	if err != nil {
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("start container: %w (%s)", err, startOut)
	}

	// The memory limit is enforced by writing the container's cgroup. runsc — which needs the required
	// ignore-cgroups flag under rootless — never applies the OCI spec's linux.resources, so podman's
	// --memory alone is not enforced. A failed write is not fatal: the sandbox still runs, without a
	// cap.
	if opts.MemoryLimit > 0 {
		if err := sm.rt.ApplyMemoryLimit(containerName, opts.MemoryLimit); err != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("WARNING: memory limit %dMB not enforced (cgroup write failed): %v", opts.MemoryLimit, err)
		}
	}

	// ignore-cgroups must precede `exec` — it is a podman global option.
	// The bridge needs the bound most: its child (an LSP server) inherits the pipes carrying the
	// connection, so a dead bridge with a live server is a Wait that never returns.
	agentCmd := podmanCommand(
		"--runtime-flag", "ignore-cgroups=true",
		"exec", "-i", "-w", mountPath, containerName,
		"/sandbox-bridge",
	)

	stdin, err := agentCmd.StdinPipe()
	if err != nil {
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := agentCmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	agentCmd.Stderr = nil // agent logs go to container stderr

	if err := agentCmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("start agent: %w", err)
	}

	sm.active[taskID] = containerName
	if sm.capsMB == nil {
		sm.capsMB = map[string]int64{}
	}
	sm.capsMB[taskID] = int64(opts.MemoryLimit)
	sm.mountPaths[taskID] = mountPath
	sm.agents[taskID] = &agentConn{cmd: agentCmd, stdin: stdin, stdout: stdout}

	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("agent ready")
	return assignedPorts, nil
}

// Exec runs one command inside the task's sandbox container and returns the combined stdout/stderr.
// It takes no environment: a container's environment is configured on the container
// (containerEnvArgs), and podman accepts no `-e` after the container name (execCommandArgs).
func (sm *SandboxManager) Exec(taskID, command string) (string, error) {
	return sm.execInternal(taskID, command, nil)
}

// ExecWithInput runs one command inside the task's sandbox container with stdin input, and returns
// the combined stdout/stderr.
func (sm *SandboxManager) ExecWithInput(taskID, command string, stdin []byte) (string, error) {
	return sm.execInternal(taskID, command, stdin)
}

// execInternal is the body Exec and ExecWithInput share. A non-nil stdin is piped to the command.
func (sm *SandboxManager) execInternal(taskID, command string, stdin []byte) (string, error) {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	mountPath := sm.mountPaths[taskID]
	sm.mu.Unlock()

	if !ok {
		return "", fmt.Errorf("no sandbox container for task %s", taskID)
	}

	c := podmanCommand(execCommandArgs(stdin != nil, mountPath, containerName, command)...)

	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}

	// The capture bounds what one tool command can make this process hold: output past
	// MaxCaptureBytes is counted, not stored, and the text says it stopped.
	out := toolresult.NewCapture()
	c.Stdout = out
	c.Stderr = out
	if err := c.Run(); err != nil {
		return out.String(), fmt.Errorf("exec failed: %w", err)
	}
	return out.String(), nil
}

// ProcessHandle holds a running process inside the sandbox (no PTY).
// Used for JSONL-based processes like coding agents.
type ProcessHandle struct {
	Cmd    *exec.Cmd
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
}

// ShellProcess holds a running shell process inside the sandbox.
type ShellProcess struct {
	Cmd  *exec.Cmd
	Ptmx *os.File
}

// ExecProject runs one command inside the project's sandbox container, creating that container when
// none exists. It is for the project-level filesystem operations, and returns the combined
// stdout/stderr.
func (sm *SandboxManager) ExecProject(project *types.Project, command string, opts SandboxOpts) (string, error) {
	taskID := ProjectKey(project.ID)
	if err := sm.ensureProjectContainer(taskID, project, opts); err != nil {
		return "", err
	}
	return sm.Exec(taskID, command)
}

// ensureProjectContainer makes the project-level sandbox container exist and running: it creates one
// when none exists and recreates one that stopped or crashed. ContainerIsRunning carries the TTL cache
// that keeps this off podman inspect on every call.
func (sm *SandboxManager) ensureProjectContainer(taskID string, project *types.Project, opts SandboxOpts) error {
	if !sm.ContainerIsRunning(taskID) {
		_ = sm.Stop(taskID) // clean up stale entry if any
		if _, err := sm.Create(taskID, project.Path, project, opts); err != nil {
			return fmt.Errorf("create sandbox container: %w", err)
		}
		return nil
	}

	// A running container can be stale: its worktree bind mount can point at a directory the project
	// left behind when it moved. The container is reused only while the mounted host path still matches
	// the project's path, so the terminal and the agent see the project at its current path.
	absWorktree, err := filepath.Abs(project.Path)
	if err != nil {
		return fmt.Errorf("resolve project path: %w", err)
	}
	mountPath := MountPath(project.Name)
	sm.mu.Lock()
	containerName := sm.active[taskID]
	sm.mu.Unlock()
	source, err := sm.rt.GetContainerMountSource(containerName, mountPath)
	if err != nil {
		// An unreadable mount source is read as a stale one: the container is recreated rather than
		// served with a mount nobody can verify.
		logging.For(logging.Sandbox).With(logging.ProjectID, project.ID).Infof("cannot inspect mount source (recreating): %v", err)
		source = ""
	}
	if filepath.Clean(source) != filepath.Clean(absWorktree) {
		logging.For(logging.Sandbox).With(logging.ProjectID, project.ID).Infof("mount source %q != worktree %q (recreating stale container)", source, absWorktree)
		_ = sm.Stop(taskID)
		if _, err := sm.Create(taskID, project.Path, project, opts); err != nil {
			return fmt.Errorf("create sandbox container: %w", err)
		}
	}
	return nil
}

// ExecProjectWithInput runs one command inside the project's sandbox container with stdin input,
// creating that container when none exists.
func (sm *SandboxManager) ExecProjectWithInput(project *types.Project, command string, stdin []byte, opts SandboxOpts) (string, error) {
	taskID := ProjectKey(project.ID)
	if err := sm.ensureProjectContainer(taskID, project, opts); err != nil {
		return "", err
	}
	return sm.ExecWithInput(taskID, command, stdin)
}

// ExecTask runs one command inside a task's sandbox container, creating that container when none
// exists. It is for the task-level filesystem operations of the diff view editor, and returns the
// combined stdout/stderr.
func (sm *SandboxManager) ExecTask(taskID, worktreePath string, project *types.Project, command string, opts SandboxOpts) (string, error) {
	sm.mu.Lock()
	_, exists := sm.active[taskID]
	sm.mu.Unlock()
	if !exists {
		if _, err := sm.Create(taskID, worktreePath, project, opts); err != nil {
			return "", fmt.Errorf("create sandbox container: %w", err)
		}
	}
	return sm.Exec(taskID, command)
}

// StartShell starts an interactive shell, creating the sandbox container when none exists. It is for
// the project-level terminal, which has no task lifecycle to manage the container. The caller owns
// Close() on the ShellProcess and Stop() on the container.
func (sm *SandboxManager) StartShell(taskID, worktreePath string, project *types.Project, opts SandboxOpts) (*ShellProcess, []types.AssignedPort, error) {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	mountPath := sm.mountPaths[taskID]
	sm.mu.Unlock()

	var assignedPorts []types.AssignedPort
	if !ok {
		if worktreePath == "" {
			return nil, nil, fmt.Errorf("no sandbox container for %s", taskID)
		}
		var err error
		assignedPorts, err = sm.Create(taskID, worktreePath, project, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("create sandbox container: %w", err)
		}
		sm.mu.Lock()
		containerName = sm.active[taskID]
		mountPath = sm.mountPaths[taskID]
		sm.mu.Unlock()
	} else if !sm.ContainerIsRunning(taskID) {
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("container %s not running, recreating", containerName)
		_ = sm.Stop(taskID)
		var err error
		assignedPorts, err = sm.Create(taskID, worktreePath, project, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("recreate sandbox container: %w", err)
		}
		sm.mu.Lock()
		containerName = sm.active[taskID]
		mountPath = sm.mountPaths[taskID]
		sm.mu.Unlock()
	}

	shell := "sh"
	if _, err := sm.podmanExec("exec", containerName, "test", "-e", "/bin/bash"); err == nil {
		shell = "bash"
	}

	// cmd.Env comes from podmanCommand → sandboxruntime.PodmanEnv, so the CLI receives only the
	// rootless-podman essentials and none of the server's secrets. The shell gets the container's own
	// environment: podman exec inherits it unless an -e says otherwise.
	cmd := podmanCommand(shellExecArgs(containerName, mountPath, shell)...)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		return nil, nil, fmt.Errorf("start shell: %w", err)
	}

	syscall.SetNonblock(int(ptmx.Fd()), true)

	sp := &ShellProcess{
		Cmd:  cmd,
		Ptmx: ptmx,
	}

	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("started shell in container %s", containerName)
	return sp, assignedPorts, nil
}

// Close terminates the shell process and cleans up the PTY.
func (sp *ShellProcess) Close() error {
	if sp.Ptmx != nil {
		_ = sp.Ptmx.Close()
	}
	if sp.Cmd != nil && sp.Cmd.Process != nil {
		_ = sp.Cmd.Process.Kill()
		_ = sp.Cmd.Wait()
	}
	return nil
}

// StartProcess starts a non-interactive process inside the task's sandbox container. Unlike
// StartShell it allocates no PTY, only plain stdin/stdout pipes, which is what a JSONL protocol such
// as a coding agent's RPC mode needs.
// Stdin and Stdout are os/exec pipes, so the returned command's Wait is what closes them: the caller
// owns the process until it Waits, and reading Stdout to EOF does not release it.
func (sm *SandboxManager) StartProcess(taskID, command string, args []string) (*ProcessHandle, error) {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	mountPath := sm.mountPaths[taskID]
	sm.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("no sandbox container for task %s", taskID)
	}

	// No -t: this process has no PTY, and the protocol needs the raw pipes.
	execArgs := []string{
		"exec", "-i",
		"-w", mountPath,
		containerName,
		command,
	}
	execArgs = append(execArgs, args...)

	// Same reason as the bridge: this is a long-lived connection, and its wait must be bounded.
	cmd := podmanCommand(execArgs...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	cmd.Stderr = nil

	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, fmt.Errorf("start process in container: %w", err)
	}

	ph := &ProcessHandle{
		Cmd:    cmd,
		Stdin:  stdin,
		Stdout: stdout,
	}

	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("started process %q in container %s (pid=%d)", command, containerName, cmd.Process.Pid)
	return ph, nil
}

// BinaryAvailable reports whether `which <binaryName>` succeeds inside the task's sandbox container.
func (sm *SandboxManager) BinaryAvailable(taskID, binaryName string) bool {
	if binaryName == "" {
		return false
	}
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	sm.mu.Unlock()

	if !ok {
		return false
	}

	_, err := sm.podmanExec("exec", containerName, "which", binaryName)
	return err == nil
}

// recordFinalPeak gives the sink the container's last memory numbers. Stop calls it before
// removal: memory.peak dies with the container.
func (sm *SandboxManager) recordFinalPeak(taskID, containerName string) {
	sm.mu.Lock()
	sink := sm.peakSink
	sm.mu.Unlock()
	mem := sm.memory()
	if sink != nil {
		// Reporting neither number records nothing, so a run cannot erase a previous one.
		if usage := mem.Usage(containerName); usage.Known && (usage.Peak > 0 || usage.OOMKills > 0) {
			sink(taskID, usage.Peak, int64(usage.OOMKills))
		}
	}
	mem.Forget(containerName)
}

// retainContainer keeps a task mapped to its container when `podman rm -f` fails. Stop drops the
// mapping first, so without this a later Stop finds nothing to remove, and the startup sweep skips
// running containers: the container survives until the server shuts down. The mapping is
// restored only while the task still names this container.
func (sm *SandboxManager) retainContainer(taskID, containerName string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if cur, tracked := sm.active[taskID]; !tracked || cur == containerName {
		sm.active[taskID] = containerName
	}
}

// Charges returns what each live container costs the memory budget, in MB, keyed by the task ID it
// was created for. The cost of one container is sandboxruntime.ChargeMB.
func (sm *SandboxManager) Charges() map[string]int64 {
	charges, _ := sm.memoryCharges()
	return charges
}

// MemoryAccounting returns, in MB, what this manager's live containers hold and what they cost the
// memory budget.
func (sm *SandboxManager) MemoryAccounting() (heldMB, chargeMB int64) {
	charges, heldMB := sm.memoryCharges()
	for _, charge := range charges {
		chargeMB += charge
	}
	return heldMB, chargeMB
}

// memoryCharges returns what each live container costs the budget, keyed by task ID, and what they hold
// in total.
func (sm *SandboxManager) memoryCharges() (map[string]int64, int64) {
	sm.mu.Lock()
	containers := make(map[string]string, len(sm.active))
	caps := make(map[string]int64, len(sm.active))
	for id, name := range sm.active {
		containers[id] = name
		caps[id] = sm.capsMB[id]
	}
	sm.mu.Unlock()

	charges := make(map[string]int64, len(containers))
	var heldMB int64
	mem := sm.memory()
	for id, name := range containers {
		used, charge := sandboxruntime.ChargeMB(mem.Usage(name), caps[id])
		heldMB += used
		charges[id] = charge
	}
	return charges, heldMB
}

// Stop removes the sandbox container for a task.
func (sm *SandboxManager) Stop(taskID string) error {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	if ok {
		delete(sm.active, taskID)
		delete(sm.capsMB, taskID)
	}
	client := sm.clients[taskID]
	if client != nil {
		delete(sm.clients, taskID)
	}
	ac := sm.agents[taskID]
	if ac != nil {
		delete(sm.agents, taskID)
	}
	delete(sm.livenessCache, taskID)
	sm.mu.Unlock()
	if ok {
		sm.recordFinalPeak(taskID, containerName)
	}

	// The bridge client is closed first: it holds the pipes the bridge reads.
	if client != nil {
		_ = client.Close()
	}
	if ac != nil && ac.cmd.Process != nil {
		_ = ac.stdin.Close()
		_ = ac.stdout.Close()
		_ = ac.cmd.Process.Kill()
		_ = ac.cmd.Wait()
	}

	if !ok {
		return nil // already stopped
	}

	err := sm.rt.RemoveContainer(containerName)
	if err != nil {
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("warning: failed to remove container: %v", err)
		sm.retainContainer(taskID, containerName)
		return fmt.Errorf("remove container: %w", err)
	}

	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("removed container %s", containerName)
	return nil
}

// ContainerIsRunning reports whether the container is tracked in the active map and running in
// podman. A confirmed answer is cached for livenessTTL; an untracked or stopped container is false.
func (sm *SandboxManager) ContainerIsRunning(taskID string) bool {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	// A confirmation inside the TTL answers without asking podman.
	if ok {
		lastCheck := sm.livenessCache[taskID]
		if time.Since(lastCheck) < livenessTTL {
			sm.mu.Unlock()
			return true
		}
	}
	sm.mu.Unlock()

	if !ok {
		return false
	}

	running, err := sm.rt.IsRunning(containerName)
	if err != nil {
		running = false
	}

	sm.mu.Lock()
	if running {
		sm.livenessCache[taskID] = time.Now()
	} else {
		delete(sm.livenessCache, taskID)
	}
	sm.mu.Unlock()
	return running
}

// parsePortBinding reads one `podman port` line. IPv6 addresses are printed unbracketed
// ("fd00::5:18121"), so the host port is whatever follows the last colon.
func parsePortBinding(line string) (types.AssignedPort, bool) {
	left, right, ok := strings.Cut(line, " -> ")
	if !ok {
		return types.AssignedPort{}, false
	}
	containerPort, err := strconv.Atoi(strings.Split(left, "/")[0])
	if err != nil {
		return types.AssignedPort{}, false
	}
	hostText, hostPortText, hasPort := strings.CutLast(right, ":")
	if !hasPort {
		return types.AssignedPort{}, false
	}
	hostPort, err := strconv.Atoi(hostPortText)
	if err != nil {
		return types.AssignedPort{}, false
	}
	// A wildcard address, and "*" where podman prints it, mean every interface: "".
	host, err := types.NormalizeSandboxHostIP(hostText)
	if err != nil {
		host = ""
	}
	return types.AssignedPort{HostPort: hostPort, ContainerPort: containerPort, HostIP: host}, true
}

// GetContainerPorts asks podman for the live port mappings of a container. An untracked container or
// one with no mapping answers with an empty slice.
func (sm *SandboxManager) GetContainerPorts(taskID string) ([]types.AssignedPort, error) {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	sm.mu.Unlock()
	if !ok {
		return nil, nil
	}
	out, err := sm.podmanExec("port", containerName)
	if err != nil {
		return nil, fmt.Errorf("podman port: %w", err)
	}
	var ports []types.AssignedPort
	seen := make(map[types.AssignedPort]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		port, ok := parsePortBinding(line)
		if !ok {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("ignoring unreadable port line %q", line)
			continue
		}
		// One container port bound on both families reads as the same mapping twice.
		if seen[port] {
			continue
		}
		seen[port] = true
		ports = append(ports, port)
	}
	return ports, nil
}

// ActiveTaskIDs returns the IDs of every container this server session tracks: task IDs plus the
// project-level "proj:..." keys.
func (sm *SandboxManager) ActiveTaskIDs() []string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	ids := make([]string, 0, len(sm.active))
	for id := range sm.active {
		ids = append(ids, id)
	}
	return ids
}

// GetMemoryStats answers the live memory usage of the task's sandbox container, read from the
// container's cgroup v2 memory controller.
func (sm *SandboxManager) GetMemoryStats(taskID string) *types.SandboxMemoryStats {
	sm.mu.Lock()
	name, tracked := sm.active[taskID]
	sm.mu.Unlock()

	if !tracked {
		return &types.SandboxMemoryStats{}
	}

	return types.NewSandboxMemoryStats(sm.memory().Usage(name))
}

// ImageReady reports whether image is available locally. An empty image means the app-wide
// default; a reference podman could misread as a flag is refused without asking it.
func (sm *SandboxManager) ImageReady(image string) bool {
	if image == "" {
		image = BaseImage
	}
	return sm.rt.ImageExists(image)
}

// PullImageWithProgress downloads a container image, streaming progress lines via onProgress. A pull is a
// podman subprocess and only a cancelled context ends one, so a caller whose work a person can stop passes the
// context that stops it.
func (sm *SandboxManager) PullImageWithProgress(ctx context.Context, image string, onProgress func(line string)) error {
	if image == "" {
		image = BaseImage
	}
	// A short name cannot be pulled either: podman asks which registry it means and has no TTY to ask
	// on.
	if err := sandboxruntime.ValidateImageRef(image); err != nil {
		return err
	}
	image = sm.rt.ResolveImageRef(image)
	logging.For(logging.Sandbox).Infof("pulling image %s", image)

	if err := sm.streamPodman(podmanCommandContext(ctx, "pull", image), "pull", image, "pull", onProgress); err != nil {
		return err
	}
	logging.For(logging.Sandbox).Infof("image %s pulled", image)
	return nil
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
		pw.Close()
		pr.Close()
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
	pw.Close() // signal EOF to reader goroutine
	if waitErr != nil {
		return fmt.Errorf("%s image %s: %w", op, image, waitErr)
	}
	return nil
}

// ProjectImageName is the image name a project's Dockerfile image is built under, with a
// sanitized project name for readability.
//
// It is qualified with the local registry on purpose: a project name may contain a dot, so
// "sandbox-getmike.dev" looks like a host but is a short name to podman (see image_ref.go) -
// and `podman build -t sandbox-x` stores the result as "localhost/sandbox-x" anyway.
func ProjectImageName(projectName string) string {
	safeName := strings.ReplaceAll(projectName, " ", "-")
	safeName = strings.ReplaceAll(safeName, "/", "-")
	safeName = strings.ToLower(safeName)
	if ProjectImagePrefix == "" {
		return sandboxruntime.QualifyLocalImageRef(safeName)
	}
	return sandboxruntime.QualifyLocalImageRef(fmt.Sprintf("%s-%s", ProjectImagePrefix, safeName))
}

// RemoveProjectImage retires the name ProjectImageName gives a project's own build. `images -q` is asked
// first because most projects never built one; a podman that cannot answer is a failure.
func (sm *SandboxManager) RemoveProjectImage(projectName string) error {
	ref := ProjectImageName(projectName)
	out, err := sm.podmanExec("images", "-q", ref)
	if err != nil {
		return fmt.Errorf("look up project image %s: %w", ref, err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil
	}
	if out, err := sm.podmanExec("rmi", ref); err != nil {
		return fmt.Errorf("remove project image %s: %w (%s)", ref, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// StopProjectContainers stops every container a project owns: its task containers and the container
// held under ProjectKey. A sandbox settings change calls it, so the next use recreates each container
// with the new settings.
func (sm *SandboxManager) StopProjectContainers(projectID string, taskIDs []string) {
	for _, taskID := range taskIDs {
		_ = sm.Stop(taskID)
	}
	_ = sm.Stop(ProjectKey(projectID))
}

// Cleanup removes all active sandbox containers.
func (sm *SandboxManager) Cleanup() {
	sm.mu.Lock()
	tasks := make([]string, 0, len(sm.active))
	for taskID := range sm.active {
		tasks = append(tasks, taskID)
	}
	sm.mu.Unlock()

	for _, taskID := range tasks {
		_ = sm.Stop(taskID)
	}
}
