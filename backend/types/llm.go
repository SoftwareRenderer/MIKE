package types

import (
	"encoding/json/v2"
	"strings"
)

// Attachment is one file attached to a user message — the element type of the JSON array stored in
// TaskMessage.Attachments. Its JSON tags are camelCase (`mimeType`) because they follow what the
// frontend sends, not the usual snake_case.
type Attachment struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"` // base64, optionally a data: URL
}

// ImageSource carries base64 image data for a multi-modal content part. It holds raw base64;
// the llama client serializes it into OpenAI's
// {type:"image_url", image_url:{url:"data:<media>;base64,..."}} wire format.
type ImageSource struct {
	Type      string `json:"type"` // always "base64"
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// ContentPart represents a part of a multi-modal message (text or image).
type ContentPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// ImageSource is set only for image parts.
	ImageSource *ImageSource `json:"source,omitzero"`
}

// NewImagePart builds an image ContentPart from an attachment. An empty mime
// type falls back to image/png (what the frontend sends for clipboard images),
// and a data: URL is stripped down to its bare base64 payload.
func NewImagePart(att Attachment) ContentPart {
	mediaType := att.MimeType
	if mediaType == "" {
		mediaType = "image/png"
	}
	data := att.Data
	if _, after, found := strings.Cut(data, ","); found {
		data = after
	}
	return ContentPart{
		Type:        "image",
		ImageSource: &ImageSource{Type: "base64", MediaType: mediaType, Data: data},
	}
}

// ContentParts builds the multi-modal content for a message: the text as the leading part, then
// one image part per attachment (an attachment with no data is dropped). ok is false when
// attachmentsJSON is empty or unparseable, so the caller sends plain-text content instead of a
// content-part message the model may reject.
func ContentParts(text, attachmentsJSON string) (parts []ContentPart, ok bool) {
	if attachmentsJSON == "" {
		return nil, false
	}
	var atts []Attachment
	if err := json.Unmarshal([]byte(attachmentsJSON), &atts); err != nil {
		return nil, false
	}
	parts = make([]ContentPart, 0, len(atts)+1)
	parts = append(parts, ContentPart{Type: "text", Text: text})
	for _, att := range atts {
		if att.Data == "" {
			continue
		}
		parts = append(parts, NewImagePart(att))
	}
	return parts, true
}

// ChatMessage represents a message in the conversation.
type ChatMessage struct {
	Role             string        `json:"role"`
	Content          string        `json:"content"`
	ContentParts     []ContentPart // multi-modal content parts; when set, overrides Content in LLM API
	ReasoningContent string        `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCallMsg `json:"tool_calls,omitempty"`   // assistant's tool calls (for message history)
	ToolCallID       string        `json:"tool_call_id,omitempty"` // tool result's reference to assistant's call
	// ToolResultSuccess is internal metadata and is not sent to providers.
	ToolResultSuccess *bool `json:"-"`
}

// ToolCallMsg is a tool call in an assistant message (non-streaming format).
type ToolCallMsg struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	Type string `json:"type"`
}

// ChatTool represents a tool definition.
type ChatTool struct {
	Type     string   `json:"type"`
	Function *ToolDef `json:"function"`
}

// ToolDef defines a tool's schema. It carries only what a provider is sent: the UI label a tool call is
// shown under comes from llama.GetToolDisplayName or the extension that contributed the tool.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ChatToolCall carries the Index that says which tool call a streaming delta belongs to; the client
// merges by index, not by arrival order.
type ChatToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	Type string `json:"type"`
}

// ChatChoiceDelta takes reasoning as reasoning_content (llama.cpp, cloud providers) or reasoning
// (vLLM); the llama client folds the latter into ReasoningContent.
type ChatChoiceDelta struct {
	Content          *string        `json:"content"`
	ReasoningContent *string        `json:"reasoning_content,omitzero"`
	Reasoning        *string        `json:"reasoning,omitzero"`
	ToolCalls        []ChatToolCall `json:"tool_calls,omitempty"`
}

// ChatChoiceMessage takes reasoning under the same two names as ChatChoiceDelta.
type ChatChoiceMessage struct {
	Content          *string `json:"content"`
	ReasoningContent *string `json:"reasoning_content,omitzero"`
	Reasoning        *string `json:"reasoning,omitzero"`
}

// ChatChoice is a single choice in the response.
type ChatChoice struct {
	Delta        ChatChoiceDelta   `json:"delta"`
	Message      ChatChoiceMessage `json:"message"`
	FinishReason string            `json:"finish_reason"`
}

// PromptTokensDetails holds breakdown of prompt tokens.
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// ChatUsage is the token usage an LLM response reports.
type ChatUsage struct {
	PromptTokens        int                 `json:"prompt_tokens"`
	PromptTokensDetails PromptTokensDetails `json:"prompt_tokens_details"`
	CompletionTokens    int                 `json:"completion_tokens"`
	PromptMs            int64               `json:"-"` // populated from timings after parse
	PredictedMs         int64               `json:"-"` // populated from timings after parse
}

// ChatTimings is the processing timing an LLM response reports.
type ChatTimings struct {
	CacheN      int     `json:"cache_n"`  // tokens served from KV cache
	PromptN     int     `json:"prompt_n"` // tokens actually processed
	PromptMs    float64 `json:"prompt_ms"`
	PredictedN  int     `json:"predicted_n"` // tokens generated
	PredictedMs float64 `json:"predicted_ms"`
}

// PromptProgressData is the prompt processing progress from llama.cpp.
type PromptProgressData struct {
	Total     int `json:"total"`
	Cache     int `json:"cache"`
	Processed int `json:"processed"`
	TimeMs    int `json:"time_ms"`
}

// ChatResponse is a full streaming response frame.
type ChatResponse struct {
	Choices        []ChatChoice        `json:"choices"`
	Usage          *ChatUsage          `json:"usage,omitzero"`
	Timings        *ChatTimings        `json:"timings,omitzero"`
	PromptProgress *PromptProgressData `json:"prompt_progress,omitzero"`
	Metrics        *VllmMetrics        `json:"metrics,omitzero"`
}

// VllmMetrics carries the vLLM server-side timings this backend reads, sent on the final frame
// beside usage. vLLM sends no timings block, so this is its only timing source:
// time_to_first_token_ms is prompt processing, generation_time_ms is generation. vLLM reports more
// (queue_time_ms, mean_itl_ms, tokens_per_second); none are captured — nothing reads them, and this
// struct is never re-serialised to the client.
type VllmMetrics struct {
	TimeToFirstTokenMs float64 `json:"time_to_first_token_ms"`
	GenerationTimeMs   float64 `json:"generation_time_ms"`
}

// StreamCallback is called for each streaming token/tool_call.
type StreamCallback func(choice ChatChoice)

// PromptProgressCallback is called when the LLM sends prompt processing progress.
type PromptProgressCallback func(progress PromptProgressData)

// UsageCallback receives a snapshot of accumulated usage during streaming, each time it changes
// (llama.cpp: per-frame timings; vLLM: the final usage frame). The pointer is a copy, safe to
// retain. The usage ChatStream returns is only available after the stream ends, which is too late
// for live stats.
type UsageCallback func(usage *ChatUsage)
