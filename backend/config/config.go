// Package config owns the effective server configuration: the config table, the two
// provider/model pairs that route work (worker_* for chat, utility_* for titles, summaries
// and commit messages), and the environment defaults used where a row is absent.
package config

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"mike/backend/crypto"
	"mike/backend/httputil"
	"mike/backend/llmadapter"
	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/logging"
)

// AgentProviderLister lists the agent provider entries an extension contributes.
// agent.AgentRegistry satisfies it; the interface keeps config from importing agent.
type AgentProviderLister interface {
	ToProviders() []types.Provider
}

// ServerToolLister is satisfied by extensions.ToolRegistry; the interface keeps config from importing it.
// The list travels with the configuration and is never stored: what is installed is not a preference.
type ServerToolLister interface {
	NetworkedExtensions() []types.NetworkedExtension
}

// DefaultWorkspaceDir is the worktrees directory used when neither the --worktrees-dir
// flag nor MIKE_WORKTREES_DIR names one.
const DefaultWorkspaceDir = "./.worktrees"

// DefaultRegistryURL is the hosted extension registry index this store falls back to when
// MIKE_REGISTRY_URL names none.
const DefaultRegistryURL = "https://registry.getmike.dev/registry.json"

// SetRegistryURL wires the resolved registry index (startup.Config.RegistryURL) into the store.
// It runs at wiring time, before the server serves, and the index is never stored in the database.
func (cs *ConfigStore) SetRegistryURL(url string) {
	if url == "" {
		url = DefaultRegistryURL
	}
	cs.registryURL = url
}

// RegistryURL returns the extension registry index URL this store was wired with.
func (cs *ConfigStore) RegistryURL() string {
	if cs.registryURL == "" {
		return DefaultRegistryURL
	}
	return cs.registryURL
}

// configDB is config's whole persistence need: its own key/value table.
type configDB interface {
	GetConfigValue(key string) (string, error)
	GetConfigValues(keys ...string) (map[string]string, error)
	SetConfigValue(key, value string) error
	// ConfigGeneration counts config-table writes, so a cached config can tell stale from current
	// without re-reading.
	ConfigGeneration() uint64
}

var _ configDB = (*store.Store)(nil)

// ConfigStore reads and writes the server configuration.
type ConfigStore struct {
	db            configDB
	dbPath        string
	version       string
	agentRegistry AgentProviderLister
	serverTools   ServerToolLister
	// workspaceDirOverride is the resolved worktrees directory. It is never persisted.
	workspaceDirOverride string
	llmAdapter           *llmadapter.Adapter
	tlsCAAvailable       bool
	registryURL          string // empty means DefaultRegistryURL
	// The admission gate's numbers as the process started them, for the About tab to state.
	// They are facts about the running process, never stored preferences.
	memoryBudgetMB  int64
	memoryTotalMB   int64
	memoryBudgetPct int
	fileSizeLimitMB int64
	// gvisorVersion is the runsc release the sandbox probe read. nil and "" answer different questions;
	// the contract is on configResponse.GVisorVersion.
	gvisorVersion *string

	// box opens stored provider keys. It is built once at startup: a derivation costs hundreds of
	// milliseconds, so no read path may pay one.
	box *crypto.Box
	// mcpLocked is the resolved MIKE_RESTRICT_MCP decision.
	mcpLocked bool
	// statResetLocked is the resolved MIKE_RESTRICT_STAT_RESET decision. One field feeds both the route
	// that refuses the reset and the config view that hides it, so the two cannot disagree.
	statResetLocked bool

	snapMu sync.Mutex
	snap   *configSnapshot
}

// configSnapshot is the read-side cache. It holds providers exactly as stored, so no plaintext
// secret sits in it.
type configSnapshot struct {
	generation uint64
	rows       map[string]string
	providers  []types.Provider
	mcpServers []types.MCPServer
}

// SetLLMAdapter wires the adapter that maps an outgoing request to the format its provider expects.
func (cs *ConfigStore) SetLLMAdapter(a *llmadapter.Adapter) {
	cs.llmAdapter = a
}

// SetWorkspaceDirOverride sets the worktrees directory. Call it before `GetConfig()`.
func (cs *ConfigStore) SetWorkspaceDirOverride(dir string) {
	cs.workspaceDirOverride = dir
}

// SetTLSCAAvailable records that the server presents the certificate the local CA signed, which is
// what makes that CA downloadable.
func (cs *ConfigStore) SetTLSCAAvailable(available bool) {
	cs.tlsCAAvailable = available
}

// SetMemoryBudget records the ceiling the admission gate started with, so the About tab can state what
// every sandbox MIKE starts may occupy. A capacity of 0 means the gate is disabled.
func (cs *ConfigStore) SetMemoryBudget(capacityMB, totalMB int64, pct int) {
	cs.memoryBudgetMB = capacityMB
	cs.memoryTotalMB = totalMB
	cs.memoryBudgetPct = pct
}

// SetFileSizeLimitMB records the largest file this server moves. The browser multiplies it by 1<<20 and
// caps what it offers a person at that size, so a pick and a refusal quote the same number.
func (cs *ConfigStore) SetFileSizeLimitMB(megabytes int64) {
	cs.fileSizeLimitMB = megabytes
}

// SetGVisorVersion records the runsc release the sandbox probe read, for the About tab to state.
func (cs *ConfigStore) SetGVisorVersion(version string) {
	cs.gvisorVersion = &version
}

// WorkspaceDir returns the worktrees directory, made absolute. `GetConfig()` carries the same value;
// ask here when only the directory is needed.
func (cs *ConfigStore) WorkspaceDir() string {
	dir := cs.workspaceDirOverride
	if dir == "" {
		dir = DefaultWorkspaceDir
	}
	// Resolve a relative path so callers can compare it against absolute ones.
	if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	return dir
}

// DatabaseDir returns the directory holding this server's SQLite file, which a project deletion has to
// keep out of its way.
func (cs *ConfigStore) DatabaseDir() string {
	return filepath.Dir(cs.dbPath)
}

// SetAgentRegistry wires the registry whose agent providers appear in the config response.
func (cs *ConfigStore) SetAgentRegistry(reg AgentProviderLister) {
	cs.agentRegistry = reg
}

// agentProviders returns the agent providers the wired registry discovers, or nil when none is wired.
func (cs *ConfigStore) agentProviders() []types.Provider {
	if cs.agentRegistry == nil {
		return nil
	}
	return cs.agentRegistry.ToProviders()
}

// SetServerToolLister wires the registry the config response reads the server-side tool extensions from.
func (cs *ConfigStore) SetServerToolLister(l ServerToolLister) {
	cs.serverTools = l
}

// filterPersistedProviders drops the agent:// providers the registry discovers at runtime, so a save
// stores only what a person configured. A provider with a non-agent:// URL and a non-llm kind stays
// user-persistable.
func filterPersistedProviders(providers []types.Provider) []types.Provider {
	filtered := make([]types.Provider, 0, len(providers))
	for _, p := range providers {
		if types.IsAgentURL(p.URL) {
			continue
		}
		filtered = append(filtered, p)
	}
	return filtered
}

// assignProviderIDs gives each provider without an ID a new integer, one above the highest ID present.
func assignProviderIDs(providers []types.Provider) {
	maxID := 0
	for _, p := range providers {
		if p.ID > maxID {
			maxID = p.ID
		}
	}
	next := maxID + 1
	for i := range providers {
		if providers[i].ID == 0 {
			providers[i].ID = next
			next++
		}
	}
}

// NewConfigStore creates a ConfigStore. box comes from crypto.New at startup, and mcpLocked and
// statResetLocked are the resolved MIKE_RESTRICT_MCP and MIKE_RESTRICT_STAT_RESET decisions.
func NewConfigStore(s configDB, dbPath, version string, box *crypto.Box, mcpLocked, statResetLocked bool) *ConfigStore {
	// Abs reports an error only where the working directory is unreadable, which a server that booted
	// from it cannot be; an unqualified path still resolves against that directory.
	abs, _ := filepath.Abs(dbPath)
	return &ConfigStore{db: s, dbPath: abs, version: version, box: box, mcpLocked: mcpLocked, statResetLocked: statResetLocked}
}

func (cs *ConfigStore) snapshot() (*configSnapshot, error) {
	generation := cs.db.ConfigGeneration()
	cs.snapMu.Lock()
	defer cs.snapMu.Unlock()
	if cs.snap != nil && cs.snap.generation == generation {
		return cs.snap, nil
	}
	rows, err := cs.db.GetConfigValues(append(append([]string{}, configRowKeys...), "providers", mcpServersRow)...)
	if err != nil {
		return nil, err
	}
	providers := make([]types.Provider, 0)
	if raw := rows["providers"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &providers); err != nil {
			return nil, err
		}
	}
	cs.snap = &configSnapshot{generation: generation, rows: rows, providers: providers, mcpServers: parseMCPServers(rows[mcpServersRow])}
	return cs.snap, nil
}

// copyProviders returns a writable copy, so a caller patching a model's context window or dropping a
// secret cannot reach the cached row behind it.
func copyProviders(src []types.Provider) []types.Provider {
	out := make([]types.Provider, len(src))
	copy(out, src)
	for i := range out {
		if out[i].Models != nil {
			out[i].Models = append([]types.ModelConfig{}, out[i].Models...)
		}
	}
	return out
}

// storedProviders is the provider list as stored, secrets sealed. Every read-modify-write of that row
// goes through it, because GetConfig hands out no key and writing its result back would drop one.
func (cs *ConfigStore) storedProviders() ([]types.Provider, error) {
	snap, err := cs.snapshot()
	if err != nil {
		return nil, err
	}
	return copyProviders(snap.providers), nil
}

// GetConfig retrieves the full server configuration and hands out no plaintext secret: a provider's
// APIKey is absent, because this sits on the request path. Whoever authenticates an outbound call asks for
// that one key, by GetProviderAPIKey or ResolveAPIKey.
func (cs *ConfigStore) GetConfig() (*types.Config, error) {
	workspaceDir := cs.WorkspaceDir()
	snap, err := cs.snapshot()
	if err != nil {
		return nil, err
	}
	providers := filterPersistedProviders(copyProviders(snap.providers))
	for i := range providers {
		if providers[i].Kind != "agent" {
			providers[i].DisplayName = ""
		}
		providers[i].APIKey = nil
	}
	// The MCP registry goes out masked rather than emptied: Settings shows which servers exist and
	// which of them hold a token, and never the token.
	mcpServers := copyMCPServers(snap.mcpServers)
	maskMCPServerSecrets(mcpServers, snap.mcpServers)
	rows := snap.rows

	cfg := &types.Config{
		WorkspaceDir: workspaceDir,
		DatabasePath: cs.dbPath,
		RegistryURL:  cs.RegistryURL(),
		Providers:    providers,
		MCPServers:   mcpServers,
	}
	for _, p := range configPrefs {
		p.decode(rows[p.rowKey()], cfg)
	}
	cfg.KeyboardShortcuts = normalizeKeyboardShortcuts(cfg.KeyboardShortcuts)
	return cfg, nil
}

// normalizeKeyboardShortcuts returns nil when no binding is set, so the field is omitted from an API
// response. `Empty()` holds which fields decide that.
func normalizeKeyboardShortcuts(ks *types.KeyboardShortcuts) *types.KeyboardShortcuts {
	if ks.Empty() {
		return nil
	}
	return ks
}

// UpdateConfig persists the full server configuration. API keys are encrypted before they reach the
// database.
func (cs *ConfigStore) UpdateConfig(c *types.Config) error {
	c.Providers = filterPersistedProviders(c.Providers)
	assignProviderIDs(c.Providers)
	// Refused before any row is written, so a rejected save leaves the config as it was.
	if err := validateModelSampling(c.Providers); err != nil {
		return err
	}
	if err := validateProviderPricing(c.Providers); err != nil {
		return err
	}
	storedKeys, err := cs.storedKeysByProviderID()
	if err != nil {
		return err
	}
	// The MCP registry validates and seals in one pass, before any row is written.
	mcpServers, err := cs.prepareMCPServers(c.MCPServers)
	if err != nil {
		return err
	}
	if err := cs.refuseMCPChange(mcpServers); err != nil {
		return err
	}
	for i := range c.Providers {
		if c.Providers[i].Concurrency < 1 {
			c.Providers[i].Concurrency = 1
		}
		if c.Providers[i].MaxRequestsPerSecond < 0 {
			c.Providers[i].MaxRequestsPerSecond = 0
		}
		if c.Providers[i].StreamIdleSeconds < 0 {
			c.Providers[i].StreamIdleSeconds = 0
		}
		// A value is a new key to seal, an omitted one or the masked placeholder keeps what is stored,
		// and an empty string clears it.
		switch {
		case c.Providers[i].APIKey == nil || *c.Providers[i].APIKey == maskedAPIKey:
			if key, ok := storedKeys[c.Providers[i].ID]; ok {
				c.Providers[i].APIKey = &key
			}
		case *c.Providers[i].APIKey == "":
			c.Providers[i].APIKey = nil
		default:
			if cs.box == nil {
				return fmt.Errorf("no encryption key configured: cannot store an API key for provider %q", c.Providers[i].Name)
			}
			encrypted, err := cs.box.Encrypt(providerKeyPurpose, strconv.Itoa(c.Providers[i].ID), *c.Providers[i].APIKey)
			if err != nil {
				return fmt.Errorf("failed to encrypt API key for provider %q: %w", c.Providers[i].Name, err)
			}
			c.Providers[i].APIKey = &encrypted
		}
		// The frontend derives a display name from the URL.
		if !types.IsAgentURL(c.Providers[i].URL) && c.Providers[i].Kind != "agent" {
			c.Providers[i].DisplayName = ""
		}
	}
	providersJSON, err := json.Marshal(c.Providers)
	if err != nil {
		return err
	}
	mcpJSON, err := json.Marshal(mcpServers)
	if err != nil {
		return err
	}
	if err := cs.db.SetConfigValue("providers", string(providersJSON)); err != nil {
		return err
	}
	// The whole list, every time: an MCP server absent from this write is a server that was deleted.
	if err := cs.db.SetConfigValue(mcpServersRow, string(mcpJSON)); err != nil {
		return err
	}
	// Every preference row the config answered. A field that held nothing is no row to write, which
	// leaves an earlier answer in place rather than erasing it.
	for _, p := range configPrefs {
		text, ok, err := p.encode(c)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := cs.db.SetConfigValue(p.rowKey(), text); err != nil {
			return err
		}
	}
	return nil
}

// configResponse is the /api/config body. A field documented as a fact about the process reports this
// build's resolved decision; a stored preference never sets it.
type configResponse struct {
	WorkspaceDir                  string                   `json:"workspace_dir"`
	DatabasePath                  string                   `json:"database_path"`
	Version                       string                   `json:"version"`
	Providers                     []types.Provider         `json:"providers"`
	WorkerProvider                string                   `json:"worker_provider"`
	WorkerModel                   string                   `json:"worker_model"`
	UtilityProvider               string                   `json:"utility_provider"`
	UtilityModel                  string                   `json:"utility_model"`
	DefaultAutoCommit             *bool                    `json:"default_auto_commit"`
	DefaultAutoMerge              *bool                    `json:"default_auto_merge"`
	DefaultSubtasksAutoMerge      *bool                    `json:"default_subtasks_auto_merge"`
	DefaultOperatingMode          *string                  `json:"default_operating_mode"`
	DefaultMaxFailedTurns         *int                     `json:"default_max_failed_turns,omitzero"`
	DefaultAutoSummarizeThreshold *int                     `json:"default_auto_summarize_threshold,omitzero"`
	HideModelBadge                *bool                    `json:"hide_model_badge,omitzero"`
	UpdateCheckEnabled            *bool                    `json:"update_check_enabled,omitzero"`
	RunSiblingsParallel           *bool                    `json:"run_siblings_parallel,omitzero"`
	SortOldestFirst               *bool                    `json:"sort_oldest_first,omitzero"`
	AutoMaximizeChatMobile        *bool                    `json:"auto_maximize_chat_mobile,omitzero"`
	CollapseReasoning             *bool                    `json:"collapse_reasoning,omitzero"`
	FocusOnMessages               *bool                    `json:"focus_on_messages,omitzero"`
	ReclaimIdleSandbox            *bool                    `json:"reclaim_idle_sandbox,omitzero"`
	LoopBreaker                   *bool                    `json:"loop_breaker,omitzero"`
	UnpinLLMSlots                 *bool                    `json:"unpin_llm_slots,omitzero"`
	KeyboardShortcuts             *types.KeyboardShortcuts `json:"keyboard_shortcuts,omitzero"`
	// MCPServers is the registry with every header value masked. A project's own selection is on the
	// project row, not here.
	MCPServers []types.MCPServer `json:"mcp_servers,omitempty"`
	// MCPRestricted is MIKE_RESTRICT_MCP: the registry is listed and offered but frozen, so Settings
	// shows it read-only.
	MCPRestricted bool `json:"mcp_restricted"`
	// StatsResetRestricted is MIKE_RESTRICT_STAT_RESET: Settings hides the reset because the server
	// refuses it. Read by frontend/src/lib/components/StatsModal.svelte.
	StatsResetRestricted bool `json:"stats_reset_restricted"`
	// TLSCAAvailable tells the UI to offer the CA download (GET /api/tls/ca). The CA's path is not
	// published: the route already knows where it lives. Read by ConfigModal.svelte's System Info row
	// and by lib/api/auth.ts's pairing notice.
	TLSCAAvailable bool `json:"tls_ca_available"`
	// MemoryBudgetMB is the ceiling every sandbox MIKE started shares, MemoryTotalMB the installed RAM
	// it was computed from and MemoryBudgetPct the configured percentage. A budget of 0 means the gate
	// is disabled and the UI says nothing about memory. ConfigModal.svelte draws the ceiling alone: the
	// other two are its provenance, and the row prints no figure of this machine.
	MemoryBudgetMB  int64 `json:"memory_budget_mb"`
	MemoryTotalMB   int64 `json:"memory_total_mb"`
	MemoryBudgetPct int   `json:"memory_budget_pct"`
	// GVisorVersion is the runsc release installed on this host. Its two absences read differently: nil
	// means this build never probed (a config cached from an older server) and the UI prints no row; ""
	// means no runsc prints a version, and the row says "Not installed".
	GVisorVersion *string `json:"gvisor_version,omitzero"`
	// FileSizeLimitMB is the ceiling one file moves under here, in megabytes: the figure a too-large
	// refusal quotes. A 0 means no decision was injected.
	FileSizeLimitMB int64 `json:"file_size_limit_mb"`
	// ServerNetworkExtensions are the extensions whose contributed tools reach the network from this
	// process. Read-only: a project's isolation bounds its container, and these calls never enter it.
	ServerNetworkExtensions []types.NetworkedExtension `json:"server_network_extensions,omitempty"`
}

// storedAPIKey is the stored key of the provider whose URL matches serverURL, plus the record identity
// it was sealed under, or "" for none. A trailing slash is ignored on both sides.
func storedAPIKey(providers []types.Provider, serverURL string) (sealed, record string) {
	serverURL = strings.TrimRight(serverURL, "/")
	for _, p := range providers {
		if strings.TrimRight(p.URL, "/") == serverURL {
			if v := p.APIKeyValue(); v != "" {
				return v, strconv.Itoa(p.ID)
			}
			return "", ""
		}
	}
	return "", ""
}

// maskedAPIKey stands in for a stored key in a response. The browser omits it from what it sends back,
// and one that comes back reads as "unchanged".
const maskedAPIKey = types.MaskedSecret

// providerKeyPurpose is the record kind a provider API key is sealed under, so a value from an
// extension or another provider cannot open here.
const providerKeyPurpose = "provider"

// maskAPIKeys masks the providers that hold a stored key. That list comes from the row, not from the
// list being masked, which may be the keyless config view.
func maskAPIKeys(providers []types.Provider, storedKeys map[int]string) {
	for i := range providers {
		if _, ok := storedKeys[providers[i].ID]; ok {
			masked := maskedAPIKey
			providers[i].APIKey = &masked
		}
	}
}

// storedKeysByProviderID maps provider id to its stored secret, so a response can say a key is set
// without carrying it and a write can keep a key the payload did not repeat.
func (cs *ConfigStore) storedKeysByProviderID() (map[int]string, error) {
	snap, err := cs.snapshot()
	if err != nil {
		return nil, err
	}
	out := make(map[int]string, len(snap.providers))
	for _, p := range snap.providers {
		if v := p.APIKeyValue(); v != "" {
			out[p.ID] = v
		}
	}
	return out, nil
}

// buildConfigResponse builds the /api/config body from the config view, adding the agent providers the
// registry discovers and masking every stored secret before the response leaves.
func (cs *ConfigStore) buildConfigResponse(cfg *types.Config) configResponse {
	providers := cfg.Providers
	for _, ap := range cs.agentProviders() {
		if !slices.ContainsFunc(providers, func(ep types.Provider) bool { return ep.URL == ap.URL }) {
			providers = append(providers, ap)
		}
	}
	// The frontend assumes an array, so a nil models list must serialize as [].
	for i := range providers {
		if providers[i].Models == nil {
			providers[i].Models = []types.ModelConfig{}
		}
	}
	// An unreadable row masks nothing: this list already carries no keys, so the worst case is a field
	// shown empty.
	stored, _ := cs.storedKeysByProviderID()
	maskAPIKeys(providers, stored)
	// The MCP registry is masked here as well as in `GetConfig()`, because a PUT responds from the list
	// the request sent, which held plaintext headers on its way in. An unreadable row masks nothing here
	// either.
	mcpServers := copyMCPServers(cfg.MCPServers)
	storedServers, _ := cs.storedMCPServers()
	maskMCPServerSecrets(mcpServers, storedServers)
	return configResponse{
		WorkspaceDir:                  cfg.WorkspaceDir,
		DatabasePath:                  cfg.DatabasePath,
		Version:                       cs.version,
		Providers:                     providers,
		MCPServers:                    mcpServers,
		MCPRestricted:                 cs.mcpLocked,
		StatsResetRestricted:          cs.statResetLocked,
		WorkerProvider:                cfg.WorkerProvider,
		WorkerModel:                   cfg.WorkerModel,
		UtilityProvider:               cfg.UtilityProvider,
		UtilityModel:                  cfg.UtilityModel,
		DefaultAutoCommit:             cfg.DefaultAutoCommit,
		DefaultAutoMerge:              cfg.DefaultAutoMerge,
		DefaultSubtasksAutoMerge:      cfg.DefaultSubtasksAutoMerge,
		DefaultOperatingMode:          operatingModePtr(cfg.DefaultOperatingMode),
		DefaultMaxFailedTurns:         cfg.DefaultMaxFailedTurns,
		DefaultAutoSummarizeThreshold: cfg.DefaultAutoSummarizeThreshold,
		HideModelBadge:                cfg.HideModelBadge,
		UpdateCheckEnabled:            cfg.UpdateCheckEnabled,
		RunSiblingsParallel:           cfg.RunSiblingsParallel,
		SortOldestFirst:               cfg.SortOldestFirst,
		AutoMaximizeChatMobile:        cfg.AutoMaximizeChatMobile,
		CollapseReasoning:             cfg.CollapseReasoning,
		FocusOnMessages:               cfg.FocusOnMessages,
		ReclaimIdleSandbox:            cfg.ReclaimIdleSandbox,
		LoopBreaker:                   cfg.LoopBreaker,
		UnpinLLMSlots:                 cfg.UnpinLLMSlots,
		KeyboardShortcuts:             normalizeKeyboardShortcuts(cfg.KeyboardShortcuts),
		TLSCAAvailable:                cs.tlsCAAvailable,
		FileSizeLimitMB:               cs.fileSizeLimitMB,
		MemoryBudgetMB:                cs.memoryBudgetMB,
		MemoryTotalMB:                 cs.memoryTotalMB,
		MemoryBudgetPct:               cs.memoryBudgetPct,
		GVisorVersion:                 cs.gvisorVersion,
		ServerNetworkExtensions:       cs.serverNetworkExtensions(),
	}
}

func (cs *ConfigStore) serverNetworkExtensions() []types.NetworkedExtension {
	if cs.serverTools == nil {
		return nil
	}
	return cs.serverTools.NetworkedExtensions()
}

// HandleConfig handles GET and PUT /api/config.
func (cs *ConfigStore) HandleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, err := cs.GetConfig()
		if err != nil {
			httputil.JSONError(w, http.StatusInternalServerError, "failed to get config")
			return
		}
		resp := cs.buildConfigResponse(cfg)
		httputil.JSONResponse(w, http.StatusOK, resp)
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			httputil.JSONError(w, http.StatusBadRequest, "could not read request body")
			return
		}
		updates, err := newConfigUpdates(body)
		if err != nil {
			httputil.JSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		current, err := cs.GetConfig()
		if err != nil {
			httputil.JSONError(w, http.StatusInternalServerError, "failed to get current config")
			return
		}
		// Providers and the MCP registry are lists this endpoint replaces wholesale, each with a shape of
		// its own, so they decode straight into their types here. Every preference row merges below, out
		// of the table.
		var incoming []types.Provider
		if updates.field("providers", &incoming) {
			current.Providers = incoming
		}
		var incomingServers []types.MCPServer
		if updates.field("mcp_servers", &incomingServers) {
			// A header carrying the masked placeholder is a token the form never saw.
			current.MCPServers = incomingServers
		}
		for _, p := range configPrefs {
			p.merge(updates, current)
		}
		if threshold := current.DefaultAutoSummarizeThreshold; threshold != nil {
			// The reader treats a value outside 1..100 as unset, so clamping keeps the UI showing what
			// is stored.
			clamped := min(max(*threshold, 1), 100)
			current.DefaultAutoSummarizeThreshold = &clamped
		}
		if updates.err != nil {
			httputil.JSONError(w, http.StatusBadRequest, updates.err.Error())
			return
		}
		if err := cs.UpdateConfig(current); err != nil {
			// A frozen registry is a person asking for something the operator forbade, so the answer is
			// a refusal, not a fault.
			if errors.Is(err, ErrMCPLocked) {
				httputil.JSONError(w, http.StatusForbidden, err.Error())
				return
			}
			// Whoever typed the value can correct it, so name the field rather than log a fault.
			if errors.Is(err, ErrInvalidConfig) {
				httputil.JSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			httputil.JSONError(w, http.StatusInternalServerError, "failed to update config")
			return
		}
		resp := cs.buildConfigResponse(current)
		httputil.JSONResponse(w, http.StatusOK, resp)
	default:
		httputil.MethodNotAllowed(w)
	}
}

// DefaultAutoSummarizeThreshold is the auto-summarization threshold, as a percent of the context window.
const DefaultAutoSummarizeThreshold = 90

// AutoSummarizeThreshold returns the configured auto-summarization threshold as a percent of the
// context window (1-100). An unset row or a value outside that range answers
// DefaultAutoSummarizeThreshold.
func (cs *ConfigStore) AutoSummarizeThreshold() int {
	v, ok := cs.storedInt(prefDefaultAutoSummarizeThreshold)
	if !ok || v < 1 || v > 100 {
		return DefaultAutoSummarizeThreshold
	}
	return v
}

// GetRunSiblingsParallel returns whether a parent's startable subtasks run in parallel rather than one
// at a time, which is what an unset row answers.
func (cs *ConfigStore) GetRunSiblingsParallel() bool {
	return cs.storedFlag(prefRunSiblingsParallel)
}

// GetReclaimIdleSandbox reports whether the memory supervisor may release the container of a task idle
// past the reclaim grace.
func (cs *ConfigStore) GetReclaimIdleSandbox() bool {
	return cs.storedFlag(prefReclaimIdleSandbox)
}

// GetCollapseReasoning reports whether a turn's reasoning text is kept off the wire while it streams.
// An absent row answers on: docs/llm-streaming.md → Collapsed Reasoning.
func (cs *ConfigStore) GetCollapseReasoning() bool {
	return cs.storedFlagOr(prefCollapseReasoning, true)
}

// GetLoopBreaker reports whether a run that reaches its consecutive-failed-turn limit is recovered from
// instead of handed back.
func (cs *ConfigStore) GetLoopBreaker() bool {
	return cs.storedFlag(prefLoopBreaker)
}

// GetUnpinLLMSlots reports whether a running task is freed of the provider running-task slot, so only
// the per-request gate bounds the provider. An unset row keeps the slot pinned.
func (cs *ConfigStore) GetUnpinLLMSlots() bool {
	return cs.storedFlag(prefUnpinLLMSlots)
}

// GetProviderAPIKey is the key stored for a provider URL, or "" when no provider matches or none is
// set. It is one of the two places a stored key is opened.
func (cs *ConfigStore) GetProviderAPIKey(serverURL string) string {
	sealed, record := cs.sealedKeyFor(serverURL)
	if sealed == "" || cs.box == nil {
		return ""
	}
	plain, err := cs.box.Decrypt(providerKeyPurpose, record, sealed)
	if err != nil {
		// An unreadable key is no key: the run continues as if none were set, and Settings is where a
		// person types it again.
		logging.For(logging.LLM).Warnf("provider API key for %s did not open: %s", serverURL, err)
		return ""
	}
	return plain
}

// sealedKeyFor is the stored key for a provider URL and the record it was sealed under.
func (cs *ConfigStore) sealedKeyFor(serverURL string) (sealed, record string) {
	snap, err := cs.snapshot()
	if err != nil {
		return "", ""
	}
	return storedAPIKey(snap.providers, serverURL)
}

// ProvidersWithUnreadableKeys names the providers whose stored secret this build cannot open. Startup
// says it once, so a run with no key is not silent.
func (cs *ConfigStore) ProvidersWithUnreadableKeys() []string {
	providers, err := cs.storedProviders()
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range providers {
		v := p.APIKeyValue()
		if v == "" {
			continue
		}
		if cs.box == nil || !cs.box.Opens(providerKeyPurpose, strconv.Itoa(p.ID), v) {
			out = append(out, p.Name)
		}
	}
	return out
}

// SaveModelContextWindow persists a discovered context window for a model in the config. The write is
// best-effort: a row that will not land leaves the window undiscovered, and the next request probes
// again.
func (cs *ConfigStore) SaveModelContextWindow(modelName, providerURL string, contextWindow int) {
	// The stored row, not the config view: this writes the list back, and the view has no keys to write.
	providers, err := cs.storedProviders()
	if err != nil {
		return
	}

	for i := range providers {
		if providers[i].URL == providerURL {
			for j := range providers[i].Models {
				if providers[i].Models[j].Name == modelName {
					providers[i].Models[j].ContextWindow = &contextWindow
					break
				}
			}
			break
		}
	}

	providersJSON, _ := json.Marshal(providers)
	_ = cs.db.SetConfigValue("providers", string(providersJSON))
}
