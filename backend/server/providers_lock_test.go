package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/config"
	"mike/backend/testutil/teststore"
)

// fetchModelsStore builds a config store, optionally with a one-provider file in force.
func fetchModelsStore(t *testing.T, locked bool) *config.ConfigStore {
	t.Helper()
	s := teststore.Store(t)
	cs := teststore.ConfigStore(t, s, "")
	if !locked {
		return cs
	}
	path := filepath.Join(t.TempDir(), "providers.json")
	body := `[{"url":"http://listed/v1","models":["m"]}]`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write provider file: %v", err)
	}
	pf, err := config.LoadProviderFile(path, true, nil, nil)
	if err != nil {
		t.Fatalf("load provider file: %v", err)
	}
	cs.SetProviderFile(pf)
	return cs
}

func fetchModels(t *testing.T, cs *config.ConfigStore, serverURL string) *httptest.ResponseRecorder {
	t.Helper()
	s := &Server{configStore: cs}
	req := httptest.NewRequest(http.MethodPost, "/api/config/fetch-models",
		strings.NewReader(`{"llama_server_url":"`+serverURL+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.handleFetchModels(rr, req)
	return rr
}

// TestFetchModelsIsRefusedWhileLocked covers the route; the agent exemption sits with the decision that
// makes it, in config's TestProviderFileAllowsOnlyItsOwnEndpoints.
func TestFetchModelsIsRefusedWhileLocked(t *testing.T) {
	rr := fetchModels(t, fetchModelsStore(t, true), "http://elsewhere/v1")
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "providers file") {
		t.Errorf("refusal does not say who froze it: %s", rr.Body.String())
	}
}

// Unlocked, the route still probes: the 403 above is the lock, not a route that stopped working.
func TestFetchModelsStillProbesUnlocked(t *testing.T) {
	rr := fetchModels(t, fetchModelsStore(t, false), "http://127.0.0.1:1/v1")
	if rr.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 with the probe's answer: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"error"`) {
		t.Errorf("a dead endpoint answered %s, want the probe's own failure", rr.Body.String())
	}
}
