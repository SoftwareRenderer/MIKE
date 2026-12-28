package exec

import (
	"strings"
	"testing"

	"mike/backend/types"
	"mike/pkg/logging"
)

func TestClassifyOverflow(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		request int
		history int
		budget  int
		want    overflowCause
	}{
		{name: "inside the budget", request: 1000, history: 900, budget: 2000, want: causeFits},
		{name: "no window reported", request: 100000, history: 900, budget: 0, want: causeUnknown},
		{name: "the batch is what does not fit", request: 3000, history: 1500, budget: 2000, want: causeToolOutput},
		{name: "the conversation alone is over", request: 5000, history: 2500, budget: 2000, want: causeHistory},
	}
	for _, tc := range cases {
		if got := classifyOverflow(tc.request, tc.history, tc.budget); got != tc.want {
			t.Errorf("%s: cause = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRequestSplitSeparatesNewestToolBatch(t *testing.T) {
	t.Parallel()
	conv := convWith(
		trimRow{id: "c1", name: types.ToolReadFile, output: filler(1000, "aa")},
		trimRow{id: "c2", name: types.ToolReadFile, output: filler(1000, "bb")},
	)
	total, history := requestSplit(conv)
	if got, want := total-history, estimatePromptTokens(conv[3:]); got != want {
		t.Errorf("batch = %d tokens, want the two results at %d", got, want)
	}
	if history != estimatePromptTokens(conv[:3]) {
		t.Errorf("conversation = %d tokens, want the request without its batch at %d", history, estimatePromptTokens(conv[:3]))
	}
	plain := []types.ChatMessage{{Role: "system", Content: "prompt"}, {Role: "user", Content: "hello"}}
	if total, history := requestSplit(plain); total != history {
		t.Errorf("a conversation with no tool results split into %d request tokens and %d conversation tokens", total, history)
	}
}

// gateSetup is summarizeSetup plus what a must-fit test needs: a context window, and a usage far under it,
// so any summary these tests see came from the gate and not from the usage trigger.
func gateSetup(t *testing.T, window int, summaries ...string) (*TaskExecutor, *taskExecSetup, *loopContext) {
	t.Helper()
	te, setup, lc, _ := summarizeSetup(t, summaries...)
	cw := window
	lc.contextWindow = &cw
	lc.usage = &types.ChatUsage{PromptTokens: 10}
	return te, setup, lc
}

func summarizationRows(t *testing.T, te *TaskExecutor, taskID, threadID string) int {
	n := 0
	for _, role := range rolesInOrder(t, te, taskID, threadID) {
		if role == "summarization" {
			n++
		}
	}
	return n
}

func TestFitRequestSendsAFittingConversationUnchanged(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 8192)
	lc.messages = []types.ChatMessage{
		{Role: "system", Content: "the prompt"},
		{Role: "user", Content: "hello"},
	}

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if len(sent) != 2 || sent[1].Content != "hello" {
		t.Errorf("a request inside its budget was rewritten: %+v", sent)
	}
}

func TestFitRequestTrimsHistoricalResultsToReserveDuringHint(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 1000)
	lc.messages = append(convWith(trimRow{id: "old", name: types.ToolReadFile, output: filler(875, "aa")}),
		types.ChatMessage{Role: "assistant", Content: "working"},
		types.ChatMessage{Role: "user", Content: compactionHintText(setup.task.ID)},
	)
	estimated := estimatePromptTokens(lc.messages)
	if estimated <= outboundPromptBudget(1000, defaultSummarizeThreshold) || estimated > 1000 {
		t.Fatalf("test request = %d tokens, want between the outbound ceiling and hard window", estimated)
	}
	want := lc.messages[3].Content

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if sent[3].Content == want || !strings.Contains(sent[3].Content, "trimmed to") {
		t.Error("the pending-hint request did not trim a historical result to the reserve")
	}
	if over := estimatePromptTokens(sent) - outboundPromptBudget(1000, defaultSummarizeThreshold); over > 0 {
		t.Errorf("the pending-hint request is %d tokens over the outbound ceiling", over)
	}
	if lc.messages[3].Content != want {
		t.Error("the reserve trim reached the stored conversation")
	}
	if got := summarizationRows(t, te, setup.task.ID, "thread-1"); got != 0 {
		t.Errorf("%d summarization rows before the notes turns finish, want 0", got)
	}
}

func TestFitRequestTrimsAboveHardWindowDuringHint(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 1000)
	lc.messages = append(convWith(trimRow{id: "old", name: types.ToolReadFile, output: filler(1100, "aa")}),
		types.ChatMessage{Role: "assistant", Content: "working"},
		types.ChatMessage{Role: "user", Content: compactionHintText(setup.task.ID)},
	)
	if estimated := estimatePromptTokens(lc.messages); estimated <= 1000 {
		t.Fatalf("test request = %d tokens, want above the hard window", estimated)
	}
	want := lc.messages[3].Content

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if !strings.Contains(sent[3].Content, "trimmed to") {
		t.Error("the pending-hint request above the hard window was sent without trimming")
	}
	if over := estimatePromptTokens(sent) - outboundPromptBudget(1000, defaultSummarizeThreshold); over > 0 {
		t.Errorf("the trimmed request is %d tokens over the outbound ceiling", over)
	}
	if lc.messages[3].Content != want {
		t.Error("the trim reached the stored conversation instead of the sent copy")
	}
}

func TestFitRequestWithoutAWindowJudgesNothing(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 8192)
	lc.contextWindow = nil
	lc.messages = convWith(trimRow{id: "c1", name: types.ToolReadFile, output: filler(8000, "aa")})

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if sent[3].Content != lc.messages[3].Content {
		t.Error("an unreported window must send what the conversation holds")
	}
}

// TestFitRequestTrimsTheBatchAndKeepsTheConversation trims the batch, which is the cause here: summarizing
// would drop history to clear room for output nobody read.
func TestFitRequestTrimsTheBatchAndKeepsTheConversation(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 4000)
	conv := convWith(trimRow{id: "c1", name: types.ToolReadFile, output: filler(8000, "aa")})
	lc.messages = conv

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	budget := outboundPromptBudget(4000, defaultSummarizeThreshold)
	if over := estimatePromptTokens(sent) - budget; over > 0 {
		t.Errorf("the request sent is %d tokens over budget", over)
	}
	if !strings.Contains(sent[3].Content, "trimmed to") {
		t.Error("the oversized result was sent whole")
	}
	if lc.messages[3].Content != conv[3].Content {
		t.Error("the trim was written back into the conversation; the stored row keeps every byte")
	}
	if n := len(rolesInOrder(t, te, setup.task.ID, "thread-1")); n != 0 {
		t.Errorf("%d rows were written for a run that only trimmed", n)
	}
}

// TestFitRequestPricesAResumedConversationFromTheStoredCount measures a resumed run, which rebuilds its
// conversation from stored rows and has made no call yet: the count stored on the newest assistant row is
// the only real measure of what that conversation costs.
func TestFitRequestPricesAResumedConversationFromTheStoredCount(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 4000)
	lc.usage = nil
	lc.reportedPrompt = promptBudget(4000, defaultSummarizeThreshold) / 2
	lc.messages = convWith(trimRow{id: "c1", name: types.ToolReadFile, output: filler(3000, "aa")})

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if !strings.Contains(sent[3].Content, "trimmed to") {
		t.Error("the resumed run priced its conversation by estimate alone and sent the oversized result whole")
	}
	if n := summarizationRows(t, te, setup.task.ID, "thread-1"); n != 0 {
		t.Errorf("%d summarization rows, want 0", n)
	}
}

// TestFitRequestTrimsADenseResultThatOnlyItsBytesPrice stops the failure it exists for: 150,299 tokens of
// conversation already counted against a 262,144 window, and one tool result the estimate cannot price by
// its words — a megabyte of base64 answering a command for a build artifact, which the provider counts
// although a word count calls it free.
func TestFitRequestTrimsADenseResultThatOnlyItsBytesPrice(t *testing.T) {
	t.Parallel()
	const window = 262144
	te, setup, lc := gateSetup(t, window)
	lc.usage = &types.ChatUsage{PromptTokens: 150299}
	blob := denseBlob(1<<20, 76)
	lc.messages = convWith(trimRow{id: "c1", name: types.ToolBash, output: blob})

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if !strings.Contains(sent[3].Content, "trimmed to") {
		t.Fatalf("the megabyte went out whole: %d bytes of the %d sent back", len(sent[3].Content), len(blob))
	}
	budget := outboundPromptBudget(window, defaultSummarizeThreshold)
	extra := reportedConversation(lc) - conversationTokens(buildLLMContext(lc.messages))
	sentTotal, _ := requestSplit(sent)
	if over := sentTotal + extra - budget; over > 0 {
		t.Errorf("the request is %d tokens over the budget the provider priced", over)
	}
	if n := summarizationRows(t, te, setup.task.ID, "thread-1"); n != 0 {
		t.Errorf("%d summarization rows, want 0: the output is the cause, not the conversation", n)
	}
	if lc.messages[3].Content != blob {
		t.Error("the trim reached the conversation; the stored row keeps every byte")
	}
}

func TestFitRequestSummarizesWhenTheConversationIsTheCause(t *testing.T) {
	chdirRepoRoot(t)
	// A summarization cannot shrink the rendered system prompt or the tail reproduction, whose caps are
	// constants, so the window must leave room for both or the fit assertion measures those instead of
	// the gate. This one still forces the conversation itself to be the cause.
	const window = 2048
	te, setup, lc := gateSetup(t, window, "SUMMARY-GATE")
	lc.messages = append([]types.ChatMessage{
		{Role: "system", Content: "the prompt"},
		{Role: "user", Content: filler(3000, "aa")},
	}, convWith(trimRow{id: "c1", name: types.ToolBash, output: "listed"})[2:]...)

	te.fitRequestToWindow(setup, lc, "test-model")
	if _, pending := compactionHintStatus(lc.messages, setup.task.ID); !pending {
		t.Fatal("the oversized conversation did not emit its compaction hint")
	}
	if got := summarizationRows(t, te, setup.task.ID, "thread-1"); got != 0 {
		t.Errorf("%d summarization rows before the hint turn, want 0", got)
	}
	answerCompactionHint(t, te, setup, lc, "notes written")
	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if !strings.Contains(sent[0].Content, "SUMMARY-GATE") {
		t.Error("a conversation over its budget was sent without a summary")
	}
	if got := summarizationRows(t, te, setup.task.ID, "thread-1"); got != 1 {
		t.Errorf("%d summarization rows, want 1", got)
	}
	if over := estimatePromptTokens(sent) - outboundPromptBudget(window, defaultSummarizeThreshold); over > 0 {
		t.Errorf("the request sent is %d tokens over the outbound ceiling", over)
	}
}

// TestFitRequestTrimsWhatTheProviderPricedOverBudget trims the conversation the provider counted larger
// than a word count can.
func TestFitRequestTrimsWhatTheProviderPricedOverBudget(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 4000)
	lc.messages = convWith(trimRow{id: "c1", name: types.ToolReadFile, output: filler(3000, "aa")})
	budget := outboundPromptBudget(4000, defaultSummarizeThreshold)
	lc.usage = &types.ChatUsage{PromptTokens: budget / 2}

	sent := te.fitRequestToWindow(setup, lc, "test-model")

	if !strings.Contains(sent[3].Content, "trimmed to") {
		t.Error("the estimate alone said the request fitted, so the oversized result was sent whole")
	}
	if n := summarizationRows(t, te, setup.task.ID, "thread-1"); n != 0 {
		t.Errorf("%d summarization rows, want 0: the conversation is inside what the provider priced", n)
	}
	extra := reportedConversation(lc) - conversationTokens(buildLLMContext(lc.messages))
	sentTotal, _ := requestSplit(sent)
	if over := sentTotal + extra - budget; over > 0 {
		t.Errorf("the request sent is %d tokens over what the provider priced as the budget", over)
	}
}

// TestFitRequestIgnoresAReportedCountOlderThanTheSummary drops a reported count for a conversation a
// summarization has already replaced.
func TestFitRequestIgnoresAReportedCountOlderThanTheSummary(t *testing.T) {
	t.Parallel()
	te, setup, lc := gateSetup(t, 1000)
	lc.messages = []types.ChatMessage{
		{Role: "system", Content: "the prompt"},
		{Role: "assistant", Content: "the answer it priced"},
		{Role: "summarization", Content: "what replaced all of it"},
		{Role: "user", Content: "hello"},
	}
	lc.usage = &types.ChatUsage{PromptTokens: 50000}

	if got := reportedConversation(lc); got != 0 {
		t.Errorf("reported conversation = %d tokens, want 0: that number prices rows that are gone", got)
	}
	sent := te.fitRequestToWindow(setup, lc, "test-model")
	if sent[len(sent)-1].Content != "hello" {
		t.Error("a request inside its budget was rewritten")
	}
}

// TestSummarizeNowAnswersOneConversationStateOnce holds the one rule that keeps the two triggers from
// costing two summaries: a conversation that has not grown since a summarization is worth no second one,
// whichever trigger asked and however far over the threshold its usage sits.
func TestSummarizeNowAnswersOneConversationStateOnce(t *testing.T) {
	chdirRepoRoot(t)

	t.Run("the usage trigger asks twice", func(t *testing.T) {
		te, setup, lc := gateSetup(t, 1000, "SUMMARY-ONE", "SUMMARY-TWO")
		lc.usage = &types.ChatUsage{PromptTokens: 950} // over the 900 budget, and stays over
		lc.messages = []types.ChatMessage{
			{Role: "system", Content: "the prompt"},
			{Role: "user", Content: filler(3000, "aa")},
		}

		te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
		answerCompactionHint(t, te, setup, lc, "notes written")
		te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
		te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)

		if got := summarizationRows(t, te, setup.task.ID, "thread-1"); got != 1 {
			t.Errorf("%d summarization rows, want 1: the conversation never grew between the two asks", got)
		}
	})

	t.Run("the cause rule asks about a conversation that has not grown", func(t *testing.T) {
		te, setup, lc := gateSetup(t, 1000, "SUMMARY-GATE")
		lc.messages = []types.ChatMessage{
			{Role: "system", Content: "the prompt"},
			{Role: "user", Content: filler(3000, "aa")},
		}
		lc.summarizedAtLen = len(lc.messages)

		te.fitRequestToWindow(setup, lc, "test-model")

		if got := summarizationRows(t, te, setup.task.ID, "thread-1"); got != 0 {
			t.Errorf("%d summarization rows, want 0: the conversation has not grown since the last one", got)
		}
	})
}

// TestGateReportsTheCutToTheLog reads the log line the operator sees, not the notice the model is sent.
// It runs without t.Parallel: TestSink redirects the whole process's log.
func TestGateReportsTheCutToTheLog(t *testing.T) {
	buf, restore := logging.TestSink()
	defer restore()

	te, setup, lc := gateSetup(t, 4000)
	lc.messages = convWith(trimRow{id: "c1", name: types.ToolReadFile, output: filler(8000, "aa")})
	te.fitRequestToWindow(setup, lc, "test-model")

	got := buf.String()
	if !strings.Contains(got, "component=exec") || !strings.Contains(got, "task_id="+setup.task.ID) {
		t.Errorf("the report must name the component and the task, got %q", got)
	}
	if !strings.Contains(got, "read_file") || !strings.Contains(got, "dropping ") {
		t.Errorf("the report must name the tool and what it dropped, got %q", got)
	}
}

func TestGateStaysSilentWhenTheRequestFits(t *testing.T) {
	buf, restore := logging.TestSink()
	defer restore()

	te, setup, lc := gateSetup(t, 32768)
	lc.messages = convWith(trimRow{id: "c1", name: types.ToolReadFile, output: "one\ntwo\n"})
	te.fitRequestToWindow(setup, lc, "test-model")

	if strings.Contains(buf.String(), setup.task.ID) {
		t.Errorf("a request that fitted was reported anyway: %q", buf.String())
	}
}
