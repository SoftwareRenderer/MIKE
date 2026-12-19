package types

import (
	"encoding/json/v2"
	"strings"
	"testing"
)

// TestModelConfigWireNames is both halves of one contract: the names a stored model row is written
// with, and the fact that a field nobody set is absent rather than null. A rename leaves every existing
// config's pricing and sampler quietly empty; an unset field written as a value would read back as
// "zero" where it means "inherit the provider default".
func TestModelConfigWireNames(t *testing.T) {
	t.Run("a set field carries its stored name", func(t *testing.T) {
		inputP := 3.5
		outputP := 7.25
		cacheReadP := 1.0
		cacheWriteP := 2.5
		powerW := 420.0
		ctx := 32768
		temp := 0.7
		topP := 0.9
		topK := 40
		minP := 0.05
		freqPenalty := -1.5
		presPenalty := 0.25
		repPenalty := 1.1
		seed := 1234

		m := ModelConfig{
			Name:              "model-a",
			ReasoningEffort:   "high",
			ContextWindow:     &ctx,
			InputPrice:        &inputP,
			OutputPrice:       &outputP,
			CacheReadPrice:    &cacheReadP,
			CacheWritePrice:   &cacheWriteP,
			PowerConsumptionW: &powerW,
			Sampling: &ModelSampling{
				Temperature:       &temp,
				TopP:              &topP,
				TopK:              &topK,
				MinP:              &minP,
				FrequencyPenalty:  &freqPenalty,
				PresencePenalty:   &presPenalty,
				RepetitionPenalty: &repPenalty,
				Seed:              &seed,
			},
		}

		data, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		jsonStr := string(data)

		for _, key := range []string{
			`"name":"model-a"`,
			`"context_window":32768`,
			`"input_price":3.5`,
			`"output_price":7.25`,
			`"cache_read_price":1`,
			`"cache_write_price":2.5`,
			`"power_consumption_w":420`,
			`"sampling":{`,
			`"temperature":0.7`,
			`"top_p":0.9`,
			`"top_k":40`,
			`"min_p":0.05`,
			`"frequency_penalty":-1.5`,
			`"presence_penalty":0.25`,
			`"repetition_penalty":1.1`,
			`"seed":1234`,
		} {
			if !strings.Contains(jsonStr, key) {
				t.Fatalf("expected %s in JSON, got: %s", key, jsonStr)
			}
		}
	})

	t.Run("an unset field is omitted and reads back nil", func(t *testing.T) {
		m := ModelConfig{Name: "model-b", ReasoningEffort: "medium"}

		data, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		jsonStr := string(data)

		for _, key := range []string{
			"input_price", "output_price", "cache_read_price", "cache_write_price",
			"power_consumption_w", "context_window", "sampling",
		} {
			if strings.Contains(jsonStr, key) {
				t.Fatalf("expected %s to be omitted, got: %s", key, jsonStr)
			}
		}

		var out ModelConfig
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.InputPrice != nil || out.OutputPrice != nil || out.CacheReadPrice != nil ||
			out.CacheWritePrice != nil || out.PowerConsumptionW != nil || out.ContextWindow != nil ||
			out.Sampling != nil {
			t.Fatalf("expected all override fields nil, got: %+v", out)
		}
	})
}

// TestProviderUnmarshalNormalizesReasoningEffort: an empty effort and a plain model-name string
// list both normalize to "default".
func TestProviderUnmarshalNormalizesReasoningEffort(t *testing.T) {
	var p Provider
	data := `{"name":"p","url":"http://x/v1","concurrency":1,"models":[{"name":"a"},{"name":"b","reasoning_effort":""},{"name":"c","reasoning_effort":"default"}]}`
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, m := range p.Models {
		if m.ReasoningEffort != "default" {
			t.Errorf("model %s: expected default effort \"default\", got %q", m.Name, m.ReasoningEffort)
		}
	}

	// A plain model-name string list normalizes to the default level.
	var legacy Provider
	legacyData := `{"name":"p","url":"http://x/v1","concurrency":1,"models":["m1","m2"]}`
	if err := json.Unmarshal([]byte(legacyData), &legacy); err != nil {
		t.Fatalf("unmarshal legacy: %v", err)
	}
	for _, m := range legacy.Models {
		if m.ReasoningEffort != "default" {
			t.Errorf("legacy model %s: expected default effort \"default\", got %q", m.Name, m.ReasoningEffort)
		}
	}
}

// TestProviderInterfaceDefaultsToTheOpenAIWire pins the two spellings of the compatible wire, and the
// re-marshal: a save and a provider file both compare the marshaled bytes, so a decode that left the field
// empty would make one row read as two.
func TestProviderInterfaceDefaultsToTheOpenAIWire(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "absent", body: `{"url":"http://x/v1"}`, want: ProviderInterfaceOpenAI},
		{name: "empty", body: `{"url":"http://x/v1","interface":""}`, want: ProviderInterfaceOpenAI},
		{name: "openai stated", body: `{"url":"http://x/v1","interface":"openai"}`, want: ProviderInterfaceOpenAI},
		{name: "anthropic", body: `{"url":"https://api.anthropic.com/v1","interface":"anthropic"}`, want: ProviderInterfaceAnthropic},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p Provider
			if err := json.Unmarshal([]byte(tc.body), &p); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := p.EffectiveInterface(); got != tc.want {
				t.Errorf("EffectiveInterface() = %q, want %q", got, tc.want)
			}
			out, err := json.Marshal(p)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if want := `"interface":"` + tc.want + `"`; !strings.Contains(string(out), want) {
				t.Errorf("re-marshaled row %s does not state %s", out, want)
			}
		})
	}
}

// TestProviderUnmarshalAcceptsAProviderWithNoModelList: an agent extension's row carries no model
// list, so a provider whose `models` key is absent or null is a provider, not a malformed one.
func TestProviderUnmarshalAcceptsAProviderWithNoModelList(t *testing.T) {
	cases := []struct {
		name    string
		models  string
		wantN   int
		wantErr bool
	}{
		{name: "key absent", models: "", wantN: 0},
		{name: "null", models: `,"models":null`, wantN: 0},
		{name: "empty list", models: `,"models":[]`, wantN: 0},
		{name: "one model", models: `,"models":[{"name":"gpt"}]`, wantN: 1},
		{name: "names as strings", models: `,"models":["a","b"]`, wantN: 2},
		{name: "a bare string", models: `,"models":"gpt"`, wantErr: true},
		{name: "a model row nobody named", models: `,"models":[{"reasoning_effort":"low"}]`, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"name":"p1","kind":"agent","url":"agent://pi"` + tc.models + `}`
			var p Provider
			err := json.Unmarshal([]byte(body), &p)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("a %s model list was accepted; refusing it is what stops a typo reading as no models", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(p.Models) != tc.wantN {
				t.Errorf("models = %d, want %d", len(p.Models), tc.wantN)
			}

			// The config body is a list of providers; the row has to read back inside one.
			var list []Provider
			if err := json.Unmarshal([]byte("["+body+"]"), &list); err != nil {
				t.Fatalf("unmarshal as a config body: %v", err)
			}
			if len(list) != 1 || len(list[0].Models) != tc.wantN {
				t.Errorf("config body read back %d provider(s) with %d model(s)", len(list), len(list[0].Models))
			}
		})
	}
}
