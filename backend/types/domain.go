// Package types is the shared kernel: domain rows that double as API DTOs, request
// payloads, the WebSocket vocabulary, and the rules every layer must agree on — Status and
// ExecutionState, ref validation, branch slugging, crypto/rand task IDs. Behaviour belongs
// elsewhere; this is the vocabulary.
package types

import (
	"time"

	"mike/pkg/sandboxruntime"
)

// Task represents a card on the Kanban board.
type Task struct {
	ID                        string         `json:"id"`
	ProjectID                 string         `json:"project_id"`
	Title                     string         `json:"title"`
	Prompt                    string         `json:"prompt"`
	Status                    Status         `json:"status"`
	SessionID                 string         `json:"session_id"`
	Branch                    string         `json:"branch"`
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

// Config represents global server configuration.
type Config struct {
	WorkspaceDir                  string         `json:"workspace_dir"`
	DatabasePath                  string         `json:"database_path"`
	RegistryURL                   string         `json:"registry_url"`
	Providers                     []Provider     `json:"providers"`
	WorkerProvider                string         `json:"worker_provider"`
	WorkerModel                   string         `json:"worker_model"`
	UtilityProvider               string         `json:"utility_provider"`
	UtilityModel                  string         `json:"utility_model"`
	DefaultAutoCommit             *bool          `json:"default_auto_commit"`
	DefaultAutoMerge              *bool          `json:"default_auto_merge"`
	DefaultSubtasksAutoMerge      *bool          `json:"default_subtasks_auto_merge"`
	DefaultOperatingMode          *OperatingMode `json:"default_operating_mode"`
	DefaultMaxFailedTurns         *int           `json:"default_max_failed_turns,omitzero"`
	DefaultAutoSummarizeThreshold *int           `json:"default_auto_summarize_threshold,omitzero"`
	// HideModelBadge hides the model badge on board task cards. Nil = visible (default).
	HideModelBadge *bool `json:"hide_model_badge,omitzero"`
	// UpdateCheckEnabled is the operator's answer to "may MIKE ask whether a newer release exists".
	// Nil means never answered — off, and still owed the first-run question. docs/auto-update.md.
	UpdateCheckEnabled *bool `json:"update_check_enabled,omitzero"`
	// RunSiblingsParallel starts all of a parent's startable subtasks at once. Nil = off, which
	// starts one at a time.
	RunSiblingsParallel *bool `json:"run_siblings_parallel,omitzero"`
	// SortOldestFirst puts the least recently moved card at the top of a board column. Nil = off,
	// which keeps the newest move on top.
	SortOldestFirst *bool `json:"sort_oldest_first,omitzero"`
	// AutoMaximizeChatMobile maximizes the task chat while its input holds focus on the mobile
	// layout. Nil = on (default).
	AutoMaximizeChatMobile *bool `json:"auto_maximize_chat_mobile,omitzero"`
	// CollapseReasoning keeps a turn's reasoning text off the wire while it streams; the chat shows its rate
	// instead. Nil = on (default); a stored false is what streams the text. GetCollapseReasoning and the
	// chat answer an absent row alike. docs/llm-streaming.md.
	CollapseReasoning *bool `json:"collapse_reasoning,omitzero"`
	// FocusOnMessages folds a turn's tool calls and reasoning into one line. It changes only what the chat
	// draws; every byte still reaches the browser. Nil = on (default). docs/api-contract.md.
	FocusOnMessages *bool `json:"focus_on_messages,omitzero"`
	// ReclaimIdleSandbox lets the memory supervisor release the container of a task idle past the
	// reclaim grace. Nil = off. docs/sandbox-runtime.md.
	ReclaimIdleSandbox *bool `json:"reclaim_idle_sandbox,omitzero"`
	// LoopBreaker recovers from a run that reached its consecutive-failed-turn limit instead of stopping
	// it: cut the failed call and the turns after it, then send "Proceed". Nil = off.
	LoopBreaker *bool `json:"loop_breaker,omitzero"`
	// UnpinLLMSlots lets a running task reach its provider without holding one of that provider's
	// concurrency slots for the whole run; only the per-request gate is left to bound it. Nil = off,
	// which keeps the slot pinned to the task. backend/exec/task_gate.go.
	UnpinLLMSlots     *bool              `json:"unpin_llm_slots,omitzero"`
	KeyboardShortcuts *KeyboardShortcuts `json:"keyboard_shortcuts,omitzero"`
	// MCPServers is the registered MCP registry with every header value masked: GetConfig hands out no
	// plaintext secret. The code that dials a server asks for OpenMCPServers instead.
	MCPServers []MCPServer `json:"mcp_servers,omitempty"`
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

// ModelSampling holds a model's sampler overrides. A nil field is left out of the request body, so
// the provider samples its own way; the bounds on a typed value are judged where the row is saved.
type ModelSampling struct {
	Temperature       *float64 `json:"temperature,omitzero"`
	TopP              *float64 `json:"top_p,omitzero"`
	TopK              *int     `json:"top_k,omitzero"`
	MinP              *float64 `json:"min_p,omitzero"`
	FrequencyPenalty  *float64 `json:"frequency_penalty,omitzero"`
	PresencePenalty   *float64 `json:"presence_penalty,omitzero"`
	RepetitionPenalty *float64 `json:"repetition_penalty,omitzero"`
	Seed              *int     `json:"seed,omitzero"`
}

type ModelConfig struct {
	Name              string         `json:"name"`
	ReasoningEffort   string         `json:"reasoning_effort"`
	ContextWindow     *int           `json:"context_window,omitzero"`      // nil if not reported by LLM
	InputPrice        *float64       `json:"input_price,omitzero"`         // USD per 1M input (non-cached) tokens; nil = inherit provider default
	OutputPrice       *float64       `json:"output_price,omitzero"`        // USD per 1M output tokens; nil = inherit provider default
	CacheReadPrice    *float64       `json:"cache_read_price,omitzero"`    // USD per 1M cache-read tokens; nil = inherit provider default
	CacheWritePrice   *float64       `json:"cache_write_price,omitzero"`   // USD per 1M cache-write tokens; nil = inherit provider default
	PowerConsumptionW *float64       `json:"power_consumption_w,omitzero"` // Watts override; nil = inherit provider default
	Sampling          *ModelSampling `json:"sampling,omitzero"`            // nil = the model sends no sampler override at all
}

// ProviderKind distinguishes between standard LLM providers and coding agents.
const (
	ProviderKindLLM   = "llm"
	ProviderKindAgent = "agent"
)

// AgentSandbox describes mounts and env vars for an agent sandbox container.
type AgentSandbox struct {
	Mounts []SandboxMount `json:"mount"` // bind mounts into the container
	Envs   []SandboxEnv   `json:"env"`   // env vars for the agent process
}

// Provider is a named LLM server preset with a list of available models.
type Provider struct {
	ID                    int           `json:"id"`   // stable identifier for LLM providers (agents use Name); URL stays editable
	Name                  string        `json:"name"` // agent provider name (manifest-derived); empty for LLM providers
	DisplayName           string        `json:"display_name"`
	Kind                  string        `json:"kind"` // "llm" (default) or "agent"
	URL                   string        `json:"url"`
	APIKey                *string       `json:"api_key,omitzero"` // nil=preserve, ""=clear, value=set; encrypted in DB, masked in API responses
	Models                []ModelConfig `json:"models"`
	Concurrency           int           `json:"concurrency"`
	MaxRequestsPerSecond  int           `json:"max_requests_per_second"`    // 0 = unlimited; max new LLM request starts per second
	StreamIdleSeconds     int           `json:"stream_idle_seconds"`        // 0 = no ceiling: a provider that goes quiet mid-stream is waited out, not dropped
	AgentConfigDir        string        `json:"agent_config_dir,omitempty"` // optional host path override for the agent config dir; empty means use extension default
	InputPrice            float64       `json:"input_price"`                // USD per 1M input (non-cached) tokens
	OutputPrice           float64       `json:"output_price"`               // USD per 1M output tokens
	CacheReadPrice        float64       `json:"cache_read_price"`           // USD per 1M cache-read tokens
	CacheWritePrice       float64       `json:"cache_write_price"`          // USD per 1M cache-write tokens (overrides input_price when set)
	PowerConsumptionW     float64       `json:"power_consumption_w"`        // Watts
	ElectricityCostPerKwh float64       `json:"electricity_cost_per_kwh"`   // USD per kWh
}

// IsAgent reports whether this provider is a coding agent rather than a standard LLM: its kind
// is not the LLM kind.
func (p *Provider) IsAgent() bool {
	return p.EffectiveKind() != ProviderKindLLM
}

// EffectiveKind returns the provider kind; an empty Kind is the LLM kind.
func (p *Provider) EffectiveKind() string {
	if p.Kind == "" {
		return ProviderKindLLM
	}
	return p.Kind
}

// APIKeyValue returns the API key as a string; nil is the empty string.
func (p *Provider) APIKeyValue() string {
	if p.APIKey == nil {
		return ""
	}
	return *p.APIKey
}

// PortForward specifies a container port to forward. Host port is auto-assigned at runtime.
type PortForward struct {
	ContainerPort int `json:"container_port"`
	// HostIP is the host address to bind. Empty means every interface.
	HostIP string `json:"host_ip,omitempty"`
}

// AssignedPort is a runtime host→container port mapping assigned during sandbox creation.
type AssignedPort struct {
	HostPort      int `json:"host_port"`
	ContainerPort int `json:"container_port"`
	// HostIP is the bound address. Empty means every interface.
	HostIP string `json:"host_ip,omitempty"`
}

// SandboxMemoryStats reports a task's live sandbox memory; LimitMB 0 means no enforced limit.
type SandboxMemoryStats struct {
	Running   bool   `json:"running"`
	CurrentMB int64  `json:"memory_current_mb"`
	LimitMB   int64  `json:"memory_limit_mb"`
	PeakMB    int64  `json:"memory_peak_mb"`
	OOMKills  uint64 `json:"oom_kills"`
}

// NewSandboxMemoryStats is one container's measured usage in the form a client reads. A container
// whose cgroup could not be read is reported as not running.
func NewSandboxMemoryStats(usage sandboxruntime.MemoryUsageMB) *SandboxMemoryStats {
	return &SandboxMemoryStats{
		Running:   usage.Known,
		CurrentMB: usage.Current,
		LimitMB:   usage.Limit,
		PeakMB:    usage.Peak,
		OOMKills:  usage.OOMKills,
	}
}

// LSPSandboxMemory is the editor footer's view of the container holding a language server: the cgroup
// numbers while it lives, and how it ended once it has. The second half cannot come from the cgroup, which
// goes away with the container (docs/sandbox-runtime.md), and LimitMB is then the configured limit — the
// only one still knowable.
type LSPSandboxMemory struct {
	SandboxMemoryStats
	Ended         bool   `json:"ended,omitzero"`
	OOMKilled     bool   `json:"oom_killed,omitzero"`
	ExtensionName string `json:"extension_name,omitzero"` // the name Settings shows
}

// MemoryAlertAck is a dismissed alert and the numbers it showed. Counters only rise,
// so numbers replace a timestamp.
type MemoryAlertAck struct {
	PeakMB   int64 `json:"peak_mb"`
	OOMKills int64 `json:"oom_kills"`
	LimitMB  int64 `json:"limit_mb"`
}

// SandboxMount specifies a custom host path bind mount for sandbox containers.
type SandboxMount struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	Mode          string `json:"mode"` // "rw" or "ro"
}

// SandboxEnv specifies an environment variable to set in sandbox containers.
type SandboxEnv struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// DefaultSandboxMemoryLimitMB is the cap Store.CreateProject gives a row that arrives without one;
// a stored 0 means no cap. frontend/src/lib/utils/memory-stats.ts mirrors this number.
const DefaultSandboxMemoryLimitMB = 1024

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
	SandboxBuildContext string         `json:"sandbox_build_context,omitempty"`
	SandboxMemoryLimit  int            `json:"sandbox_memory_limit"`
	ForwardPorts        []PortForward  `json:"forward_ports,omitempty"`
	SandboxMounts       []SandboxMount `json:"sandbox_mounts,omitempty"`
	SandboxEnvs         []SandboxEnv   `json:"sandbox_envs,omitempty"`
	SandboxCapabilities []string       `json:"sandbox_capabilities,omitempty"`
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

// GitCommit represents a git commit in the log.
type GitCommit struct {
	Hash     string   `json:"hash"`
	Short    string   `json:"short"`
	Subject  string   `json:"subject"`
	Body     string   `json:"body,omitempty"` // full commit message body (excluding subject)
	Author   string   `json:"author"`
	Date     string   `json:"date"`
	Parents  []string `json:"parents,omitempty"`
	Branches []string `json:"branches,omitempty"` // branch names pointing at this commit
}

// GitLogResponse wraps the commit log with branch/origin metadata.
type GitLogResponse struct {
	Commits       []GitCommit `json:"commits"`
	CurrentBranch string      `json:"current_branch"`       // name of the checked-out branch
	OriginTip     string      `json:"origin_tip,omitempty"` // commit hash where origin/<branch> points
	HasMore       bool        `json:"has_more,omitzero"`    // true if more commits available beyond this batch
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
	Kind             string    `json:"kind,omitempty"`        // sub-classifies a row within its role; advisory rows: "diagnostics" | "merge_conflict" | "auto_answer" | "context_cut" (titles the note)
	CreatedAt        time.Time `json:"created_at"`
}

// ProjectStats holds aggregated token usage for a project.
type ProjectStats struct {
	TotalTasks           int          `json:"total_tasks"`
	TotalPromptTokens    int          `json:"total_prompt_tokens"`
	TotalCacheTokens     int          `json:"total_cache_tokens"`
	TotalProcessedTokens int          `json:"total_processed_tokens"`
	TotalGeneratedTokens int          `json:"total_generated_tokens"`
	AvgPromptTps         float64      `json:"avg_prompt_tps"`
	AvgGenerationTps     float64      `json:"avg_generation_tps"`
	TotalPowerKwh        float64      `json:"total_power_kwh"` // kWh
	ByModel              []ModelStats `json:"by_model"`
	TotalCost            float64      `json:"total_cost"` // USD (API + electricity)
}

// ModelStats holds token usage aggregated by provider/model.
type ModelStats struct {
	ModelName        string  `json:"model_name"`
	ProviderName     string  `json:"provider_name,omitempty"`
	PromptTokens     int     `json:"prompt_tokens"`
	CacheTokens      int     `json:"cache_tokens"`
	ProcessedTokens  int     `json:"processed_tokens"`
	GeneratedTokens  int     `json:"generated_tokens"`
	AvgPromptTps     float64 `json:"avg_prompt_tps"`
	AvgGenerationTps float64 `json:"avg_generation_tps"`
	PredictedMs      int64   `json:"predicted_ms"` // Cumulative generation time in milliseconds
	PowerKwh         float64 `json:"power_kwh"`    // kWh
	TaskCount        int     `json:"task_count"`
	Cost             float64 `json:"cost"` // USD (API + electricity)
}
