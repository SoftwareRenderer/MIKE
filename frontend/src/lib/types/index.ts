// One type per JSON shape the Go server answers. A field name is the wire's spelling.

import { t, type MessageKey } from '$lib/i18n';

/** TOOL_DISPLAY_KEYS maps a raw tool name to the catalog key naming it, for a row stored without a
 *  display name. Catalog keys are held, never translated strings: a `t()` result written here would
 *  freeze the locale the module loaded in, and a language switch must re-render a tool badge. */
const TOOL_DISPLAY_KEYS: Record<string, MessageKey> = {
    read_file: 'tool.read',
    write_file: 'tool.write',
    edit_file: 'tool.edit',
    bash: 'tool.execute',
    ask_question: 'tool.question',
    request_review: 'tool.done',
};

export function getToolDisplayName(displayName: string | undefined, toolName: string): string {
    if (displayName) return displayName;
    const key = TOOL_DISPLAY_KEYS[toolName];
    return key ? t(key) : toolName;
}

export interface PortForward {
    container_port: number;
    /** Host address to publish on; empty means every interface. */
    host_ip?: string;
}

export interface SandboxMount {
    host_path: string;
    container_path: string;
    mode: 'rw' | 'ro';
}

export interface SandboxEnv {
    key: string;
    value: string;
}

export interface AssignedPort {
    host_port: number;
    container_port: number;
    /** Bound address; empty means every interface. */
    host_ip?: string;
}

/** SandboxMemoryStats is the `sandbox_stats` task event: one container's live memory. Every figure is
 *  whole megabytes, 0 means unknown, and a limit_mb of 0 means no enforced limit. */
export interface SandboxMemoryStats {
    running: boolean;
    memory_current_mb: number;
    memory_limit_mb: number;
    memory_peak_mb: number;
    oom_kills: number;
}

/** One network flow, named from the guest's side; rx is what the guest received.
 *  Addresses are host:port, or the bare host for ICMP, which has no ports. */
export interface SandboxNetworkFlow {
    /** IP protocol: 1 ICMP, 6 TCP, 17 UDP; absent on frames from older servers. */
    proto?: number;
    state: string;
    local: string;
    remote: string;
    /** The name the container's own resolver answered this address with — display only, absent
     *  when no DNS exchange was seen; the address stays shown beside it. */
    host?: string;
    /** Container run that produced this row; absent on frames from older servers. */
    run_id?: number;
    rx_bytes: number;
    tx_bytes: number;
}

/** One refused destination and protocol; count folds repeats. */
export interface SandboxNetworkBlocked {
    /** IP protocol: 6 TCP, 17 UDP; absent on frames from older servers. */
    proto?: number;
    dest: string;
    host?: string;
    ts: number;
    count: number;
    /** Container run that produced this refusal; absent on frames from older servers. */
    run_id?: number;
}

/** SandboxNetworkStats is the `sandbox_network_stats` task event: live flows plus the closed-flow
 *  history of all runs. rx_total and tx_total cover every run; row run_id values keep equal peers
 *  from separate runs distinct. */
export interface SandboxNetworkStats {
    running: boolean;
    run_id?: number;
    flows?: SandboxNetworkFlow[];
    closed?: SandboxNetworkFlow[];
    blocked?: SandboxNetworkBlocked[];
    /** Operator-configured resolver IPs without ports. */
    dns_servers?: string[];
    rx_total: number;
    tx_total: number;
}

/** LSPSandboxMemory is what /lsp/memory answers about the container holding a language server. Once the
 *  container has ended its cgroup is gone, so `ended`, `oom_killed` and `extension_name` come from the
 *  container record, and `memory_limit_mb` then carries the limit the extension is configured with. */
export interface LSPSandboxMemory extends SandboxMemoryStats {
    ended?: boolean;
    oom_killed?: boolean;
    /** The name Settings shows for the extension whose container this was. */
    extension_name?: string;
}

/** CloneFailureInfo is what a stopped clone leaves to read: the sentence, and git's own lines. */
export interface CloneFailureInfo {
    message: string;
    detail: string;
}

export interface Project {
    id: string;
    name: string;
    path: string;
    // Clone placeholder fields are client-only; the server does not send or store them.
    cloning?: boolean;
    cloneProgress?: number;
    cloneReceivedBytes?: number;
    cloneBytesPerSecond?: number;
    cloneLog?: string[];
    cloneFailure?: CloneFailureInfo;
    /** The folder at `path` is one this server cloned. With `initialized` it is the grant that lets a
     *  project deletion remove the folder too. */
    cloned?: boolean;
    /** The folder at `path` is one this server created with `git init`, into a folder that was absent or
     *  empty. See `cloned`. */
    initialized?: boolean;
    origin_branch?: string;
    sandbox_enabled?: boolean;
    sandbox_network_isolation?: boolean;
    sandbox_image?: string;
    sandbox_dockerfile_path?: string;
    /**
     * The committed subtree sent as a Dockerfile build context, relative to the repository root.
     * Empty means the directory holding the Dockerfile.
     */
    sandbox_build_context?: string;
    sandbox_memory_limit?: number;
    forward_ports?: PortForward[];
    /** The destinations the container may reach while the enforce switch is on; entries are stored canonicalized. */
    sandbox_network_allowlist?: string[];
    /** The operator's switch: the list judges the container only when true (docs/sandbox-runtime.md). */
    sandbox_network_enforce?: boolean;
    sandbox_mounts?: SandboxMount[];
    sandbox_envs?: SandboxEnv[];
    sandbox_capabilities?: string[];
    /** A finished task's branch is published to the remote for a review to take, instead of merged into the
     *  base branch. docs/commit-and-done.md → The push lane. */
    push_instead_of_merge?: boolean;
    /** A published branch also becomes a draft pull request. Read only beside a published branch, a GitHub
     *  remote and a stored token. */
    github_draft_pr?: boolean;
    /** Whether a GitHub token is stored. The token itself never reaches the browser. */
    github_token_set?: boolean;
    /** The project's answer to the "Assisted-by" commit trailer; default on. */
    commit_assisted_by?: boolean;
    /** The project's own Assisted-by line, written verbatim. Blank takes the default prefill back. */
    commit_assisted_by_line?: string;
    /** Half of the project's own commit identity. An empty value leaves that half to the server's
     *  identity, and a server that names none leaves it to the repository's own git config. */
    git_author_name?: string;
    git_author_email?: string;
    /** The registered MCP servers this project may offer tools from. A whole list on write: an absent
     *  key leaves it alone, an empty one enables nothing. */
    mcp_server_ids?: string[];
    active_terminal_ports?: AssignedPort[];
    created_at: string;
    updated_at: string;
}

/** ProjectUpdates is what `PUT /api/projects/{id}` takes: a partial update, so an absent field is left
 *  alone. It mirrors `UpdateProjectRequest` in `backend/types/request.go`. */
export interface ProjectUpdates {
    name?: string;
    sandbox_enabled?: boolean;
    sandbox_network_isolation?: boolean;
    sandbox_image?: string;
    sandbox_dockerfile_path?: string;
    sandbox_build_context?: string;
    sandbox_memory_limit?: number;
    sandbox_forward_ports?: PortForward[];
    sandbox_network_allowlist?: string[];
    sandbox_network_enforce?: boolean;
    sandbox_mounts?: SandboxMount[];
    sandbox_envs?: SandboxEnv[];
    sandbox_capabilities?: string[];
    push_instead_of_merge?: boolean;
    github_draft_pr?: boolean;
    /** The write-only half of the GitHub credential: an absent key leaves the stored one alone, an empty
     *  string clears it, and a value replaces it. A read answers `github_token_set` and never this. */
    github_token?: string;
    commit_assisted_by?: boolean;
    /** An absent key leaves the stored line alone, an empty string takes the default prefill back. */
    commit_assisted_by_line?: string;
    /** Each half is written on its own: an absent key leaves the stored one alone, an empty string clears it. */
    git_author_name?: string;
    git_author_email?: string;
    mcp_server_ids?: string[];
}

/** MemoryAlertAckPayload is a dismissed memory alert and the numbers it showed, as the task row carries them. */
export interface MemoryAlertAckPayload {
    peak_mb: number;
    oom_kills: number;
    limit_mb: number;
}

/** GitRemoteInfo is what a project's `origin` points at, with any credential the person wrote into the
 *  address left out. `github` is false when the repository has no origin at all. */
export interface GitRemoteInfo {
    host: string;
    owner: string;
    repo: string;
    github: boolean;
}

export interface Task {
    id: string;
    project_id: string;
    title: string;
    prompt: string;
    status: string;
    session_id?: string;
    branch?: string;
    base_commit?: string; // commit hash of base_ref at task start
    branch_tip?: string; // commit hash at time of commit-and-done
    output?: string;
    execution_state: string;
    has_merge_conflict: boolean;
    llama_server_url?: string;
    model_name?: string;
    reasoning_effort?: string;
    max_consecutive_failed_turns: number;
    auto_commit: boolean;
    auto_merge: boolean;
    subtasks_auto_merge: boolean;
    operating_mode: string; // "act", "plan", or "explore"
    parent_task_id?: string;
    title_generating: boolean;
    summarizing: boolean;
    current_thread_id?: string;
    worktree_exists?: boolean;
    created_at: string;
    updated_at: string;
    /** When the task last changed column — the board's sort key (newest move first). */
    moved_at: string;
    assigned_ports?: AssignedPort[];
    base_ref?: string;
    session_cost?: number;
    /** Peak container memory (MB) of the last sandbox run; absent when no run recorded one. */
    sandbox_memory_peak_mb?: number;
    /** Processes the OOM killer took from that same container; absent when none were recorded. */
    sandbox_oom_kills?: number;
    /** The last relayed run's byte totals: what the guest received. The flow ledger is live-only;
     *  these outlive a server restart. Absent when no relayed run moved a byte. */
    sandbox_net_rx_total?: number;
    /** The same run's bytes the guest sent. Same single writer as the rx total. */
    sandbox_net_tx_total?: number;
    /** The alert dismissed and its numbers; null when nobody dismissed one. */
    memory_alert_ack?: MemoryAlertAckPayload | null;
}

export interface Thread {
    id: string;
    task_id: string;
    parent_thread_id?: string;
    name: string;
    is_active: boolean;
    git_branch?: string;
    checkpoint_message_id?: string;
    checkpoint_message_time?: string;
    checkpoint_commit_hash?: string;
    created_at: string;
}

/**
 * ToolCallInfo is one tool call as the client holds it.
 *
 * The fields are the `tool_call` and `tool_result` frames' payload (`backend/types/ws.go`) under the names
 * the client uses. `contentIndex` and `reasoningIndex` are not on the wire: the stream handler stamps them
 * with the offsets the call arrived at, which is what lets `chat-layout` interleave the card inside the
 * reasoning text.
 */
export interface ToolCallInfo {
    toolId: string;
    toolName: string;
    displayName?: string;
    args: Record<string, unknown>;
    raw_args?: string;
    sandbox?: boolean;
    path?: string;
    result?: string;
    resultTruncated?: boolean;
    originalLines?: number;
    originalBytes?: number;
    messageId?: string;
    success?: boolean;
    interrupted?: boolean; // stopped by a user message, not a failure
    duration?: number;
    isPending?: boolean;
    bytesWritten?: number; // confirmed on-disk bytes for a completed write_file
    linesAdded?: number;
    linesRemoved?: number;
    startedAt?: number;
    contentIndex?: number;
    reasoningIndex?: number;
}

export interface ChatEntry {
    id: string;
    role: string;
    content: string;
    severity?: string;
    /** Sub-classification within a role — advisory rows: 'diagnostics' | 'merge_conflict' | 'auto_answer' | 'context_cut'. */
    kind?: string;
    mergeLabel?: string;
    isError?: boolean;
    reasoningContent?: string;
    hasReasoning?: boolean;
    /**
     * What a collapsed turn has instead of `reasoningContent`: how much the call has reasoned. The chat
     * prices that count into a rate; it is dropped with `isStreaming`.
     */
    reasoningPending?: { chars: number };
    /** ReasoningRowId is the stored row whose full read holds this row's withheld reasoning. The frame that
     * closes a collapsed call names it; a row read from the server is its own. */
    reasoningRowId?: string;
    isStreaming?: boolean;
    threadId?: string;
    buildLog?: {
        title: string;
        lines: string[];
        done?: boolean;
    };
    attachments?: Array<{ mimeType: string; data: string }>;
    toolCalls?: ToolCallInfo[];
    toolCall?: {
        toolName: string;
        displayName?: string;
        args: Record<string, unknown>;
        raw_args?: string;
        result?: string;
        success?: boolean;
        duration?: number;
        isPending?: boolean;
        startedAt?: number;
    };
    error?: {
        code: string;
        message: string;
    };
    /** What a turn's model reported. The row prints only model_name; the token counts stay because the
     *  context donut is recounted from the last assistant row after a history read or a model switch. */
    stats?: {
        model_name: string;
        prompt_tokens: number;
        predicted_tokens: number;
    };
    /** The instant the server stored this entry's row. It is the server's clock or nothing: a row the
     *  browser wrote before the server answered stays without one until a frame or a read names it, since
     *  a row dated here would sit among rows dated by the server. */
    createdAt?: string;
    /** When this browser opened an entry that has no row — a build box, a queue notice. It orders such a
     *  row among the stored ones and is never printed. */
    openedAt?: number;
    queued?: boolean;
    /** The queue action this outgoing entry came from, so re-deriving the queue does not draw it twice. */
    actionId?: string;
    /** This browser wrote the entry, so dismissing it needs no request: the server has no such row. */
    local?: boolean;
}

export interface Board {
    tasks: Task[];
}

export interface Config {
    workspace_dir: string;
    database_path: string;
    version: string;
    providers: Provider[];
    worker_provider: string;
    worker_model: string;
    utility_provider: string;
    utility_model: string;
    pwa_name?: string; // server-wide PWA manifest name; empty keeps the MIKE default
    default_auto_commit?: boolean;
    default_auto_merge?: boolean;
    default_subtasks_auto_merge?: boolean;
    default_operating_mode?: string; // "act", "plan", or "explore"
    default_max_failed_turns?: number;
    default_auto_summarize_threshold?: number; // percent of context window, 1-100
    hide_model_badge?: boolean; // hide the model badge on task cards
    // A turn's reasoning stays off the wire while it streams; the chat shows its rate instead. Default on,
    // which is what GetCollapseReasoning answers for an absent row too.
    collapse_reasoning?: boolean;
    // A turn's tool calls and reasoning fold into one line in the chat. The bytes still arrive, unlike with
    // collapse_reasoning. Default on; a stored false unfolds.
    focus_on_messages?: boolean;
    // Whether the server may ask the release manifest for a newer version. Absent means never asked — off,
    // and still owed the first-run question. MIKE_DISABLE_UPDATES outranks it.
    update_check_enabled?: boolean;
    run_siblings_parallel?: boolean; // start all of a parent's subtasks at once (default off)
    sort_oldest_first?: boolean; // put the least recently moved card on top of a column (default off)
    auto_maximize_chat_mobile?: boolean; // maximize the chat while its input has focus (default on)
    reclaim_idle_sandbox?: boolean; // release a waiting task's container to the memory budget (default off)
    // Recovery from a run that reached its consecutive-failed-turn limit: the failed call and the turns
    // after it are cut, then "Proceed" is sent. Default off.
    loop_breaker?: boolean;
    // A running task reaches its provider without reserving one of that provider's concurrency slots for
    // its whole run. Default off, which keeps a slot pinned to the task.
    unpin_llm_slots?: boolean;
    tls_ca_available?: boolean; // server runs its own cert signed by its local CA → GET /api/tls/ca offers it
    // The ceiling everything MIKE started shares, in megabytes. memory_total_mb is the installed RAM it
    // was computed from and memory_budget_pct the configured percentage. Absent or 0 when the gate is off.
    memory_budget_mb?: number;
    memory_total_mb?: number;
    memory_budget_pct?: number;
    // The server's per-file ceiling in megabytes; absent means the browser's own default.
    file_size_limit_mb?: number;
    // The runsc release installed on the server's host. undefined means the server never probed (a cached
    // config from an older build) and the row is hidden; "" means no runsc prints a version, and the row
    // says "Not installed".
    gvisor_version?: string;
    keyboard_shortcuts?: KeyboardShortcuts;
    /** The extensions whose contributed tools reach the network from the server process. Read-only: a
     *  PUT naming this key writes nothing. */
    server_network_extensions?: NetworkedExtension[];
    /** The registered MCP servers, every header value masked. A project's own selection is on its row. */
    mcp_servers?: MCPServer[];
    /** MIKE_RESTRICT_MCP: the registry is listed and offered but frozen, so this tab is read-only and
     *  the only MCP write left is a project's own enable list. */
    mcp_restricted?: boolean;
    /** MIKE_RESTRICT_STAT_RESET: Token Usage hides the reset because the server refuses it. */
    stats_reset_restricted?: boolean;
    /** The operator's provider file is in force: this list is what its file says, so Settings shows it and
     *  writes nothing. The default model pairs stay the person's to choose. */
    providers_restricted?: boolean;
}

/** KeyboardShortcuts is the server-side binding map. One binding is modifiers in fixed order
 *  (control, meta, shift, alt) joined with "+", then the key. Absent means the default, "" means
 *  disabled, and any other text is the person's own binding. */
export interface KeyboardShortcuts {
    create_task?: string;
    create_task_submit?: string;
    /** Opens the terminal panel on pages with a terminal button. */
    open_terminal?: string;
    /** Starts the task in the task view while the Start Task button is shown. */
    start_task?: string;
    /** Maximizes or minimizes the focused area (chat, diff, editor, terminal). */
    toggle_fullscreen?: string;
    /**
     * Modifier+Click that toggles task-card multi-select (e.g. "meta+click").
     * Unbound modifier clicks reach the browser, so they open the card's link.
     */
    multi_select_click?: string;
    /** The keycap hints on shortcut buttons stay hidden (tooltips stay). */
    hide_hints?: boolean;
}

/** ProviderSampling is a model row's sampler overrides. A blank field is absent here and on the wire, so
 *  the provider keeps its own value; a 0 is a value somebody typed, and is sent. */
export interface ProviderSampling {
    temperature?: number;
    top_p?: number;
    top_k?: number;
    min_p?: number;
    frequency_penalty?: number;
    presence_penalty?: number;
    repetition_penalty?: number;
    seed?: number;
}

export interface ProviderModel {
    name: string;
    reasoning_effort?: string; // known level or a custom value passed through verbatim to the server
    context_window?: number; // nil if not reported by LLM
    input_price?: number;
    output_price?: number;
    cache_read_price?: number;
    cache_write_price?: number;
    power_consumption_w?: number;
    sampling?: ProviderSampling;
}

/** reasoningEffortOptions lists the effort levels offered as suggestions; any other value reaches the
 *  server as given.
 *
 *  A function, not a const array: its labels come from the locale, so a module-scope `t()` answer would
 *  outlive every language switch. */
export function reasoningEffortOptions(): Array<{ value: string; label: string }> {
    return [
        { value: 'default', label: t('effort.default') },
        { value: 'none', label: t('effort.none') },
        { value: 'low', label: t('effort.low') },
        { value: 'medium', label: t('effort.medium') },
        { value: 'high', label: t('effort.high') },
    ];
}

export interface Provider {
    id?: number;               // stable identifier for LLM providers; URL stays editable
    name?: string;             // agent provider name (from manifest); empty for LLM providers
    display_name?: string;    // only populated for agent providers (from manifest); LLM display names are derived from URL
    kind?: 'llm' | 'agent';    // "llm" (default) or "agent"
    interface?: ProviderInterface; // the wire requests are written in; absent is the OpenAI-compatible one
    url: string;
    api_key?: string;          // masked ("••••••••••") when read from config, full value when sent
    models: ProviderModel[];
    concurrency: number;
    max_requests_per_second: number; // 0 = unlimited; max new LLM request starts per second
    stream_idle_seconds: number; // 0 = no ceiling; seconds a response may stay silent before it is ended
    agent_config_dir?: string; // optional host path override for agent config dir; empty means use extension default
    input_price?: number;      // USD per 1M input (non-cached) tokens
    output_price?: number;     // USD per 1M output tokens
    cache_read_price?: number; // USD per 1M cache-read tokens
    cache_write_price?: number; // USD per 1M cache-write tokens (overrides input_price when set)
    power_consumption_w?: number;        // Watts
    electricity_cost_per_kwh?: number;   // USD per kWh
}

/** ProviderInterface is the wire a provider's requests are written in. An absent field is the
 *  OpenAI-compatible one. */
export type ProviderInterface = 'openai' | 'anthropic';

/** providerInterfaceOptions lists the wires a provider may be dialled on. A function, not a const array:
 *  its labels come from the locale. */
export function providerInterfaceOptions(): Array<{ value: ProviderInterface; label: string }> {
    return [
        { value: 'openai', label: t('settings.provider.interfaceOpenAI') },
        { value: 'anthropic', label: t('settings.provider.interfaceAnthropic') },
    ];
}

/** AGENT_URL_PREFIX is the URL prefix an agent provider is reached through, e.g. 'agent://pi'. */
export const AGENT_URL_PREFIX = 'agent://';

/** isAgentProvider reports whether the provider is an agent rather than an LLM. Any provider-shaped
 *  object answers the question. */
export function isAgentProvider(p: { kind?: string; url: string }): boolean {
    return p.kind === 'agent' || p.url.startsWith(AGENT_URL_PREFIX);
}

/**
 * ChatTurn is one prompt of a conversation, as the turn read answers it: enough to name the prompt and to find its row
 * again. `text` is the head of the prompt, bounded by the server; its first line is what a header shows.
 */
export interface ChatTurn {
    id: string;
    created_at: string;
    text: string;
    /** This prompt's position, in the encoding the message window takes as `from`. */
    cursor: string;
}

export interface TaskMessage {
    id: string;
    task_id: string;
    thread_id?: string;
    role: string;
    content: string;
    reasoning_content?: string;
    has_reasoning?: boolean; // true if message has reasoning (even if content is suppressed)
    tool_calls?: string;
    tool_result?: string;
    attachments?: string | Array<{ mimeType: string; data: string }>;
    model_name?: string;
    prompt_tokens?: number;
    predicted_tokens?: number;
    prompt_ms?: number;
    predicted_ms?: number;
    duration?: number;
    git_commit_hash?: string;
    /** Sub-classification within a role — advisory rows: 'diagnostics' | 'merge_conflict' | 'auto_answer' | 'context_cut'. */
    kind?: string;
    created_at: string;
}

export interface GitCommit {
    hash: string;
    short: string;
    subject: string;
    body?: string; // full commit message body (excluding subject)
    author: string;
    date: string;
    parents?: string[];
    branches?: string[]; // branch names pointing at this commit
}

export interface GitLogResponse {
    commits: GitCommit[];
    current_branch: string;
    origin_tip?: string; // commit hash where origin/<branch> points
    has_more?: boolean; // true if more commits available beyond this batch
}

/** TaskCommit is a commit from a task's worktree history. */
export interface TaskCommit {
    hash: string;
    short: string;
    subject: string;
    date: string;
}

/** TaskSyncDigest is the digest `GET …/tasks/{id}/sync` answers: whether each part of the task view has
 *  moved, so a screen that stopped being read asks instead of guessing.
 *  `docs/reconnection.md → View Reconciliation (The Tab that Comes Back)`. */
export interface TaskSyncDigest {
    status: string;
    execution_state: string;
    summarizing: boolean;
    has_merge_conflict: boolean;
    branch: string;
    branch_tip?: string;
    updated_at: string;
    /** The conversation this task is on; a switch replaces a screen's whole window. */
    thread?: string;
    conversation: { epoch: string; revision: number; messages: number };
    /** `known: false` means the server never computed a diff. */
    diff: { known: boolean; hash?: string; staged: number };
}

export interface ProjectCounts {
    backlog: number;
    in_progress: number;
    review: number;
}

/** StorageUsage is the server's own filesystem, as the `storage_usage` frame pushes it. Bytes, not a rounded unit. */
export interface StorageUsage {
    total_bytes: number;
    avail_bytes: number;
}

/** TaskSpaceFigure is what one project's task worktrees hold, from the `storage_usage` frame naming that
 *  project. The server sends one only after its walk priced every checkout, so a browser holds no figure
 *  for a project it was never sent, and the figure lags the filesystem reading. */
export interface TaskSpaceFigure {
    tasks_bytes: number;
    tasks_count: number;
}

export interface ModelStats {
    model_name: string;
    provider_name: string;
    prompt_tokens: number;
    cache_tokens: number;
    processed_tokens: number;
    generated_tokens: number;
    avg_prompt_tps: number;
    avg_generation_tps: number;
    power_kwh?: number; // kWh
    task_count: number;
    cost: number; // USD (API + electricity)
}

export interface ProjectStats {
    total_tasks: number;
    total_prompt_tokens: number;
    total_cache_tokens: number;
    total_processed_tokens: number;
    total_generated_tokens: number;
    avg_prompt_tps: number;
    avg_generation_tps: number;
    total_power_kwh?: number; // kWh
    by_model: ModelStats[];
    total_cost: number; // USD (API + electricity)
}

// LockWait is a wait a click is watching, named by its domain. `phase` arrives only from the provider
// wait, which reads differently before the first token and after it.
export interface LockWait {
    domain: 'worktree' | 'stash' | string;
    seconds: number;
    phase?: string;
}

// StreamEventType names the events a task's conversation stream carries.
export type StreamEventType =
    | 'token'
    | 'reasoning'
    | 'reasoning_progress'
    | 'tool_call'
    | 'tool_result'
    | 'tool_progress'
    | 'tool_output'
    | 'status'
    | 'queue'
    | 'lock_wait'
    | 'complete'
    | 'error'
    | 'user_message'
    | 'stats'
    | 'thread_switch'
    | 'summarization'
    | 'git_checkpoint_pending'
    | 'git_checkpoint_complete'
    | 'merge_resolution'
    | 'diff_changed'
    | 'build_progress'
    | 'sandbox_stats'
    | 'sandbox_network_stats'
    | 'prompt_progress'
    | 'hint'
    | 'advisory';

export interface StreamEvent {
    type: StreamEventType;
    data: unknown;
}

// ─── Diff / Commit / Task Event types ───

export type DiffStatsEntry = {
    hash: string;
    files: number;
    additions: number;
    deletions: number;
    untracked_n?: number;
    file_hashes?: Record<string, string>;
    removed_files?: string[];
    staged_paths?: string[];
    has_committed_changes?: boolean;
    already_merged?: boolean;
};

export type CommitQueueEntry = { taskID: string; status: 'queued' | 'processing' };
/** What a `commit_status` frame carries: a status a slot holds, or `released`, which empties it. */
export type CommitQueueStatus = CommitQueueEntry['status'] | 'released';

export type TaskEventData = { task_id: string; type: string; data: any };

// ─── Extension types ───

export type ExtensionType = 'lsp' | 'ui' | 'css' | 'agent' | 'llm' | 'i18n' | 'tool';

/** NetworkedExtension is an enabled extension whose contributed tools reach the network from the server
 *  process. The configuration carries it; it is never stored. */
export interface NetworkedExtension {
    name: string;
    display_name: string;
    tools: string[];
}

// ─── MCP types (backend/types/mcp.go) ───

/** MCPServer is one registered Streamable-HTTP MCP server. `value` is the masked placeholder when it comes
 *  from the server, and a real token only while the form holds one the person typed. */
export interface MCPServer {
    /** Survives a rename: a project's enable list holds these. Absent on a server never saved. */
    id?: string;
    name: string;
    url: string;
    enabled: boolean;
    headers?: MCPHeader[];
    /** 0 or absent takes the server's default deadline. */
    timeout_seconds?: number;
}

export interface MCPHeader {
    name: string;
    /** Absent or the masked placeholder keeps what is stored; "" clears it. */
    value?: string;
}

export interface ExtensionManifest {
    display_name: string;
    description: string;
    author: string;
    homepage?: string;
    license_url?: string;
    version: string;
    priority?: number; // loading order: lower values load first (default 0)
    config_schema?: ConfigSchema;
    capabilities?: ExtensionCapabilities;
}

export interface ExtensionCapabilities {
    lsp?: LSPConfig;
    ui?: UIExtensionConfig;
    css?: CSSExtensionConfig;
    agent?: AgentExtensionConfig;
    network?: NetworkExtensionConfig;
    llm?: LLMExtensionConfig;
    i18n?: I18NExtensionConfig;
    /** Tools this extension contributes to the agent, declared as data. */
    tools?: ContributedTool[];
}

/** ContributedTool is one tool an extension's manifest declares: the name the model calls and the label on its card. */
export interface ContributedTool {
    name: string;
    display_name?: string;
    description: string;
}

export interface LLMExtensionConfig {
    mappings_file?: string; // provider mappings file in the extension dir (default "mappings.json")
}

/** I18NExtensionConfig is a data-only translation pack: a message catalog and an optional prompt-template overlay, both inside
 *  the extension's own directory (no sandbox, mounts, network or permissions). `locale` is a bare BCP-47
 *  language subtag — "de", not "de-DE". The active language is derived from which pack is enabled, so no
 *  separate language setting has to agree with it, and the core holds no language names: the tag is
 *  carried through verbatim. */
export interface I18NExtensionConfig {
    locale: string;
    // Catalog file, relative to the directory the record is served from
    // (`served_url`). Resolved with resolveAssetURL, which rejects an external URL
    // — and the backend refuses to store one, so the two ends of that fence agree.
    messages_url: string;
    // Locale-substituted prompt templates in the same directory. Every *.tmpl there is parse-checked
    // at install.
    prompts_dir?: string;
}

export interface NetworkExtensionConfig {
    allowed_domains: string[];
    headers?: Record<string, string>;
}

export interface AgentExtensionConfig {
    wasm_module: string;
    capabilities?: string[];
    description?: string;    // short description shown in provider card
    setup_info?: string;     // setup instructions shown in provider card
    config_schema?: ConfigSchema;
    /** Only a folder a person approves reaches a container; this is what the manifest asks for. */
    sandbox?: { mount?: SandboxMount[]; env?: SandboxEnv[] };
}

export interface LSPConfig {
    command: string;
    args: string[];
    file_types?: LSPFileType[];
    syntax?: Record<string, SyntaxSpec>;
    language: string;
    initParamsOverride?: Record<string, any>;
    editor_enabled?: boolean;  // LSP features in the editor (diagnostics, completions, hover) — NOT syntax highlighting, which reads the manifest either way
    tool_calls_enabled?: boolean;  // LSP tools for agent (references, definition, etc.)
    chat_diagnostics_enabled?: boolean;  // After an edit, hand the file to its language server and report what it answers back to the agent. Absent means off — unlike the two above.
}

/** LSPFileType is one file type an LSP extension owns, mirroring extensions.LSPFileType. */
export interface LSPFileType {
    /** Bare lowercase suffix, no leading dot: "tsx". */
    extension: string;
    /** The LSP well-known identifier this file is opened as: "typescriptreact". */
    language_id: string;
    /** Human name for the editor's status bar: "TypeScript JSX". */
    label?: string;
    /** Key into LSPConfig.syntax. Absent means: fall back to a core grammar, else plain text. */
    syntax?: string;
}

/** DelimiterPair is an open/close delimiter: a block comment, a bracket pair, or a region marker. */
export interface DelimiterPair {
    open: string;
    close: string;
}

/** StringDelimiter is one string form. `quote` is one character or that character repeated — Python's triple double quote is
 *  a string form, while a two-character sequence like `<!--` is a delimiter and belongs in `block_comment`
 *  or `pairs`. */
export interface StringDelimiter {
    quote: string;
    escapes?: boolean;
    multiline?: boolean;
}

/** SyntaxSpec is a grammar declared as data. The core owns the machinery — a stream tokenizer, a bracket
 *  fold provider, an indent service — and everything language-shaped comes from here. */
export interface SyntaxSpec {
    line_comment?: string;
    /** Additional line-comment markers (PHP has `//` and `#`); `line_comment` is what Ctrl-/ uses. */
    line_comments?: string[];
    block_comment?: DelimiterPair;
    strings?: StringDelimiter[];
    /** Bracket pairs: they drive highlighting, bracket matching, folding and indentation. */
    pairs?: DelimiterPair[];
    keywords?: string[];
    types?: string[];
    constants?: string[];
    builtins?: string[];
    numbers?: boolean;
    /** Optional region markers ("#region" / "#endregion"), matched inside comment tokens. */
    region?: DelimiterPair;
    /**
     * A name whose first letter is upper-case is coloured as a type name (Go's exported `ChatMessage`, a
     * JS class). Default true; declare false where the convention does not hold.
     */
    capitalized_types?: boolean;
    /**
     * A name applied to arguments (`name(`) is coloured as a function name. Default true; the declared
     * word lists still win, so a keyword before a bracket stays a keyword.
     */
    call_as_function?: boolean;
}

export interface UIExtensionConfig {
    injection_points: string[];
    /** Fully-qualified capability names the extension requests (e.g. "createTask.description.insertText"). */
    permissions?: string[];
    /** Lowercase file suffixes, no leading dot (e.g. "stl"), that this extension renders. An enabled
     * row's list is what `GET /api/fs/read?kind=bytes` accepts a file for. */
    file_suffixes?: string[];
}

export interface CSSExtensionConfig {
    css_url: string; // global stylesheet path (resolved against the extension's own served directory; external URLs are rejected)
}

export interface ConfigSchema {
    properties?: SchemaProperty[]; // array to preserve insertion order
}

export interface SchemaProperty {
    key: string;
    type: string; // "string", "number", "boolean", "url", "mount", "env"
    title?: string;
    description?: string;
    default?: any;
    minimum?: number;
    maximum?: number;
    enum?: any[];
    sensitive?: boolean;
}

export interface ContainerConfig {
    image?: string;
    dockerfile?: string;
    entrypoint?: string[];
    working_dir?: string;
}

export interface ExtensionSandboxConfig {
    network_isolation: boolean;
    memory_limit: number;
    forward_ports?: PortForward[];
    mounts?: SandboxMount[];
    envs?: SandboxEnv[];
    capabilities?: string[];
    /** How the extension checks that it can resolve a workspace at all, and which
     *  diagnostic codes mean "could not load" when it cannot. */
    environment?: { check: { command: string; args?: string[]; timeout_seconds?: number }; suppress_codes?: string[]; note?: string };
    /** Workspace files whose change makes the language server re-read the project. */
    reload_files?: string[];
    /** Where this server reads resolved dependencies from inside its own container, and the variable it
     *  reads that location from. A manifest names where it looks; the host directory that fills it is a
     *  person's choice under Settings → Extensions. */
    dependency_cache?: { container_path: string; env: string };
    /**
     * The host directory the person granted to fill that cache, or empty when none is granted. The server
     * reports it and only its own endpoint sets it — a manifest cannot supply it, which is why the two
     * fields are separate.
     */
    dependency_host_path?: string;
}

export interface Extension {
    id: string;
    name: string;
    author?: string;
    version: string;
    type: ExtensionType;
    manifest: ExtensionManifest;
    config: Record<string, any>;
    container_config: ContainerConfig;
    sandbox_config: ExtensionSandboxConfig;
    install_source: string;
    image_ref?: string;
    enabled: boolean;
    /** Absolute filesystem path of the extension (only for local installs). */
    local_path?: string;
    /**
     * Where the server serves this extension's files from, as `servedURLFromDir` derives it from the
     * installed record. Every asset URL is built from it. The manifest's author string is not what the
     * install laid down on disk, and a row loading a staging copy sits nowhere near `<author>/<name>`.
     */
    served_url?: string;
    running: boolean;
    ports?: AssignedPort[];
    /**
     * Development rows only: the project whose repository this extension is, which task's bytes are
     * the running ones (empty for the repository itself), and whether anything has been loaded at
     * all. An unloaded row is inert — it carries no manifest to register and has nothing to serve.
     */
    project_id?: string;
    task_id?: string;
    loaded?: boolean;
    installed_at: string;
    built_at: string;
    repo?: string;
    commit?: string;
}

export interface RegistryEntry {
    name: string;
    version: string;
    type: ExtensionType;
    display_name: string;
    description: string;
    author: string;
    featured?: boolean;
    homepage?: string;
    license_url?: string;
    image?: string;
    dockerfile_url?: string;
    repo?: string;
    commit?: string;
    subdir?: string;
    capabilities?: Record<string, any>;
    /** Absolute on-disk directory for filesystem (unpublished) local extensions. */
    local_path?: string;
}

/**
 * ExtensionConsentRequest is a development load refused because the version reaches for something the
 * person has not approved for it (docs/extension-authoring.md → Loading). `entry` and `agent_mounts` are
 * the properties the install dialog renders, read off the manifest this load would have applied rather
 * than off the browser's copy of the row, and `fingerprint` is what the retry echoes back.
 */
export interface ExtensionConsentRequest {
    consent_required: true;
    entry: Pick<RegistryEntry, 'name' | 'display_name' | 'version' | 'description' | 'author' | 'type'> & {
        capabilities?: Record<string, any> | null;
    };
    agent_mounts?: { host_path: string; container_path: string; mode: string }[];
    fingerprint: string;
    reasons: string[];
}

/** ReloadExtensionResult is the answer to one press of Try Extension: the version ran, or it is held until the person answers. */
export type ReloadExtensionResult =
    | { status: 'loaded'; extension: Extension }
    | { status: 'consent'; consent: ExtensionConsentRequest };

/** ExtensionChangelogEntry is one entry of an extension's published CHANGELOG.jsonl. */
export interface ExtensionChangelogEntry {
    hash: string;
    version: string;
    description: string;
}

export interface ExtensionUpdate {
    id: string;
    name: string;
    current_version: string;
    available_version: string;
    current_commit?: string;
    available_commit?: string;
    /** UI permissions this update would newly grant (present in the registry version but not installed). */
    new_permissions?: string[];
    /** The update names a host in `allowed_domains` the installed manifest does not; removing one never sets it. */
    domains_added?: boolean;
    /** Changes newer than the installed commit, oldest → newest. */
    changelog?: ExtensionChangelogEntry[];
}

/**
 * SessionInfo is one active login session (GET /api/sessions). No token, token-hash or CSRF field exists
 * in this shape, so a listing cannot carry a credential.
 */
export interface SessionInfo {
    id: string;
    /** RFC3339 UTC login time; "" when the server stored no login time. */
    created_at: string;
    /** RFC3339 UTC last authenticated request; "" when never used since login. */
    last_seen: string;
    /** RFC3339 UTC expiry. */
    expires_at: string;
    /** Client IP recorded at login; "" when the server stored none. */
    ip: string;
    /** User-Agent recorded at login; "" when the server stored none. */
    user_agent: string;
    /** The session making the request — "this device". */
    current: boolean;
}

/**
 * PasskeyInfo is one registered passkey (GET /api/auth/passkeys). A row is a device, not an account: one
 * install has one operator. No credential field exists — the key and the bytes that verify it never leave
 * the server.
 */
export interface PasskeyInfo {
    /** The credential id, in the base64url form a path parameter can carry. It names the row back to the
     *  server and means nothing to anyone else. */
    id: string;
    /** The label the device was paired with, or what the browser said it was. */
    name: string;
    /** RFC3339 UTC registration time. */
    created_at: string;
    /** RFC3339 UTC last verified sign-in. "" when the device has never signed in. */
    last_used: string;
}

/**
 * PairingCode is a pairing code minted from Settings (POST /api/auth/pairing). It authorizes one passkey
 * registration on one browser and expires. It authenticates nothing: it is not a credential and never
 * signs anyone in.
 */
export interface PairingCode {
    /** The code as the screen shows it: eight characters in two groups. */
    code: string;
    /** The link a second device opens, with the code in the **fragment** so it reaches no access log. */
    url: string;
    /** The same URL as a PNG data URL, for a QR the second device can scan. */
    qr_png: string;
    /** RFC3339 UTC expiry, for the countdown. */
    expires_at: string;
}

/**
 * APITokenInfo is one API token (GET /api/tokens). No token field exists: the plaintext is handed out
 * once, by the request that created it, so a listing cannot carry a credential.
 */
export interface APITokenInfo {
    id: string;
    /** The name the person gave it — the only thing that names the row afterwards. */
    label: string;
    /** RFC3339 UTC issue time. */
    created_at: string;
    /** RFC3339 UTC last request it authenticated. "" when it has never been used. */
    last_used_at: string;
}

/** CreatedAPIToken is a created token: the row plus its secret, which is shown once and never stored in
 *  this browser. */
export interface CreatedAPIToken extends APITokenInfo {
    token: string;
}

/** UpdateInstall is what this install could do about a new release. `managed` is the answer the client
 *  acts on; it reads `can_stage` only to decide whether to fetch a newer release on its own. */
export interface UpdateInstall {
    kind: 'packaged' | 'container' | 'source' | 'unknown';
    dir?: string;
    can_stage: boolean;
}

/** UpdateStatus is the whole update answer, which every update route returns — a failed route still
 *  answers it. */
export interface UpdateStatus {
    /** This binary's version; a development or image build reports a name no release has. */
    current_version: string;
    /** The manifest's newest release. Empty when no check has produced one — not "up to date". */
    latest?: string;
    published?: string;
    notes_url?: string;
    /** This machine's archive, absent when the newest release names none for it. */
    asset?: { url: string; sha256: string };
    /** A newer release with an archive for this machine. The dot is lit from this. */
    available: boolean;
    /** RFC3339 UTC. Empty when nothing has been checked. */
    checked_at?: string;
    /** The last check's failure, kept so the About tab can say why the dot never lit. */
    last_error?: string;
    /** What a check learned that is neither an error nor a version, e.g. a release with no archive for this machine. */
    note?: string;
    staged_version?: string;
    backup_path?: string;
    /** A downloaded, verified release waiting for the install click. */
    prepared_version?: string;
    prepared_bytes?: number;
    /** How many files installing it would replace. */
    prepared_files?: number;
    prepared_at?: string;
    enabled: boolean;
    /** Something outside this process decides its release, so nothing here checks, downloads, installs or restarts. */
    managed: boolean;
    /** False while nobody has ever answered the opt-in question — the state that owes the prompt. */
    answered: boolean;
    install: UpdateInstall;
    manifest_url: string;
    /** What this server is doing right now — 'prepare' or 'apply'. Empty when neither is. */
    working?: string;
}

/** UpdatePreparedResult is POST /api/updates/prepare: the release now downloaded and verified. Installing
 *  it is still a click. */
export interface UpdatePreparedResult {
    version: string;
    bytes: number;
    sha256: string;
    /** How many files installing would replace. */
    files: number;
    notes?: string[];
}

/** UpdateApplyResult is POST /api/updates/apply: the release now in place. A `restarting` of false means
 *  finish it by hand. */
export interface UpdateApplyResult {
    version: string;
    bytes: number;
    sha256: string;
    backup_path: string;
    replaced: string[];
    notes?: string[];
    restarting: boolean;
    restart_note?: string;
}

/** UpdateRestartResult is POST /api/updates/restart. A process with no restart path refuses instead of
 *  answering this. */
export interface UpdateRestartResult {
    restarting: boolean;
    applies?: string;
}

