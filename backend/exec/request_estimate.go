package exec

import (
	"mike/backend/llama"
	"mike/backend/types"
)

// requestEstimator combines the provider's actual request renderer with process-local calibration.
type requestEstimator struct {
	client     *llama.LlamaClient
	tools      []types.ChatTool
	key        promptCalibrationKey
	calibrator *promptCalibrator
	stream     bool
}

// measure returns the raw request estimate and its calibrated projection. Without a client, it uses
// the message-text fallback.
func (e requestEstimator) measure(messages []types.ChatMessage) (raw, projected int, err error) {
	if e.client == nil {
		raw = estimatePromptTokens(messages)
		return raw, raw, nil
	}
	raw, err = e.client.EstimatePromptTokens(messages, e.tools, e.stream)
	if err != nil {
		return 0, 0, err
	}
	projected = raw
	if e.calibrator != nil {
		if calibrated, ok := e.calibrator.Estimate(e.key, raw); ok {
			projected = calibrated
		}
	}
	return raw, projected, nil
}

func (e requestEstimator) measureProjected(messages []types.ChatMessage) (int, error) {
	_, projected, err := e.measure(messages)
	return projected, err
}

// record learns from one successful completion.
func (e requestEstimator) record(messages []types.ChatMessage, usage *types.ChatUsage) {
	if e.client == nil || e.calibrator == nil || usage == nil || usage.PromptTokens <= 0 {
		return
	}
	raw, _, err := e.measure(messages)
	if err != nil {
		return
	}
	e.calibrator.Record(e.key, raw, usage.PromptTokens)
}

// correction returns the positive difference between the provider's last prompt count and the
// projected request before its latest answer.
func (e requestEstimator) correction(lc *loopContext) int {
	if lc == nil {
		return 0
	}
	if e.client == nil {
		return max(reportedConversation(lc)-conversationTokens(buildLLMContext(lc.messages)), 0)
	}
	counted, last := reportedPromptBoundary(lc)
	if counted <= 0 {
		return 0
	}
	before, err := e.measureProjected(buildLLMContext(lc.messages[:last]))
	if err != nil {
		return 0
	}
	return max(counted-before, 0)
}

func (te *TaskExecutor) loopRequestEstimator(setup *taskExecSetup, lc *loopContext, stream bool) requestEstimator {
	if lc == nil || lc.client == nil {
		return requestEstimator{}
	}
	var serverURL, modelName string
	if lc.mc != nil {
		serverURL, modelName = lc.mc.get()
	}
	if (serverURL == "" || modelName == "") && setup != nil {
		serverURL, modelName = setup.serverURL, setup.modelName
	}
	return te.requestEstimatorForClient(lc.client, serverURL, modelName, lc.tools, stream)
}

func (te *TaskExecutor) requestEstimatorFor(serverURL, modelName, reasoningEffort string, tools []types.ChatTool, stream bool) requestEstimator {
	if serverURL == "" || modelName == "" || te.configStore == nil {
		return requestEstimator{}
	}
	client := te.newLlamaClient(serverURL, modelName, reasoningEffort, te.configStore.ProviderAPIKey(serverURL), nil)
	return te.requestEstimatorForClient(client, serverURL, modelName, tools, stream)
}

func (te *TaskExecutor) requestEstimatorForClient(client *llama.LlamaClient, serverURL, modelName string, tools []types.ChatTool, stream bool) requestEstimator {
	if client == nil || serverURL == "" || modelName == "" || te.calibration == nil {
		return requestEstimator{}
	}
	return requestEstimator{
		client:     client,
		tools:      tools,
		key:        newPromptCalibrationKey(serverURL, modelName, client.Interface()),
		calibrator: te.calibration,
		stream:     stream,
	}
}
