package llama

// What the Messages wire puts on the socket: the endpoint and headers a call dials with, the body a
// conversation is written into, and the budgets this API requires where the other wire takes none.
import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

// messagesRecorder is what a Messages fake saw: the endpoint, the headers, and the body as the provider
// decoded it.
type messagesRecorder struct {
	path   string
	header http.Header
	body   map[string]any
	raw    string
}

// sentRequest is the body as the provider reads it.
type sentRequest struct {
	Model       string         `json:"model"`
	MaxTokens   int            `json:"max_tokens"`
	Stream      *bool          `json:"stream"`
	System      string         `json:"system"`
	Messages    []sentTurn     `json:"messages"`
	Tools       []sentTool     `json:"tools"`
	ToolChoice  map[string]any `json:"tool_choice"`
	Thinking    *sentThinking  `json:"thinking"`
	Temperature *float64       `json:"temperature"`
	TopP        *float64       `json:"top_p"`
	TopK        *int           `json:"top_k"`
}

type sentTurn struct {
	Role    string      `json:"role"`
	Content []sentBlock `json:"content"`
}

type sentBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	ToolUseID string         `json:"tool_use_id"`
	Content   string         `json:"content"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Input     map[string]any `json:"input"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

type sentTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"input_schema"`
	FunctionName string         `json:"function"`
}

type sentThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

// messageFakes are the answers a Messages fake holds, one per call shape.
type messageFakes struct {
	stream     string // the SSE body a streaming call is answered with
	completion string // the JSON body a non-streaming call is answered with
}

// messagesServer answers a streaming call with sse, and records the request it answered.
func messagesServer(t *testing.T, sse string) (*LlamaClient, *messagesRecorder) {
	t.Helper()
	return messagesServerAnswering(t, messageFakes{stream: sse})
}

// messagesServerAnswering serves one Messages endpoint, and fails a call it holds no answer for.
func messagesServerAnswering(t *testing.T, fakes messageFakes) (*LlamaClient, *messagesRecorder) {
	t.Helper()
	rec := new(messagesRecorder)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		rec.path, rec.header, rec.raw = r.URL.Path, r.Header.Clone(), string(raw)
		if err := json.Unmarshal(raw, &rec.body); err != nil {
			t.Errorf("the request body is not JSON: %v (%s)", err, raw)
		}
		streaming, _ := rec.body["stream"].(bool)
		body := fakes.completion
		if streaming {
			body = fakes.stream
		}
		if body == "" {
			t.Errorf("the fake holds no answer for a streaming=%v call", streaming)
			return
		}
		if streaming {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	c := NewLlamaClient(server.URL, "claude-test", "off", "sk-ant-test")
	c.SetInterface(types.ProviderInterfaceAnthropic)
	return c, rec
}

// sent decodes what the client posted.
func (r *messagesRecorder) sent(t *testing.T) sentRequest {
	t.Helper()
	var got sentRequest
	if err := json.Unmarshal([]byte(r.raw), &got); err != nil {
		t.Fatalf("decode the posted body: %v (%s)", err, r.raw)
	}
	return got
}

// sseEvent renders one Messages event the way the provider sends it: the data payload, named by its own
// type on the line above.
func sseEvent(payload string) string {
	var probe struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(payload), &probe)
	return "event: " + probe.Type + "\ndata: " + payload + "\n\n"
}

func userTurn(text string) types.ChatMessage { return types.ChatMessage{Role: "user", Content: text} }
func assistantTurn(text string) types.ChatMessage {
	return types.ChatMessage{Role: "assistant", Content: text}
}

// TestAnthropicDialsTheMessagesEndpoint: the endpoint is composed from the URL field the operator typed —
// the host, or the host with its /v1 — and the credential rides in the headers this API reads.
func TestAnthropicDialsTheMessagesEndpoint(t *testing.T) {
	cases := []struct {
		name string
		base func(serverURL string) string
		want string
	}{
		{name: "host", base: func(u string) string { return u }, want: "/v1/messages"},
		{name: "host with v1", base: func(u string) string { return u + "/v1" }, want: "/v1/messages"},
		{name: "gateway prefix", base: func(u string) string { return u + "/claude/" }, want: "/claude/v1/messages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.want {
					t.Errorf("dialled %s, want %s", r.URL.Path, tc.want)
				}
				if got := r.Header.Get("x-api-key"); got != "sk-ant-test" {
					t.Errorf("x-api-key = %q, want the provider's key", got)
				}
				if got := r.Header.Get("anthropic-version"); got != anthropicVersion {
					t.Errorf("anthropic-version = %q, want %q", got, anthropicVersion)
				}
				if got := r.Header.Get("Authorization"); got != "" {
					t.Errorf("Authorization = %q, want none: this API reads x-api-key", got)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Write([]byte(sseEvent(`{"type":"message_stop"}`)))
			}))
			defer server.Close()

			c := NewLlamaClient(tc.base(server.URL), "claude-test", "off", "sk-ant-test")
			c.SetInterface(types.ProviderInterfaceAnthropic)
			if _, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, func(types.ChatChoice) {}, nil, nil); err != nil {
				t.Fatalf("ChatStream: %v", err)
			}
		})
	}
}

// TestAnthropicRequestWritesTheConversation: the leading system prompt leaves the turns for the top-level
// field, a tool answer becomes the tool_result block of a user turn, a replayed tool call becomes a
// tool_use block whose arguments are an object, an attachment becomes a base64 image block, and a note no
// person typed arrives as user text.
func TestAnthropicRequestWritesTheConversation(t *testing.T) {
	c, rec := messagesServer(t, sseEvent(`{"type":"message_stop"}`))
	tools := []types.ChatTool{{Type: "function", Function: &types.ToolDef{
		Name:        types.ToolReadFile,
		Description: "Read a file",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
	}}}
	messages := []types.ChatMessage{
		{Role: "system", Content: "You are MIKE."},
		userTurn("read it"),
		{Role: "assistant", ToolCalls: []types.ToolCallMsg{{
			ID: "toolu_1", Type: "function",
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: types.ToolReadFile, Arguments: `{"path":"a.txt"}`},
		}}},
		{Role: "tool", ToolCallID: "toolu_1", Content: "file body"},
		{Role: "advisory", Content: "the run was retried"},
		{Role: "user", ContentParts: []types.ContentPart{
			{Type: "text", Text: "and this"},
			{Type: "image", ImageSource: &types.ImageSource{Type: "base64", MediaType: "image/png", Data: "aGk="}},
		}},
	}

	if _, err := c.ChatStream(t.Context(), messages, tools, func(types.ChatChoice) {}, nil, nil); err != nil {
		t.Fatalf("ChatStream: %v", err)
	}

	sent := rec.sent(t)
	if sent.Model != "claude-test" {
		t.Errorf("model = %q", sent.Model)
	}
	if sent.System != "You are MIKE." {
		t.Errorf("system = %q, want the hoisted prompt", sent.System)
	}
	if sent.Stream == nil || !*sent.Stream {
		t.Errorf("stream = %v, want true", sent.Stream)
	}
	for _, turn := range sent.Messages {
		if turn.Role == "system" {
			t.Fatal("a system turn reached the message list")
		}
	}

	var roles []string
	for _, turn := range sent.Messages {
		roles = append(roles, turn.Role)
	}
	if got := strings.Join(roles, ","); got != "user,assistant,user" {
		t.Errorf("turn roles = %s, want user,assistant,user: the advisory rides with the user turns", got)
	}

	var texts []string
	for _, b := range sent.Messages[len(sent.Messages)-1].Content {
		if b.Type == "text" {
			texts = append(texts, b.Text)
		}
	}
	if got := strings.Join(texts, "|"); got != "the run was retried|and this" {
		t.Errorf("last user turn text = %q, want the advisory beside the user's own text", got)
	}

	var result, use *sentBlock
	var image *sentBlock
	for i := range sent.Messages {
		for j := range sent.Messages[i].Content {
			b := &sent.Messages[i].Content[j]
			switch b.Type {
			case "tool_result":
				result = b
			case "tool_use":
				use = b
			case "image":
				image = b
			}
		}
	}
	if result == nil || result.ToolUseID != "toolu_1" || result.Content != "file body" {
		t.Errorf("tool_result = %+v, want the answer to toolu_1", result)
	}
	if use == nil || use.ID != "toolu_1" || use.Name != types.ToolReadFile {
		t.Fatalf("tool_use = %+v, want the replayed call", use)
	}
	if use.Input["path"] != "a.txt" {
		t.Errorf("tool_use input = %v, want the arguments as an object", use.Input)
	}
	if image == nil || image.Source == nil || image.Source.MediaType != "image/png" || image.Source.Data != "aGk=" {
		t.Errorf("image block = %+v, want a base64 source", image)
	}

	if len(sent.Tools) != 1 || sent.Tools[0].Name != types.ToolReadFile || sent.Tools[0].Description != "Read a file" {
		t.Fatalf("tools = %+v, want the definition unwrapped from its function envelope", sent.Tools)
	}
	if sent.Tools[0].FunctionName != "" {
		t.Errorf("tool carries a function envelope: %+v", sent.Tools[0])
	}
	if sent.Tools[0].InputSchema["type"] != "object" {
		t.Errorf("input_schema = %v, want the parameters schema itself", sent.Tools[0].InputSchema)
	}
	if kind, _ := sent.ToolChoice["type"].(string); kind != "auto" {
		t.Errorf("tool_choice = %v, want auto", sent.ToolChoice)
	}
}

// TestAnthropicTurnsAlternateAndAnswerWhatWasAsked: consecutive turns of one role are one turn, so a batch
// of tool answers is a single user turn, and a tool call that never heard back is answered anyway — this
// API refuses a tool_use whose result is missing.
func TestAnthropicTurnsAlternateAndAnswerWhatWasAsked(t *testing.T) {
	c, rec := messagesServer(t, sseEvent(`{"type":"message_stop"}`))
	calls := func(ids ...string) []types.ToolCallMsg {
		var out []types.ToolCallMsg
		for _, id := range ids {
			m := types.ToolCallMsg{ID: id, Type: "function"}
			m.Function.Name = types.ToolBash
			m.Function.Arguments = `{"command":"ls"}`
			out = append(out, m)
		}
		return out
	}
	messages := []types.ChatMessage{
		userTurn("go"),
		{Role: "assistant", ToolCalls: calls("a", "b")},
		{Role: "tool", ToolCallID: "a", Content: "one"},
		{Role: "tool", ToolCallID: "b", Content: "two"},
		{Role: "assistant", ToolCalls: calls("c")}, // never answered
		userTurn("and now"),
	}

	if _, err := c.ChatStream(t.Context(), messages, nil, func(types.ChatChoice) {}, nil, nil); err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	sent := rec.sent(t)

	var kinds []string
	for _, turn := range sent.Messages {
		var blocks []string
		for _, b := range turn.Content {
			blocks = append(blocks, b.Type)
		}
		kinds = append(kinds, turn.Role+":"+strings.Join(blocks, "+"))
	}
	want := []string{
		"user:text",
		"assistant:tool_use+tool_use",
		"user:tool_result+tool_result",
		"assistant:tool_use",
		"user:tool_result+text",
	}
	if got := strings.Join(kinds, ","); got != strings.Join(want, ",") {
		t.Errorf("turns = %s\nwant %s", got, strings.Join(want, ","))
	}
	last := sent.Messages[len(sent.Messages)-1]
	if last.Content[0].ToolUseID != "c" || last.Content[0].Content != noResultRecorded {
		t.Errorf("the unanswered call was answered with %+v, want %q", last.Content[0], noResultRecorded)
	}

	// No tools offered means no tool_choice at all.
	if len(sent.Tools) != 0 || sent.ToolChoice != nil {
		t.Errorf("tools = %+v tool_choice = %v, want neither", sent.Tools, sent.ToolChoice)
	}
}

// TestAnthropicMaxTokensIsAlwaysStated: max_tokens is required here, so a call states one even when the
// executor measured nothing, and a measured budget is only ever lowered. A caller's own cap wins outright.
func TestAnthropicMaxTokensIsAlwaysStated(t *testing.T) {
	cases := []struct {
		name   string
		budget int
		cap    *int
		want   int
	}{
		{name: "nothing measured", budget: 0, want: anthropicOutputFloor},
		{name: "a measured share", budget: 30_000, want: 30_000},
		{name: "over what any model generates", budget: 1_000_000, want: anthropicOutputCeiling},
		{name: "a stated cap", budget: 30_000, cap: new(64), want: 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := messagesServerAnswering(t, messageFakes{completion: `{"content":[{"type":"text","text":"ok"}]}`})
			c.SetOutputBudget(tc.budget)
			if _, _, err := c.ChatCompletion(t.Context(), []types.ChatMessage{userTurn("hi")},
				&ChatCompletionOptions{MaxTokens: tc.cap}); err != nil {
				t.Fatalf("ChatCompletion: %v", err)
			}
			if got := rec.sent(t).MaxTokens; got != tc.want {
				t.Errorf("max_tokens = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestAnthropicThinkingFollowsEffort: the effort levels ask for a thinking budget, and one that leaves the
// answer no room under max_tokens is not asked for at all — this API refuses such a request. Temperature
// pins to 1 while thinking is on.
func TestAnthropicThinkingFollowsEffort(t *testing.T) {
	cases := []struct {
		name       string
		effort     string
		budget     int
		wantTokens int
	}{
		{name: "default sends none", effort: "default", budget: 30_000},
		{name: "off sends none", effort: "off", budget: 30_000},
		{name: "low", effort: "low", budget: 30_000, wantTokens: 512},
		{name: "medium", effort: "medium", budget: 30_000, wantTokens: 2048},
		{name: "high", effort: "high", budget: 30_000, wantTokens: 8192},
		{name: "high over a window nobody reported", effort: "high", budget: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := messagesServer(t, sseEvent(`{"type":"message_stop"}`))
			c.reasoningEffort = tc.effort
			c.SetOutputBudget(tc.budget)
			c.SetSampling(&types.ModelSampling{Temperature: new(float64(0.3))})
			if _, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, func(types.ChatChoice) {}, nil, nil); err != nil {
				t.Fatalf("ChatStream: %v", err)
			}
			sent := rec.sent(t)
			if tc.wantTokens == 0 {
				if sent.Thinking != nil {
					t.Errorf("thinking = %+v, want none", sent.Thinking)
				}
				if sent.Temperature == nil || *sent.Temperature != 0.3 {
					t.Errorf("temperature = %v, want the override sent with no thinking", sent.Temperature)
				}
				return
			}
			if sent.Thinking == nil || sent.Thinking.Type != "enabled" || sent.Thinking.BudgetTokens != tc.wantTokens {
				t.Fatalf("thinking = %+v, want an enabled budget of %d", sent.Thinking, tc.wantTokens)
			}
			if sent.Temperature != nil {
				t.Errorf("temperature = %v, want it left out: thinking pins it to 1", *sent.Temperature)
			}
		})
	}
}

// TestAnthropicSendsOnlyTheSamplersItTakes: the three names Messages knows reach the body, and the rest of
// a model's overrides stay out — this API answers a body carrying a field it does not know with a refusal.
func TestAnthropicSendsOnlyTheSamplersItTakes(t *testing.T) {
	c, rec := messagesServer(t, sseEvent(`{"type":"message_stop"}`))
	c.SetSampling(&types.ModelSampling{
		Temperature:       new(float64(0.4)),
		TopP:              new(0.9),
		TopK:              new(40),
		MinP:              new(float64(0.05)),
		Seed:              new(7),
		FrequencyPenalty:  new(float64(0.5)),
		PresencePenalty:   new(float64(0.5)),
		RepetitionPenalty: new(1.1),
	})
	if _, err := c.ChatStream(t.Context(), []types.ChatMessage{userTurn("hi")}, nil, func(types.ChatChoice) {}, nil, nil); err != nil {
		t.Fatalf("ChatStream: %v", err)
	}

	sent := rec.sent(t)
	if sent.Temperature == nil || *sent.Temperature != 0.4 || sent.TopP == nil || *sent.TopP != 0.9 || sent.TopK == nil || *sent.TopK != 40 {
		t.Errorf("temperature/top_p/top_k = %v/%v/%v, want the three overrides", sent.Temperature, sent.TopP, sent.TopK)
	}
	for _, unsupported := range []string{"min_p", "seed", "frequency_penalty", "presence_penalty", "repetition_penalty", "reasoning_effort", "thinking_budget_tokens", "chat_template_kwargs"} {
		if _, ok := rec.body[unsupported]; ok {
			t.Errorf("%s reached the Messages body: this API refuses a field it does not know", unsupported)
		}
	}
}

// TestAnthropicDeterministicBytes: the same conversation twice is the same bytes twice, as it must be for
// any provider that reuses a prompt across calls.
func TestAnthropicDeterministicBytes(t *testing.T) {
	c, rec := messagesServer(t, sseEvent(`{"type":"message_stop"}`))
	messages := []types.ChatMessage{
		{Role: "system", Content: "sys"},
		userTurn("one"),
		assistantTurn("two"),
		userTurn("three"),
	}
	for range 2 {
		if _, err := c.ChatStream(t.Context(), messages, nil, func(types.ChatChoice) {}, nil, nil); err != nil {
			t.Fatalf("ChatStream: %v", err)
		}
		if rec.raw == "" {
			t.Fatal("nothing was posted")
		}
	}
	// The same map is posted twice; the shared marshal is what must be deterministic.
	first := rec.raw
	if _, err := c.ChatStream(t.Context(), messages, nil, func(types.ChatChoice) {}, nil, nil); err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if rec.raw != first {
		t.Errorf("the same conversation posted as two different bodies:\n%s\n%s", first, rec.raw)
	}
}
