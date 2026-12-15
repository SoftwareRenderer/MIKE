package exec

import (
	json "encoding/json/v2"
	"testing"
	"time"

	"mike/backend/stream"
	"mike/backend/types"
)

func TestHandleLoopDetected_IncrementsAndPreservesLoopStreak(t *testing.T) {
	t.Parallel()
	e := newTestExecutor(t)
	now := time.Now().UTC()

	proj := &types.Project{ID: "proj-streak", Name: "Streak Test", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &types.Task{
		ID: "task-streak", ProjectID: proj.ID, Title: "Test", Prompt: "Test",
		Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	detector := newLoopDetector()
	messages := []types.ChatMessage{{Role: "system", Content: "system prompt"}}

	// A hint below maxLoopHints keeps the turn running and preserves the streak.
	terminated := handleLoopDetected(e, task, proj.ID, task.ID, detector, LoopTool, "foo.go", &messages, false)
	if terminated {
		t.Fatal("first loop should not terminate")
	}
	if detector.loopStreak != 1 {
		t.Errorf("expected loopStreak=1, got %d", detector.loopStreak)
	}

	terminated = handleLoopDetected(e, task, proj.ID, task.ID, detector, LoopTool, "foo.go", &messages, false)
	if terminated {
		t.Fatal("second loop should not terminate")
	}
	if detector.loopStreak != 2 {
		t.Errorf("expected loopStreak=2, got %d", detector.loopStreak)
	}

	// A streak of maxLoopHints hints ends the turn.
	terminated = handleLoopDetected(e, task, proj.ID, task.ID, detector, LoopTool, "foo.go", &messages, false)
	if !terminated {
		t.Fatal("third loop should terminate (>= maxLoopHints)")
	}
}

func TestHandleLoopDetected_IdeationModeSuppressesHints(t *testing.T) {
	t.Parallel()
	e := newTestExecutor(t)
	now := time.Now().UTC()

	proj := &types.Project{ID: "proj-exploration", Name: "exploration", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	_ = e.store.CreateProject(proj)
	task := &types.Task{
		ID:            "task-exploration",
		ProjectID:     proj.ID,
		Title:         "Ideation task",
		Prompt:        "Brainstorm",
		Status:        types.StatusInProgress,
		OperatingMode: "explore",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := e.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	detector := newLoopDetector()
	messages := []types.ChatMessage{{Role: "system", Content: "system prompt"}}

	// Explore mode injects no hint and ends no turn.
	for i := range 5 {
		terminated := handleLoopDetected(e, task, proj.ID, task.ID, detector, LoopTool, "foo.go", &messages, true)
		if terminated {
			t.Fatalf("explore mode should never terminate (iteration %d)", i+1)
		}
	}
	if len(messages) != 1 {
		t.Errorf("expected 1 message (system only), got %d", len(messages))
	}
	// Each explore-mode call resets the streak.
	if detector.loopStreak != 0 {
		t.Errorf("expected loopStreak=0 in explore mode, got %d", detector.loopStreak)
	}
	taskAfter, _ := e.store.GetTaskByID(task.ID)
	if taskAfter.ExecutionState == types.ExecStateFailed {
		t.Error("task should not be in failed state in explore mode")
	}
}

// TestHandleLoopDetected_HintBroadcastCarriesMessageID sends the hint broadcast with the ID of the
// persisted message, which is how the browser dedupes the real-time entry against the history row.
func TestHandleLoopDetected_HintBroadcastCarriesMessageID(t *testing.T) {
	t.Parallel()
	e := newTestExecutor(t)
	now := time.Now().UTC()

	proj := &types.Project{ID: "proj-hint-id", Name: "Hint ID Test", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &types.Task{
		ID: "task-hint-id", ProjectID: proj.ID, Title: "Test", Prompt: "Test",
		Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	detector := newLoopDetector()
	messages := []types.ChatMessage{{Role: "system", Content: "system prompt"}}

	terminated := handleLoopDetected(e, task, proj.ID, task.ID, detector, LoopStatement, "", &messages, false)
	if terminated {
		t.Fatal("loop hint should not terminate on first detection")
	}

	// The hint must be persisted with IsLoopHint set.
	hintMsgs, err := e.store.GetTaskMessages(task.ID, task.CurrentThreadID)
	if err != nil {
		t.Fatalf("get task messages: %v", err)
	}
	if len(hintMsgs) != 1 {
		t.Fatalf("expected 1 persisted hint message, got %d", len(hintMsgs))
	}
	hintMsg := hintMsgs[0]
	if !hintMsg.IsLoopHint {
		t.Error("expected persisted hint message to have IsLoopHint=true")
	}
	if hintMsg.Role != "user" {
		t.Errorf("expected hint role=user, got %q", hintMsg.Role)
	}
	if hintMsg.Content != buildHint(LoopStatement, "") {
		t.Errorf("unexpected hint content: %q", hintMsg.Content)
	}

	// The broadcast frame must carry the same message ID so the frontend can
	// dedupe the real-time entry against the DB entry on history reload.
	hintFrame, found := findTaskStreamEvent(taskStreamFrames(t, e.appStreamMgr, proj.ID, task.ID), "hint")
	if !found {
		t.Fatal("no hint broadcast frame received")
	}
	if hintFrame.Data["id"] != hintMsg.ID {
		t.Errorf("hint broadcast id = %v, want %s", hintFrame.Data["id"], hintMsg.ID)
	}
	if hintFrame.Data["content"] != hintMsg.Content {
		t.Errorf("hint broadcast content = %v, want %s", hintFrame.Data["content"], hintMsg.Content)
	}
}

// TestUserMessageToChatMessage covers the frame a browser send becomes: plain text stays plain, attachments
// become a text part plus an image part, a data: prefix is stripped from the bytes, and an attachment string
// that is not JSON is dropped rather than sent as a half-formed part.
func TestUserMessageToChatMessage(t *testing.T) {
	t.Parallel()
	attach := func(t *testing.T, atts ...types.Attachment) string {
		t.Helper()
		b, err := json.Marshal(atts)
		if err != nil {
			t.Fatalf("marshal attachments: %v", err)
		}
		return string(b)
	}

	for _, tc := range []struct {
		name        string
		content     string
		attachments string
		wantContent string
		wantParts   []types.ContentPart
	}{
		{
			name: "plain text", content: "hello world",
			wantContent: "hello world",
		},
		{
			name: "an attachment becomes a second part", content: "check this image",
			attachments: attach(t, types.Attachment{MimeType: "image/png", Data: "iVBORw0KGgo="}),
			// A message with parts carries no plain content of its own: the text is its first part.
			wantParts: []types.ContentPart{
				{Type: "text", Text: "check this image"},
				{Type: "image", ImageSource: &types.ImageSource{MediaType: "image/png", Data: "iVBORw0KGgo="}},
			},
		},
		{
			name: "a data: prefix is stripped from the bytes", content: "test",
			attachments: attach(t, types.Attachment{MimeType: "image/png", Data: "data:image/png;base64,abc123"}),
			wantParts: []types.ContentPart{
				{Type: "text", Text: "test"},
				{Type: "image", ImageSource: &types.ImageSource{MediaType: "image/png", Data: "abc123"}},
			},
		},
		{
			name: "an unlabelled attachment is a png", content: "test",
			attachments: attach(t, types.Attachment{MimeType: "", Data: "base64data"}),
			wantParts: []types.ContentPart{
				{Type: "text", Text: "test"},
				{Type: "image", ImageSource: &types.ImageSource{MediaType: "image/png", Data: "base64data"}},
			},
		},
		{
			name: "attachments that are not JSON are dropped", content: "test",
			attachments: "not-json", wantContent: "test",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := userMessageToChatMessage(stream.UserMessage{Content: tc.content, Attachments: tc.attachments})
			if msg.Role != "user" {
				t.Errorf("role = %q, want user", msg.Role)
			}
			if msg.Content != tc.wantContent {
				t.Errorf("content = %q, want %q", msg.Content, tc.wantContent)
			}
			if len(msg.ContentParts) != len(tc.wantParts) {
				t.Fatalf("got %d content parts, want %d: %+v", len(msg.ContentParts), len(tc.wantParts), msg.ContentParts)
			}
			for i, want := range tc.wantParts {
				got := msg.ContentParts[i]
				if got.Type != want.Type || got.Text != want.Text {
					t.Errorf("part[%d] = %s:%q, want %s:%q", i, got.Type, got.Text, want.Type, want.Text)
				}
				if want.ImageSource == nil {
					if got.ImageSource != nil {
						t.Errorf("part[%d] carries an image source %+v, want none", i, got.ImageSource)
					}
					continue
				}
				if got.ImageSource == nil {
					t.Fatalf("part[%d] has no image source, want %+v", i, want.ImageSource)
				}
				if got.ImageSource.MediaType != want.ImageSource.MediaType || got.ImageSource.Data != want.ImageSource.Data {
					t.Errorf("part[%d] image source = %+v, want media type %q and data %q",
						i, *got.ImageSource, want.ImageSource.MediaType, want.ImageSource.Data)
				}
			}
		})
	}
}
