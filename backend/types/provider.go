package types

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
)

// DefaultReasoningEffort applies to models without an explicit setting: server decides.
const DefaultReasoningEffort = "default"

// ProviderKind distinguishes between standard LLM providers and coding agents.
const (
	ProviderKindLLM   = "llm"
	ProviderKindAgent = "agent"
)

// ProviderInterface names the wire a request to an LLM provider is written in. These two are the whole
// set: a save or a provider file carrying anything else is refused.
const (
	// ProviderInterfaceOpenAI posts {base}/chat/completions; an absent Interface reads as this one.
	ProviderInterfaceOpenAI = "openai"
	// ProviderInterfaceAnthropic posts {base}/v1/messages.
	ProviderInterfaceAnthropic = "anthropic"
)

// ModelSampling holds a model's sampler overrides. A nil field is left out of the request body, so
// the provider samples its own way; the bounds on a typed value are judged where the row is saved.
type ModelSampling struct {
	Temperature       *float64 `json:"temperature,omitzero"`
	TopP              *float64 `json:"top_p,omitzero"`
	TopK              *int     `json:"top_k,omitzero"`
	MinP              *float64 `json:"min_p,omitzero"`
	FrequencyPenalty  *float64 `json:"frequency_penalty,omitzero"`
	PresencePenalty   *float64 `json:"presence_penalty,omitzero"`
	RepetitionPenalty *float64 `json:"repetition_penalty,omitzero"`
	Seed              *int     `json:"seed,omitzero"`
}

type ModelConfig struct {
	Name              string         `json:"name"`
	ReasoningEffort   string         `json:"reasoning_effort"`
	ContextWindow     *int           `json:"context_window,omitzero"`      // nil if not reported by LLM
	InputPrice        *float64       `json:"input_price,omitzero"`         // USD per 1M input (non-cached) tokens; nil = inherit provider default
	OutputPrice       *float64       `json:"output_price,omitzero"`        // USD per 1M output tokens; nil = inherit provider default
	CacheReadPrice    *float64       `json:"cache_read_price,omitzero"`    // USD per 1M cache-read tokens; nil = inherit provider default
	CacheWritePrice   *float64       `json:"cache_write_price,omitzero"`   // USD per 1M cache-write tokens; nil = inherit provider default
	PowerConsumptionW *float64       `json:"power_consumption_w,omitzero"` // Watts override; nil = inherit provider default
	Sampling          *ModelSampling `json:"sampling,omitzero"`            // nil = the model sends no sampler override at all
}

// Provider is a named LLM server preset with a list of available models.
type Provider struct {
	ID                    int           `json:"id"`   // stable identifier for LLM providers (agents use Name); URL stays editable
	Name                  string        `json:"name"` // agent provider name (manifest-derived); empty for LLM providers
	DisplayName           string        `json:"display_name"`
	Kind                  string        `json:"kind"`      // "llm" (default) or "agent"
	Interface             string        `json:"interface"` // "openai" (default) or "anthropic"; the wire a request is written in
	URL                   string        `json:"url"`
	APIKey                *string       `json:"api_key,omitzero"` // nil=preserve, ""=clear, value=set; encrypted in DB, masked in API responses
	Models                []ModelConfig `json:"models"`
	Concurrency           int           `json:"concurrency"`
	MaxRequestsPerSecond  int           `json:"max_requests_per_second"`    // 0 = unlimited; max new LLM request starts per second
	StreamIdleSeconds     int           `json:"stream_idle_seconds"`        // 0 = no ceiling: a provider that goes quiet mid-stream is waited out, not dropped
	AgentConfigDir        string        `json:"agent_config_dir,omitempty"` // optional host path override for the agent config dir; empty means use extension default
	InputPrice            float64       `json:"input_price"`                // USD per 1M input (non-cached) tokens
	OutputPrice           float64       `json:"output_price"`               // USD per 1M output tokens
	CacheReadPrice        float64       `json:"cache_read_price"`           // USD per 1M cache-read tokens
	CacheWritePrice       float64       `json:"cache_write_price"`          // USD per 1M cache-write tokens (overrides input_price when set)
	PowerConsumptionW     float64       `json:"power_consumption_w"`        // Watts
	ElectricityCostPerKwh float64       `json:"electricity_cost_per_kwh"`   // USD per kWh
}

// IsAgent reports whether this provider is a coding agent rather than a standard LLM: its kind
// is not the LLM kind.
func (p *Provider) IsAgent() bool {
	return p.EffectiveKind() != ProviderKindLLM
}

// EffectiveKind returns the provider kind; an empty Kind is the LLM kind.
func (p *Provider) EffectiveKind() string {
	if p.Kind == "" {
		return ProviderKindLLM
	}
	return p.Kind
}

// EffectiveInterface returns the wire protocol this provider is dialed on; an empty Interface is the
// OpenAI-compatible one.
func (p *Provider) EffectiveInterface() string {
	if p.Interface == "" {
		return ProviderInterfaceOpenAI
	}
	return p.Interface
}

// APIKeyValue returns the API key as a string; nil is the empty string.
func (p *Provider) APIKeyValue() string {
	if p.APIKey == nil {
		return ""
	}
	return *p.APIKey
}

// UnmarshalJSON decodes a Provider, accepting models either as []ModelConfig or as []string, taking an
// absent or null list as no models, and normalizing an empty Kind to "llm".
func (p *Provider) UnmarshalJSON(data []byte) error {
	type providerAlias Provider
	var raw struct {
		*providerAlias
		Models jsontext.Value `json:"models"`
	}
	raw.providerAlias = (*providerAlias)(p)

	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	// A Kind of "" is the LLM kind; a Kind of "pi" is the agent kind.
	if p.Kind == "" {
		p.Kind = ProviderKindLLM
	} else if p.Kind == "pi" {
		p.Kind = ProviderKindAgent
	}

	// Normalized here, so a stored row, a provider file row and a save all state the compatible wire the
	// same way.
	if p.Interface == "" {
		p.Interface = ProviderInterfaceOpenAI
	}

	// A provider with no model list is a provider that answers nothing: an agent extension's row
	// carries no models, and a hand-written file may leave the key out entirely. Only a value that is
	// neither list is a shape this cannot read.
	switch models := strings.TrimSpace(raw.Models.String()); models {
	case "", "null":
		return nil
	}

	var newModels []ModelConfig
	if err := json.Unmarshal(raw.Models, &newModels); err == nil && len(newModels) > 0 {
		if newModels[0].Name != "" {
			p.Models = newModels
			for i := range p.Models {
				if p.Models[i].ReasoningEffort == "" {
					p.Models[i].ReasoningEffort = DefaultReasoningEffort
				}
			}
			return nil
		}
	}

	var oldModels []string
	if err := json.Unmarshal(raw.Models, &oldModels); err == nil {
		p.Models = make([]ModelConfig, len(oldModels))
		for i, name := range oldModels {
			p.Models[i] = ModelConfig{Name: name, ReasoningEffort: DefaultReasoningEffort}
		}
		return nil
	}

	return errors.New("invalid models format")
}
