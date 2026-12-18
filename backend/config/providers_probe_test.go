package config

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The two probes dial an address the request typed using a key the operator's file owns, so under the lock
// they are refused the way MIKE_RESTRICT_MCP refuses an MCP Test — a refusal a person can read, not a fault.

func postProbe(t *testing.T, cs *ConfigStore, handler func(http.ResponseWriter, *http.Request), body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/config/probe", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

func TestTestConnectionIsRefusedWhileLocked(t *testing.T) {
	cs, _ := lockedStore(t, fileBody, fileKeys)

	rr := postProbe(t, cs, cs.HandleTestConnection, `{"llama_server_url":"http://file/v1","model_name":"from-file"}`)
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "providers file") {
		t.Errorf("refusal does not say who froze it: %s", rr.Body.String())
	}
}

// Unlocked, the route still runs its probe: the refusal above is the lock, not a route that stopped working.
func TestTestConnectionStillProbesUnlocked(t *testing.T) {
	cs := testConfigStore(t)

	// Nothing listens on this port, so the probe answers with its own result rather than dialling far.
	rr := postProbe(t, cs, cs.HandleTestConnection, `{"llama_server_url":"http://127.0.0.1:1/v1","model_name":"m"}`)
	if rr.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 with the probe's answer: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"success":false`) {
		t.Errorf("a dead endpoint answered %s, want the probe's own failure", rr.Body.String())
	}
}
