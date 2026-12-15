package config

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestIsAgentProvider(t *testing.T) {
	cs := testConfigStore(t)

	saveProviders(t, cs, []types.Provider{
		{Name: "llm-provider", Kind: "llm", URL: "http://localhost:8080/v1", Concurrency: 1},
		{Name: "claude-agent", Kind: "agent", URL: "agent://claude", Concurrency: 1},
		{Name: "other-agent", Kind: "claude", URL: "https://api.claude.com/v1", Concurrency: 1},
	})
	if cs.IsAgentProvider("http://localhost:8080/v1") {
		t.Error("LLM provider should not be detected as agent")
	}

	if !cs.IsAgentProvider("agent://claude") {
		t.Error("agent:// URL should be detected as agent")
	}

	if !cs.IsAgentProvider("https://api.claude.com/v1") {
		t.Error("Other agent kind should be detected as agent")
	}

	if cs.IsAgentProvider("http://unknown/v1") {
		t.Error("Unknown URL should not be detected as agent")
	}
}

func TestGetAgentProvider(t *testing.T) {
	cs := testConfigStore(t)

	if p := cs.GetAgentProvider(); p != nil {
		t.Errorf("expected nil, got %v", p)
	}

	// A persisted agent:// row is pruned as registry-derived; a persisted agent-kind provider without an
	// agent:// URL stays findable.
	saveProviders(t, cs, []types.Provider{
		{Name: "llm", Kind: "llm", URL: "http://localhost:8080/v1", Concurrency: 1},
		{Name: "my-agent", Kind: "agent", URL: "agent://my-agent", Concurrency: 1},
		{Name: "claude-https", Kind: "claude", URL: "https://api.claude.com/v1", Concurrency: 1},
	})
	if p := cs.GetAgentProvider(); p == nil || p.Name != "claude-https" {
		t.Errorf("expected persisted agent-kind provider claude-https, got %v", p)
	}

	// A persisted agent-kind row takes precedence over the registry.
	cs.SetAgentRegistry(&mockAgentLister{
		providers: []types.Provider{
			{Name: "pi", Kind: "agent", DisplayName: "Pi Coding Agent", URL: "agent://pi", Concurrency: 1},
		},
	})
	if p := cs.GetAgentProvider(); p == nil || p.Name != "claude-https" {
		t.Errorf("expected persisted provider to win over registry, got %v", p)
	}

	// With no persisted agent-kind row, the registry agent answers.
	saveProviders(t, cs, []types.Provider{
		{Name: "llm", Kind: "llm", URL: "http://localhost:8080/v1", Concurrency: 1},
	})
	if p := cs.GetAgentProvider(); p == nil || p.Name != "pi" {
		t.Errorf("expected registry agent pi, got %v", p)
	}
}

// mockAgentLister is the AgentProviderLister a test wires in place of the agent registry.
type mockAgentLister struct {
	providers []types.Provider
}

func (m *mockAgentLister) ToProviders() []types.Provider {
	return m.providers
}

// TestBuildConfigResponseServesTheRegistryAgentSet: the provider list a browser sees is the stored LLM
// rows plus exactly the agents the enabled extensions report — merged in with their display names, with
// an orphan left behind by a disabled extension absent, and with every row carrying a models array rather
// than null, which is what a database written before an empty list was stored as [] holds no list for.
func TestBuildConfigResponseServesTheRegistryAgentSet(t *testing.T) {
	llm := types.Provider{Name: "llm", Kind: types.ProviderKindLLM, URL: "http://localhost:8080/v1", Concurrency: 1}
	pi := types.Provider{Name: "pi", Kind: types.ProviderKindAgent, DisplayName: "Pi Coding Agent", URL: "agent://pi", Concurrency: 1}

	for _, tc := range []struct {
		name string
		// stored saves the rows the normal path would; legacyRows writes raw JSON instead, standing
		// in for a database written before agent rows stopped being persisted.
		stored     []types.Provider
		legacyRows []types.Provider
		// registry is what the enabled agent extensions report; nil means none is wired at all.
		registry []types.Provider
		wantURLs []string
	}{
		{
			name:     "the stored rows alone when no registry is wired",
			stored:   []types.Provider{llm},
			wantURLs: []string{"http://localhost:8080/v1"},
		},
		{
			name:     "the registry agent is merged in beside them",
			stored:   []types.Provider{llm},
			registry: []types.Provider{pi},
			wantURLs: []string{"http://localhost:8080/v1", "agent://pi"},
		},
		{
			// The agent extension was disabled; its row is still in the database, and the registry
			// decides the set rather than the row.
			name:       "an orphan agent row never comes back",
			legacyRows: []types.Provider{llm, {Name: "orphan", Kind: types.ProviderKindAgent, URL: "agent://orphan", Concurrency: 1}},
			registry:   []types.Provider{pi},
			wantURLs:   []string{"http://localhost:8080/v1", "agent://pi"},
		},
		{
			name:       "a legacy row holding no models list is served as an array",
			legacyRows: []types.Provider{{ID: 7, Name: "legacy", Kind: types.ProviderKindLLM, URL: "http://legacy:8080/v1", Concurrency: 1}},
			wantURLs:   []string{"http://legacy:8080/v1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := testConfigStore(t)
			if tc.stored != nil {
				if err := cs.UpdateConfig(&types.Config{Providers: tc.stored}); err != nil {
					t.Fatalf("update config: %v", err)
				}
			}
			if tc.legacyRows != nil {
				seedLegacyProviderRows(t, cs, tc.legacyRows)
			}
			if tc.registry != nil {
				cs.SetAgentRegistry(&mockAgentLister{providers: tc.registry})
			}

			cfg, err := cs.GetConfig()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			resp := cs.buildConfigResponse(cfg)

			urls := make([]string, 0, len(resp.Providers))
			for _, p := range resp.Providers {
				urls = append(urls, p.URL)
				// A non-nil Models slice serialises as "models": [], never as null.
				if p.Models == nil {
					t.Errorf("provider %s: Models = nil, want non-nil empty slice", p.URL)
				}
				if p.URL == "agent://pi" && p.DisplayName != "Pi Coding Agent" {
					t.Errorf("registry agent display name = %q, want %q", p.DisplayName, "Pi Coding Agent")
				}
			}
			slices.Sort(urls)
			want := slices.Clone(tc.wantURLs)
			slices.Sort(want)
			if !slices.Equal(urls, want) {
				t.Errorf("response providers = %v, want exactly %v", urls, want)
			}
		})
	}
}

// seedLegacyProviderRows writes raw provider JSON straight to the config store, standing in for a
// database that persisted agent:// rows.
func seedLegacyProviderRows(t *testing.T, cs *ConfigStore, providers []types.Provider) {
	t.Helper()
	raw, err := json.Marshal(providers)
	if err != nil {
		t.Fatalf("marshal providers: %v", err)
	}
	if err := cs.db.SetConfigValue("providers", string(raw)); err != nil {
		t.Fatalf("seed providers: %v", err)
	}
}

func TestGetConfigPrunesOrphanAgentProviders(t *testing.T) {
	cs := testConfigStore(t)

	// An agent:// row persisted beside LLM providers and a non-agent:// agent-kind provider.
	seedLegacyProviderRows(t, cs, []types.Provider{
		{Name: "llm", Kind: "llm", URL: "http://localhost:8080/v1", Concurrency: 1},
		{Name: "pi", Kind: "agent", URL: "agent://pi", Concurrency: 1},
		{Name: "claude-https", Kind: "claude", URL: "https://api.claude.com/v1", Concurrency: 1},
	})

	cfg, err := cs.GetConfig()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if len(cfg.Providers) != 2 {
		t.Fatalf("expected 2 providers after pruning, got %d: %v", len(cfg.Providers), cfg.Providers)
	}
	for _, p := range cfg.Providers {
		if strings.HasPrefix(p.URL, "agent://") {
			t.Errorf("agent:// provider %q was not pruned", p.URL)
		}
	}
}

// TestAgentProviderRowsNeverReachStorage: an agent provider is derived from the enabled extensions, so
// whichever door it is offered at — UpdateConfig, or PUT /api/config from the browser — only the LLM row
// is stored, the raw row holds no trace of the agent, and the caller is served only that row. An
// agent:// row in the database is a provider that survives its extension being uninstalled.
func TestAgentProviderRowsNeverReachStorage(t *testing.T) {
	for _, tc := range []struct {
		name string
		// write saves the LLM row beside an agent row and returns the providers the caller was
		// served: the PUT response for the route, the config response for the direct call.
		write func(t *testing.T, cs *ConfigStore) []types.Provider
	}{
		{
			name: "UpdateConfig",
			write: func(t *testing.T, cs *ConfigStore) []types.Provider {
				read := saveProviders(t, cs, []types.Provider{
					{Name: "llm", Kind: types.ProviderKindLLM, URL: "http://localhost:8080/v1", Concurrency: 1},
					{Name: "pi", Kind: types.ProviderKindAgent, URL: "agent://pi", Concurrency: 1, DisplayName: "Pi Coding Agent"},
				})
				return cs.buildConfigResponse(read).Providers
			},
		},
		{
			name: "PUT /api/config",
			write: func(t *testing.T, cs *ConfigStore) []types.Provider {
				body, err := json.Marshal(map[string]any{
					"providers": []map[string]any{
						{"name": "llm", "kind": "llm", "url": "http://localhost:8080/v1", "models": []any{map[string]any{"name": "model-a"}}, "concurrency": 1},
						// The client sends an empty list: Provider.UnmarshalJSON requires the field to be
						// present.
						{"name": "pi", "kind": "agent", "url": "agent://pi", "models": []any{}, "concurrency": 1, "display_name": "Pi Coding Agent"},
					},
					"worker_provider":  "llm",
					"worker_model":     "model-a",
					"utility_provider": "llm",
					"utility_model":    "model-a",
				})
				if err != nil {
					t.Fatalf("marshal the PUT body: %v", err)
				}
				w := httptest.NewRecorder()
				cs.HandleConfig(w, httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(string(body))))
				if w.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
				}
				var resp struct {
					Providers []types.Provider `json:"providers"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				return resp.Providers
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := testConfigStore(t)

			served := tc.write(t, cs)
			if len(served) != 1 || served[0].URL != "http://localhost:8080/v1" {
				t.Fatalf("the caller was served %v, want only the LLM provider", served)
			}
			read, err := cs.GetConfig()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			if len(read.Providers) != 1 || read.Providers[0].URL != "http://localhost:8080/v1" {
				t.Fatalf("expected only the LLM provider to persist, got %v", read.Providers)
			}
			raw, err := cs.db.GetConfigValue("providers")
			if err != nil {
				t.Fatalf("get raw providers: %v", err)
			}
			if strings.Contains(raw, "agent://") {
				t.Errorf("an agent:// row reached the database: %s", raw)
			}
		})
	}
}
