package sandbox

// The container configuration one request carries: what the project's row says, and what the
// caller decides beside it.

import (
	"mike/backend/prompts"
	"mike/backend/types"
)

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
	// NetworkAllowlist is the destination list; NetworkEnforce decides whether it is judged. Under
	// NetworkIsolation neither has effect — that removes the network instead.
	NetworkAllowlist []types.SandboxNetworkRule
	NetworkEnforce   bool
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
		NetworkAllowlist: project.SandboxNetworkAllowlist,
		NetworkEnforce:   project.SandboxNetworkEnforce,
		MemoryLimit:      project.SandboxMemoryLimit,
		ForwardPorts:     project.ForwardPorts,
		SkillsDir:        prompts.SkillsDir(),
		ProjectSkillsDir: prompts.ProjectSkillsDir(project.Path),
		SandboxMounts:    project.SandboxMounts,
		SandboxEnvs:      project.SandboxEnvs,
		Capabilities:     project.SandboxCapabilities,
	}
}
