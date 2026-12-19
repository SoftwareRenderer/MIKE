package types

// MoveTaskRequest is the request body for moving a task.
type MoveTaskRequest struct {
	Status string `json:"status"`
}

// CreateProjectRequest is the request body for creating a project.
type CreateProjectRequest struct {
	Path   string `json:"path"`
	GitURL string `json:"git_url,omitempty"`
	// InitRepo asks this server to create the repository at Path with `git init`, which it does only when
	// the folder is absent or empty. The project's deletion grant comes from that write, not from this
	// field.
	InitRepo                bool          `json:"init_repo,omitzero"`
	Name                    string        `json:"name,omitempty"`
	SandboxEnabled          bool          `json:"sandbox_enabled"`
	SandboxNetworkIsolation *bool         `json:"sandbox_network_isolation"`
	SandboxImage            string        `json:"sandbox_image,omitempty"`
	SandboxDockerfilePath   string        `json:"sandbox_dockerfile_path,omitempty"`
	SandboxBuildContext     string        `json:"sandbox_build_context,omitempty"`
	SandboxMemoryLimit      int           `json:"sandbox_memory_limit"`
	SandboxForwardPorts     []PortForward `json:"sandbox_forward_ports,omitempty"`
	// SandboxNetworkAllowlist is the destination list; SandboxNetworkEnforce decides whether it is
	// judged. Both are stored while isolation is off; enforcement is the operator's explicit switch.
	SandboxNetworkAllowlist []SandboxNetworkRule `json:"sandbox_network_allowlist,omitempty"`
	SandboxNetworkEnforce   bool                 `json:"sandbox_network_enforce,omitzero"`
	SandboxMounts           []SandboxMount       `json:"sandbox_mounts,omitempty"`
	SandboxEnvs             []SandboxEnv         `json:"sandbox_envs,omitempty"`
	SandboxCapabilities     []string             `json:"sandbox_capabilities,omitempty"`
}

// DeleteProjectRequest is the optional body of a project deletion. delete_data is the person's decision to
// give up the folder as well; confirm_name is that folder's name typed back, which this server checks.
type DeleteProjectRequest struct {
	DeleteData  bool   `json:"delete_data,omitzero"`
	ConfirmName string `json:"confirm_name,omitzero"`
}

// UpdateProjectRequest is the request body for updating a project.
type UpdateProjectRequest struct {
	Name                    string        `json:"name,omitempty"`
	SandboxEnabled          *bool         `json:"sandbox_enabled,omitzero"`
	SandboxNetworkIsolation *bool         `json:"sandbox_network_isolation,omitzero"`
	SandboxImage            *string       `json:"sandbox_image,omitzero"`
	SandboxDockerfilePath   *string       `json:"sandbox_dockerfile_path,omitzero"`
	SandboxBuildContext     *string       `json:"sandbox_build_context,omitzero"`
	SandboxMemoryLimit      *int          `json:"sandbox_memory_limit,omitzero"`
	SandboxForwardPorts     []PortForward `json:"sandbox_forward_ports,omitempty"`
	// SandboxNetworkAllowlist is written whole: nil leaves the stored list alone, an empty list clears it.
	SandboxNetworkAllowlist []SandboxNetworkRule `json:"sandbox_network_allowlist,omitzero"`
	// SandboxNetworkEnforce is a switch write: nil leaves it alone, true or false sets it.
	SandboxNetworkEnforce *bool          `json:"sandbox_network_enforce,omitzero"`
	SandboxMounts         []SandboxMount `json:"sandbox_mounts,omitempty"`
	SandboxEnvs           []SandboxEnv   `json:"sandbox_envs,omitempty"`
	SandboxCapabilities   []string       `json:"sandbox_capabilities,omitempty"`
	CommitAssistedBy      *bool          `json:"commit_assisted_by,omitzero"`
	// CommitAssistedByLine is the project's own Assisted-by trailer line, written verbatim. The empty
	// string takes the per-model defaults back.
	CommitAssistedByLine *string `json:"commit_assisted_by_line,omitzero"`
	// GitAuthorName and GitAuthorEmail are this project's commit identity, half by half: a half that
	// is set outranks this server's boot stamp, and a half that is not is left to it. Pointers because
	// a partial update must tell "leave it alone" from "clear it" — the empty string clears.
	GitAuthorName  *string `json:"git_author_name,omitzero"`
	GitAuthorEmail *string `json:"git_author_email,omitzero"`
	// MCPServerIDs is this project's MCP opt-in list. A pointer because a partial update must tell
	// "leave it alone" from "enable nothing"; the list is written whole either way.
	MCPServerIDs *[]string `json:"mcp_server_ids,omitzero"`
	// The project's own answers about how a finished task's branch leaves the repository; types.Project
	// states what they mean.
	PushInsteadOfMerge *bool `json:"push_instead_of_merge,omitzero"`
	GithubDraftPR      *bool `json:"github_draft_pr,omitzero"`
	// GithubToken is write-only: an absent key leaves the stored token alone, the empty string clears it,
	// and a read answers github_token_set and never this.
	GithubToken *string `json:"github_token,omitzero"`
}

// GitCheckoutRequest is the request body for git checkout.
type GitCheckoutRequest struct {
	Branch string `json:"branch"`
}
