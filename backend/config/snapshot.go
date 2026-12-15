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
