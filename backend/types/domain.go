// Package types is the shared kernel: domain rows that double as API DTOs, request
// payloads, the WebSocket vocabulary, and the rules every layer must agree on — Status and
// ExecutionState, ref validation, branch slugging, crypto/rand task IDs. Behaviour belongs
// elsewhere; this is the vocabulary.
package types

import (
	"time"
)

// Task represents a card on the Kanban board.
type Task struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	Prompt    string `json:"prompt"`
	Status    Status `json:"status"`
	SessionID string `json:"session_id"`
	Branch    string `json:"branch"`
	// BranchName is the branch name a model chose for this task, already judged by BranchNameSlug. It is what
	// the branch is renamed to the next time that is safe; empty means no name was accepted, so the
	// ID-named branch stands. Only Store.SetTaskBranchName writes it, so a task copy older than the model's
	// answer cannot undo it.
	BranchName                string         `json:"branch_name"`
	BaseRef                   string         `json:"base_ref,omitempty"`
	BaseCommit                string         `json:"base_commit,omitempty"` // the commit base_ref named when the executor started this row's own turn
	BranchTip                 string         `json:"branch_tip,omitempty"`  // commit hash at time of commit-and-done
	Output                    string         `json:"output"`
	ExecutionState            ExecutionState `json:"execution_state"`
	HasMergeConflict          bool           `json:"has_merge_conflict"`
	LlamaServerURL            string         `json:"llama_server_url"`
	ModelName                 string         `json:"model_name"`
	ReasoningEffort           string         `json:"reasoning_effort"`
	MaxConsecutiveFailedTurns int            `json:"max_consecutive_failed_turns"`
	AutoCommit                bool           `json:"auto_commit"`
	AutoMerge                 bool           `json:"auto_merge"`
	SubtasksAutoMerge         bool           `json:"subtasks_auto_merge"` // parent-only: children inherit this as auto_merge
	OperatingMode             OperatingMode  `json:"operating_mode"`      // "act" (default), "plan", or "explore"
	ParentTaskID              string         `json:"parent_task_id,omitempty"`
	TitleGenerating           bool           `json:"title_generating"`
	Summarizing               bool           `json:"summarizing"`
	CurrentThreadID           string         `json:"current_thread_id,omitempty"`
	WorktreeExists            bool           `json:"worktree_exists"`
	// TitleLLM records that a model wrote the task title, rather than a person or the prompt's first
	// line. Only a title a model wrote may name the task's branch.
	TitleLLM bool `json:"-"`
	// Autostarted records that this run began without a click on this task; StartTask() resets it, and
	// only such a run may be answered from the parent's context.
	Autostarted bool      `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	// CommittedAt is when the commit-and-done click's commit landed. The commit message is written from
	// the thread rows after it, so a reopened task's next message covers only the new work. Nil means the
	// task was never committed.
	CommittedAt *time.Time `json:"-"`
	// MovedAt is when the task last changed column; the board orders by it, newest first.
	MovedAt       time.Time      `json:"moved_at"`
	AssignedPorts []AssignedPort `json:"assigned_ports,omitempty"`
	SessionCost   float64        `json:"session_cost"`
	// SandboxMemoryPeakMB is the last run's peak. Written only by Store.RecordTaskSandboxMemory.
	SandboxMemoryPeakMB int64 `json:"sandbox_memory_peak_mb,omitzero"`
	// Processes the OOM killer took from that same container. Same single writer.
	SandboxOOMKills int64 `json:"sandbox_oom_kills,omitzero"`
	// The last relayed run's totals in bytes: what the guest received and sent. The flow ledger is
	// live-only; these two are what a panel can still show after a server restart. Written only by
	// Store.RecordTaskSandboxNetTotals.
	SandboxNetRxTotal uint64 `json:"sandbox_net_rx_total,omitzero"`
	SandboxNetTxTotal uint64 `json:"sandbox_net_tx_total,omitzero"`
	// Nil when nobody dismissed the alert. Written only by Store.DismissTaskMemoryAlert.
	MemoryAlertAck *MemoryAlertAck `json:"memory_alert_ack"`
	// MemorySupervisorPaused is set when the memory supervisor pauses the task. A start or stop a
	// person asked for clears it, so the supervisor never resumes a task that person moved.
	MemorySupervisorPaused bool `json:"memory_supervisor_paused,omitzero"`
}

// IsPlanMode reports whether the task is in plan mode.
func (t *Task) IsPlanMode() bool {
	return t.OperatingMode == ModePlan
}

// IsExploreMode reports whether the task is in exploration mode.
func (t *Task) IsExploreMode() bool {
	return t.OperatingMode == ModeExplore
}

// Board represents the collection of tasks for a project.
type Board struct {
	Tasks []Task `json:"tasks"`
}

// TaskThread represents a conversation branch within a task.
type TaskThread struct {
	ID                    string     `json:"id"`
	TaskID                string     `json:"task_id"`
	ParentThreadID        string     `json:"parent_thread_id,omitempty"`
	Name                  string     `json:"name"`
	IsActive              bool       `json:"is_active"`
	GitBranch             string     `json:"git_branch,omitempty"`
	CheckpointMessageID   string     `json:"checkpoint_message_id,omitempty"`
	CheckpointMessageTime *time.Time `json:"checkpoint_message_time,omitzero"`
	CheckpointCommitHash  string     `json:"checkpoint_commit_hash,omitempty"` // git commit at fork point
	WorktreeStashHash     string     `json:"worktree_stash_hash,omitempty"`    // git stash create hash for worktree restoration
	CreatedAt             time.Time  `json:"created_at"`
}

// Project represents a workspace project.
type Project struct {
	ID                      string `json:"id"`
	Name                    string `json:"name"`
	Path                    string `json:"path"`
	OriginBranch            string `json:"origin_branch,omitempty"`
	SandboxEnabled          bool   `json:"sandbox_enabled"`
	SandboxNetworkIsolation bool   `json:"sandbox_network_isolation"`
	SandboxImage            string `json:"sandbox_image,omitempty"`
	SandboxDockerfilePath   string `json:"sandbox_dockerfile_path,omitempty"`
	// SandboxBuildContext is the repository-relative subtree an image build may read. Empty means the
	// directory holding the Dockerfile, which is the smallest context that lets a Dockerfile copy its own
	// files; anything wider is a value a person set.
	SandboxBuildContext string        `json:"sandbox_build_context,omitempty"`
	SandboxMemoryLimit  int           `json:"sandbox_memory_limit"`
	ForwardPorts        []PortForward `json:"forward_ports,omitempty"`
	// SandboxNetworkAllowlist is the list of destinations the container may reach when the switch
	// below is on; while it is off the stored entries stage what would be allowed and the guard only
	// labels. The entries are canonicalized by types.NormalizeSandboxNetworkAllowlist before stored.
	SandboxNetworkAllowlist []SandboxNetworkRule `json:"sandbox_network_allowlist,omitempty"`
	// SandboxNetworkEnforce is the operator's switch beside the list: on, the stored list decides
	// what the container may reach and a supervision failure refuses the container; off — the
	// default — the guard runs observing, labeling flows and losing labels on failure, never
	// refusing a dial (docs/sandbox-runtime.md).
	SandboxNetworkEnforce bool           `json:"sandbox_network_enforce,omitzero"`
	SandboxMounts         []SandboxMount `json:"sandbox_mounts,omitempty"`
	SandboxEnvs           []SandboxEnv   `json:"sandbox_envs,omitempty"`
	SandboxCapabilities   []string       `json:"sandbox_capabilities,omitempty"`
	// MCPServerIDs is this project's opt-in list: the registered servers whose tools it may offer.
	// An ID with no registered server behind it is inert, not an error — a server a person deleted
	// must not fail every project that had it enabled.
	MCPServerIDs        []string       `json:"mcp_server_ids,omitempty"`
	ActiveTerminalPorts []AssignedPort `json:"active_terminal_ports,omitempty"` // transient: assigned ports from project-level terminal
	// CommitAssistedBy is this project's answer to the "Assisted-by" commit trailer, read through
	// AssistedByEnabled.
	CommitAssistedBy *bool `json:"commit_assisted_by,omitzero"`
	// CommitAssistedByLine is this project's own trailer line, written verbatim. An empty line asks for
	// the per-model defaults. Whether a trailer is owed at all is CommitAssistedBy's answer.
	CommitAssistedByLine string `json:"commit_assisted_by_line,omitempty"`
	// GitAuthorName and GitAuthorEmail are this project's own commit identity. Each half that is set
	// outranks the identity this server was stamped with at boot, and each half that is not is left to
	// it; git.ProjectIdentity is where the two are layered.
	GitAuthorName  string `json:"git_author_name,omitempty"`
	GitAuthorEmail string `json:"git_author_email,omitempty"`
	// PushInsteadOfMerge publishes a finished task's branch to the remote instead of merging it into the
	// base branch, for a repository that only takes changes through a review. exec decides with it, never a
	// call site. docs/commit-and-done.md → The push lane.
	PushInsteadOfMerge bool `json:"push_instead_of_merge"`
	// GithubDraftPR opens a draft pull request after such a push. It is read only beside
	// PushInsteadOfMerge, a GitHub remote, and a stored token.
	GithubDraftPR bool `json:"github_draft_pr"`
	// GithubTokenSet says a GitHub token is stored. The token itself is never on a row: it is sealed, and
	// only the draft-PR call opens it.
	GithubTokenSet bool `json:"github_token_set"`
	// Cloned says this server cloned the folder at Path. It is one of the two grants that let a project
	// deletion remove that folder; nothing sets it for a folder that already existed.
	Cloned bool `json:"cloned,omitzero"`
	// Initialized says this server created the repository at Path with `git init`, into a folder that was
	// absent or empty. It is the other grant. `POST /api/fs/init-git` sets neither: that endpoint
	// initializes a folder of the operator's own files.
	Initialized bool      `json:"initialized,omitzero"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// AssistedByEnabled says whether this project's commit messages credit the models that contributed.
// The line is a thing a person asked for, so an unset value means off.
func (p *Project) AssistedByEnabled() bool {
	return p.CommitAssistedBy != nil && *p.CommitAssistedBy
}

// ProjectCounts holds task counts per status for a project.
type ProjectCounts struct {
	Backlog    int `json:"backlog"`
	InProgress int `json:"in_progress"`
	Review     int `json:"review"`
}

// TaskMessage represents a chat message for a task.
type TaskMessage struct {
	ID               string    `json:"id"`
	TaskID           string    `json:"task_id"`
	ThreadID         string    `json:"thread_id,omitempty"`
	Role             string    `json:"role"`
	Severity         string    `json:"severity,omitempty"` // system-message severity: "" (default/warning), "info", "error"
	Content          string    `json:"content"`
	ReasoningContent string    `json:"reasoning_content,omitempty"`
	HasReasoning     bool      `json:"has_reasoning,omitzero"` // true if message has reasoning (even if suppressed)
	ToolCalls        string    `json:"tool_calls,omitempty"`
	ToolResult       string    `json:"tool_result,omitempty"`
	ResultTruncated  bool      `json:"result_truncated,omitzero"` // true if tool_result output was truncated
	Attachments      string    `json:"attachments,omitempty"`     // JSON array of {mimeType, data} for images
	ModelName        string    `json:"model_name,omitempty"`
	ProviderName     string    `json:"provider_name,omitempty"`
	PromptTokens     int       `json:"prompt_tokens,omitzero"`
	PredictedTokens  int       `json:"predicted_tokens,omitzero"`
	CacheTokens      int       `json:"cache_tokens,omitzero"`
	PromptMs         int       `json:"prompt_ms,omitzero"`
	PredictedMs      int       `json:"predicted_ms,omitzero"`
	Duration         int64     `json:"duration,omitzero"`
	GitCommitHash    string    `json:"git_commit_hash,omitempty"`
	IsLoopHint       bool      `json:"is_loop_hint,omitzero"` // injected loop hint: kept out of the rebuilt LLM context
	AssistantMsgID   string    `json:"-"`                     // assistant row a tool_call row belongs to; rebuild-internal (groupTaskMessages), never sent to the client
	Kind             string    `json:"kind,omitempty"`        // Role-specific kind; advisory rows use "diagnostics", "merge_conflict", "auto_answer", or "context_cut", and compaction hints use "compaction_hint".
	CreatedAt        time.Time `json:"created_at"`
}

// KeyboardShortcuts holds the shortcut bindings a person customizes. A nil binding means "use
// the default"; "" means disabled. Values are normalized: modifiers in fixed order (control,
// meta, shift, alt) joined with "+" then the key, which may be the pseudo-key "click"
// ("meta+click").
type KeyboardShortcuts struct {
	// CreateTask opens the create-task dialog on the project board.
	CreateTask *string `json:"create_task,omitzero"`
	// CreateTaskSubmit creates the task inside the create-task dialog.
	CreateTaskSubmit *string `json:"create_task_submit,omitzero"`
	// OpenTerminal opens the terminal panel on pages with a terminal button.
	OpenTerminal *string `json:"open_terminal,omitzero"`
	// StartTask starts the task in the task view while the Start Task button is shown.
	StartTask *string `json:"start_task,omitzero"`
	// ToggleFullscreen maximizes or minimizes the focused area (chat, diff, file editor, terminal
	// panel) in the task view / explorer views.
	ToggleFullscreen *string `json:"toggle_fullscreen,omitzero"`
	// MultiSelectClick is the modifier+click combo that toggles task-card multi-select (e.g.
	// "meta+click"). Other modifier clicks on a card are left to the browser, which opens the
	// card's link in a new tab or window.
	MultiSelectClick *string `json:"multi_select_click,omitzero"`
	// HideHints hides the keycap hints on shortcut buttons (tooltips stay).
	HideHints *bool `json:"hide_hints,omitzero"`
}

// Empty reports whether no binding is set at all, which is how "all defaults" reaches the API: a
// caller drops the whole object rather than answering an empty one. A binding counts by presence, not
// by value — HideHints=false is a preference someone chose. TestKeyboardShortcutsEmptyCoversEveryField
// fails when a field joins the struct and is left out here. A nil receiver is empty.
func (k *KeyboardShortcuts) Empty() bool {
	if k == nil {
		return true
	}
	return k.CreateTask == nil && k.CreateTaskSubmit == nil && k.OpenTerminal == nil &&
		k.StartTask == nil && k.ToggleFullscreen == nil && k.MultiSelectClick == nil && k.HideHints == nil
}
