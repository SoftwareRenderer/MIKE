package exec

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"mike/backend/llama"
	"mike/backend/types"
)

func TestFitRequestRejectsKnownWindowWithoutUser(t *testing.T) {
	te, setup, lc := gateSetup(t, 1000)
	lc.usage = nil
	lc.reportedPrompt = 0
	lc.messages = []types.ChatMessage{{Role: "system", Content: "system only"}}

	sent, err := te.fitRequestToWindowChecked(setup, lc, "test-model")
	if !errors.Is(err, errRequestDoesNotFit) {
		t.Fatalf("fitRequestToWindowChecked() error = %v, want errRequestDoesNotFit", err)
	}
	if sent != nil {
		t.Fatalf("an unfitted request was returned: %+v", sent)
	}
}

func TestLoopRequestEstimatorUsesEffectiveInterface(t *testing.T) {
	te, setup, lc := gateSetup(t, 1000)
	client := te.newLlamaClient(setup.serverURL, setup.modelName, "off", "", nil)
	client.SetInterface(types.ProviderInterfaceAnthropic)
	lc.client = client

	estimator := te.loopRequestEstimator(setup, lc, true)
	want := newPromptCalibrationKey(setup.serverURL, setup.modelName, types.ProviderInterfaceAnthropic)
	if estimator.key != want {
		t.Errorf("calibration key = %+v, want effective-interface key %+v", estimator.key, want)
	}
}

func TestRequestSplitMeasuredKeepsHistoryBelowRequest(t *testing.T) {
	client := llama.NewLlamaClient("http://provider", "test-model", "off", "")
	messages := convWith(trimRow{id: "call-1", name: types.ToolReadFile, output: "x"})
	measure := func(candidate []types.ChatMessage) (int, error) {
		return client.EstimatePromptTokens(candidate, nil, false)
	}

	total, history, err := requestSplitMeasured(messages, measure)
	if err != nil {
		t.Fatalf("requestSplitMeasured: %v", err)
	}
	if history > total {
		t.Errorf("history estimate = %d exceeds request estimate %d; the renderer invented tool output", history, total)
	}
}

func TestCompletionCalibrationUsesObservedUsage(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "non-streaming"
		if streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			te, _, _ := gateSetup(t, 1000)
			messages := []types.ChatMessage{{Role: "user", Content: "hello"}}
			const actualPromptTokens = 12345
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var request struct {
					Stream bool `json:"stream"`
				}
				_ = json.Unmarshal(raw, &request)
				if calls.Add(1) == 1 {
					if request.Stream {
						// Usage without a terminal frame is a failed attempt. Its usage must not
						// become a calibration sample.
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12345,\"completion_tokens\":1}}\n\n")
						return
					}
					http.Error(w, "failed attempt", http.StatusInternalServerError)
					return
				}
				if request.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12345,\"completion_tokens\":1}}\n\n")
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"ok\"}}],\"usage\":{\"prompt_tokens\":12345,\"completion_tokens\":1}}")
			}))
			t.Cleanup(server.Close)

			client := te.newLlamaClient(server.URL, "test-model", "off", "", nil)
			estimator := te.requestEstimatorForClient(client, server.URL, "test-model", nil, streaming)
			raw, _, err := estimator.measure(messages)
			if err != nil {
				t.Fatalf("measure before calls: %v", err)
			}

			if streaming {
				_, err = te.StreamCompletion(t.Context(), server.URL, "test-model", messages, func(types.ChatChoice) {}, nil)
			} else {
				_, _, err = te.ChatCompletion(t.Context(), server.URL, "test-model", messages, nil)
			}
			if err == nil {
				t.Fatal("the first call succeeded, want a failed attempt")
			}
			if got, ok := te.calibration.Estimate(estimator.key, raw); ok || got != raw {
				t.Fatalf("failed call changed calibration: Estimate = (%d, %v), want fallback (%d, false)", got, ok, raw)
			}

			if streaming {
				_, err = te.StreamCompletion(t.Context(), server.URL, "test-model", messages, func(types.ChatChoice) {}, nil)
			} else {
				_, _, err = te.ChatCompletion(t.Context(), server.URL, "test-model", messages, nil)
			}
			if err != nil {
				t.Fatalf("successful call: %v", err)
			}
			_, projected, err := estimator.measure(messages)
			if err != nil {
				t.Fatalf("measure after successful call: %v", err)
			}
			if projected != actualPromptTokens {
				t.Errorf("calibrated second estimate = %d, want observed prompt usage %d (raw %d)", projected, actualPromptTokens, raw)
			}
		})
	}
}
