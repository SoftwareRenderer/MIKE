package exec

import (
	"math"
	"strings"
	"sync"
)

// promptCalibrationKey identifies one provider, model and effective interface.
// Request-shaping details belong to the request renderer, not to this key.
type promptCalibrationKey struct {
	providerURL   string
	model         string
	interfaceName string
}

func newPromptCalibrationKey(providerURL, model, interfaceName string) promptCalibrationKey {
	return promptCalibrationKey{
		providerURL:   strings.TrimRight(providerURL, "/"),
		model:         model,
		interfaceName: interfaceName,
	}
}

// promptCalibrator stores a process-local running-mean additive correction for each key.
type promptCalibrator struct {
	mu     sync.Mutex
	states map[promptCalibrationKey]*promptCalibrationState
}

type promptCalibrationState struct {
	count    int
	deltaSum float64
}

func newPromptCalibrator() *promptCalibrator {
	return &promptCalibrator{states: make(map[promptCalibrationKey]*promptCalibrationState)}
}

// Estimate applies the observed mean correction. It returns false when no usable calibration exists.
func (c *promptCalibrator) Estimate(key promptCalibrationKey, raw int) (int, bool) {
	if raw <= 0 {
		return raw, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[key]
	if state == nil {
		return raw, false
	}
	delta := int(math.Round(state.deltaSum / float64(state.count)))
	if projected := raw + delta; projected > 0 {
		return projected, true
	}
	// A non-positive projection would treat a known request as free; use the raw estimate instead.
	return raw, false
}

// Record adds one successful request's raw estimate and provider-reported prompt count.
func (c *promptCalibrator) Record(key promptCalibrationKey, raw, actual int) {
	if raw <= 0 || actual <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[key]
	if state == nil {
		state = new(promptCalibrationState)
		c.states[key] = state
	}
	state.count++
	state.deltaSum += float64(actual - raw)
}
