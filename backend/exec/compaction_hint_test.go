package exec

import (
	"context"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestCompactionHintTextUsesTaskID(t *testing.T) {
	t.Parallel()

	hint := compactionHintText("frost-amber-quartz")
	if !strings.Contains(hint, "/tmp/notes_frost-amber-quartz.md") {
		t.Fatalf("hint does not name the task notes file: %q", hint)
	}
	if !strings.Contains(hint, "next turn") {
		t.Fatalf("hint does not explain the deferred compaction: %q", hint)
	}
}

func TestCompactionHintStatus(t *testing.T) {
	t.Parallel()

	const taskID = "frost-amber-quartz"
	hint := compactionHintText(taskID)
	for _, tc := range []struct {
		name         string
		messages     []types.ChatMessage
		wantAnswered bool
		wantPending  bool
	}{
		{
			name:        "waiting for the notes turn",
			messages:    []types.ChatMessage{{Role: "user", Content: hint}},
			wantPending: true,
		},
		{
			name: "answered and ready to compact",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", Content: "notes written"},
			},
			wantAnswered: true,
			wantPending:  true,
		},
		{
			name: "real user input supersedes the hint",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "user", Content: "a new request"},
			},
		},
		{
			name: "a summary retires the hint",
			messages: []types.ChatMessage{
				{Role: "user", Content: hint},
				{Role: "assistant", Content: "notes written"},
				{Role: "summarization", Content: "summary"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answered, pending := compactionHintStatus(tc.messages, taskID)
			if answered != tc.wantAnswered || pending != tc.wantPending {
				t.Fatalf("compactionHintStatus() = (%t, %t), want (%t, %t)", answered, pending, tc.wantAnswered, tc.wantPending)
			}
		})
	}
}

func TestQueuedManualRequestJoinsPendingHint(t *testing.T) {
	chdirRepoRoot(t)
	te, base, lc, proj := summarizeSetup(t)
	setup := newExecRun(t, te, base.task, proj, "", "test-model", base.worktreePath, nil)
	t.Cleanup(setup.cancel)
	lc.mc = &modelConfig{}
	lc.messages = []types.ChatMessage{{Role: "user", Content: compactionHintText(base.task.ID)}}

	reqCtx, reqCancel := context.WithCancel(t.Context())
	req := &summarizeRequest{ctx: reqCtx, resultCh: make(chan error, 1), cancel: reqCancel}
	setup.summarizeCh <- req

	if got := te.waitForIdleInput(setup, lc, "test-model"); got != idleResume {
		t.Fatalf("waitForIdleInput() = %v, want idleResume", got)
	}
	if lc.manualCompaction != req {
		t.Fatal("queued manual request was not attached to the pending hint")
	}
}

func TestCompactionHintPersistsAcrossRestart(t *testing.T) {
	chdirRepoRoot(t)
	te, setup, lc, proj := summarizeSetup(t, "SUMMARY-AFTER-HINT")

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	rows, err := te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		t.Fatalf("read hint rows: %v", err)
	}
	if len(rows) != 1 || rows[0].Role != "user" || rows[0].Kind != compactionHintKind || rows[0].Content != compactionHintText(setup.task.ID) {
		t.Fatalf("threshold did not persist exactly one user hint: %+v", rows)
	}

	reloaded, err := te.store.TaskByID(setup.task.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	rebuilt := buildMessagesFromDB(reloaded, rows, setup.worktreePath, promptScopeOf(proj))
	if answered, pending := compactionHintStatus(rebuilt, setup.task.ID); answered || !pending {
		t.Fatalf("restart hint state = (answered=%t, pending=%t), want (false, true)", answered, pending)
	}

	answerCompactionHint(t, te, setup, lc, "notes written")
	rows, err = te.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		t.Fatalf("read answered hint rows: %v", err)
	}
	rebuilt = buildMessagesFromDB(reloaded, rows, setup.worktreePath, promptScopeOf(proj))
	if answered, pending := compactionHintStatus(rebuilt, setup.task.ID); !answered || !pending {
		t.Fatalf("answered restart hint state = (answered=%t, pending=%t), want (true, true)", answered, pending)
	}

	te.summarize.maybeAutoSummarize(setup, lc, "test-model", nextCallProceeds)
	if got := summarizationRows(t, te, setup.task.ID, setup.task.CurrentThreadID); got != 1 {
		t.Fatalf("summarization rows = %d, want 1 after the hint answer", got)
	}
}
