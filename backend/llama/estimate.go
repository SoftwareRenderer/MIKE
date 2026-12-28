package llama

import (
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strings"

	"mike/backend/types"
)

// estimateTextTokens estimates tokens from words and bytes. It is not a tokenizer.
func estimateTextTokens(text string) int {
	byWords := int(float64(len(estimateWordRE.FindAllString(text, -1))) * estimateTokensPerWord)
	if byBytes := len(text) / estimateMinBytesPerToken; byBytes > byWords {
		return byBytes
	}
	return byWords
}

var estimateWordRE = regexp.MustCompile(`\S+`)

const (
	estimateMinBytesPerToken = 4
	estimateTokensPerWord    = 1.3
)

// EstimatePromptTokens estimates the provider's prompt token count for the
// prompt-bearing part of the outbound request. It uses the same message and
// tool rendering as the sender, including provider adaptations, but makes no
// network request. Response-only fields are excluded. Image payloads are not
// priced as base64 text; their provider-specific cost is left to calibration.
func (c *LlamaClient) EstimatePromptTokens(messages []types.ChatMessage, tools []types.ChatTool, stream bool) (int, error) {
	var reqBody map[string]any
	if c.iface == types.ProviderInterfaceAnthropic {
		reqBody = c.anthropicRequest(messages, tools, stream, c.anthropicMaxTokens())
	} else {
		reqBody = c.openAIRequest(messages, tools, stream, 0)
		c.applyAdapter(reqBody)
	}
	return estimatePromptBody(reqBody)
}

func (c *LlamaClient) openAIRequest(messages []types.ChatMessage, tools []types.ChatTool, stream bool, maxTokens int) map[string]any {
	reqBody := map[string]any{
		"model":       c.modelName,
		"messages":    requestMessages(messages),
		"stream":      stream,
		"tool_choice": "none",
	}
	if stream {
		reqBody["return_progress"] = true
		// vLLM omits stream usage unless this option is set; llama.cpp accepts it.
		reqBody["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(tools) > 0 {
		reqBody["tools"] = tools
		reqBody["tool_choice"] = "auto"
	}
	if maxTokens > 0 {
		reqBody["max_tokens"] = maxTokens
	}
	applyReasoningParams(reqBody, c.reasoningEffort)
	applySamplingParams(reqBody, c.sampling)
	return reqBody
}

// responseOnlyFields control generation or transport, not the prompt the provider tokenizes.
var responseOnlyFields = map[string]struct{}{
	"stream":                 {},
	"stream_options":         {},
	"return_progress":        {},
	"max_tokens":             {},
	"temperature":            {},
	"top_p":                  {},
	"top_k":                  {},
	"min_p":                  {},
	"frequency_penalty":      {},
	"presence_penalty":       {},
	"repetition_penalty":     {},
	"seed":                   {},
	"thinking":               {},
	"thinking_budget_tokens": {},
}

func estimatePromptBody(body map[string]any) (int, error) {
	payload := make(map[string]any, len(body))
	for key, value := range body {
		if _, responseOnly := responseOnlyFields[key]; responseOnly {
			continue
		}
		payload[key] = value
	}

	data, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return 0, fmt.Errorf("marshal prompt payload: %w", err)
	}
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		return 0, fmt.Errorf("decode prompt payload: %w", err)
	}
	stripImagePayloads(generic)
	data, err = json.Marshal(generic, json.Deterministic(true))
	if err != nil {
		return 0, fmt.Errorf("marshal prompt payload without image data: %w", err)
	}
	return estimateTextTokens(string(data)), nil
}

// stripImagePayloads removes base64 image data while retaining the request framing.
func stripImagePayloads(value any) {
	switch value := value.(type) {
	case map[string]any:
		if value["type"] == "image_url" {
			if image, ok := value["image_url"].(map[string]any); ok {
				if url, ok := image["url"].(string); ok {
					image["url"] = stripBase64DataURL(url)
				}
			}
		}
		if value["type"] == "image" {
			if source, ok := value["source"].(map[string]any); ok {
				source["data"] = ""
			}
		}
		for _, child := range value {
			stripImagePayloads(child)
		}
	case []any:
		for _, child := range value {
			stripImagePayloads(child)
		}
	}
}

func stripBase64DataURL(url string) string {
	prefix, _, found := strings.Cut(url, ";base64,")
	if !found {
		return url
	}
	return prefix + ";base64,"
}
