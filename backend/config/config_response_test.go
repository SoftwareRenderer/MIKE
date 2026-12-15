package config

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

// marshalConfigResponse is the /api/config body as the browser receives it: which keys are present, and
// what each one says.
func marshalConfigResponse(t *testing.T, cs *ConfigStore) map[string]any {
	t.Helper()
	cfg, err := cs.GetConfig()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	raw, err := json.Marshal(cs.buildConfigResponse(cfg))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

// About reads the ceiling the gate was started with, so the operator can see what every sandbox MIKE
// started has to share. A store that was never told answers 0 rather than inventing a figure.
func TestConfigResponseReportsTheMemoryBudget(t *testing.T) {
	t.Run("unset answers zero", func(t *testing.T) {
		out := marshalConfigResponse(t, testConfigStore(t))
		if out["memory_budget_mb"] != float64(0) || out["memory_total_mb"] != float64(0) || out["memory_budget_pct"] != float64(0) {
			t.Errorf("a store never told the budget reads %v/%v/%v, want 0/0/0",
				out["memory_budget_mb"], out["memory_total_mb"], out["memory_budget_pct"])
		}
	})

	t.Run("the startup decision is reported", func(t *testing.T) {
		cs := testConfigStore(t)
		cs.SetMemoryBudget(13624, 15138, 90)
		out := marshalConfigResponse(t, cs)
		if out["memory_budget_mb"] != float64(13624) || out["memory_total_mb"] != float64(15138) || out["memory_budget_pct"] != float64(90) {
			t.Errorf("budget read %v/%v/%v, want 13624/15138/90",
				out["memory_budget_mb"], out["memory_total_mb"], out["memory_budget_pct"])
		}
	})
}

// TestConfigResponseReportsTheGVisorVersion keeps the two absences apart: a build that never probed
// publishes no key, and a host with no runsc that answers publishes "", which the row prints as
// "Not installed".
func TestConfigResponseReportsTheGVisorVersion(t *testing.T) {
	t.Run("a store never told publishes no key", func(t *testing.T) {
		out := marshalConfigResponse(t, testConfigStore(t))
		if _, ok := out["gvisor_version"]; ok {
			t.Errorf("gvisor_version = %v, want the key absent", out["gvisor_version"])
		}
	})

	t.Run("no runsc is answered, not hidden", func(t *testing.T) {
		cs := testConfigStore(t)
		cs.SetGVisorVersion("")
		out := marshalConfigResponse(t, cs)
		if v, ok := out["gvisor_version"]; !ok || v != "" {
			t.Errorf("gvisor_version = %v (present %v), want the empty string", v, ok)
		}
	})

	t.Run("the release the probe read is served", func(t *testing.T) {
		cs := testConfigStore(t)
		cs.SetGVisorVersion("release-20261109.0")
		if got := marshalConfigResponse(t, cs)["gvisor_version"]; got != "release-20261109.0" {
			t.Errorf("gvisor_version = %v, want release-20261109.0", got)
		}
	})
}

// stubToolLister stands in for the extension tool registry, which is wired at startup.
type stubToolLister struct{ list []types.NetworkedExtension }

func (s stubToolLister) NetworkedExtensions() []types.NetworkedExtension { return s.list }

// The list is derived from what is installed, so it is served and ignored on write.
func TestConfigResponseServerNetworkExtensionsIsServedAndNeverWritten(t *testing.T) {
	cs := testConfigStore(t)
	cs.SetServerToolLister(stubToolLister{list: []types.NetworkedExtension{
		{Name: "contrib-searxng", DisplayName: "SearXNG Search", Tools: []string{"web_search"}},
	}})

	read := func() []types.NetworkedExtension {
		t.Helper()
		w := httptest.NewRecorder()
		cs.HandleConfig(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		var out struct {
			ServerNetworkExtensions []types.NetworkedExtension `json:"server_network_extensions"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return out.ServerNetworkExtensions
	}

	got := read()
	if len(got) != 1 || got[0].DisplayName != "SearXNG Search" || len(got[0].Tools) != 1 || got[0].Tools[0] != "web_search" {
		t.Fatalf("served %v, want the extension and its tool", got)
	}

	body := `{"server_network_extensions":[{"name":"injected","display_name":"Injected","tools":["nope"]}]}`
	w := httptest.NewRecorder()
	cs.HandleConfig(w, httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("a PUT naming a derived key was refused: %d %s", w.Code, w.Body.String())
	}
	if after := read(); len(after) != 1 || after[0].Name != "contrib-searxng" {
		t.Errorf("a PUT wrote the derived list: %v", after)
	}
}

// No extension tool registry means no notice to show, so the key is absent rather than empty.
func TestConfigResponseOmitsServerNetworkExtensionsWithoutARegistry(t *testing.T) {
	w := httptest.NewRecorder()
	cs := testConfigStore(t)
	cs.HandleConfig(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := out["server_network_extensions"]; ok {
		t.Errorf("the key is served with nothing wired: %v", out["server_network_extensions"])
	}
}
