package exec

import (
	"sync"
	"testing"

	"mike/backend/types"
)

func TestPromptCalibratorFallbackAndCorrection(t *testing.T) {
	calibrator := newPromptCalibrator()
	key := newPromptCalibrationKey("http://provider/", "model", types.ProviderInterfaceOpenAI)
	if got, ok := calibrator.Estimate(key, 100); ok || got != 100 {
		t.Fatalf("uncalibrated Estimate = (%d, %v), want (100, false)", got, ok)
	}
	calibrator.Record(key, 100, 120)
	if got, ok := calibrator.Estimate(key, 100); !ok || got != 120 {
		t.Errorf("calibrated Estimate = (%d, %v), want (120, true)", got, ok)
	}
	if got, ok := calibrator.Estimate(key, 200); !ok || got != 220 {
		t.Errorf("correction was not applied to a new request: (%d, %v), want (220, true)", got, ok)
	}
}

func TestPromptCalibratorCorrectsOverestimate(t *testing.T) {
	calibrator := newPromptCalibrator()
	key := newPromptCalibrationKey("http://provider", "model", types.ProviderInterfaceOpenAI)
	calibrator.Record(key, 200, 160)
	if got, ok := calibrator.Estimate(key, 200); !ok || got != 160 {
		t.Errorf("overestimate correction = (%d, %v), want (160, true)", got, ok)
	}
	if got, ok := calibrator.Estimate(key, 20); ok || got != 20 {
		t.Errorf("non-positive correction must fall back to the raw estimate: (%d, %v), want (20, false)", got, ok)
	}
}

func TestPromptCalibratorKeyIsolation(t *testing.T) {
	calibrator := newPromptCalibrator()
	base := newPromptCalibrationKey("http://provider/", "model", types.ProviderInterfaceOpenAI)
	same := newPromptCalibrationKey("http://provider", "model", types.ProviderInterfaceOpenAI)
	if base != same {
		t.Fatalf("provider URL trailing slash changes the key: base=%+v same=%+v", base, same)
	}
	calibrator.Record(base, 100, 130)
	for name, key := range map[string]promptCalibrationKey{
		"provider":  newPromptCalibrationKey("http://other", "model", types.ProviderInterfaceOpenAI),
		"model":     newPromptCalibrationKey("http://provider", "other", types.ProviderInterfaceOpenAI),
		"interface": newPromptCalibrationKey("http://provider", "model", types.ProviderInterfaceAnthropic),
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := calibrator.Estimate(key, 100); ok || got != 100 {
				t.Errorf("Estimate = (%d, %v), want fallback (100, false)", got, ok)
			}
		})
	}
}

func TestPromptCalibratorIgnoresMissingUsage(t *testing.T) {
	calibrator := newPromptCalibrator()
	key := newPromptCalibrationKey("http://provider", "model", types.ProviderInterfaceOpenAI)
	for _, sample := range []struct {
		raw    int
		actual int
	}{
		{raw: 100, actual: 0},
		{raw: 0, actual: 100},
		{raw: -1, actual: 100},
	} {
		calibrator.Record(key, sample.raw, sample.actual)
	}
	if got, ok := calibrator.Estimate(key, 100); ok || got != 100 {
		t.Errorf("Estimate after ignored samples = (%d, %v), want fallback", got, ok)
	}
}

func TestPromptCalibratorConcurrentReadAndUpdate(t *testing.T) {
	calibrator := newPromptCalibrator()
	key := newPromptCalibrationKey("http://provider", "model", types.ProviderInterfaceOpenAI)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			calibrator.Record(key, 100, 120)
			calibrator.Estimate(key, 100)
		})
	}
	wg.Wait()
	if got, ok := calibrator.Estimate(key, 100); !ok || got != 120 {
		t.Errorf("Estimate after concurrent updates = (%d, %v), want (120, true)", got, ok)
	}
}
