package types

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
	PWAName                       string         `json:"pwa_name"`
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
	// instead. Nil = on (default); a stored false is what streams the text. CollapseReasoning and the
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
	// MCPServers is the registered MCP registry with every header value masked: Config hands out no
	// plaintext secret. The code that dials a server asks for OpenMCPServers instead.
	MCPServers []MCPServer `json:"mcp_servers,omitempty"`
}
