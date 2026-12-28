package exec

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"mike/backend/config"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/prompts"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/logging"
)

// summarizeOrchestrator owns a task's context window: deciding when the conversation approaches
// the model's limit, producing the rolling summary, installing it in the system prompt, and the
// two paths a manual summarize takes (the running loop's channel, or a DB read when no executor
// holds the task).
//
// It takes neither taskMu nor sandboxMu. executionState is reached only through runningState,
// whose body takes taskMu on the TaskExecutor side; across that seam only the summarize group
// (summarizeCh, activeSummarize) may be read, never the taskMu- or sandboxMu-guarded fields.
type summarizeOrchestrator struct {
	store        *store.Store
	configStore  *config.ConfigStore
	appStreamMgr *stream.AppStreamManager
	worktreeMgr  *git.WorktreeManager
	// executionState of a running task, nil when none. See the type comment for what may be read.
	runningState func(taskID string) *executionState
	// starts a task that has no executor, for the blocked message a summarization left behind.
	// Reports whether a preparation was registered.
	lazyStart func(projectID, taskID, content, modelName, serverURL, reasoningEffort string, regenerate bool) bool
	// sends the "Proceed" instruction. See TaskExecutor.sendProceed.
	sendProceed func(projectID, taskID, threadID string) error
	// injectAdvisory records and delivers a note the model must see and the person never sent.
	injectAdvisory func(setup *taskExecSetup, lc *loopContext, a advisory)
	// Keeps one provider for a summary and for a chat turn, so they cannot disagree.
	utilityTarget   func(task *types.Task) (serverURL, model string, ok bool)
	chatCompletion  func(ctx context.Context, serverURL, modelName string, messages []types.ChatMessage, opts *ChatCompletionOpts) (*types.ChatUsage, string, error)
	estimateLoop    func(*taskExecSetup, *loopContext, bool) requestEstimator
	estimateRequest func(string, string, string, []types.ChatTool, bool) requestEstimator
	// priceCall charges the task for the summary call. See TaskExecutor.PriceCall.
	priceCall         func(taskID, serverURL, model string, usage *types.ChatUsage)
	detached          func() (context.Context, context.CancelFunc)
	dbSummarizeCancel struct {
		mu    sync.Mutex
		tasks map[string]context.CancelFunc
	}
	// dbSummaryActive marks only the provider call. Real input may supersede the preceding hint turns.
	dbSummaryActive struct {
		mu    sync.Mutex
		tasks map[string]struct{}
	}
	blockedMessages struct {
		mu    sync.Mutex
		tasks map[string]struct{}
	}
	// manualRequests carries a request from the idle DB path into the executor it starts.
	manualRequests struct {
		mu    sync.Mutex
		tasks map[string]*summarizeRequest
	}
}

// newSummarizeOrchestrator wires every executor's summarize collaborator the same way.
func (te *TaskExecutor) newSummarizeOrchestrator(detached func() (context.Context, context.CancelFunc)) *summarizeOrchestrator {
	s := &summarizeOrchestrator{
		store:        te.store,
		configStore:  te.configStore,
		appStreamMgr: te.appStreamMgr,
		worktreeMgr:  te.worktreeMgr,
		runningState: te.runningState,
		lazyStart:    te.startLazy,
		sendProceed:  te.sendProceed,
		injectAdvisory: func(setup *taskExecSetup, lc *loopContext, a advisory) {
			queueAdvisory(lc, a)
			te.flushAdvisories(setup, lc)
		},
		utilityTarget:   te.utilityTarget,
		chatCompletion:  te.ChatCompletion,
		estimateLoop:    te.loopRequestEstimator,
		estimateRequest: te.requestEstimatorFor,
		priceCall:       te.PriceCall,
		detached:        detached,
	}
	s.dbSummarizeCancel.tasks = make(map[string]context.CancelFunc)
	s.dbSummaryActive.tasks = make(map[string]struct{})
	s.blockedMessages.tasks = make(map[string]struct{})
	s.manualRequests.tasks = make(map[string]*summarizeRequest)
	return s
}

// summarizeRequest is one manual summarization ask, sent to the running loop over its
// channel and answered on resultCh rather than by a return value.
type summarizeRequest struct {
	// ctx is this request's own cancellation, and the handle a ✕ click or a newer request ends it with:
	// the loop checks it before applying anything, so a cancelled summary writes no row.
	ctx      context.Context
	resultCh chan error // receives ok/err from the loop
	cancel   context.CancelFunc
}

type summarizeResult struct {
	summary         string
	promptTokens    int
	predictedTokens int
	promptMs        int64
	predictedMs     int64
}

// defaultSummarizeThreshold is the auto-summarization threshold used when no config value
// is set. It is config's default, not a copy: the Settings UI shows that number, so a turn
// must summarize at the percentage it advertises.
const defaultSummarizeThreshold = config.DefaultAutoSummarizeThreshold

const summarizeRequestTimeout = 120 * time.Second

// newRequestContext gives a summarization a timeout and a lifetime independent of the browser. The
// server supplies a detached parent; request-scoped test executors retain their request parent.
func (s *summarizeOrchestrator) newRequestContext(parent context.Context) (context.Context, context.CancelFunc) {
	if s.detached != nil {
		detached, cancelDetached := s.detached()
		ctx, cancel := context.WithTimeout(detached, summarizeRequestTimeout)
		return ctx, func() {
			cancel()
			cancelDetached()
		}
	}
	return context.WithTimeout(parent, summarizeRequestTimeout)
}

// shouldSummarize reports whether usage has crossed the summarization threshold.
func shouldSummarize(usedTokens, contextWindow, thresholdPct int) bool {
	budget := promptBudget(contextWindow, thresholdPct)
	return budget > 0 && usedTokens >= budget
}

// contextTokensUsed is what the conversation costs the next call: the last call's prompt and completion,
// or the projected conversation without its newest tool batch when usage is unreported.
func contextTokensUsed(lc *loopContext, measure requestMeasure) int {
	if lc == nil {
		return 0
	}
	if lc.usage != nil && lc.usage.PromptTokens > 0 {
		return lc.usage.PromptTokens + lc.usage.CompletionTokens
	}
	messages := buildLLMContext(lc.messages)
	_, history, err := requestSplitMeasured(messages, measure)
	if err != nil {
		return conversationTokens(messages)
	}
	return history
}

func (s *summarizeOrchestrator) summarizeMeasure(serverURL, modelName string) requestMeasure {
	if s.estimateRequest == nil {
		return estimateRequestMeasure
	}
	return s.estimateRequest(serverURL, modelName, "off", nil, false).measureProjected
}

func (s *summarizeOrchestrator) loopMeasure(setup *taskExecSetup, lc *loopContext) requestMeasure {
	if s.estimateLoop == nil {
		return estimateRequestMeasure
	}
	return s.estimateLoop(setup, lc, true).measureProjected
}

// summarizeContext produces the rolling summary and never modifies the messages slice. cut is what the
// summary is written to say about where the work stopped — see summarizeCut.
func (s *summarizeOrchestrator) summarizeContext(ctx context.Context, taskID string, messages []types.ChatMessage, serverURL, modelName, previousSummary string, cut summarizeCut) (summarizeResult, error) {
	measure := s.summarizeMeasure(serverURL, modelName)
	render := func(source []types.ChatMessage) ([]types.ChatMessage, error) {
		chatHistory := formatChatHistory(buildLLMContext(source), previousSummary != "")
		systemPrompt, userPrompt, err := prompts.RenderSummarizePrompt(prompts.SummarizeData{
			ChatHistory:     chatHistory,
			PreviousSummary: previousSummary,
			Interrupted:     cut == cutByContextLimit,
		})
		if err != nil {
			return nil, fmt.Errorf("load summarize prompt: %w", err)
		}
		// Some chat templates reject a system-only request, so the content rides the user message.
		return []types.ChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		}, nil
	}

	source := messages
	var contextWindow *int
	if s.configStore != nil {
		contextWindow = s.configStore.ModelContextWindow(modelName, serverURL)
	}
	if contextWindow != nil && *contextWindow > 0 {
		bounded, err := boundRequest(buildLLMContext(messages), *contextWindow, taskID, func(candidate []types.ChatMessage) (int, error) {
			outbound, err := render(candidate)
			if err != nil {
				return 0, err
			}
			return measure(outbound)
		})
		if err != nil {
			return summarizeResult{}, err
		}
		source = bounded
	}
	summarizeMessages, err := render(source)
	if err != nil {
		return summarizeResult{}, err
	}

	// ReasoningEffort "" means reasoning on, not off.
	usage, summary, err := s.chatCompletion(ctx, serverURL, modelName, summarizeMessages, &ChatCompletionOpts{ReasoningEffort: ""})
	if err != nil {
		return summarizeResult{}, fmt.Errorf("summarization call failed: %w", err)
	}
	// An empty summary must be rejected: buildLLMContext drops everything before the
	// summarization entry, so installing one erases the conversation.
	if strings.TrimSpace(summary) == "" {
		return summarizeResult{}, fmt.Errorf("summarization produced an empty summary")
	}

	res := summarizeResult{summary: summary}
	if usage != nil {
		res.promptTokens = usage.PromptTokens
		res.predictedTokens = usage.CompletionTokens
		res.promptMs = usage.PromptMs
		res.predictedMs = usage.PredictedMs
		// The summary replaces the conversation it read, so no assistant row carries these tokens.
		s.priceCall(taskID, serverURL, modelName, usage)
	}
	return res, nil
}

// buildLLMContext drops the summarization message and everything it replaced: their content lives
// in the system prompt. The system message itself is always kept.
func buildLLMContext(messages []types.ChatMessage) []types.ChatMessage {
	lastSummaryIdx := -1
	for i, message := range slices.Backward(messages) {
		if message.Role == "summarization" {
			lastSummaryIdx = i
			break
		}
	}

	var result []types.ChatMessage
	if len(messages) > 0 {
		result = append(result, messages[0])
	}
	startIdx := 1
	if lastSummaryIdx >= 0 {
		startIdx = lastSummaryIdx + 1
	}
	for i := startIdx; i < len(messages); i++ {
		m := messages[i]
		result = append(result, m)
	}
	return result
}

// formatChatHistory renders the conversation as plain text for the summarize prompt.
func formatChatHistory(messages []types.ChatMessage, skipSummaryMsg bool) string {
	toolResults := make(map[string]string)
	for _, m := range messages {
		if m.Role == "tool" && m.ToolCallID != "" {
			toolResults[m.ToolCallID] = m.Content
		}
	}

	var totalSize int
	for _, m := range messages {
		totalSize += len(m.Content) + len(m.ReasoningContent)
	}
	sb := strings.Builder{}
	sb.Grow(totalSize + len(messages)*50)
	for _, m := range messages {
		switch m.Role {
		case "system":
			continue
		case "summarization":
			if skipSummaryMsg {
				continue // its content arrives as PreviousSummary
			}
			sb.WriteString("Assistant: [Context summary: ")
			sb.WriteString(m.Content)
			sb.WriteString("]\n")
			continue
		case "tool":
			// A tool result is already folded into the assistant line above.
			continue
		case "advisory":
			// An LSP note is noise for a summary.
			continue
		case "user":
			sb.WriteString("User: ")
			sb.WriteString(m.Content)
			sb.WriteString("\n")
		case "assistant":
			if len(m.ToolCalls) > 0 {
				for _, tc := range m.ToolCalls {
					action := formatToolAction(tc.Function.Name, tc.Function.Arguments)
					status := formatToolStatus(tc.ID, toolResults)
					result := formatToolResult(tc.Function.Name, tc.ID, status, toolResults)
					sb.WriteString(fmt.Sprintf("Assistant: (I used the %s tool to %s %s)\n",
						tc.Function.Name, action, result))
				}
			} else if m.Content != "" {
				sb.WriteString("Assistant: ")
				sb.WriteString(m.Content)
				sb.WriteString("\n")
			}
		}
	}

	return sb.String()
}

var wordRe = regexp.MustCompile(`\S+`)

// minBytesPerToken is the tightest packing the estimate believes: whitespace-poor text — base64, a minified
// JSON document, a megabyte-long log line — has almost no words, and a word count alone prices it as free.
const minBytesPerToken = 4

// tokensPerWord is how many tokens the estimate counts for one word.
const tokensPerWord = 1.3

// wordsIn is how many words a budget of tokens leaves.
func wordsIn(tokens int) int { return int(float64(tokens) / tokensPerWord) }

// estimateTokensFromText is a floor on what a provider charges, never a tokenizer: the larger of the word
// count and the byte count.
func estimateTokensFromText(text string) int {
	byWords := int(float64(len(wordRe.FindAllString(text, -1))) * tokensPerWord)
	if byBytes := len(text) / minBytesPerToken; byBytes > byWords {
		return byBytes
	}
	return byWords
}

// textOf is a message's plain text, which for an attachment sits in its parts.
func textOf(m types.ChatMessage) string {
	if len(m.ContentParts) == 0 {
		return m.Content
	}
	var parts []string
	for _, p := range m.ContentParts {
		if p.Type == "text" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func estimatePromptTokens(messages []types.ChatMessage) int {
	total := 0
	for _, m := range messages {
		total += estimateTokensFromText(textOf(m))
		total += estimateTokensFromText(m.ReasoningContent)
		// The provider receives a tool_call with its arguments, so those words are part of the request.
		for _, tc := range m.ToolCalls {
			total += estimateTokensFromText(tc.Function.Name) + estimateTokensFromText(tc.Function.Arguments)
		}
	}
	return total
}

// extractPrevSummary returns the summary in effect: the content of the last summarization message, since
// a rolling summary appends a message rather than rewriting one. store.LastSummarizationMessageID is the
// same rule over stored rows, and the two must name the same one — that id decides which edited row is
// worth waking a running task for.
func extractPrevSummary(messages []types.ChatMessage) string {
	for _, message := range slices.Backward(messages) {
		if message.Role == "summarization" {
			return message.Content
		}
	}
	return ""
}

// setSystemPrompt installs prompt as the system message. Index 0 is the system message wherever
// one is built, so the normal case is an in-place replace; prepending is the fallback.
func setSystemPrompt(messages []types.ChatMessage, prompt string) []types.ChatMessage {
	if len(messages) > 0 && messages[0].Role == "system" {
		messages[0].Content = prompt
		return messages
	}
	logging.For(logging.Summarize).Infof("warning: conversation has no system message at index 0; prepending one to carry the summary")
	return append([]types.ChatMessage{{Role: "system", Content: prompt}}, messages...)
}

// installSummary returns the conversation as the next model call will see it — the marker row
// appended and the summary rewritten into the system prompt, its only route to the model — and what
// that call will consume. The number is estimated: no provider reports usage for a context that has
// not been sent.
func installSummary(messages []types.ChatMessage, task *types.Task, worktreePath string, scope promptScope, summary string, measure requestMeasure) ([]types.ChatMessage, int) {
	messages = append(messages, types.ChatMessage{Role: "summarization", Content: summary})
	messages = setSystemPrompt(messages, composeSystemPrompt(task, worktreePath, scope, summary))
	compressed, err := measure(buildLLMContext(messages))
	if err != nil {
		compressed = estimatePromptTokens(buildLLMContext(messages))
	}
	return messages, compressed
}

// injectProceedMessage puts the instruction in front of the run that will be fed the summary: the row
// first, then the same message in the conversation the next call reads.
func (s *summarizeOrchestrator) injectProceedMessage(setup *taskExecSetup, lc *loopContext) {
	if err := s.sendProceed(setup.projectID, setup.task.ID, setup.task.CurrentThreadID); err != nil {
		logging.For(logging.Summarize).With(logging.TaskID, setup.task.ID).Warnf("proceed instruction not recorded: %v", err)
		return
	}
	lc.messages = append(lc.messages, types.ChatMessage{Role: "user", Content: proceedInstruction})
}

// recordSummary persists a finished summary, moves the rows written while it ran after it, and publishes
// it. The row and the frame share one id and one instant, so they cannot disagree about one summary. It
// answers with that instant, and the cut note is stamped with it.
func (s *summarizeOrchestrator) recordSummary(projectID, taskID, threadID, model string, res summarizeResult, anchor time.Time, contextUsed int) time.Time {
	msgID := uuid.New().String()
	createdAt := time.Now().UTC()
	_ = s.store.CreateTaskMessage(&types.TaskMessage{
		ID:              msgID,
		TaskID:          taskID,
		ThreadID:        threadID,
		Role:            "summarization",
		Content:         res.summary,
		ModelName:       model,
		PromptTokens:    res.promptTokens,
		PredictedTokens: res.predictedTokens,
		PromptMs:        int(res.promptMs),
		PredictedMs:     int(res.predictedMs),
		CreatedAt:       createdAt,
	})
	_ = s.store.FixPostSummaryTimestamps(taskID, threadID, anchor, createdAt)

	s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeSummarization, Data: map[string]any{
		"id":               msgID,
		"summary":          res.summary,
		"created_at":       createdAt.Format(time.RFC3339),
		"prompt_tokens":    res.promptTokens,
		"predicted_tokens": res.predictedTokens,
		"model_name":       model,
		"context_used":     contextUsed,
	}})

	return createdAt
}

// setSummarizing marks the row's summarizing flag and publishes the caller's copy of the row. It is the
// writer of tasks.summarizing through writeSummarizing; a caller whose copy may have moved under it
// reads it back first with publishStoredSummarizing.
func setSummarizing(st *store.Store, appStreamMgr *stream.AppStreamManager, projectID string, task *types.Task, on bool) *types.Task {
	return writeSummarizing(st, appStreamMgr, projectID, task, on, false)
}

// publishStoredSummarizing clears the flag and publishes the row as stored now rather than the caller's
// copy, which a compaction may have rewritten mid-flight.
func publishStoredSummarizing(st *store.Store, appStreamMgr *stream.AppStreamManager, projectID string, task *types.Task) *types.Task {
	return writeSummarizing(st, appStreamMgr, projectID, task, false, true)
}

// writeSummarizing is the only writer of tasks.summarizing. A refused write is logged, not discarded: the
// board and the turn gates keep reading the column, so the log is the only place that says why the flag
// stayed set. reloadRow publishes the row as it stands now instead of the caller's stale copy; the
// published row is returned, so that caller can keep its reference on it.
func writeSummarizing(st *store.Store, appStreamMgr *stream.AppStreamManager, projectID string, task *types.Task, on, reloadRow bool) *types.Task {
	task.Summarizing = on
	if err := st.SetTaskSummarizing(task.ID, on); err != nil {
		logging.For(logging.Summarize).With(logging.TaskID, task.ID).Warnf("summarizing flag not persisted (on=%t): %v", on, err)
	}
	published := task
	if reloadRow {
		if fresh, err := st.Task(projectID, task.ID); err == nil && fresh != nil {
			fresh.Summarizing = on
			published = fresh
		}
	}
	appStreamMgr.BroadcastTaskUpdated(projectID, published)
	return published
}

// summarizeCut is why a conversation is being compacted, which is what the summary is written to say.
type summarizeCut int

const (
	// cutByContextLimit says the limit ended the run: the summary names where the work stopped.
	cutByContextLimit summarizeCut = iota
	// conversationIntact says nothing was cut off — a compaction asked for by name.
	conversationIntact
)

// proceedRow is whether another model call follows this summarization in the same turn. The persisted
// "Proceed" user row answers the summary for that call; a compaction nobody continues must not write one.
type proceedRow int

const (
	nextCallProceeds proceedRow = iota
	compactionOnly
)

// applySummarization summarizes, persists the summary, installs it in the system prompt and
// broadcasts the event. It returns the conversation for the next call, the installed summary and the
// instant of its marker row. A failed summarization leaves the messages untouched and answers with an
// empty summary and the zero time.
//
// The summary row is persisted before anything is published, so a restart at any point resumes
// with it. The prompt is rewritten in place rather than rebuilt from the DB, because the
// in-memory conversation is a superset of the persisted one.
func (s *summarizeOrchestrator) applySummarization(setup *taskExecSetup, ctx context.Context, messages []types.ChatMessage, serverURL, modelName string, resultCh chan error, cut summarizeCut, measure requestMeasure) ([]types.ChatMessage, string, time.Time) {
	task := setup.task
	taskID := setup.task.ID
	projectID := setup.projectID

	origTask := task
	// This bounds the rows a compaction moves after its marker. Do not read it back from
	// `task.UpdatedAt`: that column stores whole seconds while a message row stores nanoseconds, so the
	// value lands before the turn being cut and moves that turn below the marker.
	started := time.Now().UTC()
	setSummarizing(s.store, s.appStreamMgr, projectID, task, true)

	clearFlag := func() {
		// Clear the caller's reference too: `task` may have been reloaded below.
		origTask.Summarizing = false
		setSummarizing(s.store, s.appStreamMgr, projectID, task, false)
	}

	prevSummary := extractPrevSummary(messages)
	utilURL, utilModel, ok := s.utilityTarget(task)
	if ok {
		serverURL = utilURL
		modelName = utilModel
	}
	s.dbSummaryActive.mu.Lock()
	s.dbSummaryActive.tasks[taskID] = struct{}{}
	s.dbSummaryActive.mu.Unlock()
	sumResult, err := s.summarizeContext(ctx, taskID, messages, serverURL, modelName, prevSummary, cut)
	s.dbSummaryActive.mu.Lock()
	delete(s.dbSummaryActive.tasks, taskID)
	s.dbSummaryActive.mu.Unlock()
	if err != nil {
		logging.For(logging.Summarize).With(logging.TaskID, taskID).Warnf("summarization failed: %v", err)
		clearFlag()
		if resultCh != nil {
			resultCh <- err
		}
		return messages, "", time.Time{}
	}

	// Read the task again, because a field the prompt needs may have moved. `started` still bounds the
	// rows the compaction moves.
	if updated, err := s.store.TaskByID(taskID); err == nil && updated != nil {
		task = updated
	}
	messages, compressedUsed := installSummary(messages, task, setup.worktreePath, setup.promptScope(), sumResult.summary, measure)
	summaryAt := s.recordSummary(projectID, taskID, task.CurrentThreadID, modelName, sumResult, started, compressedUsed)

	logging.For(logging.Summarize).With(logging.TaskID, taskID).Infof("summarized context (messages preserved, LLM context compressed)")

	clearFlag()

	if resultCh != nil {
		resultCh <- nil
	}
	return messages, sumResult.summary, summaryAt
}

// maybeAutoSummarize arms the notes hint at the threshold. Once that hint has answered, the same
// method performs the deferred compaction instead of arming another hint.
func (s *summarizeOrchestrator) maybeAutoSummarize(setup *taskExecSetup, lc *loopContext, activeModel string, proceed proceedRow) {
	if lc.manualCompaction != nil && lc.manualCompaction.ctx.Err() != nil {
		s.retireCompactionHint(setup, lc)
		lc.manualCompaction = nil
		return
	}
	answered, pending := compactionHintStatus(lc.messages, setup.task.ID)
	if pending {
		if answered && lc.compactionHintFailedLen != len(lc.messages) {
			s.summarizeNow(setup, lc, activeModel, proceed)
		}
		return
	}
	if lc.manualCompaction != nil {
		// A manual request does not wait for the automatic threshold: the user asked for this
		// compaction, and a real user turn that superseded an older hint has already had its turn.
		s.queueCompactionHint(setup, lc, lc.manualCompaction)
		return
	}
	if len(lc.messages) == lc.summarizedAtLen || lc.contextWindow == nil {
		return
	}
	used := contextTokensUsed(lc, s.loopMeasure(setup, lc))
	if !shouldSummarize(used, *lc.contextWindow, s.configStore.AutoSummarizeThreshold()) {
		return
	}
	s.queueCompactionHint(setup, lc, nil)
}

// summarizeNow compacts the conversation and installs the summary for the loop's next call. A manual
// request keeps its result channel and uses the conversation-intact cut; automatic requests retain the
// context-cut advisory and Proceed behavior.
func (s *summarizeOrchestrator) summarizeNow(setup *taskExecSetup, lc *loopContext, activeModel string, proceed proceedRow) {
	req := lc.manualCompaction
	if req == nil && len(lc.messages) == lc.summarizedAtLen {
		return
	}
	// The cut point is read from the conversation as it stands, because the summarization drops it.
	cutNote := composeContextCutNote(renderRecentContext(buildLLMContext(lc.messages)))
	// Summarization goes to the task's CURRENT provider — lc.mc follows mid-run switches, setup.serverURL
	// does not.
	serverURL, _ := lc.mc.get()
	cut := cutByContextLimit
	ctx := setup.ctx
	var resultCh chan error
	if req != nil {
		cut = conversationIntact
		ctx = req.ctx
		resultCh = req.resultCh
	}
	messages, summary, markerAt := s.applySummarization(setup, ctx, lc.messages, serverURL, activeModel, resultCh, cut, s.loopMeasure(setup, lc))
	if summary != "" {
		lc.messages = messages
		// The note belongs to the compaction, so it carries the marker's instant. Anything that arrived
		// while the summary was being answered lands after both, and never between them.
		if req == nil {
			s.injectAdvisory(setup, lc, advisory{kind: advisoryContextCut, text: cutNote, at: markerAt})
		}
		if req == nil && proceed == nextCallProceeds {
			s.injectProceedMessage(setup, lc)
		}
		// The Proceed instruction belongs to what this summarization left behind.
		lc.summarizedAtLen = len(lc.messages)
		lc.compactionHintFailedLen = 0
	} else {
		lc.compactionHintFailedLen = len(lc.messages)
	}
	lc.manualCompaction = nil
	lc.detector.reset()
	lc.detector.clearHints()
}

// cancelSummarize cancels an in-progress summarization for a task.
func (s *summarizeOrchestrator) cancelSummarize(taskID string) {
	s.dbSummarizeCancel.mu.Lock()
	if cancel, ok := s.dbSummarizeCancel.tasks[taskID]; ok {
		cancel()
		delete(s.dbSummarizeCancel.tasks, taskID)
	}
	s.dbSummarizeCancel.mu.Unlock()

	s.manualRequests.mu.Lock()
	if req := s.manualRequests.tasks[taskID]; req != nil {
		req.cancel()
		delete(s.manualRequests.tasks, taskID)
	}
	s.manualRequests.mu.Unlock()

	if task, err := s.store.TaskByID(taskID); err == nil && task != nil {
		s.retireCompactionHint(&taskExecSetup{task: task, projectID: task.ProjectID}, &loopContext{})
	}

	state := s.runningState(taskID)
	if state != nil {
		state.activeSummarize.mu.Lock()
		if req := state.activeSummarize.request; req != nil {
			req.cancel()
			state.activeSummarize.request = nil
		}
		state.activeSummarize.mu.Unlock()
	}
}

// HandleSummarize triggers context summarization, live or from the DB.
func (s *summarizeOrchestrator) HandleSummarize(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")

	task, err := s.store.Task(projectID, taskID)
	if err != nil {
		httputil.Fail(w, err, "get task", "task not found")
		return
	}
	if task.LlamaServerURL == "" || task.ModelName == "" {
		httputil.JSONError(w, http.StatusBadRequest, "task has no LLM configured")
		return
	}

	// When a summarization is already running this cancels it, so the route doubles as the cancel endpoint.
	if task.Summarizing {
		logging.For(logging.Summarize).With(logging.TaskID, taskID).Infof("cancelling in-progress summarization")
		s.cancelSummarize(taskID)
		setSummarizing(s.store, s.appStreamMgr, projectID, task, false)
		httputil.JSONResponse(w, http.StatusOK, map[string]any{"status": "cancelled"})
		return
	}

	// Set summarizing flag so the UI survives refresh and ForwardUserMessage blocks lazy-start.
	setSummarizing(s.store, s.appStreamMgr, projectID, task, true)

	state := s.runningState(taskID)

	if state != nil {
		defer func() {
			task = publishStoredSummarizing(s.store, s.appStreamMgr, projectID, task)
		}()
		// The summarize must survive the browser going away. A newer request or the timeout
		// cancels it.
		reqCtx, reqCancel := s.newRequestContext(r.Context())
		defer reqCancel()
		resultCh := make(chan error, 1)
		req := &summarizeRequest{ctx: reqCtx, resultCh: resultCh, cancel: reqCancel}

		// A re-click or a ✕ cancels the request already in flight.
		state.activeSummarize.mu.Lock()
		if old := state.activeSummarize.request; old != nil {
			old.cancel()
		}
		state.activeSummarize.request = req
		state.activeSummarize.mu.Unlock()
		defer func() {
			state.activeSummarize.mu.Lock()
			if state.activeSummarize.request == req {
				state.activeSummarize.request = nil
			}
			state.activeSummarize.mu.Unlock()
		}()

		select {
		case state.summarizeCh <- req:
			select {
			case err := <-resultCh:
				if err != nil {
					httputil.Fault(w, "summarize", err)
					return
				}
			case <-reqCtx.Done():
				if reqCtx.Err() == context.DeadlineExceeded {
					httputil.JSONError(w, http.StatusInternalServerError, "summarization timed out")
					return
				}
				// Not the timeout: a newer request cancelled this one.
				http.Error(w, "summarization cancelled", http.StatusRequestTimeout)
				return
			}
			s.blockedMessages.mu.Lock()
			delete(s.blockedMessages.tasks, taskID)
			s.blockedMessages.mu.Unlock()
			// The result itself goes out over the websocket.
			httputil.JSONResponse(w, http.StatusOK, map[string]any{"status": "summarizing"})
			return
		default:
			// The loop is not taking work, so this falls through to the DB path.
			reqCancel()
			state.activeSummarize.mu.Lock()
			if state.activeSummarize.request == req {
				state.activeSummarize.request = nil
			}
			state.activeSummarize.mu.Unlock()
		}
	}

	if err := s.startIdleCompaction(projectID, task, r.Context()); err != nil {
		setSummarizing(s.store, s.appStreamMgr, projectID, task, false)
		httputil.Fault(w, "summarize", err)
		return
	}

	httputil.JSONResponse(w, http.StatusOK, map[string]any{
		"status": "summarizing",
	})
}

func (te *TaskExecutor) HandleSummarize(w http.ResponseWriter, r *http.Request) {
	te.summarize.HandleSummarize(w, r)
}
