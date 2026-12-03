package agent

import (
	"fmt"
	"strings"
	"sync"

	ext "mike/backend/extensions"
	"mike/backend/types"
	"mike/pkg/logging"
)

// ConfigStore is the part of the configuration an agent extension reads for its settings.
type ConfigStore interface {
	GetAgentProvider() *types.Provider
}

// ExtensionStore is the part of the extension table the registry scans for agent rows.
type ExtensionStore interface {
	GetByType(extType string) ([]ext.Extension, error)
}

// AgentRegistry holds the enabled agent extensions and maps an agent://<name> URL to its row.
type AgentRegistry struct {
	mu          sync.RWMutex
	store       ExtensionStore
	configStore ConfigStore
	agents      map[string]*ext.Extension // name -> extension
	enabled     []string                  // names of enabled agents
}

// NewAgentRegistry builds an empty registry over the extension table and the configuration, and fills
// it with the agent rows that are already enabled.
func NewAgentRegistry(store ExtensionStore, configStore ConfigStore) *AgentRegistry {
	r := &AgentRegistry{
		store:       store,
		configStore: configStore,
		agents:      make(map[string]*ext.Extension),
	}
	r.reload()
	return r
}

// LookupByName returns the enabled agent with that name, or nil.
func (r *AgentRegistry) LookupByName(name string) *ext.Extension {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ext, ok := r.agents[name]
	if !ok || !ext.Enabled {
		return nil
	}
	return ext
}

// ToProviders lists the enabled agents as provider entries for the config response.
func (r *AgentRegistry) ToProviders() []types.Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	providers := make([]types.Provider, 0, len(r.enabled))
	for _, name := range r.enabled {
		ext, ok := r.agents[name]
		if !ok || !ext.Enabled {
			continue
		}

		provider := types.Provider{
			Name:        ext.Name,
			DisplayName: ext.Manifest.DisplayName,
			Kind:        types.ProviderKindAgent,
			URL:         types.AgentProviderURL(ext.Name),
			Concurrency: 1, // agents are single-concurrency by default
			Models:      []types.ModelConfig{},
		}
		providers = append(providers, provider)
	}
	return providers
}

// GetAgentSandbox returns the sandbox a granted agent runs in, or nil when no mount was approved in
// Settings → Extensions.
func (r *AgentRegistry) GetAgentSandbox(agentName string) *types.AgentSandbox {
	r.mu.RLock()
	installed, ok := r.agents[agentName]
	r.mu.RUnlock()

	if !ok || !installed.Enabled {
		return nil
	}

	def := installed.Manifest.Capabilities.GetAgent()
	if def == nil {
		return nil
	}

	mountsRaw, ok := installed.Config[ext.AgentMountConfigKey]
	if !ok {
		return nil
	}
	mounts, err := ext.ParseAgentMountGrant(mountsRaw)
	if err != nil {
		logging.For(logging.Agent).Warnf("agent=%s ignored its saved sandbox mounts: %v", agentName, err)
		return nil
	}
	var granted []types.SandboxMount
	for _, m := range mounts {
		m.HostPath = ext.ExpandHostPath(m.HostPath)
		if m.Mode != "ro" && m.Mode != "rw" {
			m.Mode = "ro"
		}
		granted = append(granted, m)
	}

	// The provider's config directory replaces the host path of the first approved mount.
	if dir := r.agentConfigDir(); dir != "" {
		if len(granted) > 0 {
			logging.For(logging.Agent).Infof("agent=%s mount %q takes its host path from the provider's config directory %q",
				agentName, granted[0].ContainerPath, dir)
			granted[0].HostPath = dir
		} else {
			logging.For(logging.Agent).Warnf("agent=%s ignores agent_config_dir %q: mounting it needs a sandbox mount granted under Settings → Extensions",
				agentName, dir)
		}
	}

	var sb types.AgentSandbox
	for _, m := range granted {
		if err := refuseMount(m); err != nil {
			logging.For(logging.Agent).Warnf("agent=%s refused mount %q: %v", agentName, m.HostPath, err)
			continue
		}
		sb.Mounts = append(sb.Mounts, m)
	}
	if len(sb.Mounts) == 0 {
		return nil
	}

	// The manifest's environment variables come along only when a mount was approved.
	if def.Sandbox != nil {
		if resolved := def.ResolveSandboxTemplates(installed.Manifest.ConfigSchema); resolved != nil {
			sb.Envs = resolved.Envs
		}
	}
	if envsRaw, ok := installed.Config["sandbox_env"]; ok {
		if envs, err := parseEnvArray(envsRaw); err == nil {
			sb.Envs = envs
		}
	}
	return &sb
}

// refuseMount refuses a mount the manifest mis-shapes, or whose host path no person granted.
func refuseMount(m types.SandboxMount) error {
	if err := types.ValidateSandboxMount(m); err != nil {
		return err
	}
	return ext.CheckGrantedHostPath(m.HostPath)
}

// AgentSandboxForURL returns the sandbox the agent behind a provider URL runs in, or nil.
func (r *AgentRegistry) AgentSandboxForURL(providerURL string) *types.AgentSandbox {
	if r == nil {
		return nil
	}
	name, ok := types.ParseAgentURL(providerURL)
	if !ok {
		return nil
	}
	return r.GetAgentSandbox(name)
}

func (r *AgentRegistry) agentConfigDir() string {
	if r.configStore == nil {
		return ""
	}
	provider := r.configStore.GetAgentProvider()
	if provider == nil {
		return ""
	}
	return ext.ExpandHostPath(strings.TrimSpace(provider.AgentConfigDir))
}

// parseEnvArray reads a manifest's JSON array of environment objects.
func parseEnvArray(v any) ([]types.SandboxEnv, error) {
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("expected array, got %T", v)
	}
	envs := make([]types.SandboxEnv, 0, len(items))
	for _, item := range items {
		e, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("expected object, got %T", item)
		}
		key, _ := e["key"].(string)
		value, _ := e["value"].(string)
		envs = append(envs, types.SandboxEnv{Key: key, Value: value})
	}
	return envs, nil
}

// Reload re-reads the agent rows from the extension table.
func (r *AgentRegistry) Reload() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reload()
}

// reload is `Reload()` with r.mu already held for writing.
func (r *AgentRegistry) reload() {
	extList, err := r.store.GetByType(ext.ExtensionTypeAgent)
	if err != nil {
		logging.For(logging.Agent).Warnf("failed to query agent extensions: %v", err)
		return
	}

	r.agents = make(map[string]*ext.Extension, len(extList))
	r.enabled = r.enabled[:0]

	for i := range extList {
		ext := &extList[i]
		r.agents[ext.Name] = ext
		if ext.Enabled {
			r.enabled = append(r.enabled, ext.Name)
		}
	}
}
