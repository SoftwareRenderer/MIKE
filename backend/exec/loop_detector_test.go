package exec

import (
	json "encoding/json/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

// TestCountEditLines counts what an edit_file call added and removed for the loop hint's wording. The
// partial-JSON row is the reason it is tolerant: a streamed call is scored before its array is complete,
// and a parse failure must count nothing rather than guess.
func TestCountEditLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		args        string
		wantAdded   int
		wantRemoved int
	}{
		{
			name:        "one edit that adds a line",
			args:        `{"path":"foo.go","edits":[{"oldText":"line1\nline2","newText":"line1\nline2\nline3"}]}`,
			wantAdded:   2,
			wantRemoved: 1,
		},
		{
			name: "every edit in the array counts",
			args: `{"path":"foo.go","edits":[
				{"oldText":"a\nb\nc","newText":"a\nb"},
				{"oldText":"x\ny","newText":"x\ny\nz\nw"}
			]}`,
			wantAdded:   4,
			wantRemoved: 3,
		},
		{name: "no edits", args: `{"path":"foo.go","edits":[]}`},
		{name: "an array still being streamed", args: `{"path":"foo.go","edits":[{"oldText":"line1`},
		{name: "a one-line replacement changes no line count", args: `{"path":"foo.go","edits":[{"oldText":"single","newText":"replacement"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			added, removed := countEditLines(tc.args)
			if added != tc.wantAdded || removed != tc.wantRemoved {
				t.Errorf("countEditLines = (%d, %d), want (%d, %d)", added, removed, tc.wantAdded, tc.wantRemoved)
			}
		})
	}
}

func TestPhraseDetector_Basic(t *testing.T) {
	t.Parallel()
	det := newPhraseDetector()
	phrase := "This is a long enough phrase to be tracked by the detector. "

	// Should not fire until maxPhraseRepeats (10)
	for i := range 9 {
		if det.check(phrase) {
			t.Fatalf("phrase detector fired too early at iteration %d", i)
		}
	}

	if !det.check(phrase) {
		t.Error("phrase detector should have fired on 10th repetition")
	}
}

func TestBlockDetector_Basic(t *testing.T) {
	t.Parallel()
	det := newBlockDetector()
	block := "This is a repeating block of text. "

	det.check(block)
	// 2nd occurrence
	if det.check(block) {
		t.Error("block detector fired on 2nd repetition, want 3rd")
	}
	// 3rd occurrence
	if !det.check(block) {
		t.Error("block detector should have fired on 3rd repetition")
	}
}

func TestBlockDetector_MinLength(t *testing.T) {
	t.Parallel()
	det := newBlockDetector()
	shortBlock := "Short. "

	for i := range 10 {
		if det.check(shortBlock) {
			t.Fatalf("block detector fired for short block at iteration %d", i)
		}
	}
}

func TestLoopDetector_CheckStreamingText(t *testing.T) {
	t.Parallel()
	ld := newLoopDetector()

	t.Run("PhraseLoop", func(t *testing.T) {
		ld.reset()
		phrase := "This is a long enough phrase to be tracked by the detector. "
		for range 9 {
			ld.checkStreamingText(phrase)
		}
		if ld.checkStreamingText(phrase) != LoopPhrase {
			t.Error("expected LoopPhrase for repeated phrase")
		}
	})

	t.Run("BlockLoop", func(t *testing.T) {
		ld.reset()
		block := "Repeat me three times. "
		ld.checkStreamingText(block)
		ld.checkStreamingText(block)
		if ld.checkStreamingText(block) != LoopPhrase {
			t.Error("expected LoopPhrase for repeated block")
		}
	})
}

func TestAsksInLastParagraph(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"QuestionInSingleParagraph", "Should I use React or Vue for this project?", true},
		{"QuestionMidParagraph", "What framework would you recommend? Let me know your preference.", true},
		{"StatementOnly", "I have analyzed the code and updated the tests.", false},
		{"QuestionInEarlierParagraphOnly", "Should I use React or Vue?\n\nI'll go with React and start now.", false},
		{"QuestionInFinalParagraphAfterProse", "I analyzed the code and updated the tests.\n\nShall I merge it into main?", true},
		{"TrailingBlankLines", "Work is done.\n\nWant me to push it?\n\n\n", true},
		{"TrailingWhitespace", "Do you want the long version?   \t", true},
		{"TrailingStatementAfterQuestionList", "Options:\n- React\n- Vue\n\nI'll pick React.", false},
		{"CRLFLineEndings", "I finished the change.\r\n\r\nShould I commit it?\r\n", true},
		{"Empty", "", false},
		{"OnlyWhitespace", "\n\n   \n\t\n", false},
		{"FullwidthQuestionMark", "これを先に実装しますか。それとも確認しますか？", true},
		{"ArabicQuestionMark", "هل تريد المتابعة؟", true},
		{"SmallPresentationForm", "Should we keep this marker\uFE56", true},
		{"QuestionMarkInsideCodeFence", "The check is:\n\n```go\nif ok {\n\tfmt.Println(\"done?\")\n}\n```", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := asksInLastParagraph(tc.text); got != tc.want {
				t.Errorf("asksInLastParagraph(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

// TestExtractPathFromArgs reads the path out of argument text scored while a call is still arriving.
// A double-encoded call hides the path behind a string's escapes, where a raw pattern cannot reach it.
func TestExtractPathFromArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{name: "arriving text", args: `{"path":"a.go","offset":`, want: "a.go"},
		{name: "complete object", args: `{"path":"b.go"}`, want: "b.go"},
		{name: "encoded once more", args: strconv.Quote(`{"path":"c.go","limit":5}`), want: "c.go"},
		{name: "encoded once more and still arriving", args: strconv.Quote(`{"path":"d.go"`), want: "d.go"},
		{name: "no path named", args: `{"command":"ls"}`, want: ""},
		{name: "empty", args: ``, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractPathFromArgs(tc.args); got != tc.want {
				t.Errorf("extractPathFromArgs(%q) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

// repeatPhrase sends the same phrase often enough to reach the repeat threshold. It reports whether
// the detector found a loop.
func repeatPhrase(d *phraseDetector, phrase string) bool {
	fired := false
	for range maxPhraseRepeats {
		if d.check(phrase) {
			fired = true
			break
		}
	}
	return fired
}

// testPhrase is the sentence the phrase-detector tests repeat.
const testPhrase = "The quick brown fox jumps over the lazy dog."

func TestPhraseDetector_NoRepetition(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	text := "The quick brown fox jumps over the lazy dog today. Then the cat sat on the mat and slept all day long."
	if d.check(text) {
		t.Error("should not detect repetition in unique text")
	}
}

func TestPhraseDetector_ExactRepetition(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	if !repeatPhrase(d, testPhrase) {
		t.Error("should detect exact phrase repetition")
	}
}

func TestPhraseDetector_ShortPhraseIgnored(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	// A phrase shorter than minPhraseWords is not tracked.
	short := "Hello world."
	d.check(short)
	if d.check(short) {
		t.Error("should not fire on short phrases")
	}
}

func TestPhraseDetector_FiresOnce(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	repeatPhrase(d, testPhrase) // fires
	// A phrase is reported once; a later check reports nothing new.
	if d.check(testPhrase) {
		t.Error("should not fire again after already fired")
	}
}

func TestPhraseDetector_Reset(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	repeatPhrase(d, testPhrase) // fires

	d.reset()
	// reset clears the count, so this check is a first occurrence again.
	if d.check(testPhrase) {
		t.Error("should not fire after reset with same text")
	}
	if !repeatPhrase(d, testPhrase) {
		t.Error("should fire on repeat after reset")
	}
}

func TestPhraseDetector_MultipleSentencesInOneChunk(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	// Repeats inside one chunk count the same as repeats across chunks.
	text := strings.Repeat(testPhrase+" ", maxPhraseRepeats-1) + testPhrase
	if !d.check(text) {
		t.Error("should detect repetition when repeated sentence appears later in same chunk")
	}
}

// TestPhraseDetector_SentenceBoundary catches a repeated sentence only once the splitter cuts it out, so
// every terminator a model writes is a shape the detector can compare.
func TestPhraseDetector_SentenceBoundary(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		chunk string
	}{
		{"NewlineBoundary", testPhrase + "\n"},
		{"ExclamationBoundary", "Wow this is really amazing and incredible stuff!"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newPhraseDetector()
			if !repeatPhrase(d, tt.chunk) {
				t.Errorf("repeating %q never fired", tt.chunk)
			}
		})
	}
}

func TestPhraseDetector_CodeBlockNotTriggered(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	// Code-like text carries no sentence boundary, so the splitter cuts no segment to compare.
	code := "func main() { fmt.Println(\"hello\") }"
	d.check(code)
	if d.check(code) {
		t.Error("should not trigger on code without sentence boundaries")
	}
}

func TestPhraseDetector_IncompleteSentenceAccumulates(t *testing.T) {
	t.Parallel()
	d := newPhraseDetector()

	// The two chunks complete one sentence, which the detector accumulates across them.
	d.check("The quick brown fox jumps")
	d.check(" over the lazy dog.")
	if !repeatPhrase(d, "The quick brown fox jumps over the lazy dog.") {
		t.Error("should detect repetition when incomplete sentence is completed and then repeated")
	}
}

// makeToolCall builds a tool call with the given name and JSON arguments.
func makeToolCall(name, argsJSON string) types.ChatToolCall {
	return types.ChatToolCall{
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: name, Arguments: argsJSON},
	}
}

func TestLoopDetector_ToolLoop(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()

	args1 := map[string]string{"path": "src/main.go"}
	args1JSON, _ := json.Marshal(args1)
	tc := []types.ChatToolCall{makeToolCall("read_file", string(args1JSON))}

	// The first read of a target is not a repetition.
	if loopType, _ := d.recordTurn(tc, "", "tool_calls"); loopType != LoopNone {
		t.Errorf("first read should not trigger loop, got %v", loopType)
	}

	// The second read of the same target is the loop, and recordTurn returns the args the hint is built from.
	loopType, returnedArgs := d.recordTurn(tc, "", "tool_calls")
	if loopType != LoopTool {
		t.Fatalf("second read of same file should trigger LoopTool, got %v", loopType)
	}
	if returnedArgs != string(args1JSON) {
		t.Errorf("returned args = %q, want %q", returnedArgs, string(args1JSON))
	}

	// A state-changing call clears the read tracker, so reading that file again after
	// writing it is progress, not a loop.
	write := []types.ChatToolCall{makeToolCall("write_file", `{"path":"src/main.go","content":"x"}`)}
	if loopType, _ := d.recordTurn(write, "", "tool_calls"); loopType != LoopNone {
		t.Errorf("a write should never be a loop, got %v", loopType)
	}
	if loopType, _ := d.recordTurn(tc, "", "tool_calls"); loopType != LoopNone {
		t.Errorf("re-reading after a write should not be a loop, got %v", loopType)
	}
}

func TestLoopDetector_BashCallsDoNotTriggerToolLoop(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()
	calls := []types.ChatToolCall{makeToolCall(types.ToolBash, `{"command":"sleep 60; ps -p 8250 -o pid,stat,etime,cmd || true; tail -35 /tmp/mike-make-check-p1.log","timeout":75}`)}

	for i := range 2 {
		if loopType, _ := d.recordTurn(calls, "", "tool_calls"); loopType != LoopNone {
			t.Fatalf("bash call %d returned loop type %v, want LoopNone", i+1, loopType)
		}
	}
}

func TestLoopDetector_BashCallSeparatesReads(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()
	readCalls := []types.ChatToolCall{makeToolCall(types.ToolReadFile, `{"path":"docs/reconnection.md","offset":45,"limit":45}`)}
	bashCalls := []types.ChatToolCall{makeToolCall(types.ToolBash, `{"command":"sleep 60; ps -p 8250 -o pid,stat,etime,cmd || true","timeout":75}`)}

	if loopType, _ := d.recordTurn(readCalls, "", "tool_calls"); loopType != LoopNone {
		t.Fatalf("first read returned loop type %v, want LoopNone", loopType)
	}
	if loopType, _ := d.recordTurn(bashCalls, "", "tool_calls"); loopType != LoopNone {
		t.Fatalf("bash call returned loop type %v, want LoopNone", loopType)
	}
	if loopType, _ := d.recordTurn(readCalls, "", "tool_calls"); loopType != LoopNone {
		t.Fatalf("read after bash returned loop type %v, want LoopNone", loopType)
	}
}

func TestLoopDetector_LoopStreakResetsOnValidTurn(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()

	d.loopStreak = 2

	args := map[string]string{"path": "src/other.go"}
	argsJSON, _ := json.Marshal(args)
	tc := []types.ChatToolCall{makeToolCall("read_file", string(argsJSON))}
	loopType, _ := d.recordTurn(tc, "", "tool_calls")
	if loopType != LoopNone {
		t.Fatalf("expected LoopNone, got %v", loopType)
	}
	if d.loopStreak != 0 {
		t.Errorf("expected loopStreak=0 after valid turn, got %d", d.loopStreak)
	}

	// A new loop starts fresh
	args = map[string]string{"path": "src/main.go"}
	argsJSON, _ = json.Marshal(args)
	tc = []types.ChatToolCall{makeToolCall("read_file", string(argsJSON))}
	d.recordTurn(tc, "", "tool_calls")               // first read, valid (loopStreak stays 0)
	loopType, _ = d.recordTurn(tc, "", "tool_calls") // second read, loop
	if loopType != LoopTool {
		t.Fatal("expected LoopTool")
	}
	d.loopStreak++
	if d.loopStreak != 1 {
		t.Errorf("expected loopStreak=1 (fresh streak), got %d", d.loopStreak)
	}
}

func TestLoopDetector_ToolLoopDifferentTargets(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()

	args1 := map[string]string{"path": "src/main.go"}
	args1JSON, _ := json.Marshal(args1)
	args2 := map[string]string{"path": "src/utils.go"}
	args2JSON, _ := json.Marshal(args2)

	tc1 := []types.ChatToolCall{makeToolCall("read_file", string(args1JSON))}
	tc2 := []types.ChatToolCall{makeToolCall("read_file", string(args2JSON))}

	if loopType, _ := d.recordTurn(tc1, "", "tool_calls"); loopType != LoopNone {
		t.Error("first read should not trigger loop")
	}
	if loopType, _ := d.recordTurn(tc2, "", "tool_calls"); loopType != LoopNone {
		t.Error("read of different file should not trigger loop")
	}
}

// TestLoopDetector_TextOnlyTurn reads a text-only turn that ends in a statement as LoopStatement, and, as
// a loop, it leaves the streak alone: only a turn that asks resets it.
func TestLoopDetector_TextOnlyTurn(t *testing.T) {
	t.Parallel()
	statements := []string{
		"I need to carefully analyze the requirements and implement the solution step by step to make sure everything works correctly.",
		"I must carefully analyze the requirements and implement the solution step by step to make sure everything works correctly.",
		"The database migration completed successfully and all tables are now created with the correct schema definitions",
		"I wrote comprehensive unit tests covering edge cases and boundary conditions for the authentication module",
		"The deployment pipeline is configured with proper error handling and notification hooks for the staging environment",
	}
	for _, text := range statements {
		d := newLoopDetector()
		if loopType, _ := d.recordTurn(nil, text, "stop"); loopType != LoopStatement {
			t.Errorf("expected LoopStatement for %q, got %v", text, loopType)
		}
	}

	d := newLoopDetector()
	d.loopStreak = 2
	for _, text := range statements {
		if loopType, _ := d.recordTurn(nil, text, "stop"); loopType != LoopStatement {
			t.Fatalf("expected LoopStatement, got %v", loopType)
		}
	}
	if d.loopStreak != 2 {
		t.Errorf("expected loopStreak=2 (preserved across LoopStatement), got %d", d.loopStreak)
	}
}

// TestLoopDetector_StatementOnlyWhenLLMDone holds the finish-reason gate that precedes the paragraph
// rule: a response that did not end by choice is not a loop however it ends, and the detector reads the
// closing paragraph only after the model said it was done.
func TestLoopDetector_StatementOnlyWhenLLMDone(t *testing.T) {
	t.Parallel()
	const (
		oneParagraph  = "I have analyzed the code."
		twoParagraphs = "Analyzing the module.\n\nNext I'll rewrite it."
	)
	for _, tc := range []struct {
		name   string
		text   string
		reason string
		want   LoopType
	}{
		{"done, ending in a statement", oneParagraph, "stop", LoopStatement},
		{"done, two paragraphs, still a statement", twoParagraphs, "stop", LoopStatement},
		{"asked for tools and produced none", oneParagraph, "tool_calls", LoopNone},
		{"cut off by length", oneParagraph, "length", LoopNone},
		{"the stream has not ended", oneParagraph, "", LoopNone},
		{"two paragraphs, tools asked for and absent", twoParagraphs, "tool_calls", LoopNone},
		{"two paragraphs, cut off by length", twoParagraphs, "length", LoopNone},
		{"two paragraphs, stream not ended", twoParagraphs, "", LoopNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newLoopDetector()
			if loopType, _ := d.recordTurn(nil, tc.text, tc.reason); loopType != tc.want {
				t.Errorf("recordTurn(finish_reason=%q) = %v, want %v", tc.reason, loopType, tc.want)
			}
		})
	}
}

func TestLoopDetector_QuestionDoesNotTriggerStatement(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()

	// Text whose closing paragraph asks is not LoopStatement. Every code point
	// isQuestionMark recognises is here: a turn that asks in another script waits for the
	// reader too, and an ASCII-only list passes with that table cut back to '?'.
	questions := []string{
		"Should I use React or Vue for this project?",
		"What framework would you recommend? Let me know your preference.",
		"Could you clarify the requirements?",
	}
	for _, q := range questions {
		loopType, _ := d.recordTurn(nil, q, "stop")
		if loopType != LoopNone {
			t.Errorf("expected LoopNone for question %q, got %v", q, loopType)
		}
	}
	for _, mark := range []rune{'\u00BF', '\u037E', '\u055E', '\u061F', '\u109E',
		'\u2047', '\u2048', '\u2049', '\uFE16', '\uFE56', '\uFF1F'} {
		asks := "Should I merge this now" + string(mark)
		if loopType, _ := d.recordTurn(nil, asks, "stop"); loopType != LoopNone {
			t.Errorf("expected LoopNone for %q, got %v", asks, loopType)
		}
	}
	if d.loopStreak != 0 {
		t.Errorf("expected loopStreak=0 after question, got %d", d.loopStreak)
	}
}

func TestLoopDetector_QuestionInEarlierParagraphStillStatement(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()
	d.loopStreak = 2

	// Only the closing paragraph can be waiting for the user, so an earlier question does
	// not spare a response that ends in a statement.
	ended := "Should I use React or Vue for this project?\n\nI'll go with React and wire up the router."
	if loopType, _ := d.recordTurn(nil, ended, "stop"); loopType != LoopStatement {
		t.Errorf("expected LoopStatement when only an earlier paragraph asks, got %v", loopType)
	}
	if d.loopStreak != 2 {
		t.Errorf("expected loopStreak=2 (preserved by LoopStatement), got %d", d.loopStreak)
	}

	asks := "I'll go with React and wire up the router.\n\nWant me to add tests too?"
	if loopType, _ := d.recordTurn(nil, asks, "stop"); loopType != LoopNone {
		t.Errorf("expected LoopNone when the last paragraph asks, got %v", loopType)
	}
	if d.loopStreak != 0 {
		t.Errorf("expected loopStreak=0 after a closing question, got %d", d.loopStreak)
	}
}

func TestLoopDetector_ResetClearsPhraseFlag(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()

	chunk := "Let me think about this problem carefully and analyze the full requirements. "
	for range maxPhraseRepeats {
		d.checkStreamingText(chunk)
	}

	d.reset()
	if d.phraseDetected() {
		t.Error("phraseDetected should be false after reset")
	}
}

func TestLoopDetector_ToolCallResetsPhraseTracker(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()

	// One repeat below maxPhraseRepeats detects no loop.
	chunk := "Let me think about this problem carefully and analyze the full requirements. "
	for range maxPhraseRepeats - 1 {
		d.checkStreamingText(chunk)
	}

	// A tool call resets the phrase tracker.
	args := map[string]string{"path": "src/main.go"}
	argsJSON, _ := json.Marshal(args)
	tc := []types.ChatToolCall{makeToolCall("read_file", string(argsJSON))}
	d.recordTurn(tc, "", "tool_calls")

	// The phrase repeats again, and the reset tracker reports no loop.
	if d.checkStreamingText(chunk) == LoopPhrase {
		t.Error("phrase should not fire after tool call reset")
	}
}

func TestLoopDetector_RemoveHints(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()

	// The conversation carries hints injected at indices 2 and 4.
	messages := []types.ChatMessage{
		{Role: "user", Content: "Hello"},
		{Role: "assistant", Content: "Hi there"},
		{Role: "user", Content: "LOOP HINT 1"}, // index 2
		{Role: "assistant", Content: "Ok, calling tool"},
		{Role: "user", Content: "LOOP HINT 2"}, // index 4
		{Role: "assistant", Content: "Done"},
	}
	d.recordHintIndex(2)
	d.recordHintIndex(4)

	cleaned := d.removeHints(messages)

	if len(cleaned) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(cleaned))
	}
	expected := []struct {
		role, content string
	}{
		{"user", "Hello"},
		{"assistant", "Hi there"},
		{"assistant", "Ok, calling tool"},
		{"assistant", "Done"},
	}
	for i, e := range expected {
		if cleaned[i].Role != e.role || cleaned[i].Content != e.content {
			t.Errorf("message[%d] = {Role: %q, Content: %q}, want {Role: %q, Content: %q}",
				i, cleaned[i].Role, cleaned[i].Content, e.role, e.content)
		}
	}
	if len(d.hintIndices) != 0 {
		t.Errorf("expected hintIndices to be cleared, got %v", d.hintIndices)
	}
}

func TestLoopDetector_RemoveHints_Noop(t *testing.T) {
	t.Parallel()
	d := newLoopDetector()
	messages := []types.ChatMessage{
		{Role: "user", Content: "Hello"},
		{Role: "assistant", Content: "Hi"},
	}
	// With no recorded hint, removeHints returns the conversation unchanged.
	cleaned := d.removeHints(messages)
	if len(cleaned) != 2 {
		t.Errorf("expected 2 messages, got %d", len(cleaned))
	}
}

// TestBuildHint covers the loop-hint text the model is sent for each loop kind: the two
// hints whose exact wording is load-bearing are pinned verbatim, LoopReasoningOnly is
// checked for the things it must offer (a reason to act, and the tools to act with),
// LoopNone must produce nothing at all, and the rest must not come back empty — an empty
// hint means the loop is detected but the model is never told.
func TestBuildHint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		kind      LoopType
		arg       string
		want      string
		contains  []string
		wantEmpty bool
	}{
		{
			name: "repeated phrase",
			kind: LoopPhrase,
			want: "You repeated yourself in your last response. Continue with a new action or tool call.",
		},
		{
			name: "repeated tool target",
			kind: LoopTool,
			arg:  "src/main.go",
			want: "You've read/checked `src/main.go` twice in a row without making any changes in between. You already have the contents of this file. Summarize what you know and decide on the next action — edit the file, run a command, or mark the task complete.",
		},
		{name: "repeated text", kind: LoopText},
		{name: "no loop", kind: LoopNone, wantEmpty: true},
		{
			name: "reasoning only",
			kind: LoopReasoningOnly,
			contains: []string{"reasoning", "function calling",
				"read_file", "write_file", "edit_file", "bash", "ask_question", "request_review"},
		},
		{
			name: "statement without action",
			kind: LoopStatement,
			want: "Is the task complete? Use `ask_question` if clarification/approval is needed, or `request_review` if the task is complete. Otherwise use `read_file`, `write_file`, `edit_file`, or `bash` to make progress.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hint := buildHint(tc.kind, tc.arg)

			if tc.wantEmpty {
				if hint != "" {
					t.Errorf("kind %v should produce no hint, got %q", tc.kind, hint)
				}
				return
			}
			if hint == "" {
				t.Fatalf("kind %v produced an empty hint", tc.kind)
			}
			if tc.want != "" && hint != tc.want {
				t.Errorf("hint = %q, want %q", hint, tc.want)
			}
			for _, sub := range tc.contains {
				if !strings.Contains(hint, sub) {
					t.Errorf("hint should mention %q, got: %s", sub, hint)
				}
			}
		})
	}
}

// crashingBashCommand is a command whose read-only classification panicked, ending a turn whose tool call
// had already stored both results.
const crashingBashCommand = `cd /home/sandbox/MIKE && grep -rn --include="*.go" -E "Sprintf\(\"[^\"]*(\\|\\|\\||&&|; *\\$|\\becho\\b|\\bgrep\\b|\\brg\\b|\\bls\\b|\\bcat\\b)" backend/ pkg/ | grep -v _test | head -20; echo "=== search exec ==="; grep -rn "func (s \*Server) runSearch\|func.*search" backend/server/handler_fs.go | head -20`

// readOnlyCommandCases pins the classifier's verdicts. A separator inside quotes is text, not a separator,
// and a segment with no words decides nothing — the two rules every shape below turns on.
var readOnlyCommandCases = []struct {
	cmd  string
	want bool
}{
	{"head src/main.go", true},
	{"cat file.txt", true},
	{"ls -la", true},
	{"grep foo bar.txt", true},
	{"echo hello > file.txt", false}, // redirect
	{"python script.py", false},
	{"git commit -m msg", false},
	{"sed -i 's/a/b/' file", false},

	// A quoted separator is an argument: `&&` and `|` inside quotes start no new segment.
	{`grep "a&&|b" f`, true},
	{`cat "a && b"`, true},
	{`grep -E "s\"&&|x" f`, true},
	{crashingBashCommand, true},

	// Nothing to classify: the verdict is read-only, the same answer an unparseable command gets.
	{"", true},
	{"   ", true},
	{"| grep x", true},

	// Every segment decides: `;` separates commands the way `&&` and a pipe do.
	{"echo hi; rm -f x", false},
	{"echo hi | rm -f x", false},
	{"grep x f | wc -l && git status", false},
	{"echo a && echo b > out", false},
}

func TestIsReadOnlyCommand(t *testing.T) {
	t.Parallel()
	for _, tt := range readOnlyCommandCases {
		got := isReadOnlyCommand(tt.cmd)
		if got != tt.want {
			t.Errorf("isReadOnlyCommand(%q) = %v, want %v", tt.cmd, got, tt.want)
		}
	}
}

// FuzzIsReadOnlyCommand holds the invariant the classifier exists under: its verdict chooses which
// loop hint to show and grants nothing, so no command text may end the turn that asked for it. The
// table cases run through that verdict in TestIsReadOnlyCommand().
func FuzzIsReadOnlyCommand(f *testing.F) {
	f.Add(crashingBashCommand)
	f.Add(`grep "a&&|b" f`)
	f.Add(`| grep x`)
	f.Add(`echo hi; rm -f x`)
	f.Add(`"`)
	f.Add(`'`)
	f.Add(`\\`)
	f.Fuzz(func(t *testing.T, cmd string) {
		isReadOnlyCommand(cmd)
	})
}

// TestLoopDetector_ResetClearsStreak: detector.reset() clears loopStreak, the mechanism a user action such
// as a message delete calls when it changes the context.
func TestLoopDetector_ResetClearsStreak(t *testing.T) {
	t.Parallel()
	te := newTestExecutor(t)
	now := time.Now().UTC()

	proj := &types.Project{ID: "proj-reset-streak", Name: "Reset Streak", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	if err := te.store.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	task := &types.Task{
		ID: "task-reset-streak", ProjectID: proj.ID, Title: "Test", Prompt: "Test",
		Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := te.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	detector := newLoopDetector()
	messages := []types.ChatMessage{{Role: "system", Content: "system prompt"}}

	// Two hints build a streak.
	handleLoopDetected(te, task, proj.ID, task.ID, detector, LoopReasoningOnly, "", &messages, false)
	handleLoopDetected(te, task, proj.ID, task.ID, detector, LoopReasoningOnly, "", &messages, false)
	if detector.loopStreak != 2 {
		t.Fatalf("expected loopStreak=2, got %d", detector.loopStreak)
	}

	// reset is what the ContextChanged path does after a user action.
	detector.reset()
	if detector.loopStreak != 0 {
		t.Errorf("expected loopStreak=0 after reset, got %d", detector.loopStreak)
	}

	// A fresh streak needs maxLoopHints hints again before it ends the turn.
	for i := range 2 {
		terminated := handleLoopDetected(te, task, proj.ID, task.ID, detector, LoopReasoningOnly, "", &messages, false)
		if terminated {
			t.Fatalf("hint %d should not terminate (fresh streak, %d/3)", i+1, i+2)
		}
	}
	taskAfter, _ := te.store.TaskByID(task.ID)
	if taskAfter.ExecutionState == types.ExecStateFailed {
		t.Error("task should not be failed — reset cleared the old streak")
	}
}

func TestPhraseDetector_UTF8Streaming(t *testing.T) {
	t.Parallel()
	// Streaming chunks of multi-byte UTF-8 characters split across call boundaries.
	d := newPhraseDetector()

	// A UTF-8 phrase of at least 10 words, streamed in chunks.
	phrase := "Let me analyze the café's approach to this problème today."
	chunks := []string{
		"Let me analyze the caf",
		"é's approach to this pr",
		"oblème today.",
	}
	for _, chunk := range chunks {
		if d.check(chunk) {
			t.Error("should not detect repetition in first occurrence")
		}
	}

	fired := false
	for i := 1; i < maxPhraseRepeats; i++ {
		if d.check(phrase) {
			fired = true
			break
		}
	}
	if !fired {
		t.Error("should detect repetition of UTF-8 phrase")
	}
}

func TestPhraseDetector_PendingBufferBound(t *testing.T) {
	t.Parallel()
	// Text with no sentence boundary must leave pending bounded by maxPendingSize.
	d := newPhraseDetector()

	longText := strings.Repeat("no sentence boundary here just words ", 1000)
	if len(longText) < maxPendingSize {
		t.Fatalf("the fixture text is %d bytes, under maxPendingSize %d, so the buffer was never over its bound",
			len(longText), maxPendingSize)
	}

	d.check(longText)
	if len(d.pending) > maxPendingSize {
		t.Errorf("pending buffer %d bytes exceeds maxPendingSize %d", len(d.pending), maxPendingSize)
	}
}
