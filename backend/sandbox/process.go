package sandbox

// A process inside a container: the interactive shell that owns a PTY, the non-interactive process that
// owns plain pipes, and the `podman exec` argv each is started with.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"mike/backend/toolresult"
	"mike/backend/types"
	"mike/pkg/logging"

	"github.com/creack/pty"
)

// shellTERM is what an attached terminal reports to the program it runs. It belongs to the terminal
// session, not to the sandbox, so the shell's own exec carries it.
const shellTERM = "xterm-256color"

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

// execArgv builds a `podman exec` command line. Every flag is written before the container name:
// podman stops parsing flags at the first positional, so an `-e` after it is taken as the program to
// run. argv is what the container executes, exactly as the caller spelled it.
func execArgv(stdin bool, mountPath, containerName string, argv ...string) []string {
	args := []string{"exec"}
	if stdin {
		args = append(args, "-i")
	}
	args = append(args, "-w", mountPath, containerName)
	return append(args, argv...)
}

// execCommandArgs builds the `podman exec` argv for one shell command.
func execCommandArgs(stdin bool, mountPath, containerName, command string) []string {
	return execArgv(stdin, mountPath, containerName, "sh", "-c", command)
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
	execArgs := execArgv(true, mountPath, containerName, append([]string{command}, args...)...)

	// Same reason as the bridge: this is a long-lived connection, and its wait must be bounded.
	cmd := podmanCommand(execArgs...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	cmd.Stderr = nil

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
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

// agentConn holds the pipes to a running agent process.
type agentConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
}
