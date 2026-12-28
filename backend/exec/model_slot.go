package exec

import (
	"context"
	"sync"

	"mike/backend/config"
	"mike/backend/llama"
	"mike/backend/types"
)

// newLlamaClient builds a client for one provider: its wire, its silence policy, and the model's sampler
// overrides and output budget.
func (te *TaskExecutor) newLlamaClient(serverURL, modelName, reasoningEffort, apiKey string, silence *streamSilenceWatcher) *llama.LlamaClient {
	client := llama.NewLlamaClient(serverURL, modelName, reasoningEffort, apiKey)
	client.SetAdapter(te.llmAdapter)
	client.SetSilencePolicy(te.configStore.ProviderStreamIdle(serverURL), silence.onWait())
	client.SetSampling(te.configStore.ModelSampling(modelName, serverURL))
	client.SetInterface(te.configStore.ProviderInterface(serverURL))
	client.SetOutputBudget(outputBudget(te.configStore, modelName, serverURL))
	return client
}

// outputBudget returns the answer reserve for a reported model window.
func outputBudget(cfg *config.ConfigStore, modelName, serverURL string) int {
	window := cfg.ModelContextWindow(modelName, serverURL)
	if window == nil || *window <= 0 {
		return 0
	}
	return promptReserve(*window, cfg.AutoSummarizeThreshold())
}

// modelConfig holds the model and provider an executor uses, which a running turn may change.
type modelConfig struct {
	mu        sync.Mutex
	serverURL string
	modelName string
}

func (mc *modelConfig) get() (string, string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	return mc.serverURL, mc.modelName
}

func (mc *modelConfig) set(serverURL, modelName string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.serverURL = serverURL
	mc.modelName = modelName
}

// ChatCompletionOpts carries optional parameters for ChatCompletion.
type ChatCompletionOpts struct {
	MaxTokens       *int   // MaxTokens caps the response. nil = server default (no cap).
	ReasoningEffort string // effort override; "" = "off" (no provider lookup)
}

// utilityTarget resolves the configured Utility provider and model, falling back to the task's own
// values when unset. ok reports whether the Utility pair was used.
func (te *TaskExecutor) utilityTarget(task *types.Task) (serverURL, model string, ok bool) {
	providerName, utilModel := te.configStore.Utility()
	if providerName != "" {
		if p := te.configStore.ResolveProvider(providerName); p != nil {
			return p.URL, utilModel, true
		}
	}
	return task.LlamaServerURL, task.ModelName, false
}

// ResolveUtilityTarget returns the URL and model for utility-type LLM calls, routed through the Utility
// provider and model with the task's own pair as fallback.
func (te *TaskExecutor) ResolveUtilityTarget(task *types.Task) (serverURL, model string) {
	serverURL, model, _ = te.utilityTarget(task)
	return serverURL, model
}

// ChatCompletion sends one non-streaming chat request through the concurrency gate.
func (te *TaskExecutor) ChatCompletion(ctx context.Context, serverURL, modelName string, messages []types.ChatMessage, opts *ChatCompletionOpts) (*types.ChatUsage, string, error) {
	reasoningEffort := "off"
	var llamaOpts *llama.ChatCompletionOptions
	if opts != nil {
		if opts.ReasoningEffort != "" {
			reasoningEffort = opts.ReasoningEffort
		}
		llamaOpts = &llama.ChatCompletionOptions{
			MaxTokens: opts.MaxTokens,
		}
	}
	apiKey := te.configStore.ProviderAPIKey(serverURL)
	client := te.newLlamaClient(serverURL, modelName, reasoningEffort, apiKey, nil)
	estimator := te.requestEstimatorForClient(client, serverURL, modelName, nil, false)
	var usage *types.ChatUsage
	var text string
	err := te.RunWithGate(ctx, serverURL, func() error {
		var err error
		usage, text, err = client.ChatCompletion(ctx, messages, llamaOpts)
		if err == nil {
			estimator.record(messages, usage)
		}
		return err
	})
	return usage, text, err
}

// StreamCompletion sends one streaming chat request through the concurrency gate. The caller passes
// messages and receives tokens through the callback; queue management stays out of view. It uses the same
// provider concurrency limits as ChatCompletion.
func (te *TaskExecutor) StreamCompletion(ctx context.Context, serverURL, modelName string, messages []types.ChatMessage, cb types.StreamCallback, onProgress types.PromptProgressCallback) (*types.ChatUsage, error) {
	apiKey := te.configStore.ProviderAPIKey(serverURL)
	client := te.newLlamaClient(serverURL, modelName, "off", apiKey, nil)
	estimator := te.requestEstimatorForClient(client, serverURL, modelName, nil, true)
	var usage *types.ChatUsage
	err := te.RunWithGate(ctx, serverURL, func() error {
		var err error
		// onUsage nil: the only caller streams tokens and ignores usage.
		usage, err = client.ChatStream(ctx, messages, nil, cb, onProgress, nil)
		if err == nil {
			estimator.record(messages, usage)
		}
		return err
	})
	return usage, err
}
