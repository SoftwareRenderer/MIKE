package config

// The two probes dial the endpoint and carry the credentials of the wire the provider names — the same
// helpers the client uses, so a card that tests green dials what a turn would dial.
import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

// probeTarget is a fake provider that records what it was asked for.
type probeTarget struct {
	path   string
	header http.Header
	body   string
}

func (p *probeTarget) handler(answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		p.path, p.header, p.body = r.URL.Path, r.Header.Clone(), string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(answer))
	}
}

// TestTestConnectionDialsEitherWire: one field decides which endpoint the card's Test Connection button
// dials and which header the key it typed rides in.
func TestTestConnectionDialsEitherWire(t *testing.T) {
	cases := []struct {
		name      string
		iface     string
		wantPath  string
		wantKey   string // the header the credential must arrive under
		wantValue string
	}{
		{name: "openai", iface: "", wantPath: "/chat/completions", wantKey: "Authorization", wantValue: "Bearer sk-test"},
		{name: "anthropic", iface: types.ProviderInterfaceAnthropic, wantPath: "/v1/messages", wantKey: "x-api-key", wantValue: "sk-test"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var saw probeTarget
			server := httptest.NewServer(http.HandlerFunc(saw.handler(`{}`)))
			defer server.Close()
			cs := testConfigStore(t)

			body := `{"llama_server_url":"` + server.URL + `","model_name":"m","api_key":"sk-test"`
			if tc.iface != "" {
				body += `,"interface":"` + tc.iface + `"`
			}
			rr := postProbe(t, cs, cs.HandleTestConnection, body+"}")
			if !strings.Contains(rr.Body.String(), `"success":true`) {
				t.Fatalf("probe answered %s", rr.Body.String())
			}
			if saw.path != tc.wantPath {
				t.Errorf("dialled %s, want %s", saw.path, tc.wantPath)
			}
			if got := saw.header.Get(tc.wantKey); got != tc.wantValue {
				t.Errorf("%s = %q, want the key under the header this wire reads", tc.wantKey, got)
			}
			if version := saw.header.Get("anthropic-version"); (tc.iface != "") != (version != "") {
				t.Errorf("anthropic-version = %q, want it on the Messages probe alone", version)
			}
			if tc.iface == "" {
				return
			}
			// max_tokens is required by this API: a probe that omits it is refused before the provider
			// reads the key, and the card calls a working endpoint broken.
			var sent struct {
				MaxTokens int `json:"max_tokens"`
			}
			if err := json.Unmarshal([]byte(saw.body), &sent); err != nil {
				t.Fatalf("decode the probe body: %v (%s)", err, saw.body)
			}
			if sent.MaxTokens != 1 {
				t.Errorf("max_tokens = %d, want the one token a probe asks for", sent.MaxTokens)
			}
		})
	}
}

// TestProbeFollowsTheStoredRowsWire: a probe that names no wire dials the row that is stored — the model
// selector probes a provider nobody edited, and must ask it the way a turn would.
func TestProbeFollowsTheStoredRowsWire(t *testing.T) {
	var saw probeTarget
	server := httptest.NewServer(http.HandlerFunc(saw.handler(`{"data":[{"id":"claude-x","display_name":"Claude X"}]}`)))
	defer server.Close()

	cs := testConfigStore(t)
	if err := cs.UpdateConfig(&types.Config{Providers: []types.Provider{{
		Kind: types.ProviderKindLLM, Name: "anthropic", URL: server.URL + "/v1",
		Interface: types.ProviderInterfaceAnthropic,
		Models:    []types.ModelConfig{{Name: "claude-x"}},
	}}}); err != nil {
		t.Fatalf("save: %v", err)
	}

	if got := cs.ProbeInterface(server.URL+"/v1", ""); got != types.ProviderInterfaceAnthropic {
		t.Fatalf("ProbeInterface with nothing requested = %q, want the stored row's wire", got)
	}
	iface := cs.ProbeInterface(server.URL+"/v1", "")
	result := cs.FetchModels(FetchModelsRequest{LlamaServerURL: server.URL + "/v1", APIKey: "sk-test", Interface: iface})
	if result.Error != "" {
		t.Fatalf("fetch: %s", result.Error)
	}
	if saw.path != "/v1/models" {
		t.Errorf("dialled %s, want the Messages model list", saw.path)
	}
	if got := saw.header.Get("x-api-key"); got != "sk-test" {
		t.Errorf("x-api-key = %q, want the key the row holds", got)
	}
	if len(result.Models) != 1 || result.Models[0].Name != "claude-x" {
		t.Errorf("models = %+v, want the one the list carried", result.Models)
	}
	// A Messages list reports no context window; the model keeps whatever the operator typed rather than
	// being told zero.
	if result.Models[0].ContextWindow != nil {
		t.Errorf("context window = %d, want nobody having reported one", *result.Models[0].ContextWindow)
	}

	// An explicit request wins over the row: it is the unsaved card that is being tested.
	if got := cs.ProbeInterface(server.URL+"/v1", types.ProviderInterfaceOpenAI); got != types.ProviderInterfaceOpenAI {
		t.Errorf("ProbeInterface with a requested wire = %q, want the request to win", got)
	}
}
