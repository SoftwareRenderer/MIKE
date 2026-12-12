package config

import (
	"errors"
	"math"
	"strings"
	"testing"

	"mike/backend/types"
)

// TestEstimateCallCost prices one call from the usage the provider reported: the provider's rates, a
// model's own rates over them, and cache_write_price standing in for input_price on the uncached part.
// Where there is no price to apply it answers zero and invents nothing — an unpriced provider, a
// provider that is not an LLM (they report their own cost through session stats), a provider the config
// does not hold, and a call that reported no usage all cost nothing to say so.
func TestEstimateCallCost(t *testing.T) {
	usage := func(prompt, completion, cached int) *types.ChatUsage {
		u := &types.ChatUsage{PromptTokens: prompt, CompletionTokens: completion}
		u.PromptTokensDetails.CachedTokens = cached
		return u
	}

	for _, tc := range []struct {
		name      string
		providers []types.Provider
		url       string
		model     string
		usage     *types.ChatUsage
		want      float64
	}{
		{
			name:      "no per-token pricing",
			providers: oneProvider(types.Provider{}),
			url:       "http://llm:8010/v1",
			model:     "model-a",
			usage:     usage(1000, 500, 0),
			want:      0,
		},
		{
			name:      "the provider's rates",
			providers: oneProvider(types.Provider{InputPrice: 1.0, CacheReadPrice: 0.1, OutputPrice: 2.0}),
			url:       "http://llm:8010/v1",
			model:     "model-a",
			// (800 non-cached * $1.0 + 200 cached * $0.1 + 500 output * $2.0) / 1M
			usage: usage(1000, 500, 200),
			want:  (800*1.0 + 200*0.1 + 500*2.0) / 1_000_000,
		},
		{
			name: "the model's own rates win",
			providers: oneProvider(types.Provider{
				InputPrice: 1.0, OutputPrice: 2.0,
				Models: []types.ModelConfig{{Name: "pricey", InputPrice: new(5.0), OutputPrice: new(10.0)}},
			}),
			url:   "http://llm:8010/v1",
			model: "pricey",
			// (1000 * $5.0 + 300 * $10.0) / 1M
			usage: usage(1000, 300, 0),
			want:  (1000*5.0 + 300*10.0) / 1_000_000,
		},
		{
			name: "another model of that provider falls back to the provider's rates",
			providers: oneProvider(types.Provider{
				InputPrice: 1.0, OutputPrice: 2.0,
				Models: []types.ModelConfig{{Name: "pricey", InputPrice: new(5.0), OutputPrice: new(10.0)}},
			}),
			url:   "http://llm:8010/v1",
			model: "other-model",
			usage: usage(1000, 300, 0),
			want:  (1000*1.0 + 300*2.0) / 1_000_000,
		},
		{
			name:      "cache_write_price replaces input_price for the uncached part",
			providers: oneProvider(types.Provider{InputPrice: 1.0, CacheWritePrice: 0.5}),
			url:       "http://llm:8010/v1",
			model:     "model-a",
			usage:     usage(1000, 0, 0),
			want:      1000 * 0.5 / 1_000_000,
		},
		{
			name: "an agent provider reports its own cost",
			providers: func() []types.Provider {
				p := types.Provider{Name: "pi", Kind: types.ProviderKindAgent, URL: "agent://pi", Concurrency: 1,
					InputPrice: 1.0, OutputPrice: 2.0}
				return []types.Provider{p}
			}(),
			url:   "agent://pi",
			model: "pi",
			usage: usage(1000, 500, 0),
			want:  0,
		},
		{
			name:      "a provider the config does not hold",
			providers: oneProvider(types.Provider{InputPrice: 1.0}),
			url:       "http://unknown:9999/v1",
			model:     "model-a",
			usage:     usage(1000, 500, 0),
			want:      0,
		},
		{
			name:      "no usage reported",
			providers: oneProvider(types.Provider{InputPrice: 1.0}),
			url:       "http://llm:8010/v1",
			model:     "model-a",
			usage:     nil,
			want:      0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := testConfigStore(t)
			if err := cs.UpdateConfig(&types.Config{Providers: tc.providers}); err != nil {
				t.Fatalf("update config: %v", err)
			}
			if got := cs.EstimateCallCost(tc.url, tc.model, tc.usage); math.Abs(got-tc.want) > 1e-12 {
				t.Errorf("EstimateCallCost(%q, %q) = %v, want %v", tc.url, tc.model, got, tc.want)
			}
		})
	}
}

// oneProvider is a stored LLM provider row with the fields a pricing lookup needs filled in, so a test
// states only the rates it is about.
func oneProvider(p types.Provider) []types.Provider {
	p.Kind = types.ProviderKindLLM
	p.URL = "http://llm:8010/v1"
	p.Concurrency = 1
	if p.Models == nil {
		p.Models = []types.ModelConfig{{Name: "model-a"}}
	}
	return []types.Provider{p}
}

// TestUpdateConfigRefusesNegativePrices is the gate in front of the estimate: a negative rate would
// subtract from a task's and a project's total, so the save is refused and names the row and the field
// instead of clamping the number. Zero is a price: it says the model is free, the same reading an
// unpriced model gets.
func TestUpdateConfigRefusesNegativePrices(t *testing.T) {
	neg := -0.5
	modelPrice := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		name      string
		providers []types.Provider
		wantField string
	}{
		{"provider input_price", oneProvider(types.Provider{InputPrice: -1}), "input_price"},
		{"provider output_price", oneProvider(types.Provider{OutputPrice: -1}), "output_price"},
		{"provider cache_read_price", oneProvider(types.Provider{CacheReadPrice: -1}), "cache_read_price"},
		{"provider cache_write_price", oneProvider(types.Provider{CacheWritePrice: -1}), "cache_write_price"},
		{"provider power_consumption_w", oneProvider(types.Provider{PowerConsumptionW: -1}), "power_consumption_w"},
		{"provider electricity_cost_per_kwh", oneProvider(types.Provider{ElectricityCostPerKwh: -0.1}), "electricity_cost_per_kwh"},
		{"model input_price", oneProvider(types.Provider{Models: []types.ModelConfig{{Name: "model-a", InputPrice: modelPrice(-1)}}}), "input_price"},
		{"model output_price", oneProvider(types.Provider{Models: []types.ModelConfig{{Name: "model-a", OutputPrice: modelPrice(-1)}}}), "output_price"},
		{"model cache_read_price", oneProvider(types.Provider{Models: []types.ModelConfig{{Name: "model-a", CacheReadPrice: modelPrice(-1)}}}), "cache_read_price"},
		{"model cache_write_price", oneProvider(types.Provider{Models: []types.ModelConfig{{Name: "model-a", CacheWritePrice: modelPrice(-1)}}}), "cache_write_price"},
		{"model power_consumption_w", oneProvider(types.Provider{Models: []types.ModelConfig{{Name: "model-a", PowerConsumptionW: modelPrice(-1)}}}), "power_consumption_w"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := testConfigStore(t)
			err := cs.UpdateConfig(&types.Config{Providers: tc.providers})
			if err == nil {
				t.Fatalf("%s = -1 was accepted; a negative price would subtract from the estimate", tc.name)
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("error = %v, want one wrapping ErrInvalidConfig", err)
			}
			if !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("error %q does not name the field %q", err, tc.wantField)
			}
			// The row is what the operator reads the mistake off, so the label has to be in the message.
			if !strings.Contains(err.Error(), "llm:8010") {
				t.Fatalf("error %q does not name the provider it refuses", err)
			}
		})
	}

	t.Run("a refused save leaves the config as it was", func(t *testing.T) {
		cs := testConfigStore(t)
		good := oneProvider(types.Provider{InputPrice: 1.0, OutputPrice: 2.0})
		if err := cs.UpdateConfig(&types.Config{Providers: good}); err != nil {
			t.Fatalf("seed config: %v", err)
		}
		bad := oneProvider(types.Provider{InputPrice: 1.0, OutputPrice: neg})
		if err := cs.UpdateConfig(&types.Config{Providers: bad}); err == nil {
			t.Fatal("a negative output_price was accepted")
		}
		cfg, err := cs.GetConfig()
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		if len(cfg.Providers) != 1 || cfg.Providers[0].OutputPrice != 2.0 {
			t.Fatalf("the refused save changed the stored providers: %+v", cfg.Providers)
		}
	})

	t.Run("zero is a price", func(t *testing.T) {
		cs := testConfigStore(t)
		free := oneProvider(types.Provider{InputPrice: 0, OutputPrice: 0, CacheReadPrice: 0, CacheWritePrice: 0})
		if err := cs.UpdateConfig(&types.Config{Providers: free}); err != nil {
			t.Fatalf("a free model was refused: %v", err)
		}
	})
}
