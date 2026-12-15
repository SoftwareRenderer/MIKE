package term

// The container a project shell is started with: what the project's row allows it to see, and what
// an agent extension was granted.

import (
	"mike/backend/sandbox"
	"mike/backend/types"
)

// shellSandboxOpts is what a sandboxed shell's container is created with, kept in step with the task
// container's own options. A dependency directory granted to an LSP extension is not in it: a shell sees
// the host only through the project's Sandbox Configuration mounts, like every other container here.
func (tm *TerminalManager) shellSandboxOpts(image string, proj *types.Project, agentSandbox *types.AgentSandbox) sandbox.SandboxOpts {
	opts := sandbox.ProjectOpts(proj)
	opts.BaseImage = image
	opts.AgentSandbox = agentSandbox
	return opts
}

// agentGrantForShell is the agent sandbox a shell is given. A project-level terminal has no task, so it
// gets no folders.
func (tm *TerminalManager) agentGrantForShell(projectID, taskID string) *types.AgentSandbox {
	if tm.agentRegistry == nil || sandbox.IsProjectKey(taskID) {
		return nil
	}
	task, err := tm.store.GetTask(projectID, taskID)
	if err != nil {
		return nil
	}
	return tm.agentRegistry.AgentSandboxForURL(task.LlamaServerURL)
}
