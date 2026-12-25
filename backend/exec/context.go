package exec

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"mike/backend/prompts"
	"mike/backend/types"
	"mike/pkg/logging"
)

// buildCommitMessages renders prompts/commit_message.tmpl and its user half into the two messages the
// generator is sent.
func buildCommitMessages(turnText string) ([]types.ChatMessage, error) {
	systemPrompt, userPrompt, err := prompts.RenderCommitMessagePrompt(prompts.CommitMessageData{Conversation: turnText})
	if err != nil {
		return nil, err
	}
	return []types.ChatMessage{{Role: "system", Content: systemPrompt}, {Role: "user", Content: userPrompt}}, nil
}

// checkpointLabelPrompt is the system prompt for short git stash checkpoint labels.
const checkpointLabelPrompt = "Generate a short label of 5 words or less describing the file changes. Use imperative mood (e.g. 'Add login validation', 'Fix race condition'). Output ONLY the label, nothing else."

func buildCheckpointLabelMessages(diffStat, turnText string) []types.ChatMessage {
	return []types.ChatMessage{
		{Role: "system", Content: checkpointLabelPrompt},
		{Role: "user", Content: fmt.Sprintf("Recent changes:\n\n%s\n\nGit diff --stat:\n\n%s", turnText, diffStat)},
	}
}

// formatToolAction describes a tool call in words for the transcript.
func formatToolAction(name, arguments string) string {
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return "perform an action"
	}

	switch name {
	case types.ToolReadFile:
		if path := argStr(args, "path"); path != "" {
			return "read `" + path + "`"
		}
	case types.ToolWriteFile:
		if path := argStr(args, "path"); path != "" {
			return "write `" + path + "`"
		}
	case types.ToolEditFile:
		if path := argStr(args, "path"); path != "" {
			return "edit `" + path + "`"
		}
	case types.ToolBash:
		if cmd := argStr(args, "command"); cmd != "" {
			cmd = types.ClipMark(strings.TrimSpace(cmd), 74, "...")
			return "execute `" + cmd + "`"
		}
	case types.ToolRequestReview:
		if summary := strings.TrimSpace(argStr(args, "summary")); summary != "" {
			return "request a review: " + summary
		}
		return "request a review"
	case types.ToolCreateTask:
		return "create"
	case types.ToolEditTask:
		return "edit"
	case types.ToolLSPReferences:
		if path := argStr(args, "path"); path != "" {
			if sym := argStr(args, "symbol"); sym != "" {
				return "find references for `" + sym + "` in `" + path + "`"
			}
			return "find references in `" + path + "`"
		}
	case types.ToolLSPDefinition:
		if path := argStr(args, "path"); path != "" {
			if sym := argStr(args, "symbol"); sym != "" {
				return "find definition of `" + sym + "` in `" + path + "`"
			}
			return "find definition in `" + path + "`"
		}
	case types.ToolLSPHover:
		if path := argStr(args, "path"); path != "" {
			if sym := argStr(args, "symbol"); sym != "" {
				return "hover over `" + sym + "` in `" + path + "`"
			}
			return "get hover info in `" + path + "`"
		}
	case types.ToolLSPRename:
		if path := argStr(args, "path"); path != "" {
			if sym := argStr(args, "symbol"); sym != "" {
				if nn := argStr(args, "new_name"); nn != "" {
					return "rename `" + sym + "` to `" + nn + "` in `" + path + "`"
				}
				return "rename `" + sym + "` in `" + path + "`"
			}
			return "rename a symbol in `" + path + "`"
		}
	}
	return "perform an action"
}

// argStr reads one tool argument. A missing key and a non-string both read as empty, so a caller needs
// only test the result.
func argStr(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}

// reviewSummary extracts the summary from a request_review call.
func reviewSummary(arguments string) string {
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return ""
	}
	return strings.TrimSpace(argStr(args, "summary"))
}

// formatToolStatus reads success or failure out of a tool result.
func formatToolStatus(toolCallID string, toolResults map[string]string) string {
	output, ok := toolResults[toolCallID]
	if !ok {
		return "pending"
	}

	lower := strings.ToLower(output)
	if strings.HasPrefix(lower, "error") || strings.HasPrefix(lower, "failed") || strings.HasPrefix(lower, "tool ") {
		return "unsuccessful"
	}
	return "successful"
}

// isTaskID reports whether a string matches the task ID form (word-word-word).
func isTaskID(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) != 3 {
		return false
	}
	return !slices.Contains(parts, "")
}

// extractTaskFields reads task_id and title out of a JSON tool result.
func extractTaskFields(output string) (taskID, title string) {
	var result map[string]string
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		return "", ""
	}
	return result["task_id"], result["title"]
}

// formatToolResult gives the descriptive result text for a tool call.
func formatToolResult(name, toolCallID string, status string, toolResults map[string]string) string {
	if name == types.ToolCreateTask {
		if status == "successful" {
			taskID, title := extractTaskFields(toolResults[toolCallID])
			if isTaskID(taskID) {
				if title != "" {
					return "task ID: " + taskID + ", title: " + title
				}
				return "task ID: " + taskID
			}
			return "a task"
		}
		if status == "unsuccessful" {
			return "but was unsuccessful. Error: " + strings.TrimSpace(toolResults[toolCallID])
		}
		return "a task"
	}
	if name == types.ToolEditTask {
		if status == "successful" {
			taskID, title := extractTaskFields(toolResults[toolCallID])
			if isTaskID(taskID) {
				if title != "" {
					return "task ID: " + taskID + ", title: " + title
				}
				return "task ID: " + taskID
			}
			return "which was " + status
		}
		if status == "unsuccessful" {
			return "but was unsuccessful. Error: " + strings.TrimSpace(toolResults[toolCallID])
		}
		return "which was " + status
	}
	return "which was " + status
}

// sandboxableTools are the tools that can run inside a sandbox.
var sandboxableTools = map[string]struct{}{
	types.ToolReadFile: {}, types.ToolWriteFile: {}, types.ToolEditFile: {}, types.ToolBash: {},
}

// lspTools always run in an LSP sandbox, whatever the project settings say.
var lspTools = map[string]struct{}{
	types.ToolLSPReferences: {}, types.ToolLSPDefinition: {}, types.ToolLSPHover: {}, types.ToolLSPRename: {},
}

func inToolSet(name string, set map[string]struct{}) bool {
	_, ok := set[name]
	return ok
}

func isSandboxableTool(name string) bool {
	return inToolSet(name, sandboxableTools)
}

func isLSPTool(name string) bool {
	return inToolSet(name, lspTools)
}

// createCheckpoint snapshots the worktree after a turn's tool calls.
func (te *TaskExecutor) createCheckpoint(ctx context.Context, projectID, taskID, assistantMsgID string) {
	// Check for file changes
	statusOut, err := te.worktreeMgr.GitRunInWorktreeOutput(taskID, "status", "--porcelain")
	if err != nil || len(strings.TrimSpace(statusOut)) == 0 {
		return // no changes
	}

	te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeCheckpointPending, Data: map[string]string{"message_id": assistantMsgID}})

	// The snapshot runs in the background, so a slow git never delays the turn. It ends when the snapshot
	// and its pin finish: ctx is checked only before it starts, because a git-family hold is never bounded.
	go func() {
		select {
		case <-ctx.Done():
			return
		default:
		}

		task, _ := te.store.TaskByID(taskID)
		projectID := ""
		if task != nil {
			projectID = task.ProjectID
		}

		// Stage the work, create a snapshot, and unstage new binary files. This avoids stash entries
		// and preserves untracked binaries during restore because `git stash create` lacks `-u`.
		capture := func() (string, error) {
			_ = te.worktreeMgr.GitRunInWorktree(taskID, "add", "-A")
			out, err := te.worktreeMgr.GitRunInWorktreeOutput(taskID, "stash", "create")
			unstageNewBinaryFiles(te.worktreeMgr, taskID)
			return strings.TrimSpace(out), err
		}

		// Both locks are taken in the order docs/locking.md gives — worktree, then stash — and dropped
		// before the pin. syncTargetIntoTask() takes them the same way; the reverse is a deadlock between two
		// tasks of one project, and both waits here are indefinite.
		snapHash, snapErr := func() (string, error) {
			unlockWorktree := te.LockWorktree(taskID)
			defer unlockWorktree()
			// Staging touches the shared index, so the project's stash lock keeps two writers off it.
			if projectID != "" {
				unlockStash := te.worktreeMgr.LockProjectStash(projectID)
				defer unlockStash()
			}
			return capture()
		}()

		// A snapshot is pinned so git cannot prune the object, which keeps the state available for a later
		// restore.
		if snapErr == nil && snapHash != "" {
			if pinErr := te.worktreeMgr.PinTaskSnapshot(taskID, assistantMsgID, snapHash); pinErr != nil {
				snapErr = pinErr
			}
		}

		if snapErr != nil {
			logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("snapshot failed: %v", snapErr)
			te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeCheckpointComplete, Data: map[string]string{
				"message_id":  assistantMsgID,
				"commit_hash": "",
			}})
			return
		}

		// Database uses the hash; a ref keeps the object alive.
		if snapHash != "" {
			_ = te.store.UpdateTaskMessageCommitHash(assistantMsgID, snapHash)
		}

		te.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeCheckpointComplete, Data: map[string]string{
			"message_id":  assistantMsgID,
			"commit_hash": snapHash,
		}})
	}()
}

// GenerateCheckpointLabel generates a short label for a git stash checkpoint, falling back to task title.
func (te *TaskExecutor) GenerateCheckpointLabel(ctx context.Context, taskID, diffStat, turnText string) string {
	task, err := te.store.TaskByID(taskID)
	if err != nil {
		return "file changes"
	}
	serverURL, modelName, _ := te.utilityTarget(task)
	if serverURL == "" || modelName == "" {
		return "file changes"
	}
	fallback := task.Title
	if fallback == "" {
		fallback = "file changes"
	}

	labelMessages := buildCheckpointLabelMessages(diffStat, turnText)

	maxTokens := 10
	usage, label, err := te.ChatCompletion(ctx, serverURL, modelName, labelMessages, &ChatCompletionOpts{MaxTokens: &maxTokens, ReasoningEffort: "off"})
	// The label belongs to this task, so this task pays for it.
	te.PriceCall(taskID, serverURL, modelName, usage)
	if err != nil {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("LLM call failed: %v", err)
		return fallback
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return fallback
	}
	logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("generated: %q", label)
	return label
}

// BuildConversationFromTaskMessages turns stored TaskMessages into ChatMessages for utility prompts.
func BuildConversationFromTaskMessages(taskMsgs []types.TaskMessage) []types.ChatMessage {
	return groupTaskMessages(taskMsgs)
}

// groupTaskMessages rebuilds a conversation from persisted rows, attaching tool calls to assistants.
func groupTaskMessages(taskMsgs []types.TaskMessage) []types.ChatMessage {
	toolRows, totalToolRows := toolCallRowsByOwner(taskMsgs)
	messages := make([]types.ChatMessage, 0, len(taskMsgs))
	attached := 0
	for i, m := range taskMsgs {
		if m.IsLoopHint {
			continue
		}
		switch m.Role {
		case "tool_call":
			// Emitted with its assistant message, never here.
			continue
		case "user":
			if parts, ok := types.ContentParts(m.Content, m.Attachments); ok {
				messages = append(messages, types.ChatMessage{Role: m.Role, ContentParts: parts})
				continue
			}
			messages = append(messages, types.ChatMessage{Role: m.Role, Content: m.Content})
		case "advisory", "summarization":
			// Advisories are kept after a restart because the model still needs them (the
			// merge-conflict instructions are the case that matters); summarization rows ride
			// along and are filtered by buildLLMContext, whose system prompt carries the summary.
			messages = append(messages, types.ChatMessage{Role: m.Role, Content: m.Content})
		case "assistant":
			owned := toolRows[i]
			attached += len(owned)
			msg := types.ChatMessage{Role: m.Role, Content: m.Content}
			if m.ReasoningContent != "" {
				msg.ReasoningContent = m.ReasoningContent
			}
			for _, tc := range owned {
				toolID, toolName, rawArgs := parseToolCallRow(tc)
				if toolID == "" || toolName == "" {
					continue
				}
				msg.ToolCalls = append(msg.ToolCalls, types.ToolCallMsg{ID: toolID, Type: "function"})
				msg.ToolCalls[len(msg.ToolCalls)-1].Function.Name = toolName
				msg.ToolCalls[len(msg.ToolCalls)-1].Function.Arguments = rawArgs
			}
			messages = append(messages, msg)
			for _, tc := range owned {
				if result, ok := toolResultMessage(tc); ok {
					messages = append(messages, result)
				}
			}
		}
	}

	if unattached := totalToolRows - attached; unattached > 0 {
		logging.For(logging.Exec).Infof("dropped %d tool_call rows whose assistant message is not in this thread", unattached)
	}
	return messages
}

// toolCallRowsByOwner maps assistant rows to their tool calls.
func toolCallRowsByOwner(taskMsgs []types.TaskMessage) (map[int][]types.TaskMessage, int) {
	idxByAssistantID := make(map[string]int)
	total := 0
	for i, m := range taskMsgs {
		switch m.Role {
		case "assistant":
			if m.ID != "" {
				idxByAssistantID[m.ID] = i
			}
		case "tool_call":
			total++
		}
	}

	byAssistantIdx := make(map[int][]types.TaskMessage)
	lastAssistantIdx := -1
	for i, m := range taskMsgs {
		switch m.Role {
		case "assistant":
			lastAssistantIdx = i
		case "tool_call":
			ownerIdx := lastAssistantIdx
			if m.AssistantMsgID != "" {
				// An owner id that names no row in this thread attaches to nothing: guessing
				// would stitch a tool call onto a turn that never made it.
				idx, ok := idxByAssistantID[m.AssistantMsgID]
				if !ok {
					continue
				}
				ownerIdx = idx
			}
			if ownerIdx < 0 {
				continue
			}
			byAssistantIdx[ownerIdx] = append(byAssistantIdx[ownerIdx], m)
		}
	}
	return byAssistantIdx, total
}

func parseToolCallRow(m types.TaskMessage) (toolID, toolName, rawArgs string) {
	if m.ToolCalls == "" {
		return "", "", ""
	}
	var tcMap map[string]any
	if err := json.Unmarshal([]byte(m.ToolCalls), &tcMap); err != nil {
		return "", "", ""
	}
	toolID, _ = tcMap["tool_id"].(string)
	toolName, _ = tcMap["tool_name"].(string)
	rawArgs, _ = tcMap["raw_args"].(string)
	return toolID, toolName, rawArgs
}

// toolCallIDFromMessage reads tool_id out of the tool_calls JSON.
func toolCallIDFromMessage(m types.TaskMessage) string {
	if m.ToolCalls == "" {
		return ""
	}
	var tc map[string]any
	if err := json.Unmarshal([]byte(m.ToolCalls), &tc); err != nil {
		return ""
	}
	id, _ := tc["tool_id"].(string)
	return id
}

// toolResultMessage rebuilds the tool role message from a stored result.
func toolResultMessage(m types.TaskMessage) (types.ChatMessage, bool) {
	if m.ToolResult == "" {
		return types.ChatMessage{}, false
	}
	var result map[string]any
	// A row written before a tool's bytes were repaired, or by an older server, holds bytes v2 will not
	// decode; dropping the message here would leave an assistant tool_call with no tool row beside it, so
	// the bytes are made decodable and the row keeps its place. docs/api-contract.md → The JSON era
	if err := json.Unmarshal([]byte(toolResultText(m.ToolResult)), &result); err != nil {
		return types.ChatMessage{}, false
	}
	output, _ := result["output"].(string)
	var success *bool
	if value, ok := result["success"].(bool); ok {
		success = &value
	}
	return types.ChatMessage{Role: "tool", Content: output, ToolCallID: toolCallIDFromMessage(m), ToolResultSuccess: success}, true
}

// collectUniqueModels lists the distinct models across assistant messages.
func collectUniqueModels(taskMsgs []types.TaskMessage) []string {
	seen := make(map[string]bool)
	var models []string
	for _, m := range taskMsgs {
		if m.Role != "assistant" || m.ModelName == "" {
			continue
		}
		if !seen[m.ModelName] {
			seen[m.ModelName] = true
			models = append(models, m.ModelName)
		}
	}
	return models
}

// assistedByModel formats model name for Assisted-by trailer. The name is the configured one, so a
// namespaced id keeps the prefix that distinguishes it.
func assistedByModel(name string) string {
	return "MIKE:" + name
}

// buildAssistedBy formats the Assisted-by trailer lines. A project that wrote its own line gets that
// line alone, and no model is named beside it.
func buildAssistedBy(line string, models []string) string {
	if line != "" {
		return "\n\n" + line
	}
	if len(models) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\nAssisted-by: ")
	for i, m := range models {
		if i > 0 {
			sb.WriteString("\nAssisted-by: ")
		}
		sb.WriteString(assistedByModel(m))
	}
	return sb.String()
}

// buildCommitMessageWithAssistedBy appends the Assisted-by trailers to the commit message body.
func buildCommitMessageWithAssistedBy(body, line string, models []string) string {
	trailer := buildAssistedBy(line, models)
	if trailer == "" {
		return body
	}
	return body + trailer
}

func hasRequestReview(m *types.ChatMessage) bool {
	for _, tc := range m.ToolCalls {
		if tc.Function.Name == types.ToolRequestReview {
			return true
		}
	}
	return false
}

func collectToolIDs(msgs []*types.ChatMessage) map[string]bool {
	ids := make(map[string]bool)
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			ids[tc.ID] = true
		}
	}
	return ids
}

// ExtractCommitContext chooses which turns the commit message generator reads.
func ExtractCommitContext(messages []types.ChatMessage) []types.ChatMessage {
	var firstUser *types.ChatMessage
	var requestReviews []*types.ChatMessage // all request_review assistant messages, chronological

	for i := range messages {
		m := &messages[i]
		if m.Role == "system" {
			continue
		}
		if m.Role == "user" && firstUser == nil {
			firstUser = m
		}
		if m.Role == "assistant" {
			if hasRequestReview(m) {
				requestReviews = append(requestReviews, m)
			}
		}
	}

	if len(requestReviews) == 0 {
		return commitProse(messages)
	}

	toolIDSet := collectToolIDs(requestReviews)

	var result []types.ChatMessage
	if firstUser != nil {
		result = append(result, *firstUser)
	}
	for _, m := range requestReviews {
		result = append(result, *m)
	}
	// A tool result joins the turns it belongs to, so the generator sees what each call returned.
	for i := range messages {
		m := &messages[i]
		if m.Role == "tool" && toolIDSet[m.ToolCallID] {
			result = append(result, *m)
		}
	}
	return result
}

// commitProse returns a thread that has no review as plain text: every user and assistant message, in
// order, and no tool result. An assistant message with no text of its own contributes no row. Tool calls
// are dropped because formatTurns narrates any call it finds on a message.
func commitProse(messages []types.ChatMessage) []types.ChatMessage {
	var result []types.ChatMessage
	for i := range messages {
		m := &messages[i]
		switch m.Role {
		case "user":
			result = append(result, *m)
		case "assistant":
			if m.Content == "" {
				continue
			}
			prose := *m
			prose.ToolCalls = nil
			result = append(result, prose)
		}
	}
	return result
}

// reviewSummaries returns summaries for reviews with file changes since the previous review.
func reviewSummaries(taskMsgs []types.TaskMessage) string {
	messages := groupTaskMessages(taskMsgs)
	qualifying := qualifyingReviewCallIDs(messages, successfulToolCallIDs(taskMsgs))
	seen := make(map[string]bool)
	var summaries []string
	for i := range messages {
		if messages[i].Role != "assistant" {
			continue
		}
		for _, tc := range messages[i].ToolCalls {
			if tc.Function.Name != types.ToolRequestReview || !qualifying[tc.ID] {
				continue
			}
			summary := reviewSummary(tc.Function.Arguments)
			if summary != "" && !seen[summary] {
				seen[summary] = true
				summaries = append(summaries, summary)
			}
		}
	}
	return strings.Join(summaries, "\n\n")
}

// qualifyingReviewCallIDs returns reviews with a successful file-modifying call since the previous review.
func qualifyingReviewCallIDs(messages []types.ChatMessage, successful map[string]bool) map[string]bool {
	qualifying := make(map[string]bool)
	filesModified := false
	for i := range messages {
		if messages[i].Role != "assistant" {
			continue
		}
		for _, tc := range messages[i].ToolCalls {
			if tc.Function.Name == types.ToolRequestReview {
				if filesModified {
					qualifying[tc.ID] = true
				}
				filesModified = false
				continue
			}
			if successful[tc.ID] && isFileModifyingCall(tc.Function.Name, tc.Function.Arguments) {
				filesModified = true
			}
		}
	}
	return qualifying
}

func successfulToolCallIDs(taskMsgs []types.TaskMessage) map[string]bool {
	successful := make(map[string]bool)
	for _, m := range taskMsgs {
		if m.Role != "tool_call" || m.ToolResult == "" {
			continue
		}
		var result struct {
			Success     bool `json:"success"`
			Interrupted bool `json:"interrupted"`
		}
		if err := json.Unmarshal([]byte(m.ToolResult), &result); err != nil || !result.Success || result.Interrupted {
			continue
		}
		if id, _, _ := parseToolCallRow(m); id != "" {
			successful[id] = true
		}
	}
	return successful
}

func isFileModifyingCall(toolName, rawArgs string) bool {
	switch toolName {
	case types.ToolWriteFile, types.ToolEditFile, types.ToolLSPRename:
		return true
	case types.ToolBash:
		return !isReadOnlyCall(toolName, rawArgs)
	default:
		return false
	}
}

// lastTurnsForPrompt is how many turns a prompt that quotes the conversation takes.
const lastTurnsForPrompt = 3

// ExtractLastTurns returns the last lastTurnsForPrompt turns of a conversation.
func ExtractLastTurns(messages []types.ChatMessage) []types.ChatMessage {
	// A turn starts at a user message and holds the assistant and tool_call messages that follow it, up
	// to the next user message.
	var turns [][]types.ChatMessage
	var current []types.ChatMessage

	for _, m := range messages {
		if m.Role == "user" && len(current) > 0 {
			turns = append(turns, current)
			current = nil
		}
		if m.Role == "system" {
			continue
		}
		current = append(current, m)
	}
	if len(current) > 0 {
		turns = append(turns, current)
	}

	if len(turns) > lastTurnsForPrompt {
		turns = turns[len(turns)-lastTurnsForPrompt:]
	}

	var result []types.ChatMessage
	for _, turn := range turns {
		result = append(result, turn...)
	}
	return result
}

// FormatConversationTurns renders chat messages as readable text for prompts.
func FormatConversationTurns(messages []types.ChatMessage) string {
	return formatTurns(messages, oneRowPerTurn)
}

// commitContextText builds the context the commit message generator reads.
func commitContextText(conversation []types.ChatMessage) string {
	return formatTurns(ExtractCommitContext(conversation), foldedRows)
}

func filterCommitReviewCalls(messages []types.ChatMessage, qualifying map[string]bool) []types.ChatMessage {
	filtered := make([]types.ChatMessage, len(messages))
	copy(filtered, messages)
	for i := range filtered {
		if filtered[i].Role != "assistant" {
			continue
		}
		var calls []types.ToolCallMsg
		for _, tc := range filtered[i].ToolCalls {
			if tc.Function.Name == types.ToolRequestReview && !qualifying[tc.ID] {
				continue
			}
			calls = append(calls, tc)
		}
		filtered[i].ToolCalls = calls
	}
	return filtered
}

// turnRender is how the renderer lays a run of assistant rows out. The two readers of the text want
// different shapes: the conversation prompt re-reads each row as the message the model sent, and the
// commit-message prompt reads the run as one passage of work.
type turnRender int

const (
	oneRowPerTurn turnRender = iota // every assistant row carries its own "Assistant:" label
	foldedRows                      // consecutive assistant rows share one label
)

// commitWindow is what a commit message is written from: the thread rows written after the task's last
// commit, and that commit's instant. A task with no instant was never committed, so its whole thread is
// the window.
type commitWindow struct {
	rows      []types.TaskMessage
	committed *time.Time
}

// text renders the window as the transcript the generator is sent.
func (w commitWindow) text() string {
	conversation := BuildConversationFromTaskMessages(w.rows)
	qualifying := qualifyingReviewCallIDs(conversation, successfulToolCallIDs(w.rows))
	return commitContextText(filterCommitReviewCalls(conversation, qualifying))
}

// blank reports that the task has a commit and its rendered text, turnText, holds nothing to describe:
// a reopened task with no turn since that commit. The caller answers with the task's title and asks no
// model.
func (w commitWindow) blank(turnText string) bool {
	return w.committed != nil && strings.TrimSpace(turnText) == ""
}

// sinceLastCommit keeps the thread rows written after the task's last commit, so a reopened task's next
// message covers the new work and not the work that commit already named. A nil since keeps every row; a
// row with no instant of its own goes, because it cannot be placed after the commit. The click that
// commits holds the task's worktree lock, so it does not land inside a tool call.
func sinceLastCommit(rows []types.TaskMessage, since *time.Time) []types.TaskMessage {
	if since == nil {
		return rows
	}
	var kept []types.TaskMessage
	for _, r := range rows {
		if r.CreatedAt.After(*since) {
			kept = append(kept, r)
		}
	}
	return kept
}

// formatTurns renders messages as prompt text.
func formatTurns(messages []types.ChatMessage, render turnRender) string {
	// Map tool IDs to results for status lookup.
	toolResults := make(map[string]string)
	for _, m := range messages {
		if m.Role == "tool" && m.ToolCallID != "" {
			toolResults[m.ToolCallID] = m.Content
		}
	}

	var sb strings.Builder
	inBlock := false
	endBlock := func() {
		if inBlock {
			sb.WriteString("\n\n")
			inBlock = false
		}
	}
	for _, m := range messages {
		switch m.Role {
		case "user":
			endBlock()
			sb.WriteString("User: ")
			sb.WriteString(strings.TrimRight(m.Content, "\n"))
			sb.WriteString("\n\n")
			continue
		case "tool":
			// A standalone tool message has no preceding assistant with ToolCalls, and its text is already
			// in the assistant line when ToolCalls are present.
			continue
		}

		if render == oneRowPerTurn {
			sb.WriteString("Assistant: ")
		}
		// Reasoning rides in its own field after the rebuild (groupTaskMessages keeps it there
		// so toAPIMessage can send it as reasoning_content), and this renderer reads only
		// Content, so fold the reasoning text in here.
		text := m.Content
		if m.ReasoningContent != "" {
			text = m.ReasoningContent + "\n" + m.Content
		}
		if text != "" {
			if render == foldedRows {
				if inBlock {
					sb.WriteString("\n\n")
				} else {
					sb.WriteString("Assistant: ")
					inBlock = true
				}
			}
			sb.WriteString(strings.TrimRight(text, "\n"))
		}
		for _, tc := range m.ToolCalls {
			action := formatToolAction(tc.Function.Name, tc.Function.Arguments)
			if tc.Function.Name == types.ToolRequestReview {
				if render == foldedRows {
					summary := reviewSummary(tc.Function.Arguments)
					if summary == "" {
						continue
					}
					if inBlock {
						sb.WriteString("\n")
					} else {
						sb.WriteString("Assistant: ")
						inBlock = true
					}
					sb.WriteString(summary)
					continue
				}
				sb.WriteString(fmt.Sprintf("\nAssistant: %s", action))
				continue
			}
			status := formatToolStatus(tc.ID, toolResults)
			result := formatToolResult(tc.Function.Name, tc.ID, status, toolResults)
			// This line carries its own label.
			if render == foldedRows {
				if inBlock {
					sb.WriteString("\n")
				}
				inBlock = true
			}
			sb.WriteString(fmt.Sprintf("Assistant: (I used the %s tool to %s %s)",
				tc.Function.Name, action, result))
		}
		if render == oneRowPerTurn {
			sb.WriteString("\n\n")
		}
	}
	endBlock()
	return sb.String()
}
