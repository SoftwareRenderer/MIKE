package exec

import (
	"context"
	"slices"
	"testing"
	"time"

	"mike/backend/agent"
	"mike/backend/extensions"
	"mike/backend/stream"
	"mike/backend/types"
	pkgagent "mike/pkg/agent"
)

// TestAgentRunStoppedDuringSessionSettleNeverPrompts: switch_session is fire-and-forget — the runner only
// writes it to the agent's stdin — so a resumed run waits before its first prompt. A stop that arrives during
// that wait ends the run where it stands: nothing is written to the agent the person stopped, and the row says
// they paused it rather than that a prompt failed.
func TestAgentRunStoppedDuringSessionSettleNeverPrompts(t *testing.T) {
	t.Parallel()
	extName, adapter := registerAgentAdapter(t, &stubAdapter{binary: "cat", encodes: true})

	te, s := newTestExecutorWithStore(t)
	te.agentRegistry = agent.NewAgentRegistry(&stubExtensionStore{rows: []extensions.Extension{
		{Name: extName, Type: extensions.ExtensionTypeAgent, Enabled: true},
	}}, nil)

	proj := createProject(t, s, "proj-session-settle", "Session settle")
	task := createTaskRow(t, s, "session-settle-task", proj.ID, "in_progress", "running")
	task.SessionID = "session-before-the-restart"
	task.CurrentThreadID = "thread-session-settle"
	if err := s.UpdateTask(task); err != nil {
		t.Fatalf("save the session id: %v", err)
	}
	// A second message is what makes the run switch into the session instead of replaying the transcript.
	for _, content := range []string{"first", "second"} {
		if err := s.CreateTaskMessage(&types.TaskMessage{
			ID: "session-settle-msg-" + content, TaskID: "session-settle-task", ThreadID: "thread-session-settle",
			Role: "user", Content: content, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("store message: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // the stop arrives while the session switch is settling

	te.executeTaskWithAgent(&taskExecSetup{
		task:         task,
		project:      proj,
		projectID:    proj.ID,
		worktreePath: t.TempDir(),
		serverURL:    types.AgentURLPrefix + extName,
		ctx:          ctx,
		cancel:       cancel,
		userMsgChan:  make(chan stream.UserMessage, 1),
		summarizeCh:  make(chan *summarizeRequest, 1),
		done:         make(chan struct{}),
	})

	encoded := adapter.encodedCommands()
	if !slices.Contains(encoded, pkgagent.CommandSwitchSession) {
		t.Fatalf("encoded commands = %v: the run never reached the settle after the session switch", encoded)
	}
	if slices.Contains(encoded, pkgagent.CommandPrompt) {
		t.Errorf("encoded commands = %v: a stopped task sent its prompt to the agent the person stopped", encoded)
	}

	row, err := s.GetTaskByID("session-settle-task")
	if err != nil {
		t.Fatalf("read task: %v", err)
	}
	if row.ExecutionState != types.ExecStatePaused || row.Output != pausedByUserOutput {
		t.Errorf("exec=%s output=%q, want paused and %q: a person's stop must not be recorded as a failed prompt",
			row.ExecutionState, row.Output, pausedByUserOutput)
	}
}
