package exec

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"mike/backend/llama"
	"mike/backend/types"
)

// TestSendRetryHint_SystemRole persists the retry notification as a system message and gives its hint
// broadcast the role "system".
func TestSendRetryHint_SystemRole(t *testing.T) {
	t.Parallel()
	e := newTestExecutor(t)
	now := time.Now().UTC()

	proj := &types.Project{ID: "proj-retry-hint", Name: "Retry Hint Test", Path: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &types.Task{
		ID: "task-retry-hint", ProjectID: proj.ID, Title: "Test", Prompt: "Test",
		Status: types.StatusInProgress, ExecutionState: types.ExecStateRunning,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	e.sendRetryHint(proj.ID, task.ID, task, errors.New("EOF"))

	// The retry message must be persisted with role=system.
	msgs, err := e.store.GetTaskMessages(task.ID, task.CurrentThreadID)
	if err != nil {
		t.Fatalf("get task messages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 persisted retry message, got %d", len(msgs))
	}
	if msgs[0].Role != "system" {
		t.Errorf("expected persisted retry role=system, got %q", msgs[0].Role)
	}
	if !strings.Contains(msgs[0].Content, "Connection interrupted") {
		t.Errorf("unexpected retry content: %q", msgs[0].Content)
	}
	// One notification covers the whole retry sequence, so it names no attempt number.
	if strings.Contains(msgs[0].Content, "/3") || strings.Contains(msgs[0].Content, "attempt") {
		t.Errorf("retry notification reads as one attempt (%q); it is sent once per call, not once per attempt", msgs[0].Content)
	}

	// The broadcast frame must carry the same message ID plus role "system".
	hintFrame, found := findTaskStreamEvent(taskStreamFrames(t, e.appStreamMgr, proj.ID, task.ID), "hint")
	if !found {
		t.Fatal("no hint broadcast frame received")
	}
	if hintFrame.Data["id"] != msgs[0].ID {
		t.Errorf("hint broadcast id = %v, want %s", hintFrame.Data["id"], msgs[0].ID)
	}
	if hintFrame.Data["role"] != "system" {
		t.Errorf("hint broadcast role = %v, want \"system\"", hintFrame.Data["role"])
	}
	if hintFrame.Data["content"] != msgs[0].Content {
		t.Errorf("hint broadcast content = %v, want %s", hintFrame.Data["content"], msgs[0].Content)
	}
}

func TestIsImageFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want bool
	}{
		{"photo.png", true},
		{"image.JPG", true},
		{"icon.jpg", true},
		{"logo.jpeg", true},
		{"anim.gif", true},
		{"pic.webp", true},
		{"sprite.bmp", true},
		{"icon.svg", true},
		{"favicon.ico", true},
		{"scan.tiff", true},
		{"scan.tif", true},
		{"photo.avif", true},
		{"anim.apng", true},
		{"subdir/image.PNG", true},
		{"data.bin", false},
		{"file.exe", false},
		{"font.woff2", false},
		{"archive.zip", false},
		{"readme.md", false},
		{"script.js", false},
		{"unknown.xyz", false},
		{"noext", false},
	}

	for _, tt := range tests {
		got := isImageFile(tt.path)
		if got != tt.want {
			t.Errorf("isImageFile(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

// assertBackoffWithin fails the test if got is outside [min, max].
func assertBackoffWithin(t *testing.T, name string, got, min, max time.Duration) {
	t.Helper()
	if got < min || got > max {
		t.Errorf("%s: backoff = %v, want within [%v, %v]", name, got, min, max)
	}
}

// TestBackoffFor covers the retry ladder. A Retry-After is honoured exactly, uncapped, on every attempt —
// a provider that says ten hours means ten hours — and only for a 429: a server error keeps the short
// exponential ladder however its body is worded, because no header asked for that wait.
func TestBackoffFor(t *testing.T) {
	t.Parallel()
	const (
		jitterMin = 250 * time.Millisecond
		jitterMax = 500 * time.Millisecond
	)
	for _, tc := range []struct {
		name    string
		err     error
		attempt int
		min     time.Duration
		max     time.Duration
	}{
		{"429 honours Retry-After on the first attempt", &llama.LlamaError{StatusCode: 429, RetryAfter: 20 * time.Second}, 0, 21*time.Second + jitterMin, 21*time.Second + jitterMax},
		{"429 honours Retry-After again later", &llama.LlamaError{StatusCode: 429, RetryAfter: 20 * time.Second}, 2, 21*time.Second + jitterMin, 21*time.Second + jitterMax},
		{"a huge Retry-After is not capped", &llama.LlamaError{StatusCode: 429, RetryAfter: 10 * time.Hour}, 0, 10*time.Hour + time.Second + jitterMin, 10*time.Hour + time.Second + jitterMax},
		{"429 without Retry-After escalates", &llama.LlamaError{StatusCode: 429}, 0, 2 * time.Second, 2 * time.Second},
		{"429 second attempt", &llama.LlamaError{StatusCode: 429}, 1, 4 * time.Second, 4 * time.Second},
		{"429 third attempt", &llama.LlamaError{StatusCode: 429}, 2, 8 * time.Second, 8 * time.Second},
		{"a transport fault escalates the same way", errors.New("connection reset"), 0, 2 * time.Second, 2 * time.Second},
		{"a transport fault second attempt", errors.New("connection reset"), 1, 4 * time.Second, 4 * time.Second},
		{"a transport fault third attempt", errors.New("connection reset"), 2, 8 * time.Second, 8 * time.Second},
		{"a server error ignores Retry-After", &llama.LlamaError{StatusCode: 500, RetryAfter: 30 * time.Second}, 0, 2 * time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertBackoffWithin(t, "attempt "+fmt.Sprint(tc.attempt), backoffFor(tc.attempt, tc.err), tc.min, tc.max)
		})
	}
}
