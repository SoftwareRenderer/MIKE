package exec

import (
	"errors"

	"mike/backend/types"
)

var errRequestDoesNotFit = errors.New("request exceeds the model context window")

type requestMeasure func([]types.ChatMessage) (int, error)

func estimateRequestMeasure(messages []types.ChatMessage) (int, error) {
	return estimatePromptTokens(messages), nil
}

// requestRowPinned keeps rows that a bounded request cannot drop without changing its meaning.
func requestRowPinned(message types.ChatMessage, taskID string) bool {
	switch message.Role {
	case "system", "summarization", "advisory":
		return true
	case "user":
		return message.Content == proceedInstruction || message.Content == compactionHintText(taskID)
	}
	return false
}

type requestTurn struct {
	start  int
	end    int
	pinned bool
}

// requestTurns follows the transcript's turn boundaries: a user row or an assistant row starts a
// turn, and tool rows stay with the assistant turn that produced them.
func requestTurns(messages []types.ChatMessage, taskID string) []requestTurn {
	var turns []requestTurn
	for i, message := range messages {
		pinned := requestRowPinned(message, taskID)
		if pinned || message.Role == "user" || message.Role == "assistant" || len(turns) == 0 {
			turns = append(turns, requestTurn{start: i, end: i + 1, pinned: pinned})
			continue
		}
		turns[len(turns)-1].end = i + 1
	}
	return turns
}

func removeRequestTurn(messages []types.ChatMessage, turn requestTurn) []types.ChatMessage {
	next := make([]types.ChatMessage, 0, len(messages)-(turn.end-turn.start))
	next = append(next, messages[:turn.start]...)
	next = append(next, messages[turn.end:]...)
	return next
}

func toolCallAndResultIDs(messages []types.ChatMessage) (map[string]bool, map[string]bool) {
	calls := make(map[string]bool)
	results := make(map[string]bool)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			if call.ID != "" {
				calls[call.ID] = true
			}
		}
		if message.Role == "tool" && message.ToolCallID != "" {
			results[message.ToolCallID] = true
		}
	}
	return calls, results
}

// toolPairsPreserved prevents a cut from leaving a result without its call, or a call whose
// result was already present without that result.
func toolPairsPreserved(before, after []types.ChatMessage) bool {
	beforeCalls, beforeResults := toolCallAndResultIDs(before)
	afterCalls, afterResults := toolCallAndResultIDs(after)
	for id := range afterResults {
		if beforeCalls[id] && !afterCalls[id] {
			return false
		}
	}
	for id := range afterCalls {
		if beforeResults[id] && !afterResults[id] {
			return false
		}
	}
	return true
}

// boundRequest leaves a fitting request untouched. After a predicted overflow it removes the
// oldest complete turn and measures again, so a later turn is never cut before an older one.
func boundRequest(messages []types.ChatMessage, limit int, taskID string, measure requestMeasure) ([]types.ChatMessage, error) {
	return boundRequestWithPolicy(messages, limit, taskID, measure, false)
}

// boundRequestWithPolicy optionally preserves the latest user turn for refusal recovery.
func boundRequestWithPolicy(messages []types.ChatMessage, limit int, taskID string, measure requestMeasure, preserveLatestUser bool) ([]types.ChatMessage, error) {
	tokens, err := measure(messages)
	if err != nil {
		return nil, err
	}
	if tokens <= limit {
		return messages, nil
	}

	kept := messages
	for {
		dropped := false
		latestUser := -1
		if preserveLatestUser {
			latestUser = latestUserTurn(kept, taskID)
		}
		for i, turn := range requestTurns(kept, taskID) {
			if turn.pinned || i == latestUser {
				continue
			}
			next := removeRequestTurn(kept, turn)
			if !toolPairsPreserved(kept, next) {
				return nil, errRequestDoesNotFit
			}
			kept = next
			dropped = true
			break
		}
		if !dropped {
			return nil, errRequestDoesNotFit
		}
		tokens, err = measure(kept)
		if err != nil {
			return nil, err
		}
		if tokens <= limit {
			return kept, nil
		}
	}
}

func latestUserTurn(messages []types.ChatMessage, taskID string) int {
	last := -1
	for i, message := range messages {
		if message.Role == "user" {
			last = i
		}
	}
	if last < 0 {
		return -1
	}
	for i, turn := range requestTurns(messages, taskID) {
		if last >= turn.start && last < turn.end {
			return i
		}
	}
	return -1
}

func requestHasUser(messages []types.ChatMessage) bool {
	for _, message := range messages {
		if message.Role == "user" {
			return true
		}
	}
	return false
}

// smallerRequestAfterRefusal rebuilds a smaller request without running compaction.
func (te *TaskExecutor) smallerRequestAfterRefusal(setup *taskExecSetup, lc *loopContext, current []types.ChatMessage) ([]types.ChatMessage, error) {
	messages := buildLLMContext(lc.messages)
	estimator := te.loopRequestEstimator(setup, lc, true)
	measure := estimator.measureProjected
	currentTokens, err := measure(current)
	if err != nil {
		return nil, err
	}
	limit := currentTokens - 1
	if lc.contextWindow != nil && *lc.contextWindow > 0 {
		extra := estimator.correction(lc)
		limit = min(limit, outboundPromptBudget(*lc.contextWindow, te.configStore.AutoSummarizeThreshold())-extra)
	}
	if limit <= 0 {
		return nil, errRequestDoesNotFit
	}
	bounded, err := boundRequestWithPolicy(messages, limit, setup.task.ID, measure, true)
	if err != nil {
		return nil, err
	}
	boundedTokens, err := measure(bounded)
	if err != nil {
		return nil, err
	}
	if !requestHasUser(bounded) || boundedTokens >= currentTokens {
		return nil, errRequestDoesNotFit
	}
	return bounded, nil
}
