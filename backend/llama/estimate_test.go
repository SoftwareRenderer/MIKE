package llama

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/llmadapter"
	"mike/backend/types"
)

func estimateTestMessages() []types.ChatMessage {
	return []types.ChatMessage{
		{Role: "system", Content: "You are a precise assistant."},
		{Role: "user", ContentParts: []types.ContentPart{
			{Type: "text", Text: "Read the file"},
			{Type: "image", ImageSource: &types.ImageSource{Type: "base64", MediaType: "image/png", Data: "aGVsbG8="}},
		}},
		{Role: "assistant", Content: "I will read it.", ReasoningContent: "Need the contents.", ToolCalls: []types.ToolCallMsg{
			estimateToolCall("call-1", "read_file", `{"path":"README.md"}`),
		}},
		{Role: "tool", ToolCallID: "call-1", Content: "package main\n"},
		{Role: "assistant", ToolCalls: []types.ToolCallMsg{
			estimateToolCall("call-2", "bash", `{"command":"pwd"}`),
		}},
	}
}

func estimateToolCall(id, name, arguments string) types.ToolCallMsg {
	var call types.ToolCallMsg
	call.ID = id
	call.Type = "function"
	call.Function.Name = name
	call.Function.Arguments = arguments
	return call
}

func estimateTools() []types.ChatTool {
	return []types.ChatTool{{
		Type: "function",
		Function: &types.ToolDef{
			Name:        "read_file",
			Description: "Read a file from the workspace.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
				},
			},
		},
	}}
}

func TestEstimatePromptTokensMatchesOpenAIRequest(t *testing.T) {
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		if err := json.Unmarshal(data, &sent); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(server.Close)

	adapter := llmadapter.NewAdapter()
	adapter.SetMappings([]llmadapter.Mapping{{
		Match: server.URL,
		Body: llmadapter.BodyRules{
			Remove: []string{"return_progress"},
			Set: map[string]llmadapter.SetRule{
				"x_prompt": {Value: "adapter overhead"},
			},
		},
	}})
	client := NewLlamaClient(server.URL, "test-model", "high", "")
	client.SetAdapter(adapter)
	messages := estimateTestMessages()
	tools := estimateTools()
	want, err := client.EstimatePromptTokens(messages, tools, true)
	if err != nil {
		t.Fatalf("EstimatePromptTokens: %v", err)
	}
	if _, err := client.ChatStream(t.Context(), messages, tools, func(types.ChatChoice) {}, nil, nil); err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	got, err := estimatePromptBody(sent)
	if err != nil {
		t.Fatalf("estimatePromptBody(sent): %v", err)
	}
	if got != want {
		t.Errorf("estimate from sent request = %d, direct estimate = %d", got, want)
	}
}

func TestEstimatePromptTokensMatchesAnthropicRequest(t *testing.T) {
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		if err := json.Unmarshal(data, &sent); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
	}))
	t.Cleanup(server.Close)

	client := NewLlamaClient(server.URL, "claude-test", "off", "")
	client.SetInterface(types.ProviderInterfaceAnthropic)
	messages := estimateTestMessages()
	tools := estimateTools()
	want, err := client.EstimatePromptTokens(messages, tools, true)
	if err != nil {
		t.Fatalf("EstimatePromptTokens: %v", err)
	}
	if _, err := client.ChatStream(t.Context(), messages, tools, func(types.ChatChoice) {}, nil, nil); err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	got, err := estimatePromptBody(sent)
	if err != nil {
		t.Fatalf("estimatePromptBody(sent): %v", err)
	}
	if got != want {
		t.Errorf("estimate from sent request = %d, direct estimate = %d", got, want)
	}
}

func TestEstimatePromptTokensIncludesToolsAndExcludesResponseFields(t *testing.T) {
	for _, interfaceName := range []string{types.ProviderInterfaceOpenAI, types.ProviderInterfaceAnthropic} {
		t.Run(interfaceName, func(t *testing.T) {
			client := NewLlamaClient("http://provider", "test-model", "off", "")
			client.SetInterface(interfaceName)
			messages := []types.ChatMessage{{Role: "user", Content: "hello"}}

			withoutTools, err := client.EstimatePromptTokens(messages, nil, false)
			if err != nil {
				t.Fatalf("EstimatePromptTokens without tools: %v", err)
			}
			withTools, err := client.EstimatePromptTokens(messages, estimateTools(), false)
			if err != nil {
				t.Fatalf("EstimatePromptTokens with tools: %v", err)
			}
			if withTools <= withoutTools {
				t.Errorf("with tools = %d, without tools = %d; tool schemas must affect the estimate", withTools, withoutTools)
			}

			plain, err := client.EstimatePromptTokens(messages, nil, false)
			if err != nil {
				t.Fatalf("EstimatePromptTokens: %v", err)
			}
			streamed, err := client.EstimatePromptTokens(messages, nil, true)
			if err != nil {
				t.Fatalf("EstimatePromptTokens: %v", err)
			}
			if plain != streamed {
				t.Errorf("response-only streaming fields changed estimate: non-stream = %d, stream = %d", plain, streamed)
			}
		})
	}
}

func TestEstimatePromptTokensDoesNotPriceImageDataAsText(t *testing.T) {
	for _, interfaceName := range []string{types.ProviderInterfaceOpenAI, types.ProviderInterfaceAnthropic} {
		t.Run(interfaceName, func(t *testing.T) {
			client := NewLlamaClient("http://provider", "test-model", "off", "")
			client.SetInterface(interfaceName)
			messages := func(data string) []types.ChatMessage {
				return []types.ChatMessage{{Role: "user", ContentParts: []types.ContentPart{
					{Type: "text", Text: "Look at this"},
					{Type: "image", ImageSource: &types.ImageSource{Type: "base64", MediaType: "image/png", Data: data}},
				}}}
			}
			small, err := client.EstimatePromptTokens(messages("aGVsbG8="), nil, false)
			if err != nil {
				t.Fatalf("EstimatePromptTokens small image: %v", err)
			}
			large, err := client.EstimatePromptTokens(messages(strings.Repeat("A", 4000)), nil, false)
			if err != nil {
				t.Fatalf("EstimatePromptTokens large image: %v", err)
			}
			if small != large {
				t.Errorf("image data changed text estimate: small = %d, large = %d", small, large)
			}
		})
	}
}
