package exec

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

const storedAskQuestion = "Should I proceed with the review?"

func TestAutoAnswer_ParentStartAskQuestionUsesParentContext(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin StartOrigin
	}{
		{name: "parent-started child", origin: StartedByServer},
		{name: "person-started child", origin: StartedByPerson},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chdirRepoRoot(t)
			m := newTextStopMock(true)
			m.streamCalls.Store(1) // Hold the follow-up stream while the stored result is inspected.
			t.Cleanup(m.srv.Close)
			te, _, projectID := setupExecutorWithGitForSubtask(t)

			parent := &types.Task{
				ID: "parent-ask-start", ProjectID: projectID, Title: parentTitle, Prompt: parentPrompt,
				Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle,
				LlamaServerURL: m.srv.URL, ModelName: "parent-model", CurrentThreadID: "thread-parent-ask-start",
			}
			if err := te.store.CreateTask(parent); err != nil {
				t.Fatalf("create parent: %v", err)
			}
			const childID = "child-ask-start"
			child := &types.Task{
				ID: childID, ProjectID: projectID, Title: "Child", Prompt: "Extend the parser.",
				Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: parent.ID,
				OperatingMode: types.ModeAct, CurrentThreadID: "thread-child-ask-start",
			}
			if err := te.store.CreateTask(child); err != nil {
				t.Fatalf("create child: %v", err)
			}

			rawArgs, err := json.Marshal(map[string]string{"question": storedAskQuestion})
			if err != nil {
				t.Fatalf("marshal tool args: %v", err)
			}
			toolCalls, err := json.Marshal(map[string]any{
				"tool_id": "call_ask", "tool_name": types.ToolAskQuestion,
				"args": map[string]string{"question": storedAskQuestion}, "raw_args": string(rawArgs),
			})
			if err != nil {
				t.Fatalf("marshal tool call: %v", err)
			}
			toolResult, err := json.Marshal(map[string]any{"output": storedAskQuestion, "success": true})
			if err != nil {
				t.Fatalf("marshal tool result: %v", err)
			}
			now := time.Now().UTC()
			const assistantID = "assistant-ask-start"
			for _, msg := range []types.TaskMessage{
				{ID: "user-ask-start", TaskID: childID, ThreadID: child.CurrentThreadID, Role: "user", Content: child.Prompt, CreatedAt: now},
				{ID: assistantID, TaskID: childID, ThreadID: child.CurrentThreadID, Role: "assistant", Content: "I need clarification before I create the plan.", CreatedAt: now.Add(time.Second)},
				{ID: "tool-call-ask-start", TaskID: childID, ThreadID: child.CurrentThreadID, Role: "tool_call", AssistantMsgID: assistantID,
					ToolCalls: string(toolCalls), ToolResult: string(toolResult), CreatedAt: now.Add(2 * time.Second)},
			} {
				if err := te.store.CreateTaskMessage(&msg); err != nil {
					t.Fatalf("create message: %v", err)
				}
			}
			if err := te.StartSubtask(projectID, childID, tc.origin); err != nil {
				t.Fatalf("StartSubtask: %v", err)
			}
			state := liveExecutor(te, childID)
			if state == nil {
				t.Fatal("StartSubtask did not register the child executor")
			}
			t.Cleanup(func() {
				select {
				case <-m.release:
				default:
					close(m.release)
				}
				_ = te.StopTask(childID)
				select {
				case <-state.done:
				case <-time.After(10 * time.Second):
					t.Error("child executor did not exit")
				}
			})

			select {
			case <-m.reached:
			case <-time.After(30 * time.Second):
				t.Fatalf("streaming calls = %d, answering calls = %d: stored ask_question did not reach its expected path", m.streamCalls.Load(), m.answerCalls.Load())
			}
			wantAnswers := int32(0)
			wantOutput := storedAskQuestion
			wantAutostarted := false
			if tc.origin == StartedByServer {
				wantAnswers = 1
				wantOutput = textStopAnswer
				wantAutostarted = true
			}
			if got := m.answerCalls.Load(); got != wantAnswers {
				t.Fatalf("parent-context answering calls = %d, want %d", got, wantAnswers)
			}

			msgs, err := te.store.TaskMessages(childID, child.CurrentThreadID)
			if err != nil {
				t.Fatalf("read messages: %v", err)
			}
			found := false
			for _, msg := range msgs {
				if msg.Role != "tool_call" || !strings.Contains(msg.ToolCalls, `"ask_question"`) {
					continue
				}
				found = true
				var result struct {
					Output  string `json:"output"`
					Success bool   `json:"success"`
				}
				if err := json.UnmarshalRead(strings.NewReader(msg.ToolResult), &result); err != nil {
					t.Fatalf("decode ask_question result: %v", err)
				}
				if result.Output != wantOutput || !result.Success {
					t.Errorf("ask_question result = %+v, want output %q with success=true", result, wantOutput)
				}
			}
			if !found {
				t.Fatal("ask_question tool call was not persisted")
			}
			row, err := te.store.TaskByID(childID)
			if err != nil {
				t.Fatalf("read child: %v", err)
			}
			if row.Autostarted != wantAutostarted {
				t.Errorf("autostarted = %v, want %v", row.Autostarted, wantAutostarted)
			}
			if tc.origin == StartedByServer && (row.Status != types.StatusInProgress || row.ExecutionState != types.ExecStateRunning) {
				t.Errorf("task after the answer = %s/%s, want in_progress/running", row.Status, row.ExecutionState)
			}

			close(m.release)
			select {
			case <-state.done:
			case <-time.After(30 * time.Second):
				t.Fatal("child executor did not finish after request_review")
			}
		})
	}
}

// TestAutoAnswer_ParentStartWithDeadRootPairStillAnswers: the parent's row keeps the pair it was created
// against, so it can name a provider that no longer answers. Starting the parent starts the child, whose
// turn asks: a dead root pair must not park the child in Review awaiting a person.
func TestAutoAnswer_ParentStartWithDeadRootPairStillAnswers(t *testing.T) {
	chdirRepoRoot(t)
	m := newTextStopMock(true)
	m.askQuestion = true
	defer m.srv.Close()
	dead := newAnswerEndpoint(t, "", true)
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parent := &types.Task{
		ID: "parent-dead-root", ProjectID: projectID, Title: parentTitle, Prompt: parentPrompt,
		Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle,
		LlamaServerURL: dead.URL(), ModelName: "retired-model",
		CurrentThreadID: "thread-parent-dead-root",
	}
	if err := te.store.CreateTask(parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}
	const childID = "child-dead-root"
	child := &types.Task{
		ID: childID, ProjectID: projectID, Title: "Child", Prompt: "Extend the parser.",
		Status: types.StatusBacklog, ExecutionState: types.ExecStateIdle, ParentTaskID: parent.ID,
		OperatingMode: types.ModeAct, CurrentThreadID: "thread-child-dead-root",
		LlamaServerURL: m.srv.URL, ModelName: "test-model",
	}
	if err := te.store.CreateTask(child); err != nil {
		t.Fatalf("create child: %v", err)
	}

	started, err := te.StartReadySubtasks(projectID, parent.ID)
	if err != nil {
		t.Fatalf("StartReadySubtasks: %v", err)
	}
	if len(started) != 1 || started[0] != childID {
		t.Fatalf("the child was not started by its parent: %v", started)
	}
	state := liveExecutor(te, childID)
	if state == nil {
		t.Fatal("StartReadySubtasks did not register the child executor")
	}
	t.Cleanup(func() {
		select {
		case <-m.release:
		default:
			close(m.release)
		}
		_ = te.StopTask(childID)
	})

	select {
	case <-m.reached:
	case <-time.After(30 * time.Second):
		row, _ := te.store.TaskByID(childID)
		t.Fatalf("the child's question was handed to a person instead of answered: streaming=%d answering=%d task=%s/%s (the parent's pair was dialled %d times)",
			m.streamCalls.Load(), m.answerCalls.Load(), row.Status, row.ExecutionState, dead.asked())
	}
	if got := m.answerCalls.Load(); got != 1 {
		t.Errorf("answering calls = %d, want 1 from the child's own pair", got)
	}

	msgs, err := te.store.TaskMessages(childID, child.CurrentThreadID)
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	found := false
	for _, msg := range msgs {
		if msg.Role != "tool_call" || !strings.Contains(msg.ToolCalls, `"ask_question"`) {
			continue
		}
		found = true
		var result struct {
			Output  string `json:"output"`
			Success bool   `json:"success"`
		}
		if err := json.UnmarshalRead(strings.NewReader(msg.ToolResult), &result); err != nil {
			t.Fatalf("decode ask_question result: %v", err)
		}
		if result.Output != textStopAnswer || !result.Success {
			t.Errorf("ask_question result = %+v, want the answer the fallback pair gave", result)
		}
	}
	if !found {
		t.Fatal("ask_question tool call was not persisted")
	}
	close(m.release)
}
