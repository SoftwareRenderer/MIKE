package store

import (
	"testing"
	"time"

	"mike/backend/types"
)

func TestCreateAndGetTaskMessages(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	msgs := []*types.TaskMessage{
		newMessage("msg-1", "task-1", "user", "hello"),
		newMessage("msg-2", "task-1", "assistant", "hi there"),
		newMessage("msg-3", "task-1", "user", "how are you"),
	}
	for _, m := range msgs {
		if err := s.CreateTaskMessage(m); err != nil {
			t.Fatalf("create message: %v", err)
		}
	}

	got, err := s.GetTaskMessages("task-1", "")
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(got))
	}
	if got[0].Content != "hello" || got[1].Content != "hi there" || got[2].Content != "how are you" {
		t.Fatalf("unexpected order: %v", got)
	}
}

func TestGetTaskMessagesByThread(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	th1 := newThread("thread-1", "task-1", "Main")
	th2 := newThread("thread-2", "task-1", "Fork #1")
	if err := s.CreateThread(th1); err != nil {
		t.Fatalf("create thread 1: %v", err)
	}
	if err := s.CreateThread(th2); err != nil {
		t.Fatalf("create thread 2: %v", err)
	}

	// Messages in thread-1
	m1 := newMessage("msg-1", "task-1", "user", "msg in thread 1")
	m1.ThreadID = "thread-1"
	// Messages in thread-2
	m2 := newMessage("msg-2", "task-1", "user", "msg in thread 2")
	m2.ThreadID = "thread-2"
	// Message without thread
	m3 := newMessage("msg-3", "task-1", "user", "no thread")

	for _, m := range []*types.TaskMessage{m1, m2, m3} {
		if err := s.CreateTaskMessage(m); err != nil {
			t.Fatalf("create message: %v", err)
		}
	}

	thread1Msgs, err := s.GetTaskMessages("task-1", "thread-1")
	if err != nil {
		t.Fatalf("get messages for thread-1: %v", err)
	}
	if len(thread1Msgs) != 1 || thread1Msgs[0].Content != "msg in thread 1" {
		t.Fatalf("unexpected thread-1 messages: %+v", thread1Msgs)
	}

	allMsgs, err := s.GetTaskMessages("task-1", "")
	if err != nil {
		t.Fatalf("get all messages: %v", err)
	}
	if len(allMsgs) != 3 {
		t.Fatalf("expected 3 messages total, got %d", len(allMsgs))
	}
}

// The two columns an edit owns are written independently: retyping the question keeps its pictures, and
// taking the last picture off keeps the words.
func TestEditTaskMessageWritesOnlyTheColumnsItNames(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	msg := newMessage("msg-1", "task-1", "user", "original content")
	if err := s.CreateTaskMessage(msg); err != nil {
		t.Fatalf("create message: %v", err)
	}

	read := func() types.TaskMessage {
		t.Helper()
		got, err := s.GetTaskMessages("task-1", "")
		if err != nil {
			t.Fatalf("get messages: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("unexpected rows: %d", len(got))
		}
		return got[0]
	}

	tray := `[{"mimeType":"image/png","data":"aGVsbG8="}]`
	if err := s.EditTaskMessage("msg-1", ptrStr("edited content"), &tray); err != nil {
		t.Fatalf("edit message: %v", err)
	}
	if got := read(); got.Content != "edited content" || got.Attachments != tray {
		t.Fatalf("edited row: %q / %q", got.Content, got.Attachments)
	}

	if err := s.EditTaskMessage("msg-1", ptrStr("words only"), nil); err != nil {
		t.Fatalf("text-only edit: %v", err)
	}
	if got := read(); got.Content != "words only" || got.Attachments != tray {
		t.Fatalf("a text-only edit moved the tray: %q / %q", got.Content, got.Attachments)
	}

	// The named column is the non-nil pointer, so it is the empty string inside it that says "clear" — and
	// the column then holds the one value that means "nothing attached".
	cleared := ""
	if err := s.EditTaskMessage("msg-1", nil, &cleared); err != nil {
		t.Fatalf("clearing edit: %v", err)
	}
	if got := read(); got.Content != "words only" || got.Attachments != "" {
		t.Fatalf("an emptied tray left %q behind", got.Attachments)
	}

	// A request that names neither column writes nothing at all.
	if err := s.EditTaskMessage("msg-1", nil, nil); err != nil {
		t.Fatalf("a no-op edit: %v", err)
	}
	if got := read(); got.Content != "words only" || got.Attachments != "" {
		t.Fatalf("an edit naming no column rewrote the row: %q / %q", got.Content, got.Attachments)
	}
}

func TestUpdateTaskMessageToolResult(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	// A tool_call message with an empty tool_result is pending
	msg := &types.TaskMessage{
		ID:        "tc-1",
		TaskID:    "task-1",
		Role:      "tool_call",
		Content:   "",
		ToolCalls: `{"tool_id":"abc","tool_name":"bash","args":{"command":"sleep 10"}}`,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.CreateTaskMessage(msg); err != nil {
		t.Fatalf("create message: %v", err)
	}

	got, err := s.GetTaskMessages("task-1", "")
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(got) != 1 || got[0].ToolResult != "" {
		t.Fatalf("expected empty tool_result, got: %s", got[0].ToolResult)
	}

	resultJSON := `{"output":"done","success":true,"duration":10000}`
	if err := s.UpdateTaskMessageToolResult("tc-1", resultJSON); err != nil {
		t.Fatalf("update tool result: %v", err)
	}

	got, err = s.GetTaskMessages("task-1", "")
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(got) != 1 || got[0].ToolResult != resultJSON {
		t.Fatalf("unexpected tool_result: %s", got[0].ToolResult)
	}
}

func TestGetLastUserMessageInThread(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	th := newThread("thread-1", "task-1", "Main")
	if err := s.CreateThread(th); err != nil {
		t.Fatalf("create thread: %v", err)
	}

	baseTime := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	msgs := []*types.TaskMessage{
		func() *types.TaskMessage {
			m := newMessage("m1", "task-1", "user", "first")
			m.ThreadID = "thread-1"
			m.CreatedAt = baseTime
			return m
		}(),
		func() *types.TaskMessage {
			m := newMessage("m2", "task-1", "assistant", "reply")
			m.ThreadID = "thread-1"
			m.CreatedAt = baseTime.Add(1 * time.Second)
			return m
		}(),
		func() *types.TaskMessage {
			m := newMessage("m3", "task-1", "user", "second")
			m.ThreadID = "thread-1"
			m.CreatedAt = baseTime.Add(2 * time.Second)
			return m
		}(),
	}
	for _, m := range msgs {
		if err := s.CreateTaskMessage(m); err != nil {
			t.Fatalf("create message: %v", err)
		}
	}

	lastID, err := s.GetLastUserMessageInThread("thread-1")
	if err != nil {
		t.Fatalf("get last user message: %v", err)
	}
	if lastID != "m3" {
		t.Fatalf("expected m3, got %s", lastID)
	}
}

// One INSERT binds every column of task_messages positionally, so the claim these cases hold is that the
// value written for a column is the value its scan reads — through the listing read and through the
// single-row read a reviewer's card takes.
func TestMessageColumnsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    string
		build func(*types.TaskMessage)
		check func(*testing.T, types.TaskMessage)
	}{
		{
			name: "the usage and timing columns",
			id:   "msg-1",
			build: func(m *types.TaskMessage) {
				m.ModelName = "test-model"
				m.ProviderName = "test-provider"
				m.PromptTokens = 100
				m.PredictedTokens = 50
				m.CacheTokens = 20
				m.PromptMs = 500
				m.PredictedMs = 2000
				m.Duration = 2500
			},
			check: func(t *testing.T, m types.TaskMessage) {
				if m.ModelName != "test-model" || m.ProviderName != "test-provider" {
					t.Errorf("model/provider = %s/%s, want test-model/test-provider", m.ModelName, m.ProviderName)
				}
				if m.PromptTokens != 100 || m.PredictedTokens != 50 || m.CacheTokens != 20 {
					t.Errorf("token counts = prompt %d, predicted %d, cache %d; want 100, 50, 20", m.PromptTokens, m.PredictedTokens, m.CacheTokens)
				}
				if m.PromptMs != 500 || m.PredictedMs != 2000 || m.Duration != 2500 {
					t.Errorf("timings = promptMs %d, predictedMs %d, duration %d; want 500, 2000, 2500", m.PromptMs, m.PredictedMs, m.Duration)
				}
			},
		},
		{
			name:  "a loop hint keeps its mark",
			id:    "hint-1",
			build: func(m *types.TaskMessage) { m.IsLoopHint = true },
			check: func(t *testing.T, m types.TaskMessage) {
				if !m.IsLoopHint {
					t.Errorf("is_loop_hint read back false; the hint would reach the model as real input")
				}
			},
		},
		{
			name:  "a system row's severity, and one row with none",
			id:    "info-1",
			build: func(m *types.TaskMessage) { m.Severity = "info" },
			check: func(t *testing.T, m types.TaskMessage) {
				if m.Severity != "info" {
					t.Errorf("severity = %q, want info", m.Severity)
				}
			},
		},
		{
			name:  "a row nobody stamped a severity on",
			id:    "warn-1",
			build: func(*types.TaskMessage) {},
			check: func(t *testing.T, m types.TaskMessage) {
				if m.Severity != "" {
					t.Errorf("severity = %q, want empty", m.Severity)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStoreWithTask(t, "proj-1", "task-1")
			msg := newMessage(tc.id, "task-1", "assistant", "content")
			tc.build(msg)
			if err := s.CreateTaskMessage(msg); err != nil {
				t.Fatalf("create message: %v", err)
			}

			got, err := s.GetTaskMessages("task-1", "")
			if err != nil {
				t.Fatalf("get messages: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("the listing read answers %d rows, want 1", len(got))
			}
			tc.check(t, got[0])

			single, err := s.GetTaskMessageByID(tc.id)
			if err != nil {
				t.Fatalf("get message by id: %v", err)
			}
			tc.check(t, *single)
		})
	}
}

// TestGetTaskMessagesByThreadEmptyTaskID holds that a thread-scoped lookup with an empty taskID still
// returns the thread's messages, which is what getLastCommitHashInThread() needs to find the
// remaining commit hashes by thread alone.
func TestGetTaskMessagesByThreadEmptyTaskID(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	th := newThread("thread-1", "task-1", "Main")
	if err := s.CreateThread(th); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	m1 := newMessage("msg-1", "task-1", "user", "msg 1")
	m1.ThreadID = "thread-1"
	if err := s.CreateTaskMessage(m1); err != nil {
		t.Fatalf("create message: %v", err)
	}

	got, err := s.GetTaskMessages("", "thread-1")
	if err != nil {
		t.Fatalf("get messages by thread with empty taskID: %v", err)
	}
	if len(got) != 1 || got[0].ID != "msg-1" {
		t.Fatalf("expected msg-1 for thread-1 with empty taskID, got %+v", got)
	}
}

// TestGetLastMessageInThread pins the newest row whatever its role, and inside one turn (an
// assistant row and its tool_call rows can share a created_at) the row written last wins.
func TestGetLastMessageInThread(t *testing.T) {
	s := testStoreWithTask(t, "proj-lm", "task-lm")

	// Empty thread: no message, no error.
	last, err := s.GetLastMessageInThread("thread-empty")
	if err != nil || last != nil {
		t.Fatalf("empty thread: last=%v err=%v, want nil,nil", last, err)
	}
	if last, err := s.GetLastMessageInThread(""); err != nil || last != nil {
		t.Fatalf("empty thread id: last=%v err=%v, want nil,nil", last, err)
	}

	stamp := time.Now().UTC()
	// Turn 1: user question; turn 2: assistant answer + its tool_call, all with the SAME
	// created_at, so only insertion order (rowid) can order them.
	rows := []*types.TaskMessage{
		newMessage("m-user", "task-lm", "user", "yes"),
		newMessage("m-assistant", "task-lm", "assistant", "asking"),
		newMessage("m-tool", "task-lm", "tool_call", ""),
	}
	for i, m := range rows {
		m.ThreadID = "thread-lm"
		m.CreatedAt = stamp.Add(time.Duration(i) * time.Second)
		if err := s.CreateTaskMessage(m); err != nil {
			t.Fatalf("create message %d: %v", i, err)
		}
	}
	last, err = s.GetLastMessageInThread("thread-lm")
	if err != nil {
		t.Fatalf("get last message: %v", err)
	}
	if last == nil || last.ID != "m-tool" {
		t.Fatalf("last = %+v, want the tool_call row", last)
	}

	// Same timestamp for the assistant and its tool_call row: rowid decides.
	sameStamp := time.Now().UTC().Add(time.Hour)
	for _, m := range []*types.TaskMessage{
		newMessage("m-tie-assistant", "task-lm", "assistant", "done"),
		newMessage("m-tie-tool", "task-lm", "tool_call", ""),
	} {
		m.ThreadID = "thread-lm"
		m.CreatedAt = sameStamp
		if err := s.CreateTaskMessage(m); err != nil {
			t.Fatalf("create tie message: %v", err)
		}
	}
	if last, err = s.GetLastMessageInThread("thread-lm"); err != nil {
		t.Fatalf("get last message after tie: %v", err)
	}
	if last == nil || last.ID != "m-tie-tool" {
		t.Fatalf("tie broken wrong: %+v, want m-tie-tool (written last)", last)
	}

	// A different thread's rows never leak in.
	other := newMessage("m-other", "task-lm", "user", "elsewhere")
	other.ThreadID = "thread-other"
	if err := s.CreateTaskMessage(other); err != nil {
		t.Fatalf("create other message: %v", err)
	}
	if last, err = s.GetLastMessageInThread("thread-lm"); err != nil || last == nil || last.ID != "m-tie-tool" {
		t.Fatalf("thread filter broken: %+v err=%v", last, err)
	}
}

func idsOf(msgs []types.TaskMessage) []string {
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestLastSummarizationMessageID(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")
	for _, th := range []*types.TaskThread{
		newThread("thread-1", "task-1", "Main"),
		newThread("thread-2", "task-1", "Fork"),
	} {
		if err := s.CreateThread(th); err != nil {
			t.Fatalf("create thread %s: %v", th.ID, err)
		}
	}

	base := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	in := func(id, threadID, role, content string, offset time.Duration) {
		m := newMessage(id, "task-1", role, content)
		m.ThreadID = threadID
		m.CreatedAt = base.Add(offset)
		if err := s.CreateTaskMessage(m); err != nil {
			t.Fatalf("create message %s: %v", id, err)
		}
	}
	in("turn-1", "thread-1", "user", "first", 0)
	in("summary-old", "thread-1", "summarization", "old summary", time.Second)
	in("turn-2", "thread-1", "user", "second", 2*time.Second)
	// A created_at tie, as one turn writes several rows with the same instant: rowid
	// breaks it, which is the rule GetTaskMessages reads the thread in.
	in("summary-first", "thread-1", "summarization", "tied summary", 3*time.Second)
	in("summary-tied", "thread-1", "summarization", "newest summary", 3*time.Second)
	in("fork-summary", "thread-2", "summarization", "fork summary", 9*time.Second)

	got, err := s.LastSummarizationMessageID("thread-1")
	if err != nil {
		t.Fatalf("last summarization id: %v", err)
	}
	if got != "summary-tied" {
		t.Fatalf("expected summary-tied (newer than the tied row, and not thread-2's), got %q", got)
	}

	// thread-2's answer is its own row, however much later it is.
	got, err = s.LastSummarizationMessageID("thread-2")
	if err != nil {
		t.Fatalf("last summarization id for thread-2: %v", err)
	}
	if got != "fork-summary" {
		t.Fatalf("expected fork-summary, got %q", got)
	}

	if err := s.DeleteTaskMessageByID("fork-summary"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	got, err = s.LastSummarizationMessageID("thread-2")
	if err != nil {
		t.Fatalf("last summarization id for an unsummarized thread: %v", err)
	}
	if got != "" {
		t.Fatalf("expected an empty id for a thread with no summary, got %q", got)
	}
	if got, err := s.LastSummarizationMessageID(""); err != nil || got != "" {
		t.Fatalf("expected (\"\", nil) for an empty thread id, got (%q, %v)", got, err)
	}
}
