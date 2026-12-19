package config

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mike/backend/httputil"
	"mike/backend/llama"
	"mike/backend/types"
)

// TestConnectionRequest is the body of POST /api/config/test-connection.
type TestConnectionRequest struct {
	LlamaServerURL string `json:"llama_server_url"`
	ModelName      string `json:"model_name"`
	APIKey         string `json:"api_key"`
	// Interface is the wire the card has chosen — what the person is testing, not what was stored, since
	// the card is usually unsaved. Empty falls back to the stored row.
	Interface string `json:"interface"`
}

// TestConnectionResponse is the result of one connection test.
type TestConnectionResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// probeChatEndpoint is where Test Connection dials. Endpoint and credential headers come from the helpers
// the client itself uses, so a probe cannot drift from the requests that run a turn.
func probeChatEndpoint(iface, baseURL, apiKey string) (string, map[string]string) {
	if iface == types.ProviderInterfaceAnthropic {
		return llama.AnthropicEndpoint(baseURL, "messages"), llama.AnthropicHeaders(apiKey)
	}
	return strings.TrimRight(baseURL, "/") + "/chat/completions", bearerHeaders(apiKey)
}

// probeModelsEndpoint is where Fetch Models dials; both wires keep the list under one path, and Messages
// hangs it under /v1.
func probeModelsEndpoint(iface, baseURL, apiKey string) (string, map[string]string) {
	if iface == types.ProviderInterfaceAnthropic {
		return llama.AnthropicEndpoint(baseURL, "models"), llama.AnthropicHeaders(apiKey)
	}
	return strings.TrimRight(baseURL, "/") + "/models", bearerHeaders(apiKey)
}

// bearerHeaders is how the OpenAI-compatible wire reads a key.
func bearerHeaders(apiKey string) map[string]string {
	if apiKey == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + apiKey}
}

// TestConnection sends a minimal chat request to the LLM server and returns the result.
func (cs *ConfigStore) TestConnection(req TestConnectionRequest) TestConnectionResponse {
	anthropic := req.Interface == types.ProviderInterfaceAnthropic
	url, headers := probeChatEndpoint(req.Interface, req.LlamaServerURL, req.APIKey)

	model := req.ModelName
	if model == "" {
		model = "test"
	}
	reqBody := map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		"max_tokens": 1,
	}
	var adapterHeaders map[string]string
	if cs.llmAdapter != nil {
		baseURL := strings.TrimRight(req.LlamaServerURL, "/")
		// A Messages request takes the mapping's headers only: its body rules rewrite a chat-completions
		// body, which Messages answers with a refusal. docs/llm-streaming.md.
		if anthropic {
			if h, _, ok := cs.llmAdapter.Headers(baseURL, model, ""); ok {
				adapterHeaders = h
			}
		} else if h, _, ok := cs.llmAdapter.Adapt(baseURL, model, "", reqBody); ok {
			adapterHeaders = h
		}
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return TestConnectionResponse{Success: false, Message: fmt.Sprintf("Failed to build request: %v", err)}
	}

	client := httputil.NewClient(15 * time.Second)
	httpReq, err := http.NewRequest("POST", url, bytes.NewReader(payload))
	if err != nil {
		return TestConnectionResponse{Success: false, Message: fmt.Sprintf("Failed to build request: %v", err)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	for k, v := range adapterHeaders {
		httpReq.Header.Set(k, v)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return TestConnectionResponse{Success: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	defer resp.Body.Close()
	body, readErr := httputil.ReadUpstream(resp.Body)
	if readErr != nil {
		return TestConnectionResponse{Success: false, Message: fmt.Sprintf("HTTP %d: %v", resp.StatusCode, readErr)}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return TestConnectionResponse{Success: true, Message: "Connection successful!"}
	}
	// The provider's own error message tells a person more than a status code does.
	if len(body) > 0 {
		var errResp struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    int    `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error.Message != "" {
			return TestConnectionResponse{Success: false, Message: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, errResp.Error.Message)}
		}
	}
	return TestConnectionResponse{Success: false, Message: fmt.Sprintf("Connection failed: HTTP %d", resp.StatusCode)}
}

// HandleTestConnection handles POST /api/config/test-connection.
func (cs *ConfigStore) HandleTestConnection(w http.ResponseWriter, r *http.Request) {
	if cs.ProvidersLocked() {
		// The probe dials an address the request typed, using a key the file owns. This is the same refusal
		// MIKE_RESTRICT_MCP puts on an MCP Test.
		httputil.JSONError(w, http.StatusForbidden, ErrProvidersLocked.Error())
		return
	}

	var req TestConnectionRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	if req.LlamaServerURL == "" {
		httputil.JSONError(w, http.StatusBadRequest, "llama_server_url is required")
		return
	}

	// A masked or empty key means "use the stored key for this provider".
	req.APIKey = cs.ResolveAPIKey(req.LlamaServerURL, req.APIKey)
	req.Interface = cs.ProbeInterface(req.LlamaServerURL, req.Interface)

	result := cs.TestConnection(req)
	// A failed test is a result, not a fault: the status stays 200 and the message carries the reason.
	httputil.JSONResponse(w, http.StatusOK, result)
}

// FetchModelsRequest is the body for POST /api/config/fetch-models.
type FetchModelsRequest struct {
	LlamaServerURL string `json:"llama_server_url"`
	APIKey         string `json:"api_key"`
	Interface      string `json:"interface"`
}

// FetchedModel is one model a server's /models endpoint reported.
type FetchedModel struct {
	Name          string `json:"name"`
	ContextWindow *int   `json:"context_window,omitzero"` // nil when the server reported none
}

// FetchModelsResponse is the model list of one server, or the reason it could not be read.
type FetchModelsResponse struct {
	Models []FetchedModel `json:"models"`
	Error  string         `json:"error,omitempty"`
}

// FetchModels lists the models of one provider, on the endpoint its wire keeps them behind.
func (cs *ConfigStore) FetchModels(req FetchModelsRequest) FetchModelsResponse {
	url, headers := probeModelsEndpoint(req.Interface, req.LlamaServerURL, req.APIKey)

	client := httputil.NewClient(60 * time.Second)
	httpReq, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return FetchModelsResponse{Models: nil, Error: fmt.Sprintf("Failed to build request: %v", err)}
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	// Provider adaptation covers headers only: a model list sends no request body.
	if cs.llmAdapter != nil {
		if adapterHeaders, _, ok := cs.llmAdapter.Headers(strings.TrimRight(req.LlamaServerURL, "/"), "", ""); ok {
			for k, v := range adapterHeaders {
				httpReq.Header.Set(k, v)
			}
		}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return FetchModelsResponse{Models: nil, Error: fmt.Sprintf("Connection failed: %v", err)}
	}
	defer resp.Body.Close()
	body, readErr := httputil.ReadUpstream(resp.Body)
	if readErr != nil {
		return FetchModelsResponse{Models: nil, Error: fmt.Sprintf("Reading response: %v", readErr)}
	}

	if resp.StatusCode >= 400 {
		return FetchModelsResponse{Models: nil, Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(body))}
	}

	// Both wires answer the list as { "data": [ { "id": ... } ] }. The fields naming a model's window are
	// the self-hosted servers' — a Messages model reports none, and its row keeps the typed window.
	var oaiResp struct {
		Data []struct {
			ID          string         `json:"id"`
			MaxModelLen int            `json:"max_model_len"` // llama.cpp and vLLM
			MaxTokens   int            `json:"max_tokens"`    // some OpenAI-compatible servers
			Metadata    map[string]int `json:"metadata"`
			Meta        struct {
				NContext *int `json:"n_ctx"` // llama.cpp
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &oaiResp); err != nil {
		return FetchModelsResponse{Models: nil, Error: fmt.Sprintf("Failed to parse response: %v", err)}
	}

	models := make([]FetchedModel, 0, len(oaiResp.Data))
	for _, m := range oaiResp.Data {
		if m.ID == "" {
			continue
		}
		ctx := extractContextWindow(m.MaxModelLen, m.MaxTokens, m.Meta.NContext, m.Metadata)
		models = append(models, FetchedModel{Name: m.ID, ContextWindow: ctx})
	}
	return FetchModelsResponse{Models: models}
}

// DiscoverContextWindow returns a model's context window read from the llama-swap upstream endpoint,
// or nil when the server is not llama-swap or the query fails. llama-swap's own /v1/models omits these
// fields, so the per-model upstream endpoint is the only source. It covers llama.cpp (meta.n_ctx) and
// vLLM (max_model_len).
func (cs *ConfigStore) DiscoverContextWindow(modelName, providerURL string) *int {
	baseURL := strings.TrimRight(providerURL, "/")
	modelsURL := baseURL + "/models"

	client := httputil.NewClient(5 * time.Second)
	resp, err := client.Get(modelsURL)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, err := httputil.ReadUpstream(resp.Body)
	if err != nil {
		return nil
	}

	var oaiResp struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &oaiResp); err != nil {
		return nil
	}

	// A server that is not llama-swap has no upstream endpoint to ask.
	isLlamaSwap := false
	for _, m := range oaiResp.Data {
		if m.OwnedBy == "llama-swap" {
			isLlamaSwap = true
			break
		}
	}
	if !isLlamaSwap {
		return nil
	}

	upstreamBase := strings.TrimSuffix(baseURL, "/v1")
	upstreamURL := fmt.Sprintf("%s/upstream/%s/v1/models", upstreamBase, modelName)

	resp, err = client.Get(upstreamURL)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, err = httputil.ReadUpstream(resp.Body)
	if err != nil {
		return nil
	}

	var upstreamResp struct {
		Data []struct {
			MaxModelLen int `json:"max_model_len"` // vLLM
			Meta        struct {
				NContext *int `json:"n_ctx"` // llama.cpp
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &upstreamResp); err != nil {
		return nil
	}
	if len(upstreamResp.Data) > 0 {
		m := upstreamResp.Data[0]
		// n_ctx comes first: on llama.cpp it is the runtime context (the -c flag), which outranks any
		// advertised model maximum.
		if m.Meta.NContext != nil {
			return m.Meta.NContext
		}
		if m.MaxModelLen > 0 {
			return &m.MaxModelLen
		}
	}
	return nil
}

// extractContextWindow returns the context window among the fields a server reported.
// Priority: max_model_len > meta.n_ctx > max_tokens > metadata keys.
func extractContextWindow(maxModelLen, maxTokens int, nContext *int, metadata map[string]int) *int {
	if maxModelLen > 0 {
		return &maxModelLen
	}
	if nContext != nil && *nContext > 0 {
		return nContext
	}
	if maxTokens > 0 {
		return &maxTokens
	}
	for _, key := range []string{"max_model_len", "max_tokens", "context_length", "n_ctx"} {
		if v, ok := metadata[key]; ok && v > 0 {
			return &v
		}
	}
	return nil
}

// ModelReasoningEffort returns the reasoning effort stored for a model name across all providers,
// or types.DefaultReasoningEffort when the model is absent or names none.
func (cs *ConfigStore) ModelReasoningEffort(modelName string) string {
	cfg, err := cs.Config()
	if err != nil {
		return types.DefaultReasoningEffort
	}
	for _, provider := range cfg.Providers {
		for _, m := range provider.Models {
			if m.Name == modelName {
				if m.ReasoningEffort == "" {
					return types.DefaultReasoningEffort
				}
				return m.ReasoningEffort
			}
		}
	}
	return types.DefaultReasoningEffort
}

// ProviderIDByURL returns the provider's stable ID as a string for a server URL, or "" when none
// matches. It records the provider on a token row.
func (cs *ConfigStore) ProviderIDByURL(serverURL string) string {
	p := cs.ResolveProviderByURL(serverURL)
	if p == nil || p.ID == 0 {
		return ""
	}
	return strconv.Itoa(p.ID)
}

// ResolveProviderByURL returns a copy of the provider matching a server URL, or nil when none matches.
func (cs *ConfigStore) ResolveProviderByURL(serverURL string) *types.Provider {
	cfg, err := cs.Config()
	if err != nil {
		return nil
	}
	serverURL = strings.TrimRight(serverURL, "/")
	for i := range cfg.Providers {
		if strings.TrimRight(cfg.Providers[i].URL, "/") == serverURL {
			p := cfg.Providers[i]
			return &p
		}
	}
	return nil
}

// ResolveProvider returns a copy of the provider a reference names: the stable integer ID as a string
// for an LLM provider, or the name for an agent provider. A name also falls back to the agent registry,
// whose providers are never stored.
func (cs *ConfigStore) ResolveProvider(ref string) *types.Provider {
	if ref == "" {
		return nil
	}
	cfg, err := cs.Config()
	if err != nil {
		return nil
	}
	if id, aerr := strconv.Atoi(ref); aerr == nil && id != 0 {
		for i := range cfg.Providers {
			if cfg.Providers[i].ID == id {
				p := cfg.Providers[i]
				return &p
			}
		}
		return nil
	}
	// A non-integer reference is an agent provider name.
	for i := range cfg.Providers {
		if cfg.Providers[i].Name == ref {
			p := cfg.Providers[i]
			return &p
		}
	}
	for _, ap := range cs.agentProviders() {
		if ap.Name == ref {
			p := ap
			return &p
		}
	}
	return nil
}

// WorkerTarget returns the URL and model of the configured worker pair, for a task that names no
// pair of its own. ok is false when no provider answers the reference or the pair names no model; an
// agent provider's model is its own name.
func (cs *ConfigStore) WorkerTarget() (serverURL, model string, ok bool) {
	cfg, err := cs.Config()
	if err != nil {
		return "", "", false
	}
	p := cs.ResolveProvider(cfg.WorkerProvider)
	if p == nil || p.URL == "" {
		return "", "", false
	}
	if p.IsAgent() {
		return p.URL, p.Name, p.Name != ""
	}
	if cfg.WorkerModel == "" {
		return "", "", false
	}
	return p.URL, cfg.WorkerModel, true
}

// Utility returns the configured utility provider name and model.
func (cs *ConfigStore) Utility() (providerName, model string) {
	cfg, err := cs.Config()
	if err != nil {
		return "", ""
	}
	return cfg.UtilityProvider, cfg.UtilityModel
}

// providerInt returns the matching provider's value from get, or def when no provider matches (a server
// URL compared without its trailing slash) or the value is below 1. A failed Config also answers def.
func (cs *ConfigStore) providerInt(serverURL string, get func(p types.Provider) int, def int) int {
	cfg, err := cs.Config()
	if err != nil {
		return def
	}
	serverURL = strings.TrimRight(serverURL, "/")
	for _, provider := range cfg.Providers {
		if strings.TrimRight(provider.URL, "/") == serverURL {
			if v := get(provider); v >= 1 {
				return v
			}
			return def
		}
	}
	return def
}

// providerModel returns the stored configuration of one model of one provider, matched by server URL
// the way `providerInt()` matches a provider. It is that helper's model-level twin: each per-model
// setting is one field of the result instead of one more copy of this walk.
func (cs *ConfigStore) providerModel(modelName, providerURL string) (types.ModelConfig, bool) {
	cfg, err := cs.Config()
	if err != nil {
		return types.ModelConfig{}, false
	}
	providerURL = strings.TrimRight(providerURL, "/")
	for _, provider := range cfg.Providers {
		if strings.TrimRight(provider.URL, "/") != providerURL {
			continue
		}
		for _, m := range provider.Models {
			if m.Name == modelName {
				return m, true
			}
		}
	}
	return types.ModelConfig{}, false
}

// ProviderConcurrency returns the concurrency limit of the provider matching a server URL. The
// minimum of 1 answers when no provider matches or the value is unset.
func (cs *ConfigStore) ProviderConcurrency(serverURL string) int {
	return cs.providerInt(serverURL, func(p types.Provider) int { return p.Concurrency }, 1)
}

// ProviderMaxRequestsPerSecond returns the highest new-request-start rate, in requests per second,
// of the provider matching a server URL. Zero (unlimited) answers when no provider matches or the value
// is unset or invalid.
func (cs *ConfigStore) ProviderMaxRequestsPerSecond(serverURL string) int {
	return cs.providerInt(serverURL, func(p types.Provider) int { return p.MaxRequestsPerSecond }, 0)
}

// ProviderStreamIdle returns how long one response may stay silent before MIKE ends it, for the
// provider matching a server URL. Zero, the unset default, means no ceiling: silence is reported and
// waited out, because a provider that generates constrained output can hold thousands of tokens behind
// a silent minute and then finish normally.
func (cs *ConfigStore) ProviderStreamIdle(serverURL string) time.Duration {
	return time.Duration(cs.providerInt(serverURL, func(p types.Provider) int { return p.StreamIdleSeconds }, 0)) * time.Second
}

// IsAgentProvider reports whether the provider matching a server URL is an agent (a non-llm kind). An
// agent:// URL answers true, and a server URL no provider matches answers false.
func (cs *ConfigStore) IsAgentProvider(serverURL string) bool {
	if types.IsAgentURL(serverURL) {
		return true
	}
	cfg, err := cs.Config()
	if err != nil {
		return false
	}
	serverURL = strings.TrimRight(serverURL, "/")
	for _, provider := range cfg.Providers {
		if strings.TrimRight(provider.URL, "/") == serverURL {
			return provider.IsAgent()
		}
	}
	return false
}

// ModelContextWindow returns the context window stored for a model name and provider URL, or nil
// when the server never reported one.
func (cs *ConfigStore) ModelContextWindow(modelName, providerURL string) *int {
	m, ok := cs.providerModel(modelName, providerURL)
	if !ok {
		return nil
	}
	return m.ContextWindow
}

// SaveModelContextWindow persists a discovered context window for a model in the config. The write is
// best-effort: a row that will not land leaves the window undiscovered, and the next request probes
// again.
func (cs *ConfigStore) SaveModelContextWindow(modelName, providerURL string, contextWindow int) {
	if cs.ProvidersLocked() {
		// The row this writes is not read while the operator's file exists, so a discovered window belongs to
		// the file's author, not to this process.
		return
	}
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
