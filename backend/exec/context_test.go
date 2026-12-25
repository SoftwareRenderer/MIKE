package exec

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

// --- Checkpoint Label Prompt Tests ---

func TestBuildCheckpointLabelMessages(t *testing.T) {
	t.Parallel()
	msgs := buildCheckpointLabelMessages("src/main.go | 10 ++++++++---", "User: Fix the bug\nAssistant: I'll patch it")

	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	if msgs[0].Role != "system" {
		t.Errorf("expected system role, got %s", msgs[0].Role)
	}
	if msgs[0].Content != checkpointLabelPrompt {
		t.Error("the system turn must carry the checkpoint label instruction")
	}
	if msgs[1].Role != "user" {
		t.Errorf("expected user role, got %s", msgs[1].Role)
	}
	if !strings.Contains(msgs[1].Content, "Recent changes") {
		t.Error("user message should contain 'Recent changes' context header")
	}
	if !strings.Contains(msgs[1].Content, "Git diff --stat") {
		t.Error("the label prompt was sent without its diff-stat section")
	}
	if !strings.Contains(msgs[1].Content, "src/main.go | 10 ++++++++---") {
		t.Error("the label prompt was sent without the diff stat it labels")
	}
	if !strings.Contains(msgs[1].Content, "Assistant: I'll patch it") {
		t.Error("the label prompt was sent without the turn it labels")
	}
}

// --- ExtractCommitContext Tests ---

// reviewCall builds a request_review tool call. ExtractCommitContext selects the assistant messages to hand
// to the commit generator by Function.Name, so fixtures must set the name — an ID alone is some other tool
// call.
func reviewCall(id string) types.ToolCallMsg {
	return toolCallMsg(id, "request_review")
}

// toolCallMsg builds a tool call named name (any tool).
func toolCallMsg(id, name string) types.ToolCallMsg {
	m := types.ToolCallMsg{ID: id}
	m.Function.Name = name
	m.Function.Arguments = `{}`
	return m
}

// contentOf returns the contents of the extracted messages, for set-style assertions.
func contentOf(msgs []types.ChatMessage) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Content
	}
	return out
}

func TestExtractCommitContext_FullConversation(t *testing.T) {
	t.Parallel()
	// Typical task: system + user (task prompt) + working turns + the assistant
	// that requested the review. Only the first user message and the request_review
	// turn (with its tool results) reach the commit generator.
	messages := []types.ChatMessage{
		{Role: "system", Content: "You are a coding assistant"},
		{Role: "user", Content: "Add rate limiting to API endpoints"},
		{Role: "assistant", Content: "I'll add rate limiting"},
		{Role: "user", Content: "Also add a config option"},
		{Role: "assistant", Content: "Done", ToolCalls: []types.ToolCallMsg{toolCallMsg("call_1", "edit_file")}},
		{Role: "tool", Content: "wrote 1234 bytes", ToolCallID: "call_1"},
		{Role: "assistant", Content: "Rate limiting is implemented. Here's a summary of changes.", ToolCalls: []types.ToolCallMsg{reviewCall("call_2")}},
		{Role: "tool", Content: "review requested", ToolCallID: "call_2"},
	}

	result := ExtractCommitContext(messages)

	if len(result) != 3 {
		t.Fatalf("expected 3 messages, got %d: %v", len(result), contentOf(result))
	}

	if result[0].Role != "user" {
		t.Errorf("first message role = %q, want %q", result[0].Role, "user")
	}
	if result[0].Content != "Add rate limiting to API endpoints" {
		t.Errorf("first message content = %q, want original task prompt", result[0].Content)
	}

	if result[1].Role != "assistant" {
		t.Errorf("second message role = %q, want %q", result[1].Role, "assistant")
	}
	if result[1].Content != "Rate limiting is implemented. Here's a summary of changes." {
		t.Errorf("second message content = %q, want final assistant content", result[1].Content)
	}
	if len(result[1].ToolCalls) != 1 || result[1].ToolCalls[0].ID != "call_2" {
		t.Errorf("second message tool calls = %+v, want [call_2]", result[1].ToolCalls)
	}

	if result[2].Role != "tool" {
		t.Errorf("third message role = %q, want %q", result[2].Role, "tool")
	}
	if result[2].Content != "review requested" {
		t.Errorf("third message content = %q, want %q", result[2].Content, "review requested")
	}

	// Working turns are not commit context: neither the plain assistant, the second
	// user message, nor a non-review tool result may ride along.
	for _, m := range result[1:] {
		if m.Content == "Also add a config option" || m.Content == "wrote 1234 bytes" || m.Content == "I'll add rate limiting" {
			t.Errorf("non-request_review turn leaked into commit context: %q", m.Content)
		}
	}
}

func TestExtractCommitContext_NoRequestReview_KeepsEveryTurn(t *testing.T) {
	t.Parallel()
	// The review path keeps only the first user message, because a summary stands for the rest. The
	// fallback has no summary, so it keeps every turn, in order.
	messages := []types.ChatMessage{
		{Role: "system", Content: "system prompt"},
		{Role: "user", Content: "Add rate limiting"},
		{Role: "assistant", Content: "I'll start", ToolCalls: []types.ToolCallMsg{toolCallMsg("c1", "edit_file")}},
		{Role: "tool", Content: "edited a.go", ToolCallID: "c1"},
		{Role: "user", Content: "Also add a config option"},
		// An assistant message with no text of its own contributes no row.
		{Role: "assistant", ToolCalls: []types.ToolCallMsg{toolCallMsg("c2", "bash")}},
		{Role: "tool", Content: "ok", ToolCallID: "c2"},
		{Role: "assistant", Content: "Both are in"},
		{Role: "advisory", Content: "an advisory"},
		{Role: "summarization", Content: "a summary of older turns"},
	}

	result := ExtractCommitContext(messages)

	want := []string{"Add rate limiting", "I'll start", "Also add a config option", "Both are in"}
	if len(result) != len(want) {
		t.Fatalf("prose = %v, want %v", contentOf(result), want)
	}
	for i, w := range want {
		if result[i].Content != w {
			t.Errorf("message %d = %q, want %q", i, result[i].Content, w)
		}
	}
}

func TestExtractCommitContext_OneReviewDisablesTheProseFallback(t *testing.T) {
	t.Parallel()
	// One request_review call anywhere selects the review path, and the working turns around it stay out.
	messages := []types.ChatMessage{
		{Role: "user", Content: "Build feature"},
		{Role: "assistant", Content: "Working", ToolCalls: []types.ToolCallMsg{toolCallMsg("c1", "edit_file")}},
		{Role: "tool", Content: "edited a.go", ToolCallID: "c1"},
		{Role: "assistant", Content: "Feature built.", ToolCalls: []types.ToolCallMsg{reviewCallWithSummary("c2", "Built the feature")}},
		{Role: "tool", Content: "review requested", ToolCallID: "c2"},
		{Role: "assistant", Content: "Anything else?"},
	}

	result := ExtractCommitContext(messages)

	if len(result) != 3 {
		t.Fatalf("expected 3 messages, got %d: %v", len(result), contentOf(result))
	}
	if result[1].Content != "Feature built." {
		t.Errorf("second = %q, want the request_review assistant", result[1].Content)
	}
	for _, m := range result {
		switch m.Content {
		case "Working", "Anything else?", "edited a.go":
			t.Errorf("a working turn rode along with a review present: %q", m.Content)
		}
	}
}

func TestExtractCommitContext_MultipleRequestReviewsUsesAll(t *testing.T) {
	t.Parallel()
	// Two request_review calls in one conversation both reach the commit context.
	messages := []types.ChatMessage{
		{Role: "user", Content: "Build feature"},
		// First request_review (intermediate)
		{Role: "assistant", Content: "Phase 1 done", ToolCalls: []types.ToolCallMsg{
			{ID: "call_r1", Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "request_review", Arguments: `{}`}},
		}},
		{Role: "tool", Content: "Task complete phase 1", ToolCallID: "call_r1"},
		{Role: "assistant", Content: "Continuing...", ToolCalls: []types.ToolCallMsg{
			{ID: "call_2", Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "edit_file", Arguments: `{"path":"b.go"}`}},
		}},
		{Role: "tool", Content: "edited b.go", ToolCallID: "call_2"},
		// Final request_review
		{Role: "assistant", Content: "All done. Final summary.", ToolCalls: []types.ToolCallMsg{
			{ID: "call_r2", Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "request_review", Arguments: `{}`}},
		}},
		{Role: "tool", Content: "Task complete", ToolCallID: "call_r2"},
	}

	result := ExtractCommitContext(messages)

	if len(result) != 5 {
		t.Fatalf("expected 5 messages, got %d", len(result))
	}
	if result[0].Role != "user" || result[0].Content != "Build feature" {
		t.Errorf("first = %q, want user 'Build feature'", result[0].Content)
	}
	if result[1].Role != "assistant" || result[1].Content != "Phase 1 done" {
		t.Errorf("second = %q, want first request_review assistant", result[1].Content)
	}
	if result[2].Role != "assistant" || result[2].Content != "All done. Final summary." {
		t.Errorf("third = %q, want final request_review assistant", result[2].Content)
	}
	var toolContents []string
	for _, m := range result {
		if m.Role == "tool" {
			toolContents = append(toolContents, m.Content)
		}
	}
	if len(toolContents) != 2 || toolContents[0] != "Task complete phase 1" || toolContents[1] != "Task complete" {
		t.Errorf("tool results = %v, want [Task complete phase 1, Task complete]", toolContents)
	}
}

// TestFormatToolAction_RequestReviewIsLabelledByItsSummary renders one tool call as the commit generator's
// context reads it: a review says what it claimed to accomplish, and a review with nothing to say says only
// that it asked.
func TestFormatToolAction_RequestReviewIsLabelledByItsSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args string
		want string
	}{
		{
			name: "the summary becomes the label",
			args: `{"summary":"Added rate limiting middleware to all API endpoints with configurable max requests per minute"}`,
			want: "request a review: Added rate limiting middleware to all API endpoints with configurable max requests per minute",
		},
		{name: "no summary leaves the bare label", args: `{}`, want: "request a review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatToolAction("request_review", tc.args); got != tc.want {
				t.Errorf("formatToolAction(request_review, %s) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

// reviewCallWithSummary builds a request_review call carrying a summary.
func reviewCallWithSummary(id, summary string) types.ToolCallMsg {
	tc := toolCallMsg(id, "request_review")
	tc.Function.Arguments = `{"summary":"` + summary + `"}`
	return tc
}

// editCall builds an edit_file call for a path, whose narration names the file.
func editCall(id, path string) types.ToolCallMsg {
	tc := toolCallMsg(id, "edit_file")
	tc.Function.Arguments = `{"path":"` + path + `"}`
	return tc
}

// TestCommitContextText renders the turns the commit message is written from. The exact comparison is the
// whole assertion: a review call narrated into the text, a working call taken into the review block, or a
// second Assistant label for one turn all change a row this table pins.
func TestCommitContextText(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		conversation []types.ChatMessage
		want         string
	}{
		{
			name: "ConsecutiveReviewsShareOneAssistantBlock",
			conversation: []types.ChatMessage{
				{Role: "system", Content: "You are a coding assistant"},
				{Role: "user", Content: "Add retry with backoff to the LLM client"},
				{Role: "assistant", Content: "I'll start with the retry loop.", ToolCalls: []types.ToolCallMsg{toolCallMsg("c1", "edit_file")}},
				{Role: "tool", Content: "edited client.go", ToolCallID: "c1"},
				{Role: "assistant", Content: "Retry is in place.", ToolCalls: []types.ToolCallMsg{reviewCallWithSummary("c2", "Added bounded retry with exponential backoff")}},
				{Role: "tool", Content: "review requested", ToolCallID: "c2"},
				{Role: "user", Content: "Make the ceiling per-provider"},
				{Role: "assistant", Content: "Now it comes from provider config.", ToolCalls: []types.ToolCallMsg{toolCallMsg("c3", "edit_file")}},
				{Role: "tool", Content: "error: no such file", ToolCallID: "c3"},
				{Role: "assistant", Content: "Per-provider ceiling is wired up.", ToolCalls: []types.ToolCallMsg{reviewCallWithSummary("c4", "Made the ceiling per-provider")}},
				{Role: "tool", Content: "review requested", ToolCallID: "c4"},
			},
			want: "User: Add retry with backoff to the LLM client\n\n" +
				"Assistant: Retry is in place.\nAdded bounded retry with exponential backoff\n\n" +
				"Per-provider ceiling is wired up.\nMade the ceiling per-provider\n\n",
		},
		{
			name: "SummaryWithoutTextOpensTheBlock",
			conversation: []types.ChatMessage{
				{Role: "user", Content: "Build feature"},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{reviewCallWithSummary("c1", "Fixed the ceiling")}},
				{Role: "tool", Content: "review requested", ToolCallID: "c1"},
			},
			want: "User: Build feature\n\nAssistant: Fixed the ceiling\n\n",
		},
		{
			name: "ReviewWithoutSummaryAddsNothing",
			conversation: []types.ChatMessage{
				{Role: "user", Content: "Build feature"},
				{Role: "assistant", ToolCalls: []types.ToolCallMsg{reviewCall("c1")}},
				{Role: "tool", Content: "review requested", ToolCallID: "c1"},
			},
			want: "User: Build feature\n\n",
		},
		{
			// A review call can share an assistant message with working calls, whose lines keep their
			// own label.
			name: "OtherToolCallKeepsItsOwnLabel",
			conversation: []types.ChatMessage{
				{Role: "user", Content: "Build feature"},
				{Role: "assistant", Content: "Ran it down.", ToolCalls: []types.ToolCallMsg{reviewCallWithSummary("c1", "Fixed the ceiling"), editCall("c2", "a.go")}},
				{Role: "tool", Content: "review requested", ToolCallID: "c1"},
				{Role: "tool", Content: "edited a.go", ToolCallID: "c2"},
			},
			want: "User: Build feature\n\n" +
				"Assistant: Ran it down.\nFixed the ceiling\n" +
				"Assistant: (I used the edit_file tool to edit `a.go` which was successful)\n\n",
		},
		{
			// The prose-only rule: formatTurns narrates any tool call left on a message, so a turn
			// with no review call must still render as the assistant's own words.
			name: "NoRequestReview_NarratesNoToolCall",
			conversation: []types.ChatMessage{
				{Role: "user", Content: "Build feature"},
				{Role: "assistant", Content: "Ran it down.", ToolCalls: []types.ToolCallMsg{editCall("c1", "a.go")}},
				{Role: "tool", Content: "edited a.go", ToolCallID: "c1"},
			},
			want: "User: Build feature\n\nAssistant: Ran it down.\n\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := commitContextText(tt.conversation); got != tt.want {
				t.Errorf("commit context =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

// TestCommitWindowStartsAtTheLastCommit: the rows a commit already described are out of the next message,
// and an empty window is answered without a provider. The comparison is exact to the nanosecond, because a
// second holds many message rows.
func TestCommitWindowStartsAtTheLastCommit(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.UTC)
	rows := []types.TaskMessage{
		{ID: "before", Role: "user", Content: "Add the retry loop", CreatedAt: at.Add(-time.Nanosecond)},
		{ID: "at", Role: "assistant", Content: "Retry is in place", CreatedAt: at},
		{ID: "after", Role: "user", Content: "Make the ceiling per-provider", CreatedAt: at.Add(time.Nanosecond)},
		{ID: "unstamped", Role: "assistant", Content: "a row with no instant of its own"},
	}

	kept := sinceLastCommit(rows, &at)
	if len(kept) != 1 || kept[0].ID != "after" {
		t.Errorf("sinceLastCommit kept %+v, want only the row written after the commit", kept)
	}
	if got := sinceLastCommit(rows, nil); len(got) != len(rows) {
		t.Errorf("a task nobody has committed kept %d of %d rows", len(got), len(rows))
	}

	for _, tc := range []struct {
		name     string
		window   commitWindow
		turnText string
		want     bool
	}{
		{"a committed window with no text", commitWindow{committed: &at}, "  \n", true},
		{"a committed window with text", commitWindow{committed: &at}, "Make the ceiling per-provider", false},
		{"a task nobody has ever committed", commitWindow{}, "", false},
	} {
		if got := tc.window.blank(tc.turnText); got != tc.want {
			t.Errorf("%s: blank = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestCommitWindowIncludesOnlyReviewsWithNewChanges(t *testing.T) {
	t.Parallel()
	rows := []types.TaskMessage{{ID: "u1", Role: "user", Content: "Build feature"}}
	rows = append(rows, reviewRows("a1", "r1", "review before changes")...)
	rows = append(rows, toolTurn("a2", "e1", types.ToolEditFile, `{"path":"a.go"}`, `{"output":"edited","success":true}`)...)
	rows = append(rows, reviewRows("a3", "r2", "changed the file")...)
	rows = append(rows, toolTurn("a4", "e2", types.ToolReadFile, `{"path":"a.go"}`, `{"output":"package main","success":true}`)...)
	rows = append(rows, reviewRows("a5", "r3", "review without changes")...)

	got := (commitWindow{rows: rows}).text()
	for _, want := range []string{"Build feature", "changed the file"} {
		if !strings.Contains(got, want) {
			t.Errorf("commit context lost %q:\n%s", want, got)
		}
	}
	for _, gone := range []string{"review before changes", "review without changes"} {
		if strings.Contains(got, gone) {
			t.Errorf("commit context includes %q:\n%s", gone, got)
		}
	}
}

func TestCommitWindowDoesNotUsePreCommitChangesForPostCommitReview(t *testing.T) {
	t.Parallel()
	committed := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	rows := toolTurn("a1", "e1", types.ToolEditFile, `{"path":"a.go"}`, `{"output":"edited","success":true}`)
	rows = append(rows, reviewRows("a2", "r1", "committed review")...)
	for i := range rows {
		rows[i].CreatedAt = committed.Add(-time.Hour)
	}
	postCommit := []types.TaskMessage{{ID: "u2", Role: "user", Content: "Continue", CreatedAt: committed.Add(time.Hour)}}
	postCommit = append(postCommit, reviewRows("a3", "r2", "post-commit review without changes")...)
	for i := range postCommit {
		postCommit[i].CreatedAt = committed.Add(time.Hour)
	}
	rows = append(rows, postCommit...)

	got := (commitWindow{rows: sinceLastCommit(rows, &committed)}).text()
	for _, gone := range []string{"committed review", "post-commit review without changes"} {
		if strings.Contains(got, gone) {
			t.Errorf("commit context includes %q:\n%s", gone, got)
		}
	}
	if !strings.Contains(got, "Continue") || !strings.Contains(got, "the turn's own prose") {
		t.Errorf("commit context did not use the prose fallback:\n%s", got)
	}
}

func TestCommitWindowRetainsCallsOnQualifyingReview(t *testing.T) {
	t.Parallel()
	rows := []types.TaskMessage{
		{ID: "u1", Role: "user", Content: "Build feature"},
		{ID: "a1", Role: "assistant", Content: "Done"},
		toolCallRow("a1", "e1", types.ToolEditFile, `{"path":"a.go"}`, `{"output":"edited","success":true}`),
		toolCallRow("a1", "r1", types.ToolRequestReview, `{"summary":"Changed a.go"}`, `{"output":"review requested","success":true}`),
		toolCallRow("a1", "r2", types.ToolRequestReview, `{"summary":"Review without new changes"}`, `{"output":"review requested","success":true}`),
	}

	got := (commitWindow{rows: rows}).text()
	for _, want := range []string{"Changed a.go", "edit_file", "a.go"} {
		if !strings.Contains(got, want) {
			t.Errorf("commit context lost %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Review without new changes") {
		t.Errorf("commit context includes a nonqualifying review call:\n%s", got)
	}
}

func TestFormatConversationTurns_RequestReviewStaysALabelledTurn(t *testing.T) {
	t.Parallel()
	// The checkpoint-label prompt reads whole turns, unchanged by the commit context.
	messages := []types.ChatMessage{
		{Role: "assistant", Content: "Done", ToolCalls: []types.ToolCallMsg{reviewCallWithSummary("c1", "Fixed the ceiling")}},
	}

	want := "Assistant: Done\nAssistant: request a review: Fixed the ceiling\n\n"
	if got := FormatConversationTurns(messages); got != want {
		t.Errorf("turn text = %q, want %q", got, want)
	}
}

func TestExtractCommitContext_RequestReviewWithOtherToolCalls(t *testing.T) {
	t.Parallel()
	// The request_review turn also carries other tool calls: the assistant message is included
	// verbatim (all ToolCalls preserved) and all its tool results come along.
	messages := []types.ChatMessage{
		{Role: "user", Content: "Build feature"},
		{Role: "assistant", Content: "Done", ToolCalls: []types.ToolCallMsg{
			toolCallMsg("call_edit", "edit_file"),
			reviewCall("call_review"),
		}},
		{Role: "tool", Content: "edited", ToolCallID: "call_edit"},
		{Role: "tool", Content: "Task complete", ToolCallID: "call_review"},
	}

	result := ExtractCommitContext(messages)

	if len(result) != 4 {
		t.Fatalf("expected 4 messages, got %d: %v", len(result), contentOf(result))
	}
	if len(result[1].ToolCalls) != 2 || result[1].ToolCalls[0].ID != "call_edit" || result[1].ToolCalls[1].ID != "call_review" {
		t.Errorf("assistant tool calls = %+v, want [call_edit call_review]", result[1].ToolCalls)
	}
	toolRoles := 0
	for _, m := range result {
		if m.Role == "tool" {
			toolRoles++
		}
	}
	if toolRoles != 2 {
		t.Errorf("expected 2 tool results, got %d", toolRoles)
	}
}

func toolCallRow(assistantID, callID, toolName, rawArgs, result string) types.TaskMessage {
	return types.TaskMessage{
		Role:           "tool_call",
		AssistantMsgID: assistantID,
		ToolCalls:      fmt.Sprintf(`{"tool_id":%q,"tool_name":%q,"raw_args":%q}`, callID, toolName, rawArgs),
		ToolResult:     result,
	}
}

func toolTurn(assistantID, callID, toolName, rawArgs, result string) []types.TaskMessage {
	return []types.TaskMessage{
		{ID: assistantID, Role: "assistant"},
		toolCallRow(assistantID, callID, toolName, rawArgs, result),
	}
}

func reviewRows(assistantID, callID, summary string) []types.TaskMessage {
	args := "{}"
	if summary != "" {
		args = fmt.Sprintf(`{"summary":%q}`, summary)
	}
	return []types.TaskMessage{
		{ID: assistantID, Role: "assistant", Content: "the turn's own prose"},
		toolCallRow(assistantID, callID, types.ToolRequestReview, args, `{"output":"Task complete","success":true}`),
	}
}

func TestReviewSummaries_OnlyChangesSincePreviousReview(t *testing.T) {
	t.Parallel()
	rows := []types.TaskMessage{{ID: "u1", Role: "user", Content: "the task prompt"}}
	rows = append(rows, reviewRows("a1", "c1", "review without changes")...)
	rows = append(rows, toolTurn("a2", "c2", types.ToolEditFile, `{"path":"client.go"}`, `{"output":"edited","success":true}`)...)
	rows = append(rows, reviewRows("a3", "c3", "changed the client")...)
	rows = append(rows, toolTurn("a4", "c4", types.ToolReadFile, `{"path":"client.go"}`, `{"output":"package main","success":true}`)...)
	rows = append(rows, reviewRows("a5", "c5", "review without new changes")...)

	if got, want := reviewSummaries(rows), "changed the client"; got != want {
		t.Errorf("reviewSummaries = %q, want %q", got, want)
	}
}

func TestReviewSummaries_EveryReviewInOrder(t *testing.T) {
	t.Parallel()
	rows := toolTurn("a1", "c1", types.ToolEditFile, `{"path":"client.go"}`, `{"output":"edited","success":true}`)
	rows = append(rows, reviewRows("a2", "c2", "Added the retry loop")...)
	rows = append(rows, toolTurn("a3", "c3", types.ToolWriteFile, `{"path":"config.go","content":"package config"}`, `{"output":"wrote","success":true}`)...)
	rows = append(rows, reviewRows("a4", "c4", "Made the ceiling per-provider")...)

	if got, want := reviewSummaries(rows), "Added the retry loop\n\nMade the ceiling per-provider"; got != want {
		t.Errorf("reviewSummaries = %q, want %q", got, want)
	}
}

func TestReviewSummaries_NothingReviewed(t *testing.T) {
	t.Parallel()
	rows := []types.TaskMessage{
		{ID: "u1", Role: "user", Content: "the task prompt"},
		{ID: "a1", Role: "assistant", Content: "worked on it"},
	}
	if got := reviewSummaries(rows); got != "" {
		t.Errorf("reviewSummaries with no review = %q, want empty", got)
	}
	if got := reviewSummaries(reviewRows("a2", "c2", "")); got != "" {
		t.Errorf("reviewSummaries with a summary-less review = %q, want empty", got)
	}
}

func TestReviewSummaries_RepeatAppearsOnce(t *testing.T) {
	t.Parallel()
	rows := toolTurn("a1", "c1", types.ToolEditFile, `{"path":"parser.go"}`, `{"output":"edited","success":true}`)
	rows = append(rows, reviewRows("a2", "c2", "Fixed the parser")...)
	rows = append(rows, toolTurn("a3", "c3", types.ToolEditFile, `{"path":"parser.go"}`, `{"output":"edited","success":true}`)...)
	rows = append(rows, reviewRows("a4", "c4", "Fixed the parser")...)
	rows = append(rows, toolTurn("a5", "c5", types.ToolEditFile, `{"path":"parser_test.go"}`, `{"output":"edited","success":true}`)...)
	rows = append(rows, reviewRows("a6", "c6", "And the tests")...)

	if got, want := reviewSummaries(rows), "Fixed the parser\n\nAnd the tests"; got != want {
		t.Errorf("reviewSummaries = %q, want %q", got, want)
	}
}

func TestReviewSummaries_QualifyingToolCalls(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		toolName string
		rawArgs  string
	}{
		{name: "write file", toolName: types.ToolWriteFile, rawArgs: `{"path":"a.go"}`},
		{name: "edit file", toolName: types.ToolEditFile, rawArgs: `{"path":"a.go"}`},
		{name: "LSP rename", toolName: types.ToolLSPRename, rawArgs: `{}`},
		{name: "state changing bash", toolName: types.ToolBash, rawArgs: `{"command":"sed -i s/a/b/ a.go"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rows := toolTurn("a1", "c1", tt.toolName, tt.rawArgs, `{"success":true}`)
			rows = append(rows, reviewRows("a2", "c2", "changed")...)
			if got := reviewSummaries(rows); got != "changed" {
				t.Errorf("reviewSummaries = %q, want changed", got)
			}
		})
	}
}

func TestReviewSummaries_IgnoresNonModifyingToolCalls(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		toolName string
		rawArgs  string
		result   string
	}{
		{name: "read file", toolName: types.ToolReadFile, rawArgs: `{"path":"a.go"}`, result: `{"success":true}`},
		{name: "read-only bash", toolName: types.ToolBash, rawArgs: `{"command":"cat a.go"}`, result: `{"success":true}`},
		{name: "failed edit", toolName: types.ToolEditFile, rawArgs: `{"path":"a.go"}`, result: `{"success":false}`},
		{name: "interrupted write", toolName: types.ToolWriteFile, rawArgs: `{"path":"a.go"}`, result: `{"success":true,"interrupted":true}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rows := toolTurn("a1", "c1", tt.toolName, tt.rawArgs, tt.result)
			rows = append(rows, reviewRows("a2", "c2", "not included")...)
			if got := reviewSummaries(rows); got != "" {
				t.Errorf("reviewSummaries = %q, want empty", got)
			}
		})
	}
}

// TestEstimatePromptTokens prices the request about to be sent. A row's ceiling is the load-bearing
// half: counting bytes the provider never receives (an attachment's base64, a Content the parts
// replaced) is the error that makes a turn look too big to send.
func TestEstimatePromptTokens(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		messages  []types.ChatMessage
		minTokens int
		maxTokens int // 0 leaves that side open
	}{
		{
			name:      "PlainContent",
			messages:  []types.ChatMessage{{Role: "user", Content: "hello world this is a test"}},
			minTokens: 5, maxTokens: 15, // 6 words * 1.3
		},
		{
			name:      "WithReasoning",
			messages:  []types.ChatMessage{{Role: "assistant", Content: "answer", ReasoningContent: "let me think about this carefully step by step"}},
			minTokens: 10, maxTokens: 20, // 1 + 9 words * 1.3
		},
		{
			name: "ContentParts",
			messages: []types.ChatMessage{{Role: "user", ContentParts: []types.ContentPart{
				{Type: "text", Text: "check this image for me please"},
				{Type: "image", ImageSource: &types.ImageSource{Type: "base64", MediaType: "image/png", Data: "abc123"}},
			}}},
			minTokens: 5, maxTokens: 15, // 6 words * 1.3, and the base64 stays uncounted
		},
		{
			name: "ContentPartsOverridesContent",
			messages: []types.ChatMessage{{Role: "user", Content: "this should be ignored", ContentParts: []types.ContentPart{
				{Type: "text", Text: "this should be counted"},
			}}},
			// Both texts are 4 words, so the ceiling is what proves Content was replaced, not appended.
			maxTokens: 10,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tokens := estimatePromptTokens(tt.messages)
			if tokens < tt.minTokens || tokens > tt.maxTokens {
				t.Errorf("estimatePromptTokens = %d, want %d..%d", tokens, tt.minTokens, tt.maxTokens)
			}
		})
	}
}

// chatMsg is one message of a conversation fixture.
func chatMsg(role, content string) types.ChatMessage {
	return types.ChatMessage{Role: role, Content: content}
}

// asstWithCall is the assistant row a tool call belongs to; toolAnswer is the tool row that answers it.
// The renderers see a call only through that pair, so every fixture below needs both.
func asstWithCall(id, name, args string) types.ChatMessage {
	return types.ChatMessage{Role: "assistant", ToolCalls: []types.ToolCallMsg{{
		ID: id, Type: "function",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: name, Arguments: args},
	}}}
}

func toolAnswer(callID, content string) types.ChatMessage {
	return types.ChatMessage{Role: "tool", Content: content, ToolCallID: callID}
}

// TestExtractLastTurns covers what a commit-message prompt is built from: turns, not messages — the
// system prompt never appears, at most lastTurnsForPrompt turns are kept and they are the last ones, and
// a turn the model never answered still counts as a turn, or the question it asks disappears.
func TestExtractLastTurns(t *testing.T) {
	t.Parallel()
	threeTurns := []types.ChatMessage{
		chatMsg("system", "system prompt"),
		chatMsg("user", "Turn 1 user"), chatMsg("assistant", "Turn 1 assistant"),
		chatMsg("user", "Turn 2 user"), chatMsg("assistant", "Turn 2 assistant"),
		chatMsg("user", "Turn 3 user"), chatMsg("assistant", "Turn 3 assistant"),
	}
	fiveTurns := []types.ChatMessage{chatMsg("system", "system prompt")}
	for i := 1; i <= 5; i++ {
		fiveTurns = append(fiveTurns, chatMsg("user", fmt.Sprintf("Turn %d", i)), chatMsg("assistant", fmt.Sprintf("A%d", i)))
	}

	for _, tc := range []struct {
		name     string
		messages []types.ChatMessage
		want     []types.ChatMessage
		min      int
	}{
		{name: "nothing to take", messages: nil},
		{name: "a system prompt is not a turn", messages: []types.ChatMessage{chatMsg("system", "You are a helpful assistant")}},
		{
			name:     "one turn",
			messages: []types.ChatMessage{chatMsg("system", "system prompt"), chatMsg("user", "Hello"), chatMsg("assistant", "Hi there")},
			want:     []types.ChatMessage{chatMsg("user", "Hello"), chatMsg("assistant", "Hi there")},
		},
		{
			name:     "three turns all fit",
			messages: threeTurns,
			want:     threeTurns[1:],
		},
		{
			name:     "only the last three turns",
			messages: fiveTurns,
			want:     []types.ChatMessage{chatMsg("user", "Turn 3"), chatMsg("assistant", "A3"), chatMsg("user", "Turn 4"), chatMsg("assistant", "A4"), chatMsg("user", "Turn 5"), chatMsg("assistant", "A5")},
		},
		{
			name: "a turn keeps the rows its tool calls made",
			messages: []types.ChatMessage{
				chatMsg("system", "system prompt"),
				chatMsg("user", "Read a file"),
				asstWithCall("call_1", "read_file", `{"path":"foo.txt"}`),
				toolAnswer("call_1", "file contents"),
				chatMsg("assistant", "Here is the content"),
				chatMsg("user", "Thanks"),
				chatMsg("assistant", "You're welcome"),
			},
			min: 4,
		},
		{
			name:     "an unanswered turn is still a turn",
			messages: []types.ChatMessage{chatMsg("system", "system prompt"), chatMsg("user", "Turn 1"), chatMsg("assistant", "A1"), chatMsg("user", "Turn 2 (no response yet)")},
			want:     []types.ChatMessage{chatMsg("user", "Turn 1"), chatMsg("assistant", "A1"), chatMsg("user", "Turn 2 (no response yet)")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractLastTurns(tc.messages)
			if tc.min > 0 {
				if len(got) < tc.min {
					t.Fatalf("expected at least %d messages, got %d", tc.min, len(got))
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d messages, want %d: %+v", len(got), len(tc.want), got)
			}
			for i, want := range tc.want {
				if got[i].Role != want.Role || got[i].Content != want.Content {
					t.Errorf("message[%d] = %s:%q, want %s:%q", i, got[i].Role, got[i].Content, want.Role, want.Content)
				}
			}
		})
	}
}

// TestFormatConversationTurns covers the prompt text a commit label or a summary reads: a tool call is
// described in its assistant line and its result row never stands alone, a create_task/edit_task line
// names what the call produced (and its failure quotes the error), and no call with no recorded result
// may read as a success.
func TestFormatConversationTurns(t *testing.T) {
	t.Parallel()
	const createdJSON = `{"task_id":"frost-amber-quartz","title":"New task"}`
	const editedJSON = `{"task_id":"frost-amber-quartz","title":"New title","status":"updated"}`

	for _, tc := range []struct {
		name       string
		messages   []types.ChatMessage
		want       string
		wantSuffix string
		contains   []string
		absent     []string
	}{
		{
			name:     "a plain exchange",
			messages: []types.ChatMessage{chatMsg("user", "Hello"), chatMsg("assistant", "Hi there")},
			want:     "User: Hello\n\nAssistant: Hi there\n\n",
		},
		{
			name: "a tool call is described, its result row is not echoed",
			messages: []types.ChatMessage{
				asstWithCall("call_1", "read_file", `{"path":"foo.txt"}`),
				toolAnswer("call_1", "file contents"),
			},
			contains: []string{"I used the read_file tool to", "foo.txt"},
			absent:   []string{"[Tool result]"},
		},
		{
			name:     "a standalone tool row is skipped",
			messages: []types.ChatMessage{{Role: "tool", Content: strings.Repeat("x", 600)}},
			want:     "",
		},
		{
			name: "blank lines never stack, and every block ends with one",
			messages: []types.ChatMessage{
				chatMsg("user", "Fix the bug\n\n"),
				asstWithCall("call_1", "read_file", `{"path":"foo.go"}`),
				toolAnswer("call_1", "file contents"),
				chatMsg("assistant", "Done!\n"),
			},
			absent:     []string{"\n\n\n"},
			wantSuffix: "\n\n",
		},
		{
			name: "a created task is named by id and title",
			messages: []types.ChatMessage{
				asstWithCall("call_1", "create_task", `{"title":"New task"}`),
				toolAnswer("call_1", createdJSON),
			},
			contains: []string{"I used the create_task tool to create task ID: frost-amber-quartz, title: New task"},
			absent:   []string{"which was"},
		},
		{
			name: "a failed create quotes the error",
			messages: []types.ChatMessage{
				asstWithCall("call_1", "create_task", `{"title":"New task"}`),
				toolAnswer("call_1", "error: project not found"),
			},
			contains: []string{"but was unsuccessful. Error: error: project not found"},
		},
		{
			name: "an edited task is named by id and title",
			messages: []types.ChatMessage{
				asstWithCall("call_1", "edit_task", `{"task_id":"frost-amber-quartz","title":"New title"}`),
				toolAnswer("call_1", editedJSON),
			},
			contains: []string{"I used the edit_task tool to edit task ID: frost-amber-quartz, title: New title"},
		},
		{
			name: "a failed edit quotes the error",
			messages: []types.ChatMessage{
				asstWithCall("call_1", "edit_task", `{"task_id":"frost-amber-quartz","title":"New title"}`),
				toolAnswer("call_1", "tool edit_task failed: task frost-amber-quartz not found"),
			},
			contains: []string{
				"I used the edit_task tool to edit but was unsuccessful. Error:",
				"task frost-amber-quartz not found",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatConversationTurns(tc.messages)
			if tc.want != "" || len(tc.contains) == 0 && len(tc.absent) == 0 {
				if got != tc.want {
					t.Errorf("output = %q, want %q", got, tc.want)
				}
			}
			if tc.wantSuffix != "" && !strings.HasSuffix(got, tc.wantSuffix) {
				t.Errorf("expected trailing %q, got: %q", tc.wantSuffix, got[len(got)-5:])
			}
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("output missing %q, got:\n%s", want, got)
				}
			}
			for _, notWant := range tc.absent {
				if strings.Contains(got, notWant) {
					t.Errorf("output contains %q, got:\n%s", notWant, got)
				}
			}
		})
	}
}

// TestIsTaskID pins the shape of a task ID (three dictionary words) at the one place that
// decides whether a token in a command line is an ID. The invalid rows are the interesting
// ones: two words, four words, an empty string and the dash-adjacent forms must all read as
// prose, or a model's sentence starts being parsed as a task reference.
func TestIsTaskID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id   string
		want bool
	}{
		{id: "frost-amber-quartz", want: true},
		{id: "abc-def-ghi", want: true},
		{id: "a-b-c", want: true},
		{id: "", want: false},
		{id: "foo", want: false},
		{id: "foo-bar", want: false},
		{id: "foo-bar-baz-qux", want: false},
		{id: "-foo-bar", want: false},
		{id: "foo--bar", want: false},
		{id: "foo-bar-", want: false},
	}

	for _, tc := range cases {
		name := tc.id
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			if got := isTaskID(tc.id); got != tc.want {
				t.Errorf("isTaskID(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}

// TestFormatToolAction covers the one-line label the commit-message generator sees instead
// of a tool call's full arguments.
func TestFormatToolAction(t *testing.T) {
	t.Parallel()
	cases := []struct {
		tool string
		args string
		want string
	}{
		{tool: "create_task", args: `{"title":"Test task"}`, want: "create"},
		{tool: "edit_task", args: `{"task_id":"frost-amber-quartz","title":"New title"}`, want: "edit"},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			if got := formatToolAction(tc.tool, tc.args); got != tc.want {
				t.Errorf("formatToolAction(%q, …) = %q, want %q", tc.tool, got, tc.want)
			}
		})
	}
}

// TestFormatToolResult covers how a tool call's result is rendered back into the commit
// message context. Two things are pinned per row: what a SUCCESS names (the task id and
// title, falling back to "a task" when the result is not JSON or carries no id) and what a
// FAILURE leaks (create_task/edit_task quote the error, other tools only say it failed).
// The pending row matters too — a call with no recorded result must not claim success.
func TestFormatToolResult(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		tool    string
		status  string
		results map[string]string
		want    string
	}{
		{
			name: "create_task with id and title", tool: "create_task", status: "successful",
			results: map[string]string{"call_1": `{"task_id":"frost-amber-quartz","title":"New task"}`},
			want:    "task ID: frost-amber-quartz, title: New task",
		},
		{
			name: "create_task with a non-JSON result", tool: "create_task", status: "successful",
			results: map[string]string{"call_1": "Task created successfully"},
			want:    "a task",
		},
		{
			name: "create_task with an id only", tool: "create_task", status: "successful",
			results: map[string]string{"call_1": `{"task_id":"frost-amber-quartz"}`},
			want:    "task ID: frost-amber-quartz",
		},
		{
			name: "create_task failure quotes the error", tool: "create_task", status: "unsuccessful",
			results: map[string]string{"call_1": "error: project not found"},
			want:    "but was unsuccessful. Error: error: project not found",
		},
		{
			// No recorded result at all must not read as success.
			name: "create_task still pending", tool: "create_task", status: "pending",
			results: map[string]string{},
			want:    "a task",
		},
		{
			name: "edit_task with id and title", tool: "edit_task", status: "successful",
			results: map[string]string{"call_1": `{"task_id":"frost-amber-quartz","title":"New title","status":"updated"}`},
			want:    "task ID: frost-amber-quartz, title: New title",
		},
		{
			name: "edit_task failure quotes the error", tool: "edit_task", status: "unsuccessful",
			results: map[string]string{"call_1": "tool edit_task failed: task frost-amber-quartz not found"},
			want:    "but was unsuccessful. Error: tool edit_task failed: task frost-amber-quartz not found",
		},
		{
			name: "other tool success", tool: "read_file", status: "successful",
			results: map[string]string{"call_1": "file contents"},
			want:    "which was successful",
		},
		{
			// Unlike create_task/edit_task, an unnamed tool's error text is not echoed.
			name: "other tool failure", tool: "read_file", status: "unsuccessful",
			results: map[string]string{"call_1": "error: file not found"},
			want:    "which was unsuccessful",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatToolResult(tc.tool, "call_1", tc.status, tc.results)
			if got != tc.want {
				t.Errorf("formatToolResult(%q, %s) = %q, want %q", tc.tool, tc.status, got, tc.want)
			}
		})
	}
}

func TestBuildCommitConversation_MergesToolCallsIntoAssistant(t *testing.T) {
	t.Parallel()
	taskMsgs := []types.TaskMessage{
		{Role: "user", Content: "Fix the bug"},
		{Role: "assistant", Content: "Let me check the file"},
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_1","tool_name":"read_file","args":{"path":"foo.go"},"raw_args":"{\"path\":\"foo.go\"}"}`, ToolResult: `{"output":"file contents","success":true,"duration":10}`},
		{Role: "assistant", Content: "I see the issue"},
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_2","tool_name":"edit_file","args":{"path":"foo.go"},"raw_args":"{\"path\":\"foo.go\",\"edits\":[...]}"}`, ToolResult: `{"output":"Edited foo.go (1 edit(s) applied)","success":true,"duration":5}`},
		{Role: "assistant", Content: "Done!"},
	}

	messages := BuildConversationFromTaskMessages(taskMsgs)

	if len(messages) != 6 {
		t.Fatalf("expected 6 messages, got %d", len(messages))
	}

	if messages[1].Role != "assistant" || len(messages[1].ToolCalls) != 1 {
		t.Error("expected first assistant to have merged tool call")
	}
	if messages[1].ToolCalls[0].Function.Name != "read_file" {
		t.Errorf("expected read_file, got %s", messages[1].ToolCalls[0].Function.Name)
	}

	if messages[2].Role != "tool" || messages[2].ToolCallID != "call_1" {
		t.Errorf("expected tool result message with call_1, got role=%s toolCallID=%s", messages[2].Role, messages[2].ToolCallID)
	}

	if messages[3].Role != "assistant" || len(messages[3].ToolCalls) != 1 {
		t.Error("expected second assistant to have merged tool call")
	}
	if messages[3].ToolCalls[0].Function.Name != "edit_file" {
		t.Errorf("expected edit_file, got %s", messages[3].ToolCalls[0].Function.Name)
	}
}

func TestBuildCommitConversation_OrphanToolRowsIgnored(t *testing.T) {
	t.Parallel()
	// A tool_call row with no assistant row to own it belongs to nothing. The utility
	// conversation is built by the same groupTaskMessages the LLM context uses, so the row
	// contributes neither a call nor a result here either — an orphan result with no call is
	// noise a commit-message prompt cannot act on.
	taskMsgs := []types.TaskMessage{
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_1","tool_name":"read_file","raw_args":"{}"}`, ToolResult: `{"output":"contents","success":true}`},
		{Role: "user", Content: "Hello"},
	}

	messages := BuildConversationFromTaskMessages(taskMsgs)

	if len(messages) != 1 || messages[0].Role != "user" {
		t.Fatalf("expected only the user message, got %+v", messages)
	}
}

func TestBuildCommitConversation_AdvisoryRowKeepsToolRows(t *testing.T) {
	t.Parallel()
	// A note written between an assistant row and its tool_call rows must not cost the commit message
	// that turn's calls and results.
	taskMsgs := []types.TaskMessage{
		{ID: "a1", Role: "user", Content: "Fix it"},
		{ID: "as-1", Role: "assistant", Content: "editing"},
		{Role: "tool_call", AssistantMsgID: "as-1", ToolCalls: `{"tool_id":"call_1","tool_name":"edit_file","raw_args":"{\"path\":\"a.go\"}"}`, ToolResult: `{"output":"Edited a.go","success":true}`},
		{Role: "advisory", Content: "LSP diagnostics for this turn's changes (1 file with findings):\n\nFix issues in a.go:\n1. line 3 error"},
		{Role: "tool_call", AssistantMsgID: "as-1", ToolCalls: `{"tool_id":"call_2","tool_name":"edit_file","raw_args":"{\"path\":\"b.go\"}"}`, ToolResult: `{"output":"Edited b.go","success":true}`},
	}

	messages := BuildConversationFromTaskMessages(taskMsgs)

	if len(messages) != 5 {
		t.Fatalf("expected user, assistant, 2 tool results, advisory, got %d: %+v", len(messages), messages)
	}
	if len(messages[1].ToolCalls) != 2 {
		t.Fatalf("assistant rebuilt with %d tool calls, want 2", len(messages[1].ToolCalls))
	}
	if messages[2].ToolCallID != "call_1" || messages[3].ToolCallID != "call_2" {
		t.Errorf("tool results = %q, %q, want call_1, call_2", messages[2].ToolCallID, messages[3].ToolCallID)
	}
	if messages[4].Role != "advisory" {
		t.Fatalf("last rebuilt message = %q, want advisory (it follows the work it comments on)", messages[4].Role)
	}

	// The note itself never reaches the prompt text — FormatConversationTurns has no case
	// for it — but it must not be attributed to the user either.
	turnText := FormatConversationTurns(messages)
	if strings.Contains(turnText, "User: LSP diagnostics") {
		t.Errorf("advisory attributed to the user:\n%s", turnText)
	}
}

func TestFormatConversationTurns_FullPipeline(t *testing.T) {
	t.Parallel()
	taskMsgs := []types.TaskMessage{
		{Role: "user", Content: "Fix the login bug"},
		{Role: "assistant", Content: "Let me check the auth file"},
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_1","tool_name":"read_file","args":{"path":"src/auth.go"},"raw_args":"{\"path\":\"src/auth.go\"}"}`, ToolResult: `{"output":"package auth","success":true,"duration":10}`},
		{Role: "assistant", Content: "I see the issue. Let me fix it."},
		{Role: "tool_call", ToolCalls: `{"tool_id":"call_2","tool_name":"edit_file","args":{"path":"src/auth.go"},"raw_args":"{\"path\":\"src/auth.go\"}"}`, ToolResult: `{"output":"Edited src/auth.go (1 edit(s) applied)","success":true,"duration":5}`},
	}

	conversation := BuildConversationFromTaskMessages(taskMsgs)
	turns := ExtractLastTurns(conversation)
	result := FormatConversationTurns(turns)

	if !strings.Contains(result, "I used the read_file tool to") {
		t.Errorf("expected read_file description, got:\n%s", result)
	}
	if !strings.Contains(result, "src/auth.go") {
		t.Errorf("expected file path, got:\n%s", result)
	}
	if !strings.Contains(result, "I used the edit_file tool to") {
		t.Errorf("expected edit_file description, got:\n%s", result)
	}
	if strings.Contains(result, "[tool:") {
		t.Error("should not contain old [tool: format")
	}
	if strings.Contains(result, "[Tool result]") {
		t.Error("should not contain [Tool result] format")
	}
}
