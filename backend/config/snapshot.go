package config

import (
	"encoding/json/v2"

	"mike/backend/types"
)

// configSnapshot is the read-side cache. It holds providers exactly as stored, so no plaintext
// secret sits in it.
type configSnapshot struct {
	generation uint64
	rows       map[string]string
	providers  []types.Provider
	mcpServers []types.MCPServer
}

func (cs *ConfigStore) snapshot() (*configSnapshot, error) {
	generation := cs.db.ConfigGeneration()
	cs.snapMu.Lock()
	defer cs.snapMu.Unlock()
	if cs.snap != nil && cs.snap.generation == generation {
		return cs.snap, nil
	}
	rows, err := cs.db.ConfigValues(append(append([]string{}, configRowKeys...), "providers", mcpServersRow)...)
	if err != nil {
		return nil, err
	}
	providers := make([]types.Provider, 0)
	if raw := rows["providers"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &providers); err != nil {
			return nil, err
		}
	}
	if cs.providerFile != nil {
		// The file owns the list, so the row is not read: every provider read path — the config view, the
		// masked response, the key that opens for an outbound call — answers from the file.
		providers = cs.providerFile.Providers()
		cs.seedProviderFileDefaults(rows)
	}
	cs.snap = &configSnapshot{generation: generation, rows: rows, providers: providers, mcpServers: parseMCPServers(rows[mcpServersRow])}
	return cs.snap, nil
}

// seedProviderFileDefaults lets the file answer the two model pairs this install has not chosen for itself.
// A pair the person picked outranks it; a pair left empty, or one naming a provider the file does not offer,
// is stale, and the file's pair answers it rather than a default that resolves to nothing.
func (cs *ConfigStore) seedProviderFileDefaults(rows map[string]string) {
	for _, kind := range []string{"worker", "utility"} {
		providerRow, modelRow := kind+"_provider", kind+"_model"
		ref, model := cs.providerFile.DefaultPair(kind)
		if ref == "" {
			continue
		}
		if stored := rows[providerRow]; stored != "" && cs.providerFile.offers(stored, rows[modelRow]) {
			continue
		}
		rows[providerRow], rows[modelRow] = ref, model
	}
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
