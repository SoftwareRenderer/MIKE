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
	"mike/backend/types"
)

// TestConnectionRequest is the body of POST /api/config/test-connection.
type TestConnectionRequest struct {
	LlamaServerURL string `json:"llama_server_url"`
	ModelName      string `json:"model_name"`
	APIKey         string `json:"api_key"`
}

// TestConnectionResponse is the result of one connection test.
type TestConnectionResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// TestConnection sends a minimal chat request to the LLM server and returns the result.
func (cs *ConfigStore) TestConnection(req TestConnectionRequest) TestConnectionResponse {
	baseURL := strings.TrimRight(req.LlamaServerURL, "/")
	url := baseURL + "/chat/completions"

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
		if headers, _, ok := cs.llmAdapter.Adapt(baseURL, model, "", reqBody); ok {
			adapterHeaders = headers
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
	if req.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+req.APIKey)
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

// ResolveAPIKey returns the API key an outbound call uses: the provided one, or the stored key when
// the client sends the masked placeholder or nothing. It is the second of the two places a stored key
// is opened; the other is `GetProviderAPIKey()`.
func (cs *ConfigStore) ResolveAPIKey(serverURL string, providedKey string) string {
	if providedKey != "" && providedKey != maskedAPIKey {
		return providedKey
	}
	return cs.GetProviderAPIKey(serverURL)
}

// HandleTestConnection handles POST /api/config/test-connection.
func (cs *ConfigStore) HandleTestConnection(w http.ResponseWriter, r *http.Request) {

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

	result := cs.TestConnection(req)
	// A failed test is a result, not a fault: the status stays 200 and the message carries the reason.
	httputil.JSONResponse(w, http.StatusOK, result)
}

// FetchModelsRequest is the body for POST /api/config/fetch-models.
type FetchModelsRequest struct {
	LlamaServerURL string `json:"llama_server_url"`
	APIKey         string `json:"api_key"`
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

// FetchModels calls GET {url}/v1/models on an OpenAI-compatible endpoint and returns the model list.
func (cs *ConfigStore) FetchModels(req FetchModelsRequest) FetchModelsResponse {
	baseURL := strings.TrimRight(req.LlamaServerURL, "/")
	url := baseURL + "/models"

	client := httputil.NewClient(60 * time.Second)
	httpReq, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return FetchModelsResponse{Models: nil, Error: fmt.Sprintf("Failed to build request: %v", err)}
	}
	if req.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+req.APIKey)
	}
	// Provider adaptation covers headers only: /models sends no request body.
	if cs.llmAdapter != nil {
		if headers, _, ok := cs.llmAdapter.Adapt(baseURL, "", "", map[string]any{}); ok {
			for k, v := range headers {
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

	// The OpenAI-compatible shape: { "object": "list", "data": [{ "id": "model-name", ... }] }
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

// GetModelReasoningEffort returns the reasoning effort stored for a model name across all providers,
// or types.DefaultReasoningEffort when the model is absent or names none.
func (cs *ConfigStore) GetModelReasoningEffort(modelName string) string {
	cfg, err := cs.GetConfig()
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

// GetProviderIDByURL returns the provider's stable ID as a string for a server URL, or "" when none
// matches. It records the provider on a token row.
func (cs *ConfigStore) GetProviderIDByURL(serverURL string) string {
	p := cs.ResolveProviderByURL(serverURL)
	if p == nil || p.ID == 0 {
		return ""
	}
	return strconv.Itoa(p.ID)
}

// ResolveProviderByURL returns a copy of the provider matching a server URL, or nil when none matches.
func (cs *ConfigStore) ResolveProviderByURL(serverURL string) *types.Provider {
	cfg, err := cs.GetConfig()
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
	cfg, err := cs.GetConfig()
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

// ResolveProviderPricing returns the effective price per 1M tokens in USD for a provider and model.
// A model override wins over the provider default, and cache_write replaces input_price for non-cached
// input. An agent or unknown provider answers zero.
func ResolveProviderPricing(p *types.Provider, modelName string) (inputRate, cacheReadRate, outputRate float64) {
	if p == nil || p.EffectiveKind() != types.ProviderKindLLM {
		return 0, 0, 0
	}
	inputRate = p.InputPrice
	cacheReadRate = p.CacheReadPrice
	outputRate = p.OutputPrice
	cacheWrite := p.CacheWritePrice
	for i := range p.Models {
		m := &p.Models[i]
		if m.Name != modelName {
			continue
		}
		if m.InputPrice != nil {
			inputRate = *m.InputPrice
		}
		if m.CacheReadPrice != nil {
			cacheReadRate = *m.CacheReadPrice
		}
		if m.OutputPrice != nil {
			outputRate = *m.OutputPrice
		}
		if m.CacheWritePrice != nil {
			cacheWrite = *m.CacheWritePrice
		}
		break
	}
	if cacheWrite > 0 {
		inputRate = cacheWrite
	}
	return inputRate, cacheReadRate, outputRate
}

// EstimateCallCost returns the API cost in USD of one LLM call from its token usage. It answers 0 when
// the provider has no per-token pricing, is an agent provider (which reports its own cost), is unknown,
// or usage is nil.
func (cs *ConfigStore) EstimateCallCost(serverURL, modelName string, usage *types.ChatUsage) float64 {
	if usage == nil {
		return 0
	}
	inputRate, cacheReadRate, outputRate := ResolveProviderPricing(cs.ResolveProviderByURL(serverURL), modelName)
	if inputRate <= 0 && cacheReadRate <= 0 && outputRate <= 0 {
		return 0
	}
	cached := usage.PromptTokensDetails.CachedTokens
	nonCachedInput := max(usage.PromptTokens-cached, 0)
	return (float64(nonCachedInput)*inputRate +
		float64(cached)*cacheReadRate +
		float64(usage.CompletionTokens)*outputRate) / 1_000_000
}

// validateProviderPricing refuses a negative price, power or electricity figure rather than clamping it:
// a negative would subtract from a task's and a project's total, and the operator would learn that from a
// number instead of a message. It names the provider, the model and the field, because a model override is
// where the typo usually sits. An override nobody typed is nil and never refused.
func validateProviderPricing(providers []types.Provider) error {
	negative := func(row, field string, value float64) error {
		if value >= 0 {
			return nil
		}
		return fmt.Errorf("%w: %s: %s must be 0 or more, got %s", ErrInvalidConfig, row, field, trimNum(value))
	}
	for _, p := range providers {
		row := pricingRowLabel(p, "")
		for _, f := range []struct {
			name  string
			value float64
		}{
			{"input_price", p.InputPrice},
			{"output_price", p.OutputPrice},
			{"cache_read_price", p.CacheReadPrice},
			{"cache_write_price", p.CacheWritePrice},
			{"power_consumption_w", p.PowerConsumptionW},
			{"electricity_cost_per_kwh", p.ElectricityCostPerKwh},
		} {
			if err := negative(row, f.name, f.value); err != nil {
				return err
			}
		}
		for _, m := range p.Models {
			modelRow := pricingRowLabel(p, m.Name)
			for _, f := range []struct {
				name  string
				value *float64
			}{
				{"input_price", m.InputPrice},
				{"output_price", m.OutputPrice},
				{"cache_read_price", m.CacheReadPrice},
				{"cache_write_price", m.CacheWritePrice},
				{"power_consumption_w", m.PowerConsumptionW},
			} {
				if f.value == nil {
					continue
				}
				if err := negative(modelRow, f.name, *f.value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// pricingRowLabel identifies the row a price belongs to: the provider by name, or by URL when it has no
// name, and the model when the figure is a model override.
func pricingRowLabel(p types.Provider, modelName string) string {
	owner := strings.TrimSpace(p.Name)
	if owner == "" {
		owner = p.URL
	}
	if modelName == "" {
		return fmt.Sprintf("provider %q", owner)
	}
	return fmt.Sprintf("provider %q model %q", owner, modelName)
}

// GetWorkerTarget returns the URL and model of the configured worker pair, for a task that names no
// pair of its own. ok is false when no provider answers the reference or the pair names no model; an
// agent provider's model is its own name.
func (cs *ConfigStore) GetWorkerTarget() (serverURL, model string, ok bool) {
	cfg, err := cs.GetConfig()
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

// GetUtility returns the configured utility provider name and model.
func (cs *ConfigStore) GetUtility() (providerName, model string) {
	cfg, err := cs.GetConfig()
	if err != nil {
		return "", ""
	}
	return cfg.UtilityProvider, cfg.UtilityModel
}

// providerInt returns the matching provider's value from get, or def when no provider matches (a server
// URL compared without its trailing slash) or the value is below 1. A failed GetConfig also answers def.
func (cs *ConfigStore) providerInt(serverURL string, get func(p types.Provider) int, def int) int {
	cfg, err := cs.GetConfig()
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
	cfg, err := cs.GetConfig()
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

// GetProviderConcurrency returns the concurrency limit of the provider matching a server URL. The
// minimum of 1 answers when no provider matches or the value is unset.
func (cs *ConfigStore) GetProviderConcurrency(serverURL string) int {
	return cs.providerInt(serverURL, func(p types.Provider) int { return p.Concurrency }, 1)
}

// GetProviderMaxRequestsPerSecond returns the highest new-request-start rate, in requests per second,
// of the provider matching a server URL. Zero (unlimited) answers when no provider matches or the value
// is unset or invalid.
func (cs *ConfigStore) GetProviderMaxRequestsPerSecond(serverURL string) int {
	return cs.providerInt(serverURL, func(p types.Provider) int { return p.MaxRequestsPerSecond }, 0)
}

// GetProviderStreamIdle returns how long one response may stay silent before MIKE ends it, for the
// provider matching a server URL. Zero, the unset default, means no ceiling: silence is reported and
// waited out, because a provider that generates constrained output can hold thousands of tokens behind
// a silent minute and then finish normally.
func (cs *ConfigStore) GetProviderStreamIdle(serverURL string) time.Duration {
	return time.Duration(cs.providerInt(serverURL, func(p types.Provider) int { return p.StreamIdleSeconds }, 0)) * time.Second
}

// IsAgentProvider reports whether the provider matching a server URL is an agent (a non-llm kind). An
// agent:// URL answers true, and a server URL no provider matches answers false.
func (cs *ConfigStore) IsAgentProvider(serverURL string) bool {
	if types.IsAgentURL(serverURL) {
		return true
	}
	cfg, err := cs.GetConfig()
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

// GetModelContextWindow returns the context window stored for a model name and provider URL, or nil
// when the server never reported one.
func (cs *ConfigStore) GetModelContextWindow(modelName, providerURL string) *int {
	m, ok := cs.providerModel(modelName, providerURL)
	if !ok {
		return nil
	}
	return m.ContextWindow
}
