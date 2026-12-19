package llama

// The Anthropic Messages wire: one POST to {base}/v1/messages, the credential and the API version in
// headers, the conversation written as content blocks, and a streaming answer of typed events. The request
// is assembled as a map, as the chat-completions one is. docs/llm-streaming.md → Provider Interfaces

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"mike/backend/httputil"
	"mike/backend/types"
	"mike/pkg/logging"
)

// anthropicVersion is the API version every Messages request names, and the shapes this file reads.
const anthropicVersion = "2023-06-01"

// The output budget, in tokens. Messages requires max_tokens, so this client must state a number: the
// floor is the largest every Claude model accepts, the ceiling the largest any does. A model asked for more
// than it can generate is refused, so a stated budget is only ever lowered.
const (
	anthropicOutputFloor   = 8192
	anthropicOutputCeiling = 64000
)

// AnthropicEndpoint composes the URL of one Messages resource — "messages", "models" — under a provider
// base URL. The one URL field serves both wires, so /v1 is added only where it is missing.
func AnthropicEndpoint(baseURL, resource string) string {
	base := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	return base + "/" + resource
}

// AnthropicHeaders are the headers a Messages request carries. A provider with no key gets the version
// alone: a gateway that authenticates in front of one is a normal deployment.
func AnthropicHeaders(apiKey string) map[string]string {
	headers := map[string]string{"anthropic-version": anthropicVersion}
	if apiKey != "" {
		headers["x-api-key"] = apiKey
	}
	return headers
}

// anthropicMaxTokens is the output budget of one call: what the executor measured from the model's window,
// or the floor when nothing was measured — a utility call, or a model with no reported window.
func (c *LlamaClient) anthropicMaxTokens() int {
	if c.outputBudget <= 0 {
		return anthropicOutputFloor
	}
	return min(c.outputBudget, anthropicOutputCeiling)
}

// anthropicThinkingBudget is the thinking budget an effort level asks for, and 0 for no thinking. A budget
// that is not below max_tokens is dropped rather than sent: this API refuses the request outright.
func anthropicThinkingBudget(effort string, maxTokens int) int {
	budget, ok := reasoningEffortTokens[strings.TrimSpace(effort)]
	if !ok || budget*2 > maxTokens {
		return 0
	}
	return budget
}

// anthropicRequest builds the body of one Messages call. tools is nil for a call that offers none.
func (c *LlamaClient) anthropicRequest(messages []types.ChatMessage, tools []types.ChatTool, stream bool, maxTokens int) map[string]any {
	turns, system := anthropicTurns(messages)
	reqBody := map[string]any{
		"model":      c.modelName,
		"messages":   turns,
		"max_tokens": maxTokens,
		"stream":     stream,
	}
	if system != "" {
		reqBody["system"] = system
	}
	if len(tools) > 0 {
		reqBody["tools"] = anthropicTools(tools)
		reqBody["tool_choice"] = map[string]any{"type": "auto"}
	}
	thinking := anthropicThinkingBudget(c.reasoningEffort, maxTokens)
	applyAnthropicSampling(reqBody, c.sampling, thinking > 0)
	if thinking > 0 {
		reqBody["thinking"] = map[string]any{"type": "enabled", "budget_tokens": thinking}
	}
	return reqBody
}

// applyAnthropicSampling adds the three sampler overrides Messages knows. The rest of the chat-completions
// vocabulary is left unsent rather than translated: an unknown field in this body is a refusal.
func applyAnthropicSampling(reqBody map[string]any, s *types.ModelSampling, thinking bool) {
	if s == nil {
		return
	}
	// Thinking pins temperature to 1, so an override of it is not sent alongside.
	if !thinking {
		putNumber(reqBody, "temperature", s.Temperature)
	}
	putNumber(reqBody, "top_p", s.TopP)
	putNumber(reqBody, "top_k", s.TopK)
}

// anthropicTurn is one turn of a Messages request: whose, and the content blocks it contributes.
type anthropicTurn struct {
	role   string
	blocks []any
}

// anthropicTurns renders the conversation as Messages turns and returns the system text hoisted out of it.
// Messages admits two roles, so a tool answer becomes a tool_result block, a leading run of system messages
// becomes the top-level system field, and any other role arrives as user text. Consecutive turns of one
// role merge into one. An assistant turn's reasoning is not sent back: this API takes a thinking block only
// with the signature it handed out.
func anthropicTurns(messages []types.ChatMessage) ([]any, string) {
	answered := make(map[string]bool)
	for _, m := range messages {
		if m.Role == "tool" && m.ToolCallID != "" {
			answered[m.ToolCallID] = true
		}
	}

	var merged []anthropicTurn
	push := func(t anthropicTurn) {
		if len(t.blocks) == 0 {
			return
		}
		if n := len(merged); n > 0 && merged[n-1].role == t.role {
			merged[n-1].blocks = append(merged[n-1].blocks, t.blocks...)
			return
		}
		merged = append(merged, t)
	}

	var systemParts []string
	leadingSystem := true
	for _, m := range messages {
		if leadingSystem && m.Role == "system" {
			if m.Content != "" {
				systemParts = append(systemParts, m.Content)
			}
			continue
		}
		leadingSystem = false
		push(anthropicMessage(m))
		if m.Role != "assistant" {
			continue
		}
		// An unanswered tool call still needs an answer, or the next turn replies to nothing.
		var owed []any
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || tc.Function.Name == "" || answered[tc.ID] {
				continue
			}
			logging.For(logging.LLM).Warnf("answered an unfinished tool call (tool_call_id=%s) so the request stays well-formed", tc.ID)
			owed = append(owed, toolResultBlock(tc.ID, noResultRecorded))
		}
		push(anthropicTurn{role: "user", blocks: owed})
	}

	turns := make([]any, 0, len(merged))
	for _, t := range merged {
		turns = append(turns, map[string]any{"role": t.role, "content": t.blocks})
	}
	return turns, strings.Join(systemParts, "\n\n")
}

// anthropicMessage converts one message into its turn. A message with no blocks is dropped by the caller:
// an empty content array is a refusal.
func anthropicMessage(m types.ChatMessage) anthropicTurn {
	switch m.Role {
	case "tool":
		if m.ToolCallID == "" {
			logging.For(logging.LLM).Warnf("dropped a tool answer that names no tool call")
			return anthropicTurn{}
		}
		return anthropicTurn{role: "user", blocks: []any{toolResultBlock(m.ToolCallID, m.Content)}}
	case "assistant":
		var blocks []any
		if m.Content != "" {
			blocks = append(blocks, anthropicTextBlock(m.Content))
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || tc.Function.Name == "" {
				logging.For(logging.LLM).Warnf("dropped a tool call with no id or name (id=%q name=%q)", tc.ID, tc.Function.Name)
				continue
			}
			blocks = append(blocks, map[string]any{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": toolCallInput(tc.Function.Name, tc.Function.Arguments),
			})
		}
		return anthropicTurn{role: "assistant", blocks: blocks}
	default:
		blocks := mapContentParts(m, anthropicTextBlock, func(src *types.ImageSource) any {
			return map[string]any{"type": "image", "source": map[string]any{
				"type":       "base64",
				"media_type": src.MediaType,
				"data":       src.Data,
			}}
		})
		if len(blocks) == 0 && m.Content != "" {
			blocks = []any{anthropicTextBlock(m.Content)}
		}
		return anthropicTurn{role: "user", blocks: blocks}
	}
}

func anthropicTextBlock(text string) any {
	return map[string]any{"type": "text", "text": text}
}

func toolResultBlock(toolUseID, content string) any {
	return map[string]any{"type": "tool_result", "tool_use_id": toolUseID, "content": content}
}

// toolCallInput is a replayed tool call's arguments as the object this wire wants. toolCallArguments
// already kept them valid JSON.
func toolCallInput(name, arguments string) any {
	var input map[string]any
	if err := json.Unmarshal([]byte(toolCallArguments(name, arguments)), &input); err != nil || input == nil {
		return map[string]any{}
	}
	return input
}

// anthropicTools renders the tool definitions: the schema itself under input_schema, with no
// {"type":"function"} envelope.
func anthropicTools(tools []types.ChatTool) []any {
	built := make([]any, 0, len(tools))
	for _, t := range tools {
		if t.Function == nil || t.Function.Name == "" {
			logging.For(logging.LLM).Warnf("dropped a tool definition with no function name")
			continue
		}
		schema := any(t.Function.Parameters)
		if len(t.Function.Parameters) == 0 {
			// A tool with no arguments still needs a schema to answer against.
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		built = append(built, map[string]any{
			"name":         t.Function.Name,
			"description":  t.Function.Description,
			"input_schema": schema,
		})
	}
	return built
}

// anthropicUsage is the token count a Messages response carries. input_tokens excludes what the cache
// served and what it took in, so the prompt total is the sum of the three input fields.
type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// merge folds one usage frame into the call's totals and says whether anything moved. Each frame states
// only its own half, and a count a frame leaves out is unstated, not zero.
func (u *anthropicUsage) merge(into *types.ChatUsage) bool {
	changed := false
	if u.InputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
		into.PromptTokens = u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		into.PromptTokensDetails.CachedTokens = u.CacheReadInputTokens
		changed = true
	}
	if u.OutputTokens > 0 {
		into.CompletionTokens = u.OutputTokens
		changed = true
	}
	return changed
}

// anthropicStreamError is a provider fault that arrived inside a 200: a Messages stream reports failure as
// an event, after the response headers were sent. It is the provider's fault, so the retry loop retries it.
type anthropicStreamError struct {
	kind    string // overloaded_error, authentication_error, …
	message string
}

func (e *anthropicStreamError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("anthropic stream error: %s", e.kind)
	}
	return fmt.Sprintf("anthropic stream error %s: %s", e.kind, e.message)
}

// anthropicEvent is one event of a Messages stream; only the fields the event's own type fills are present.
type anthropicEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicUsage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// chatStreamAnthropic sends one streaming Messages call and hands back the same chat frames the
// chat-completions reader emits. This API has no prompt-progress report: a slow prefill is announced by the
// silence clock instead.
func (c *LlamaClient) chatStreamAnthropic(ctx context.Context, messages []types.ChatMessage, tools []types.ChatTool, cb types.StreamCallback, onUsage types.UsageCallback) (*types.ChatUsage, error) {
	maxTokens := c.anthropicMaxTokens()
	reqBody := c.anthropicRequest(messages, tools, true, maxTokens)

	callStart := time.Now()
	body, err := c.postAnthropic(ctx, "messages", reqBody)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	var usage *types.ChatUsage
	var firstTokenTime time.Time
	var sawMessageStop, sawStop bool
	var dataFrames int
	scanner := streamScanner(body)
	watch := c.watchSilence(ctx, body)
	defer watch.stop()

	// spoke ends the current wait: any later silence is measured against the mid-response floor.
	spoke := func() {
		watch.token()
		if firstTokenTime.IsZero() {
			firstTokenTime = time.Now()
		}
	}
	announce := func(u *anthropicUsage) {
		if u == nil {
			return
		}
		if usage == nil {
			usage = &types.ChatUsage{}
		}
		if !u.merge(usage) || onUsage == nil {
			return
		}
		snapshot := *usage
		onUsage(&snapshot)
	}

	for scanner.Scan() {
		watch.touch()
		data, ok := anthropicData(scanner.Text())
		if !ok {
			continue
		}
		dataFrames++

		var ev anthropicEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "ping":
			continue
		case "error":
			kind, message := "error", ""
			if ev.Error != nil {
				kind, message = ev.Error.Type, ev.Error.Message
			}
			return usage, &anthropicStreamError{kind: kind, message: message}
		case "message_start":
			if ev.Message != nil {
				announce(ev.Message.Usage)
			}
		case "content_block_start":
			if ev.ContentBlock == nil || ev.ContentBlock.Type != "tool_use" {
				continue
			}
			// The id and name ride this frame alone: the accumulator appends a name, so repeating it on
			// every argument piece would spell the tool's name once per delta.
			spoke()
			cb(toolCallDelta(ev.Index, ev.ContentBlock.ID, ev.ContentBlock.Name, ""))
		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				if ev.Delta.Text == "" {
					continue
				}
				text := ev.Delta.Text
				spoke()
				cb(types.ChatChoice{Delta: types.ChatChoiceDelta{Content: &text}})
			case "thinking_delta":
				if ev.Delta.Thinking == "" {
					continue
				}
				think := ev.Delta.Thinking
				spoke()
				cb(types.ChatChoice{Delta: types.ChatChoiceDelta{ReasoningContent: &think}})
			case "input_json_delta":
				if ev.Delta.PartialJSON == "" {
					continue
				}
				spoke()
				cb(toolCallDelta(ev.Index, "", "", ev.Delta.PartialJSON))
			}
		case "message_delta":
			announce(ev.Usage)
			if ev.Delta == nil || ev.Delta.StopReason == "" {
				continue
			}
			sawStop = true
			cb(types.ChatChoice{FinishReason: anthropicStopReason(ev.Delta.StopReason)})
		case "message_stop":
			sawMessageStop = true
		}
	}

	if err := watch.result(); err != nil {
		return usage, err
	}
	if err := scanner.Err(); err != nil {
		return usage, err
	}
	if !sawMessageStop && !sawStop {
		return usage, fmt.Errorf("%w: %d frame(s) read", ErrStreamAborted, dataFrames)
	}
	return finishUsage(usage, callStart, firstTokenTime), nil
}

// toolCallDelta is one streamed tool-call piece, on the content-block index the provider opened it on —
// the index the accumulator merges by, so a text block and a tool block never merge into one call.
func toolCallDelta(index int, id, name, arguments string) types.ChatChoice {
	var call types.ChatToolCall
	call.Index = index
	call.ID = id
	call.Type = "function"
	call.Function.Name = name
	call.Function.Arguments = arguments
	return types.ChatChoice{Delta: types.ChatChoiceDelta{ToolCalls: []types.ChatToolCall{call}}}
}

// anthropicStopReason maps a Messages stop_reason onto the finish reasons the loop detector reads.
func anthropicStopReason(reason string) string {
	switch reason {
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	default:
		return "stop"
	}
}

// anthropicData returns the payload of one SSE line, and whether it carried one. The event: lines name the
// frame the payload already names, so they are unread.
func anthropicData(line string) (string, bool) {
	data, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return "", false
	}
	data = strings.TrimSpace(data)
	return data, data != ""
}

// chatCompletionAnthropic sends one non-streaming Messages call, the shape the utility turns take.
func (c *LlamaClient) chatCompletionAnthropic(ctx context.Context, messages []types.ChatMessage, opts *ChatCompletionOptions) (*types.ChatUsage, string, error) {
	maxTokens := c.anthropicMaxTokens()
	if opts != nil && opts.MaxTokens != nil && *opts.MaxTokens > 0 {
		maxTokens = *opts.MaxTokens // a deliberate cap, as on the other wire
	}
	reqBody := c.anthropicRequest(messages, nil, false, maxTokens)

	callStart := time.Now()
	body, err := c.postAnthropic(ctx, "messages", reqBody)
	if err != nil {
		return nil, "", err
	}
	defer body.Close()

	payload, err := httputil.ReadUpstream(body)
	if err != nil {
		return nil, "", fmt.Errorf("read response: %w", err)
	}

	var answer struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage *anthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(payload, &answer); err != nil {
		return nil, "", fmt.Errorf("decode response: %w", err)
	}

	var usage *types.ChatUsage
	if answer.Usage != nil {
		usage = &types.ChatUsage{}
		answer.Usage.merge(usage)
	}

	// A thinking block is the model's own working and never comes back; a turn that spent its whole budget
	// thinking answers with no text.
	var text strings.Builder
	for _, block := range answer.Content {
		if block.Type != "text" || block.Text == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteByte('\n')
		}
		text.WriteString(block.Text)
	}
	return finishUsage(usage, callStart, time.Time{}), strings.TrimSpace(text.String()), nil
}
