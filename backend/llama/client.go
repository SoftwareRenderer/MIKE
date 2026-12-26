// Package llama is how MIKE talks to an LLM provider. One client speaks the two wires a provider row
// names: the OpenAI-compatible chat-completions request, and the Anthropic Messages request in
// anthropic.go. SetInterface chooses between them, and both hand back the same chat frames, usage, silence
// notices and LlamaError, so nothing downstream of a call knows which one it read.
// docs/llm-streaming.md → Provider Interfaces.
package llama

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"mike/backend/httputil"
	"mike/backend/llmadapter"
	"mike/backend/types"
	"mike/pkg/logging"
)

// LlamaError is one non-200 answer from a llama.cpp-compatible server. It carries the status code and
// any Retry-After header, so a caller can back off for the interval the provider asked for.
type LlamaError struct {
	StatusCode int
	RetryAfter time.Duration // 0 when the server did not send a Retry-After header
	Body       string
}

// Error renders the status, the body and any Retry-After as one line.
func (e *LlamaError) Error() string {
	return fmt.Sprintf("llama error %d: %s", e.StatusCode, e.Body)
}

// IsRateLimit reports whether this error is a 429 Too Many Requests response.
func (e *LlamaError) IsRateLimit() bool {
	return e.StatusCode == http.StatusTooManyRequests
}

// IsRequestRejected reports a 4xx that blames the request itself, so a retry with the same body cannot
// succeed. A timeout and a rate limit are the provider's, not the request's.
func (e *LlamaError) IsRequestRejected() bool {
	return e.StatusCode >= 400 && e.StatusCode < 500 &&
		e.StatusCode != http.StatusRequestTimeout && e.StatusCode != http.StatusTooManyRequests
}

// IsContextWindowExceeded reports whether a request refusal has error.param == "input_tokens".
func (e *LlamaError) IsContextWindowExceeded() bool {
	if !e.IsRequestRejected() {
		return false
	}
	var payload struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(e.Body), &payload) != nil {
		return false
	}
	return payload.Error.Param == "input_tokens"
}

// ErrStreamAborted says the stream ended before its terminal frame (`data: [DONE]`) or a final finish
// reason.
var ErrStreamAborted = errors.New("llama stream ended before completion")

// errorBody reads the response body, or the read failure when the body cannot be read.
func errorBody(resp *http.Response) string {
	body, err := httputil.ReadUpstream(resp.Body)
	if err != nil {
		return err.Error()
	}
	return string(body)
}

// newLlamaError builds a LlamaError from a non-200 response, parsing the
// Retry-After header (integer-seconds or HTTP-date form) when present.
func newLlamaError(statusCode int, header http.Header, body string) *LlamaError {
	return &LlamaError{
		StatusCode: statusCode,
		RetryAfter: parseRetryAfter(header.Get("Retry-After")),
		Body:       body,
	}
}

// parseRetryAfter parses a Retry-After header value into a duration.
// It returns 0 when the value is empty or unparseable.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// reasoningEffortTokens is the thinking budget per effort level. "none", "off" and "default" send none.
var reasoningEffortTokens = map[string]int{
	"low":    512,
	"medium": 2048,
	"high":   8192,
}

// applyReasoningParams sets the request fields one effort level asks for.
func applyReasoningParams(reqBody map[string]any, effort string) {
	effort = strings.TrimSpace(effort)
	switch effort {
	case "", "default":
		// The provider decides.
	case "none", "off":
		reqBody["thinking_budget_tokens"] = 0
		reqBody["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	default:
		if budget, ok := reasoningEffortTokens[effort]; ok {
			reqBody["thinking_budget_tokens"] = budget
		}
		reqBody["reasoning_control"] = true
		reqBody["reasoning_effort"] = effort
	}
}

// applySamplingParams adds a model's sampler overrides to the request body. A nil field is omitted, so
// the provider answers with its own default.
func applySamplingParams(reqBody map[string]any, s *types.ModelSampling) {
	if s == nil {
		return
	}
	putNumber(reqBody, "temperature", s.Temperature)
	putNumber(reqBody, "top_p", s.TopP)
	putNumber(reqBody, "top_k", s.TopK)
	putNumber(reqBody, "min_p", s.MinP)
	putNumber(reqBody, "frequency_penalty", s.FrequencyPenalty)
	putNumber(reqBody, "presence_penalty", s.PresencePenalty)
	putNumber(reqBody, "repetition_penalty", s.RepetitionPenalty)
	putNumber(reqBody, "seed", s.Seed)
}

func putNumber[T float64 | int](reqBody map[string]any, key string, v *T) {
	if v != nil {
		reqBody[key] = *v
	}
}

// Silence phases name where an open stream is silent: before the first token, during prompt processing,
// or between tokens.
const (
	StreamPhaseFirstToken  = "first_token"
	StreamPhaseMidResponse = "mid_response"
)

// The shortest silence that earns a progress report. These are notice thresholds, not deadlines.
const (
	streamNoticeFirstToken  = 15 * time.Second // a cold prefill of 74k tokens measures ~10s
	streamNoticeMidResponse = 30 * time.Second // longer than any gap between two tokens
	streamWaitTick          = time.Second      // the clock's resolution; the caller throttles
)

// SilenceCallback runs repeatedly while a stream stays silent past the notice threshold.
type SilenceCallback func(silent time.Duration, phase string)

// ErrStreamSilent says a stream stayed silent past the configured ceiling. It is not a connection
// failure.
type ErrStreamSilent struct {
	Silent time.Duration
	Phase  string // StreamPhaseFirstToken or StreamPhaseMidResponse
}

func (e *ErrStreamSilent) Error() string {
	if e.Phase == StreamPhaseFirstToken {
		return fmt.Sprintf("the provider sent nothing for %s", e.Silent.Round(time.Second))
	}
	return fmt.Sprintf("the provider sent nothing for %s after streaming a response", e.Silent.Round(time.Second))
}

// streamScanner is the line reader both wires read a provider's event stream with. One line is one event,
// and a single tool call's arguments can exceed a default buffer.
func streamScanner(body io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(body)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)
	return scanner
}

// silenceWatch is the clock one LLM call runs against, beside whichever reader is drawing the stream.
// Silence is measured from the last line the reader took; only a configured ceiling ends the call.
type silenceWatch struct {
	lastByte  atomic.Int64
	streaming atomic.Bool // a token has arrived, so the phase is mid-response
	silenced  atomic.Pointer[ErrStreamSilent]
	done      chan struct{}
}

// watchSilence starts that clock over body. Closing body when ctx is given up is the only way a reader
// parked on a silent provider returns. Call touch for every line read and token when the first output
// arrives; call stop when the reader is done.
func (c *LlamaClient) watchSilence(ctx context.Context, body io.ReadCloser) *silenceWatch {
	w := &silenceWatch{done: make(chan struct{})}
	w.lastByte.Store(time.Now().UnixNano())

	go func() {
		<-ctx.Done()
		body.Close()
	}()

	go func() {
		noticeFirst, noticeMid, tick := c.noticeFirstTok, c.noticeMidResp, c.waitTick
		if noticeFirst == 0 {
			noticeFirst = streamNoticeFirstToken
		}
		if noticeMid == 0 {
			noticeMid = streamNoticeMidResponse
		}
		if tick == 0 {
			tick = streamWaitTick
		}
		timer := time.NewTicker(tick)
		defer timer.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-timer.C:
			}
			silent := time.Since(time.Unix(0, w.lastByte.Load()))
			notice, phase := noticeFirst, StreamPhaseFirstToken
			if w.streaming.Load() {
				notice, phase = noticeMid, StreamPhaseMidResponse
			}
			// The ceiling stands on its own: a caller who set one below the notice floor still
			// gets the stream ended, and one above it still gets the notices first.
			if c.ceiling > 0 && silent >= c.ceiling {
				w.silenced.Store(&ErrStreamSilent{Silent: silent, Phase: phase})
				_ = body.Close()
				return
			}
			if silent >= notice && c.onWait != nil {
				c.onWait(silent, phase)
			}
		}
	}()
	return w
}

// touch says the provider sent something.
func (w *silenceWatch) touch() { w.lastByte.Store(time.Now().UnixNano()) }

// token says the answer has started, so a later silence is measured against the mid-response floor.
func (w *silenceWatch) token() { w.streaming.Store(true) }

// result is ErrStreamSilent when the ceiling ended the call, and nil otherwise.
func (w *silenceWatch) result() error {
	if e := w.silenced.Load(); e != nil {
		return e
	}
	return nil
}

// stop ends the clock's goroutine.
func (w *silenceWatch) stop() { close(w.done) }

// LlamaClient handles communication with one LLM provider, on whichever of the two wires its row names.
type LlamaClient struct {
	baseURL         string
	modelName       string
	reasoningEffort string
	apiKey          string
	httpClient      *http.Client
	sampling        *types.ModelSampling // the model's sampler overrides; nil sends none of them
	ceiling         time.Duration        // 0: silence alone never ends a stream
	onWait          SilenceCallback      // nil: silence is not reported
	noticeFirstTok  time.Duration        // 0 means streamNoticeFirstToken
	noticeMidResp   time.Duration        // 0 means streamNoticeMidResponse
	waitTick        time.Duration        // 0 means streamWaitTick
	adapter         *llmadapter.Adapter
	iface           string // types.ProviderInterfaceOpenAI or ProviderInterfaceAnthropic
	outputBudget    int    // tokens the answer may take; 0 lets the Messages lane choose its floor
}

// SetSampling sets the sampler overrides. A nil value sends none, and the provider uses its defaults.
func (c *LlamaClient) SetSampling(s *types.ModelSampling) {
	c.sampling = s
}

// SetInterface chooses the wire this client writes requests in. Anything but the Anthropic value is the
// OpenAI-compatible one, which is what a client built for an endpoint the config cannot see must assume.
func (c *LlamaClient) SetInterface(iface string) {
	c.iface = iface
}

// SetOutputBudget states how many tokens the answer may take. Messages requires a number where the
// chat-completions wire is sent none; a client given none sends the floor every Claude model accepts.
func (c *LlamaClient) SetOutputBudget(tokens int) {
	c.outputBudget = tokens
}

// SetSilencePolicy sets silence reporting and its ceiling. onWait runs periodically during silence, and
// a non-zero ceiling ends the request with ErrStreamSilent once it passes.
func (c *LlamaClient) SetSilencePolicy(ceiling time.Duration, onWait SilenceCallback) {
	c.ceiling = ceiling
	c.onWait = onWait
}

// SetAdapter sets the provider adaptation from an llm extension. A matching mapping runs after the
// standard request fields are set, so it may rewrite or remove them. A nil adapter sends the request
// unchanged.
func (c *LlamaClient) SetAdapter(a *llmadapter.Adapter) {
	c.adapter = a
}

// postChat sends one chat request with the auth header and the headers the provider mapping asked for.
// The mapping runs first, because it rewrites the body that is then marshalled.
func (c *LlamaClient) postChat(ctx context.Context, reqBody map[string]any) (*http.Response, error) {
	return c.post(ctx, c.baseURL+"/chat/completions", reqBody, c.setAuthHeader, c.applyAdapter(reqBody))
}

// postAnthropic sends one Messages request to resource and hands back its body; a non-200 answers as a
// LlamaError carrying the provider's own reason. A provider mapping contributes its headers only: its body
// rules rewrite a chat-completions body, which Messages would refuse for a field it does not know.
func (c *LlamaClient) postAnthropic(ctx context.Context, resource string, reqBody map[string]any) (io.ReadCloser, error) {
	var headers map[string]string
	if c.adapter != nil {
		if h, match, ok := c.adapter.Headers(c.baseURL, c.modelName, c.reasoningEffort); ok {
			headers = h
			logging.For(logging.LLM).Infof("request adapted for provider %s (mapping %s)", c.baseURL, match)
		}
	}
	resp, err := c.post(ctx, AnthropicEndpoint(c.baseURL, resource), reqBody, c.setAnthropicAuth, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, newLlamaError(resp.StatusCode, resp.Header, errorBody(resp))
	}
	return resp.Body, nil
}

// setAnthropicAuth writes this wire's credential headers.
func (c *LlamaClient) setAnthropicAuth(req *http.Request) {
	for k, v := range AnthropicHeaders(c.apiKey) {
		req.Header.Set(k, v)
	}
}

// post marshals reqBody and sends it to url. setAuth writes the credential headers of the wire being
// written, and addHeaders carries what a provider mapping asked for.
func (c *LlamaClient) post(ctx context.Context, url string, reqBody map[string]any, setAuth func(*http.Request), addHeaders map[string]string) (*http.Response, error) {
	// The JSON must be deterministic, or an inference provider's KV cache is invalidated
	data, err := json.Marshal(reqBody, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	setAuth(req)
	for k, v := range addHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post to llama: %w", err)
	}
	return resp, nil
}

// applyAdapter applies the matched provider mapping to reqBody in place and returns the headers to add.
// It answers nil when no mapping matches.
func (c *LlamaClient) applyAdapter(reqBody map[string]any) map[string]string {
	if c.adapter == nil {
		return nil
	}
	headers, match, ok := c.adapter.Adapt(c.baseURL, c.modelName, c.reasoningEffort, reqBody)
	if !ok {
		return nil
	}
	logging.For(logging.LLM).Infof("request adapted for provider %s (mapping %s)", c.baseURL, match)
	return headers
}

// NewLlamaClient builds a client for one provider base URL.
func NewLlamaClient(baseURL, modelName, reasoningEffort, apiKey string) *LlamaClient {
	if reasoningEffort == "" {
		reasoningEffort = types.DefaultReasoningEffort
	}
	return &LlamaClient{
		baseURL:         strings.TrimRight(baseURL, "/"),
		modelName:       modelName,
		reasoningEffort: reasoningEffort,
		apiKey:          apiKey,
		httpClient:      httputil.NewStreamClient(), // a streaming completion is not bounded by a wall-clock timeout
	}
}

// setAuthHeader sets the Authorization header on a request if an API key is configured.
func (c *LlamaClient) setAuthHeader(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
}

const noResultRecorded = "No result was recorded for this tool call: the run ended before it finished."

// toAPIMessage renders one ChatMessage in the form the provider's API takes. `requestMessages()` holds
// the rule that spans messages: a tool call needs its answer.
func toAPIMessage(m types.ChatMessage) map[string]any {
	// An advisory is an environment note the model must see that no person typed
	role := m.Role
	if role == "advisory" {
		role = "user"
	}
	result := map[string]any{
		"role": role,
	}
	if parts := apiContentParts(m); len(parts) > 0 {
		result["content"] = parts
	} else {
		result["content"] = m.Content
	}
	if calls := apiToolCalls(m); len(calls) > 0 {
		result["tool_calls"] = calls
	}
	if m.ToolCallID != "" {
		result["tool_call_id"] = m.ToolCallID
	}
	if m.Role == "assistant" && m.ReasoningContent != "" {
		result["reasoning_content"] = m.ReasoningContent
	}
	return result
}

// mapContentParts walks a message's content parts, handing each text part and each image part to the
// builder for the wire being written. A part that is neither is reported once, here.
func mapContentParts(m types.ChatMessage, text func(string) any, image func(*types.ImageSource) any) []any {
	if len(m.ContentParts) == 0 {
		return nil
	}
	parts := make([]any, 0, len(m.ContentParts))
	for i, p := range m.ContentParts {
		switch {
		case p.Type == "text":
			parts = append(parts, text(p.Text))
		case p.ImageSource != nil && p.ImageSource.Data != "":
			parts = append(parts, image(p.ImageSource))
		default:
			logging.For(logging.LLM).Warnf("dropped content part %d of a %s message: neither text nor an image with data", i, m.Role)
		}
	}
	return parts
}

// apiContentParts builds the multi-modal content array in the OpenAI shape.
func apiContentParts(m types.ChatMessage) []any {
	return mapContentParts(m,
		func(s string) any { return map[string]any{"type": "text", "text": s} },
		func(src *types.ImageSource) any {
			return map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": "data:" + src.MediaType + ";base64," + src.Data},
			}
		})
}

// apiToolCalls builds an assistant message's tool calls. Arguments that are not valid JSON become an
// empty object `{}`.
func apiToolCalls(m types.ChatMessage) []map[string]any {
	var calls []map[string]any
	for _, tc := range m.ToolCalls {
		if tc.ID == "" || tc.Function.Name == "" {
			logging.For(logging.LLM).Warnf("dropped a tool call with no id or name (id=%q name=%q)", tc.ID, tc.Function.Name)
			continue
		}
		args := toolCallArguments(tc.Function.Name, tc.Function.Arguments)
		calls = append(calls, map[string]any{
			"id":       tc.ID,
			"type":     "function",
			"function": map[string]any{"name": tc.Function.Name, "arguments": args},
		})
	}
	return calls
}

// toolCallArguments is a tool call's arguments as either wire sends them; arguments that are not a JSON
// object become an empty object.
func toolCallArguments(name, arguments string) string {
	var probe map[string]any
	if json.Unmarshal([]byte(arguments), &probe) != nil {
		logging.For(logging.LLM).Warnf("tool call %s carries %d bytes of arguments that are not a JSON object; sending {} in their place", name, len(arguments))
		return "{}"
	}
	return arguments
}

// requestMessages parses a tool call's arguments to render the chat template
func requestMessages(messages []types.ChatMessage) []map[string]any {
	converted := make([]map[string]any, len(messages))
	answered := make(map[string]bool)
	for i, m := range messages {
		converted[i] = toAPIMessage(m)
		if m.Role == "tool" && m.ToolCallID != "" {
			answered[m.ToolCallID] = true
		}
	}

	result := make([]map[string]any, 0, len(messages))
	for i, m := range messages {
		if m.Role == "tool" && m.ToolCallID == "" {
			logging.For(logging.LLM).Warnf("dropped a tool answer that names no tool call")
			continue
		}
		result = append(result, converted[i])
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || tc.Function.Name == "" || answered[tc.ID] {
				continue
			}
			logging.For(logging.LLM).Warnf("answered an unfinished tool call (tool_call_id=%s) so the request stays well-formed", tc.ID)
			result = append(result, map[string]any{
				"role": "tool", "content": noResultRecorded, "tool_call_id": tc.ID,
			})
		}
	}
	return result
}

// hasUserMessage reports whether the message list contains at least one user
// message. Some chat templates raise an error for system-only requests.
func hasUserMessage(messages []types.ChatMessage) bool {
	for _, m := range messages {
		if m.Role == "user" {
			return true
		}
	}
	return false
}

// ChatStream sends one chat request and reads the answer as it arrives. cb sees each delta, onProgress
// each prompt-processing frame, and onUsage, which may be nil, sees an in-flight usage snapshot whenever
// it changes; see types.UsageCallback.
func (c *LlamaClient) ChatStream(ctx context.Context, messages []types.ChatMessage, tools []types.ChatTool, cb types.StreamCallback, onProgress types.PromptProgressCallback, onUsage types.UsageCallback) (*types.ChatUsage, error) {
	if c.baseURL == "" {
		return nil, errors.New("llama server URL not configured")
	}
	if !hasUserMessage(messages) {
		return nil, errors.New("no user message in chat request; chat templates require at least one")
	}
	if c.iface == types.ProviderInterfaceAnthropic {
		return c.chatStreamAnthropic(ctx, messages, tools, cb, onUsage)
	}
	return c.chatStreamOpenAI(ctx, messages, tools, cb, onProgress, onUsage)
}

func (c *LlamaClient) chatStreamOpenAI(ctx context.Context, messages []types.ChatMessage, tools []types.ChatTool, cb types.StreamCallback, onProgress types.PromptProgressCallback, onUsage types.UsageCallback) (*types.ChatUsage, error) {
	reqBody := map[string]any{
		"model":           c.modelName,
		"messages":        requestMessages(messages),
		"stream":          true,
		"return_progress": true,
		// Without this, vLLM omits usage from the stream and all token
		// stats for the turn are lost. llama.cpp accepts it too (additive).
		"stream_options": map[string]any{"include_usage": true},
	}
	if len(tools) > 0 {
		reqBody["tools"] = tools
		reqBody["tool_choice"] = "auto"
	} else {
		reqBody["tool_choice"] = "none"
	}
	applyReasoningParams(reqBody, c.reasoningEffort)
	applySamplingParams(reqBody, c.sampling)

	callStart := time.Now()
	resp, err := c.postChat(ctx, reqBody)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, newLlamaError(resp.StatusCode, resp.Header, errorBody(resp))
	}

	var usage *types.ChatUsage
	var metrics *types.VllmMetrics
	var usageChanged bool // usage or timings updated on this frame
	var firstTokenTime time.Time
	var sawDone, sawFinish bool
	var dataFrames int
	scanner := streamScanner(resp.Body)
	watch := c.watchSilence(ctx, resp.Body)
	defer watch.stop()

	for scanner.Scan() {
		line := scanner.Text()
		watch.touch()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			sawDone = true
			break
		}
		dataFrames++

		var cr types.ChatResponse
		if err := json.Unmarshal([]byte(data), &cr); err != nil {
			continue
		}

		if cr.Usage != nil {
			usage = cr.Usage
			usageChanged = true
		}
		// vLLM's equivalent of timings; applied after the stream ends.
		if cr.Metrics != nil {
			metrics = cr.Metrics
		}
		// Timings is the count llama.cpp reports on every frame: PredictedN is cumulative, so a frame
		// mid-stream already carries the completion count the stats event needs.
		if cr.Timings != nil {
			if usage == nil {
				usage = &types.ChatUsage{}
			}
			usage.PromptTokens = cr.Timings.PromptN + cr.Timings.CacheN
			usage.CompletionTokens = cr.Timings.PredictedN
			usage.PromptTokensDetails.CachedTokens = cr.Timings.CacheN
			usage.PromptMs = int64(cr.Timings.PromptMs)
			usage.PredictedMs = int64(cr.Timings.PredictedMs)
			usageChanged = true
		}
		// Hand out a copy: usage is mutated in place across frames.
		if usageChanged && onUsage != nil && usage != nil {
			snapshot := *usage
			onUsage(&snapshot)
		}
		// Forward prompt processing progress (from llama.cpp return_progress).
		// Sent once per frame, before choices, so caller can emit before first token.
		if cr.PromptProgress != nil && onProgress != nil {
			onProgress(*cr.PromptProgress)
		}

		for i := range cr.Choices {
			if cr.Choices[i].FinishReason != "" {
				sawFinish = true
			}
			normalizeReasoning(&cr.Choices[i])
			if hasContent(cr.Choices[i]) {
				watch.token()
				if firstTokenTime.IsZero() {
					firstTokenTime = time.Now()
				}
			}
			cb(cr.Choices[i])
		}
	}

	if e := watch.result(); e != nil {
		return usage, e
	}

	if err := scanner.Err(); err != nil {
		return usage, err
	}
	if !sawDone && !sawFinish {
		return usage, fmt.Errorf("%w: %d frame(s) read", ErrStreamAborted, dataFrames)
	}

	// Fill missing timings: provider metrics first, then the wall clock.
	if usage != nil && metrics != nil {
		// == 0 guards keep timings priority when a server sends both.
		if usage.PromptMs == 0 {
			usage.PromptMs = int64(metrics.TimeToFirstTokenMs)
		}
		if usage.PredictedMs == 0 {
			usage.PredictedMs = int64(metrics.GenerationTimeMs)
		}
	}
	return finishUsage(usage, callStart, firstTokenTime), nil
}

// finishUsage fills the two timings a provider never reported and says what the call cost. A stream's
// prompt phase ends at its first token; a non-streaming call leaves no such mark, so its wall clock is
// split by what each side costs — a generated token takes about five times what a processed one does.
func finishUsage(usage *types.ChatUsage, callStart, firstTokenTime time.Time) *types.ChatUsage {
	if usage == nil {
		logging.For(logging.LLM).Info("no usage data received")
		return nil
	}
	if !firstTokenTime.IsZero() {
		if usage.PromptMs == 0 {
			usage.PromptMs = firstTokenTime.Sub(callStart).Milliseconds()
		}
		if usage.PredictedMs == 0 {
			usage.PredictedMs = time.Since(firstTokenTime).Milliseconds()
		}
	} else if usage.PromptMs == 0 && usage.PredictedMs == 0 {
		if total := time.Since(callStart).Milliseconds(); total > 0 {
			promptWeight := float64(usage.PromptTokens)
			genWeight := float64(usage.CompletionTokens) * 5
			if promptWeight+genWeight > 0 {
				usage.PromptMs = int64(float64(total) * promptWeight / (promptWeight + genWeight))
				usage.PredictedMs = total - usage.PromptMs
			}
		}
	}
	logging.For(logging.LLM).Infof("final usage: prompt_tokens=%d, completion_tokens=%d, cache_tokens=%d, prompt_ms=%d, predicted_ms=%d", usage.PromptTokens, usage.CompletionTokens, usage.PromptTokensDetails.CachedTokens, usage.PromptMs, usage.PredictedMs)
	return usage
}

// ChatCompletionOptions holds optional parameters for ChatCompletion.
type ChatCompletionOptions struct {
	MaxTokens *int // MaxTokens caps the response. nil = server default.
}

// ChatCompletion sends a non-streaming chat completion request and returns the usage data and full text response.
// Used for simple queries like title generation where streaming is not needed.
// Pass nil for opts to use all defaults.
func (c *LlamaClient) ChatCompletion(ctx context.Context, messages []types.ChatMessage, opts *ChatCompletionOptions) (*types.ChatUsage, string, error) {
	if c.baseURL == "" {
		return nil, "", errors.New("llama server URL not configured")
	}
	if !hasUserMessage(messages) {
		return nil, "", errors.New("no user message in chat request; chat templates require at least one")
	}
	if c.iface == types.ProviderInterfaceAnthropic {
		return c.chatCompletionAnthropic(ctx, messages, opts)
	}
	return c.chatCompletionOpenAI(ctx, messages, opts)
}

func (c *LlamaClient) chatCompletionOpenAI(ctx context.Context, messages []types.ChatMessage, opts *ChatCompletionOptions) (*types.ChatUsage, string, error) {
	var maxTokens int
	if opts != nil && opts.MaxTokens != nil {
		maxTokens = *opts.MaxTokens
	}

	reqBody := map[string]any{
		"model":       c.modelName,
		"messages":    requestMessages(messages),
		"stream":      false,
		"tool_choice": "none",
	}
	if maxTokens > 0 {
		reqBody["max_tokens"] = maxTokens
	}
	applyReasoningParams(reqBody, c.reasoningEffort)
	applySamplingParams(reqBody, c.sampling)

	callStart := time.Now()
	resp, err := c.postChat(ctx, reqBody)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", newLlamaError(resp.StatusCode, resp.Header, errorBody(resp))
	}

	var result types.ChatResponse
	payload, err := httputil.ReadUpstream(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read response: %w", err)
	}
	if err := json.Unmarshal(payload, &result); err != nil {
		return nil, "", fmt.Errorf("decode response: %w", err)
	}

	if len(result.Choices) == 0 {
		return nil, "", errors.New("no choices in response")
	}

	normalizeReasoning(&result.Choices[0])

	// A model that spends its whole budget thinking returns no content (null on
	// vLLM, "" on llama.cpp). That is a valid completion with real usage, not an
	// error — callers handle empty text with their own fallbacks.
	var content string
	if result.Choices[0].Message.Content != nil {
		content = strings.TrimSpace(*result.Choices[0].Message.Content)
	}

	var usage *types.ChatUsage
	if result.Usage != nil {
		usage = result.Usage
		if result.Timings != nil {
			usage.PromptMs = int64(result.Timings.PromptMs)
			usage.PredictedMs = int64(result.Timings.PredictedMs)
			if usage.PromptTokensDetails.CachedTokens == 0 && result.Timings.CacheN > 0 {
				usage.PromptTokensDetails.CachedTokens = result.Timings.CacheN
			}
		}
	} else if result.Timings != nil {
		usage = &types.ChatUsage{
			PromptTokens:     result.Timings.PromptN + result.Timings.CacheN,
			CompletionTokens: result.Timings.PredictedN,
			PromptMs:         int64(result.Timings.PromptMs),
			PredictedMs:      int64(result.Timings.PredictedMs),
		}
		usage.PromptTokensDetails.CachedTokens = result.Timings.CacheN
	}

	if usage != nil && result.Metrics != nil {
		// Provider metrics beat the wall-clock split below.
		if usage.PromptMs == 0 {
			usage.PromptMs = int64(result.Metrics.TimeToFirstTokenMs)
		}
		if usage.PredictedMs == 0 {
			usage.PredictedMs = int64(result.Metrics.GenerationTimeMs)
		}
	}

	return finishUsage(usage, callStart, time.Time{}), content, nil
}

// normalizeReasoning copies the alternate reasoning field (vLLM's "reasoning")
// into the canonical ReasoningContent. Without it, vLLM reasoning frames look
// empty: firstTokenTime never gets set, breaking the timing fallback, and the
// text never reaches the UI. reasoning_content wins when both are present —
// never concatenate, or servers that send both would double the text.
func normalizeReasoning(choice *types.ChatChoice) {
	if choice == nil {
		return
	}
	if (choice.Delta.ReasoningContent == nil || *choice.Delta.ReasoningContent == "") &&
		choice.Delta.Reasoning != nil && *choice.Delta.Reasoning != "" {
		choice.Delta.ReasoningContent = choice.Delta.Reasoning
	}
	if (choice.Message.ReasoningContent == nil || *choice.Message.ReasoningContent == "") &&
		choice.Message.Reasoning != nil && *choice.Message.Reasoning != "" {
		choice.Message.ReasoningContent = choice.Message.Reasoning
	}
}

// hasContent reports whether the delta carries output (text, reasoning, or tool calls).
func hasContent(choice types.ChatChoice) bool {
	if choice.Delta.ReasoningContent != nil && *choice.Delta.ReasoningContent != "" {
		return true
	}
	if choice.Delta.Content != nil && *choice.Delta.Content != "" {
		return true
	}
	for _, tc := range choice.Delta.ToolCalls {
		if tc.ID != "" || tc.Function.Name != "" {
			return true
		}
	}
	return false
}

// ToolCallAccumulator joins a stream's tool-call deltas into complete calls, keyed by the stream
// index each delta arrives on. Each call's arguments go into one growable buffer: joining them
// into a string after every delta copies the whole prefix and costs the square of their size on
// the goroutine that reads the provider's socket.
//
// A snapshot from Calls holds a view onto the buffer as it stood at that moment, since a buffer
// only ever writes past the bytes it has handed out.
type ToolCallAccumulator struct {
	order []int                // stream indexes, in the order their calls opened
	byIdx map[int]*toolCallBuf // stream index -> the call accumulating there
}

// toolCallBuf is one call being assembled, under the stream index it arrived on.
type toolCallBuf struct {
	id   string
	name string
	typ  string
	args strings.Builder
}

// Add folds one frame's deltas into the calls they belong to: an unknown stream index opens a
// call, a known one continues it. A name or argument piece is appended; an id or type replaces
// what was there, because a provider sends those whole.
func (a *ToolCallAccumulator) Add(deltas []types.ChatToolCall) {
	for _, d := range deltas {
		buf := a.byIdx[d.Index]
		if buf == nil {
			if a.byIdx == nil {
				a.byIdx = make(map[int]*toolCallBuf)
			}
			buf = &toolCallBuf{}
			a.byIdx[d.Index] = buf
			a.order = append(a.order, d.Index)
		}
		if d.ID != "" {
			buf.id = d.ID
		}
		if d.Type != "" {
			buf.typ = d.Type
		}
		if d.Function.Name != "" {
			buf.name += d.Function.Name
		}
		if d.Function.Arguments != "" {
			buf.args.WriteString(d.Function.Arguments)
		}
	}
}

// Calls returns the calls opened so far, in the order their streams opened.
func (a *ToolCallAccumulator) Calls() []types.ChatToolCall {
	if len(a.order) == 0 {
		return nil
	}
	out := make([]types.ChatToolCall, 0, len(a.order))
	for _, idx := range a.order {
		buf := a.byIdx[idx]
		call := types.ChatToolCall{Index: idx, ID: buf.id, Type: buf.typ}
		call.Function.Name = buf.name
		call.Function.Arguments = buf.args.String()
		out = append(out, call)
	}
	return out
}

// Reset drops every call, so a call that never finished leaves nothing to the next one.
func (a *ToolCallAccumulator) Reset() {
	a.order = nil
	a.byIdx = nil
}
