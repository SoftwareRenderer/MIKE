package sandbox

// Creation of the container a task runs in: its argument list, the mounts it is given, the pins that
// refuse it, and the sweep of what an earlier boot left behind. Each argument's shape and every
// capability come from pkg/sandboxruntime; this file decides only which of them a task container gets.

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/sandboxruntime"
)

// Create creates a gVisor sandbox container for a task.
//
// Mounts: the worktree at /home/sandbox/<project.Name> (read-only in plan mode) with its git
// pointer pinned read-only over it for a task container (see gitPointerMountArgs);
// project.Path/.git read-only at its own absolute path, so git can resolve refs and
// worktree metadata; a task container's git is granted that worktree (see gitTrustArgs); opts.AgentSandbox
// mounts and envs; skillsDir read-only at SkillsMount and opts.ProjectSkillsDir read-only at
// ProjectSkillsMount, each when non-empty and present; opts.SandboxMounts appended last.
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

	agentPath, err := sm.rt.AgentBinaryPath()
	if err != nil {
		return nil, fmt.Errorf("sandbox-bridge binary not found: %w", err)
	}

	createArgs := createContainerArgs(containerName, mountPath, sm.rt.RunscPath(), relaySocketFor(opts, containerName))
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
	// A networked task container's inbound path is the relay's phase-2 accept-and-map, which does
	// not exist: podman's -p would publish a port the relay never sees traffic on, and the operator
	// would review a preview that only looked connected. The refusal is the honest answer.
	if !opts.NetworkIsolation && len(opts.ForwardPorts) > 0 {
		return nil, fmt.Errorf("a networked task container cannot publish container ports: the network relay only carries traffic the container starts (isolated containers are unaffected)")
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

	gitTrust, err := gitTrustArgs(taskID, opts, mountPath)
	if err != nil {
		return nil, fmt.Errorf("cannot grant git the task worktree for %s: %w", taskID, err)
	}
	createArgs = append(createArgs, gitTrust...)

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

	// The relay carries the container's whole network: runsc attaches the sandbox's interface to
	// the child's socket during start, so the child must hold the socket first and every failure
	// here is a container that is not created. An isolated container has no network to carry.
	proxySocket := relaySocketFor(opts, containerName)
	if proxySocket != "" {
		if err := sm.startNetRelay(taskID, containerName, opts.NetworkAllowlist, opts.NetworkEnforce); err != nil {
			_, _ = sm.podmanExec("rm", "-f", containerName)
			return nil, fmt.Errorf("the task network relay could not start: %w", err)
		}
	}

	startOut, err := sm.podmanExec(append(sandboxruntime.RuntimeFlagsForExistingContainer(proxySocket), "start", containerName)...)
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

	// The bridge needs the bound most: its child (an LSP server) inherits the pipes carrying the
	// connection, so a dead bridge with a live server is a Wait that never returns.
	agentCmd := podmanCommand(append(sandboxruntime.RuntimeFlagsForExistingContainer(""),
		"exec", "-i", "-w", mountPath, containerName,
		"/sandbox-bridge")...)

	stdin, err := agentCmd.StdinPipe()
	if err != nil {
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := agentCmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close() // an os.Pipe half this process never wrote to
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	agentCmd.Stderr = nil // agent logs go to container stderr

	if err := agentCmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_, _ = sm.podmanExec("rm", "-f", containerName)
		return nil, fmt.Errorf("start agent: %w", err)
	}

	sm.active[taskID] = containerName
	if sm.netRunID == nil {
		sm.netRunID = map[string]int64{}
	}
	sm.netRunID[taskID] = time.Now().UnixNano() // must differ per run: the sampler keys its flow history on it
	if sm.capsMB == nil {
		sm.capsMB = map[string]int64{}
	}
	sm.capsMB[taskID] = int64(opts.MemoryLimit)
	sm.mountPaths[taskID] = mountPath
	sm.agents[taskID] = &agentConn{cmd: agentCmd, stdin: stdin, stdout: stdout}

	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("agent ready")
	return assignedPorts, nil
}

// cleanupStaleContainers removes the containers this manager's own name families left behind: a task or
// project sandbox, and a one-shot image build. Running containers stay (see staleContainerNames), so a
// second server cannot pull a live sandbox out from under the first.
func (sm *SandboxManager) cleanupStaleContainers() {
	sm.rt.CleanupStaleContainers("sandbox", ContainerNamePrefix+"-")
	sm.rt.CleanupStaleContainers("build", sandboxruntime.StaleBuildFilter)
}

// createContainerArgs is the task sandbox's head of the create: the shared gVisor posture, plus
// the one task-only flag. runscPath is the runtime decision this manager was built with; a
// networked task also carries its relay socket (empty for an isolated container).
func createContainerArgs(containerName, mountPath, runscPath, proxySocket string) []string {
	return append(sandboxruntime.GVisorCreateArgs(containerName, runscPath, proxySocket), "--workdir", mountPath)
}

// relaySocketFor names the container's proxy socket: the relay lane for a networked task, no
// socket (and no relay) for an isolated one.
func relaySocketFor(opts SandboxOpts, containerName string) string {
	if opts.NetworkIsolation {
		return ""
	}
	return relaySocketPath(containerName)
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

// gitTrustArgs grants a task container's git the worktree the container was given to work in. The entry's
// numbering continues the git configuration the project and the agent extension set, and a numbering this
// cannot read refuses the create.
//
// A project container gets none: its shell is a person's own, where a repository git refuses is news they
// want.
func gitTrustArgs(taskID string, opts SandboxOpts, mountPath string) ([]string, error) {
	if IsProjectKey(taskID) {
		return nil, nil
	}
	var configuredNames []string
	for _, e := range opts.SandboxEnvs {
		configuredNames = append(configuredNames, e.Key)
	}
	if opts.AgentSandbox != nil {
		for _, e := range opts.AgentSandbox.Envs {
			configuredNames = append(configuredNames, e.Key)
		}
	}
	args, err := sandboxruntime.GitTrustArgs(configuredNames, mountPath)
	if err != nil {
		return nil, err
	}
	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("granted git the worktree at %s", mountPath)
	return args, nil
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
