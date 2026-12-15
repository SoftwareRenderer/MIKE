package config

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"mike/backend/types"
)

// A stored LLM row carries no display name: the browser's label for an LLM provider is its own name, so
// a name written into the row would be a second, staler label for the same provider. A registry agent's
// label is served from the registry instead, and its row is never stored at all — see
// TestBuildConfigResponseServesTheRegistryAgentSet.
func TestDisplayNameNotPersistedForLLM(t *testing.T) {
	cs := testConfigStore(t)

	read := saveProviders(t, cs, []types.Provider{
		{Name: "llm", Kind: "llm", DisplayName: "Stale Display", URL: "http://localhost:8080/v1", Concurrency: 1},
	})
	if len(read.Providers) != 1 {
		t.Fatalf("stored %d providers, want the one LLM row: %+v", len(read.Providers), read.Providers)
	}
	for _, p := range read.Providers {
		if p.DisplayName != "" {
			t.Errorf("LLM provider %q kept display name %q, want it cleared", p.Name, p.DisplayName)
		}
	}
}

func TestGetProviderIDByURLReturnsID(t *testing.T) {
	cs := testConfigStore(t)

	saveProviders(t, cs, []types.Provider{
		{Name: "llm", Kind: "llm", DisplayName: "Stale Display", URL: "http://localhost:8080/v1", Concurrency: 1},
	})
	// ProviderName attribution must use the stable provider ID, not the (uncached) display name.
	if got := cs.GetProviderIDByURL("http://localhost:8080/v1"); got != "1" {
		t.Errorf("GetProviderIDByURL = %q, want %q", got, "1")
	}
	if got := cs.GetProviderIDByURL("http://localhost:8080/v1/"); got != "1" {
		t.Errorf("GetProviderIDByURL (trailing slash) = %q, want %q", got, "1")
	}
	if got := cs.GetProviderIDByURL("http://unknown/v1"); got != "" {
		t.Errorf("GetProviderIDByURL (unknown) = %q, want empty", got)
	}
}

func TestUpdateConfigAssignsProviderIDs(t *testing.T) {
	cs := testConfigStore(t)

	got := saveProviders(t, cs, []types.Provider{
		{ID: 5, URL: "http://a/v1", Concurrency: 1},
		{URL: "http://b/v1", Concurrency: 1},
		{URL: "http://c/v1", Concurrency: 1},
	})
	if got.Providers[0].ID != 5 {
		t.Errorf("existing provider ID changed: got %d want 5", got.Providers[0].ID)
	}
	if got.Providers[1].ID != 6 || got.Providers[2].ID != 7 {
		t.Errorf("new provider IDs not sequential after max: got %d, %d want 6, 7", got.Providers[1].ID, got.Providers[2].ID)
	}
}

func TestHandleConfig_MaxRequestsPerSecondRoundTrip(t *testing.T) {
	cs := testConfigStore(t)
	srv := configServer(t, cs)

	// PUT: send providers with max_requests_per_second
	putBody := `{"providers":[{"id":1,"url":"http://neptune:8010/v1","concurrency":2,"max_requests_per_second":4,"models":[]}]}`
	configBody(t, srv, http.MethodPut, putBody)

	// The value round-trips through its JSON field.
	body := configBody(t, srv, http.MethodGet, "")
	var got struct {
		Providers []struct {
			URL                  string `json:"url"`
			MaxRequestsPerSecond int    `json:"max_requests_per_second"`
		} `json:"providers"`
	}
	if err := json.UnmarshalRead(bytes.NewReader(body), &got); err != nil {
		t.Fatalf("decode get config: %v", err)
	}
	if len(got.Providers) != 1 || got.Providers[0].MaxRequestsPerSecond != 4 {
		t.Fatalf("expected max_requests_per_second=4 in GET response, got %+v", got.Providers)
	}
}

func TestUpdateConfig_ClampsNegativeMaxRequestsPerSecond(t *testing.T) {
	cs := testConfigStore(t)

	read := saveProviders(t, cs, []types.Provider{
		{ID: 1, URL: "http://neptune:8010/v1", Concurrency: 1, MaxRequestsPerSecond: -5},
	})
	if len(read.Providers) != 1 || read.Providers[0].MaxRequestsPerSecond != 0 {
		t.Fatalf("expected negative MaxRequestsPerSecond clamped to 0, got %+v", read.Providers)
	}
}

func TestGetProviderMaxRequestsPerSecond(t *testing.T) {
	cs := testConfigStore(t)

	saveProviders(t, cs, []types.Provider{
		{ID: 1, URL: "http://neptune:8010/v1", Concurrency: 1, MaxRequestsPerSecond: 4},
		{ID: 2, URL: "http://other:9000/v1", Concurrency: 1}, // unset → 0
	})
	// The exact URL
	if got := cs.GetProviderMaxRequestsPerSecond("http://neptune:8010/v1"); got != 4 {
		t.Fatalf("expected 4 for matching URL, got %d", got)
	}
	// A trailing slash is the same provider.
	if got := cs.GetProviderMaxRequestsPerSecond("http://neptune:8010/v1/"); got != 4 {
		t.Fatalf("expected 4 for trailing-slash URL, got %d", got)
	}
	// Unset on a known provider answers 0
	if got := cs.GetProviderMaxRequestsPerSecond("http://other:9000/v1"); got != 0 {
		t.Fatalf("expected 0 for provider without the value set, got %d", got)
	}
	// An unknown URL answers 0
	if got := cs.GetProviderMaxRequestsPerSecond("http://unknown/v1"); got != 0 {
		t.Fatalf("expected 0 for unknown URL, got %d", got)
	}
}

// TestGetProviderStreamIdleIsNoCeilingUnlessConfigured holds the default open: 0 means "wait the
// stream out", and a default number of seconds here would silently reintroduce the bound that
// fails a provider for composing a long answer.
func TestGetProviderStreamIdleIsNoCeilingUnlessConfigured(t *testing.T) {
	cs := testConfigStore(t)
	saveProviders(t, cs, []types.Provider{
		{ID: 1, URL: "http://saturn:8100/v1", Concurrency: 1, StreamIdleSeconds: 45},
		{ID: 2, URL: "http://other:9000/v1", Concurrency: 1},
		{ID: 3, URL: "http://negative:9000/v1", Concurrency: 1, StreamIdleSeconds: -7},
	})
	if got := cs.GetProviderStreamIdle("http://saturn:8100/v1"); got != 45*time.Second {
		t.Errorf("configured provider = %v, want 45s", got)
	}
	if got := cs.GetProviderStreamIdle("http://saturn:8100/v1/"); got != 45*time.Second {
		t.Errorf("trailing-slash lookup = %v, want 45s", got)
	}
	if got := cs.GetProviderStreamIdle("http://other:9000/v1"); got != 0 {
		t.Errorf("unset provider = %v, want 0 (no ceiling)", got)
	}
	if got := cs.GetProviderStreamIdle("http://unknown/v1"); got != 0 {
		t.Errorf("unknown URL = %v, want 0 (no ceiling)", got)
	}
	if got := cs.GetProviderStreamIdle("http://negative:9000/v1"); got != 0 {
		t.Errorf("negative value = %v, want it clamped to 0 like the rate limit is", got)
	}
}

// TestGetModelReasoningEffort: explicit values pass through; empty or unknown
// models fall back to "default".
func TestGetModelReasoningEffort(t *testing.T) {
	cs := testConfigStore(t)

	saveProviders(t, cs, []types.Provider{
		{
			Name: "llm", Kind: "llm", URL: "http://localhost:8080/v1", Concurrency: 1,
			Models: []types.ModelConfig{
				{Name: "known", ReasoningEffort: "high"},
				{Name: "empty", ReasoningEffort: ""},
			},
		},
	})
	if got := cs.GetModelReasoningEffort("known"); got != "high" {
		t.Errorf("known model: got %q, want high", got)
	}
	if got := cs.GetModelReasoningEffort("empty"); got != "default" {
		t.Errorf("empty-effort model: got %q, want default", got)
	}
	if got := cs.GetModelReasoningEffort("unknown-model"); got != "default" {
		t.Errorf("unknown model: got %q, want default", got)
	}
}
