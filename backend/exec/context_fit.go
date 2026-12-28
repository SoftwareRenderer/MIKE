package exec

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"mike/backend/types"
	"mike/pkg/logging"
)

// This file decides whether a request fits the model's context window, and what to cut when it does not;
// whether the conversation has grown too long is summarize.go's decision.

// promptBudget is the summarization threshold; an unreported window returns 0.
func promptBudget(contextWindow, thresholdPct int) int {
	if contextWindow <= 0 {
		return 0
	}
	if thresholdPct <= 0 || thresholdPct > 100 {
		thresholdPct = defaultSummarizeThreshold
	}
	return contextWindow * thresholdPct / 100
}

// promptReserve is half the window outside the summarization threshold, rounded up.
// A positive window retains one token for the prompt.
func promptReserve(contextWindow, thresholdPct int) int {
	if contextWindow <= 0 {
		return 0
	}
	remaining := contextWindow - promptBudget(contextWindow, thresholdPct)
	reserve := (remaining + 1) / 2
	return min(reserve, contextWindow-1)
}

func outboundPromptBudget(contextWindow, thresholdPct int) int {
	if contextWindow <= 0 {
		return 0
	}
	return contextWindow - promptReserve(contextWindow, thresholdPct)
}

// overflowCause is why a request is too large, which decides what to do about it.
type overflowCause int

const (
	// causeUnknown: nothing was measured against a budget, because no window was reported. It asks for
	// nothing, as causeFits does, and an unset cause is never mistaken for a request that was checked.
	causeUnknown overflowCause = iota
	// causeFits: the request sits inside the budget the model's reported window allows.
	causeFits
	// causeHistory: the conversation alone is past the budget, and only a summary moves it — everything
	// older than the summary stops being sent.
	causeHistory
	// causeToolOutput: the conversation fits and the newest tool results do not, so the results are cut.
	causeToolOutput
)

func classifyOverflow(requestTokens, historyTokens, budget int) overflowCause {
	switch {
	case budget <= 0:
		return causeUnknown // a window nobody reported is no judgement at all
	case requestTokens <= budget:
		return causeFits
	case historyTokens > budget:
		return causeHistory
	default:
		return causeToolOutput
	}
}

// lastAssistantIndex is the boundary shared by the request split and the reported-count correction.
func lastAssistantIndex(messages []types.ChatMessage) int {
	for i, message := range slices.Backward(messages) {
		if message.Role == "assistant" {
			return i
		}
	}
	return -1
}

// requestSplit returns what a request costs and what the same request costs without the tool batch
// after its latest assistant row. A later answer makes an older batch part of the conversation.
func requestSplit(messages []types.ChatMessage) (int, int) {
	total := estimatePromptTokens(messages)
	if last := lastAssistantIndex(messages); last >= 0 {
		return total, estimatePromptTokens(requestHistoryMessages(messages, last))
	}
	return total, total
}

// requestHistoryMessages returns messages without the content of the tool batch following last.
// The tool rows stay so the provider renderer does not invent a long unanswered-call result.
func requestHistoryMessages(messages []types.ChatMessage, last int) []types.ChatMessage {
	if last < 0 {
		return messages
	}
	end := last + 1
	for end < len(messages) && messages[end].Role == "tool" {
		end++
	}
	if end == last+1 {
		return messages
	}
	history := append([]types.ChatMessage(nil), messages...)
	for i := last + 1; i < end; i++ {
		history[i].Content = ""
		history[i].ContentParts = nil
	}
	return history
}

func requestSplitMeasured(messages []types.ChatMessage, measure requestMeasure) (total, history int, err error) {
	total, err = measure(messages)
	if err != nil {
		return 0, 0, err
	}
	history, err = measure(requestHistoryMessages(messages, lastAssistantIndex(messages)))
	if err != nil {
		return 0, 0, err
	}
	return total, history, nil
}

// conversationTokens is what a request costs without its newest tool batch.
func conversationTokens(messages []types.ChatMessage) int {
	_, history := requestSplit(messages)
	return history
}

// lastReportedCount is the provider's count for this conversation: from the last call, or from the
// stored row used when a run resumes.
func lastReportedCount(lc *loopContext) int {
	if lc.usage != nil && lc.usage.PromptTokens > 0 {
		return lc.usage.PromptTokens
	}
	return lc.reportedPrompt
}

// reportedPromptBoundary returns the provider's last prompt count and the index of the assistant
// answer it priced. It returns zero when no usable count describes the current conversation.
func reportedPromptBoundary(lc *loopContext) (count, last int) {
	if lc == nil {
		return 0, 0
	}
	count = lastReportedCount(lc)
	if count <= 0 {
		return 0, 0
	}
	last = lastAssistantIndex(lc.messages)
	if last < 0 {
		return 0, 0
	}
	for _, message := range lc.messages[last+1:] {
		if message.Role == "summarization" {
			return 0, 0
		}
	}
	return count, last
}

// reportedConversation is the provider's last prompt count plus the answer and retained tool results
// added since. The estimate cannot price provider framing, so the provider's count anchors the total.
func reportedConversation(lc *loopContext) int {
	counted, last := reportedPromptBoundary(lc)
	if counted <= 0 {
		return 0
	}
	return counted + estimatePromptTokens(requestHistoryMessages(lc.messages[last:], 0))
}

// fitRequestToWindow returns the bounded copy, or nil when no copy can fit. The exec loop uses the
// checked form so an unfitted request is never dialled.
func (te *TaskExecutor) fitRequestToWindow(setup *taskExecSetup, lc *loopContext, activeModel string) []types.ChatMessage {
	messages, err := te.fitRequestToWindowChecked(setup, lc, activeModel)
	if err != nil {
		return nil
	}
	return messages
}

// fitRequestToWindowChecked reports errRequestDoesNotFit when the pinned rows cannot be bounded.
func (te *TaskExecutor) fitRequestToWindowChecked(setup *taskExecSetup, lc *loopContext, activeModel string) ([]types.ChatMessage, error) {
	if lc.manualCompaction != nil && lc.manualCompaction.ctx.Err() != nil {
		te.summarize.retireCompactionHint(setup, lc)
		lc.manualCompaction = nil
	}
	llmMessages := buildLLMContext(lc.messages)
	thresholdBudget := 0
	outboundBudget := 0
	if lc.contextWindow != nil {
		thresholdBudget = promptBudget(*lc.contextWindow, te.configStore.AutoSummarizeThreshold())
		outboundBudget = outboundPromptBudget(*lc.contextWindow, te.configStore.AutoSummarizeThreshold())
	}
	estimator := te.loopRequestEstimator(setup, lc, true)
	measure := estimator.measureProjected
	estimated, history, err := requestSplitMeasured(llmMessages, measure)
	if err != nil {
		return nil, err
	}
	// extra carries the provider's prompt count beyond what the estimate prices.
	extra := estimator.correction(lc)
	cause := classifyOverflow(estimated+extra, history+extra, thresholdBudget)
	if cause == causeUnknown {
		return llmMessages, nil
	}
	if cause == causeHistory {
		answered, pending := compactionHintStatus(lc.messages, setup.task.ID)
		switch {
		case pending && answered && lc.compactionHintFailedLen != len(lc.messages):
			te.summarize.summarizeNow(setup, lc, activeModel, nextCallProceeds)
			llmMessages = buildLLMContext(lc.messages)
			extra = 0
		case !pending && !realUserTurnPending(lc.messages, setup.task.ID) && len(lc.messages) != lc.summarizedAtLen && te.summarize.queueCompactionHint(setup, lc, nil):
			llmMessages = buildLLMContext(lc.messages)
			extra = estimator.correction(lc)
		}
	}
	// trimming uses the final request measure and the same shortfall.
	trimmed, reports, err := trimToFitMeasured(llmMessages, outboundBudget-extra, measure)
	if err != nil {
		return nil, err
	}
	for _, r := range reports {
		logging.For(logging.Exec).With(logging.TaskID, setup.task.ID).Warnf(
			"trimmed %s result to %d tokens, dropping %d, to fit a %d token budget",
			r.toolName, r.keptTokens, r.droppedTokens, outboundBudget)
	}
	if lc.contextWindow != nil {
		bounded, err := boundRequest(trimmed, outboundBudget-extra, setup.task.ID, measure)
		if err != nil {
			return nil, err
		}
		trimmed = bounded
		if !requestHasUser(trimmed) {
			return nil, errRequestDoesNotFit
		}
	}
	return trimmed, nil
}

// minKeptTokens is the floor a trimmed tool result keeps, so the model still sees what the call returned.
const minKeptTokens = 512

// trimReport is one tool result that was shortened, for the operator's log.
type trimReport struct {
	toolName      string
	keptTokens    int
	droppedTokens int
}

// trimToFitMeasured shortens tool results using the same request measure that bounds the request.
// Cutting by text alone can hide provider framing and tool-schema cost until the final bound.
func trimToFitMeasured(messages []types.ChatMessage, limit int, measure requestMeasure) ([]types.ChatMessage, []trimReport, error) {
	kept := make([]types.ChatMessage, len(messages))
	copy(kept, messages)
	names := toolNamesByID(kept)
	cut := make(map[int]bool)
	var reports []trimReport
	for {
		current, err := measure(kept)
		if err != nil {
			return nil, reports, err
		}
		if current <= limit {
			return kept, reports, nil
		}
		over := current - limit
		i := -1
		for j := range kept {
			if kept[j].Role == "tool" && !cut[j] && estimateTokensFromText(kept[j].Content) > minKeptTokens {
				i = j
				break
			}
		}
		if i < 0 {
			return kept, reports, nil
		}
		cut[i] = true
		m := kept[i]
		name := names[m.ToolCallID]
		before := estimateTokensFromText(m.Content)
		// The notice spends the room the cut frees, or a trimmed result would come out longer.
		cost := estimateTokensFromText(trimMarker(name, "", m.Content))
		room := max(before-over-cost, minKeptTokens)
		body := cutToTokens(m.Content, room)
		for {
			kept[i].Content = body + trimMarker(name, body, m.Content)
			afterRequest, err := measure(kept)
			if err != nil {
				return nil, reports, err
			}
			if afterRequest <= limit {
				break
			}
			bodyTokens := estimateTokensFromText(body)
			if bodyTokens <= minKeptTokens {
				break
			}
			// Request framing is not additive. Keep re-measuring one cut rather than adding a second notice.
			nextRoom := max(minKeptTokens, bodyTokens-(afterRequest-limit))
			if nextRoom >= bodyTokens {
				nextRoom = bodyTokens - 1
			}
			nextBody := cutToTokens(m.Content, nextRoom)
			if len(nextBody) >= len(body) {
				nextBody = cutToTokens(m.Content, nextRoom-1)
				if len(nextBody) >= len(body) {
					break
				}
			}
			body = nextBody
		}
		after := estimateTokensFromText(kept[i].Content)
		reports = append(reports, trimReport{toolName: name, keptTokens: after, droppedTokens: before - after})
	}
}

// toolNamesByID maps each tool result to the tool that produced it, which lives in the assistant
// message's tool_calls rather than in the result.
func toolNamesByID(messages []types.ChatMessage) map[string]string {
	names := make(map[string]string)
	for _, m := range messages {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" {
				names[tc.ID] = tc.Function.Name
			}
		}
	}
	return names
}

// trimMarker tells the model how much it missed and how to ask for the rest: a trimmed read is re-read with
// offset and limit, a trimmed command is re-run narrowed.
func trimMarker(toolName, body, original string) string {
	switch toolName {
	case types.ToolReadFile:
		return fmt.Sprintf("\n… (trimmed to %d of %d lines to fit the context window; re-read with offset and limit for the rest)",
			strings.Count(body, "\n")+1, strings.Count(original, "\n")+1)
	case types.ToolBash:
		return fmt.Sprintf("\n… (trimmed to %d of %d bytes to fit the context window; re-run the command narrowed with head, sed -n or grep for the rest)",
			len(body), len(original))
	}
	return fmt.Sprintf("\n… (trimmed to %d of %d bytes to fit the context window)", len(body), len(original))
}

// cutToTokens keeps the longest prefix of text that estimates at target tokens or fewer, ending on a line
// boundary where one exists. A cut mid-statement reads as content, and the model finishes it.
func cutToTokens(text string, target int) string {
	if target <= 0 || estimateTokensFromText(text) <= target {
		return text
	}
	// The estimate counts words and bytes, so the target becomes the room each of them leaves.
	words := wordsIn(target)
	bytes := target * minBytesPerToken
	lines := strings.Split(text, "\n")
	kept := 0
	for kept < len(lines) {
		n := len(strings.Fields(lines[kept]))
		size := len(lines[kept]) + 1
		if n > words || size > bytes {
			break
		}
		words -= n
		bytes -= size
		kept++
	}
	if kept > 0 {
		return strings.Join(lines[:kept], "\n")
	}
	return cutDenseLine(lines[0], target)
}

// cutDenseLine keeps the prefix of a line too dense to stop at a break: the byte room the target implies
// decides where it ends, and the words inside that prefix are then counted back.
func cutDenseLine(line string, target int) string {
	end := min(target*minBytesPerToken, len(line))
	for end > 0 && !utf8.RuneStart(line[end-1]) {
		end--
	}
	cut := line[:end]
	if keep := wordsIn(target); len(strings.Fields(cut)) > keep {
		if ends := wordRe.FindAllStringIndex(cut, keep+1); len(ends) > keep {
			cut = cut[:ends[keep][0]]
		}
	}
	return cut
}
