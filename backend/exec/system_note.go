package exec

import (
	"errors"
	"maps"
	"time"
	"uuid"

	"mike/backend/git"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/logging"
)

// The kinds the frontend words and colours a card from. A new one needs a case in chat-entries.ts and a
// sentence in en.ts, spelled identically.
const (
	retryNoteKind        = "retry"
	memoryPauseNoteKind  = "memory_pressure"
	memoryResumeNoteKind = "memory_resumed"
	loopBreakerNoteKind  = "loop_breaker"
	// worktreeFailedNoteKind's sentence comes from git, so it stays out of systemNoteText's switch: the
	// row's own text is what the person reads.
	worktreeFailedNoteKind = "worktree_failed"
)

// systemNote is a note about the run in the task's own history. Role "system" is display-only:
// groupTaskMessages drops it when it rebuilds the conversation, so the model never reads one.
type systemNote struct {
	kind     string
	severity string // "" | "info" | "warning" | "error" — how the card is drawn
	content  string
}

// record returns the row id, or "" when the write failed. An empty thread is still where a task that has
// no thread shows its messages from, so a note can be written without one.
func (n systemNote) record(s *store.Store, taskID, threadID string) string {
	id := uuid.New().String()
	if err := s.CreateTaskMessage(&types.TaskMessage{
		ID:        id,
		TaskID:    taskID,
		ThreadID:  threadID,
		Role:      "system",
		Severity:  n.severity,
		Content:   n.content,
		Kind:      n.kind,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("system note not stored (kind=%q): %v", n.kind, err)
		return ""
	}
	return id
}

// recordOnThread declines a note with no thread to carry it.
func (n systemNote) recordOnThread(s *store.Store, taskID, threadID string) string {
	if threadID == "" {
		return ""
	}
	return n.record(s, taskID, threadID)
}

// show sends the note to the task's clients, with `extra` merged into the flat frame. A caller holding no
// row id still sends: a client acting on the signal must not be left holding a dead stream.
func (n systemNote) show(asm *stream.AppStreamManager, projectID, taskID, msgID string, extra map[string]any) {
	data := map[string]any{
		"role":       "system",
		"content":    n.content,
		"created_at": time.Now().UTC().Format(time.RFC3339),
	}
	if msgID != "" {
		data["id"] = msgID
	}
	if n.kind != "" {
		data["kind"] = n.kind
	}
	if n.severity != "" {
		data["severity"] = n.severity
	}
	maps.Copy(data, extra)
	asm.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeHint, Data: data})
}

// noteWorktreeRefusal records the reason git would not make a task's worktree on the task's own history
// and shows it to its clients. The click's toast is gone after a reload, and a start the server made on
// its own, or one replayed from the offline queue, has no toast at all — the row is their only account.
// Only a refusal git answered is noted; every other start failure has its own reporter.
func (te *TaskExecutor) noteWorktreeRefusal(taskID string, err error) {
	var refusal *git.WorktreeCreateError
	if !errors.As(err, &refusal) {
		return
	}
	task, terr := te.store.TaskByID(taskID)
	if terr != nil {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("worktree refusal not noted (task unreadable): %v", terr)
		return
	}
	note := systemNote{kind: worktreeFailedNoteKind, severity: "error", content: "Task did not start: " + refusal.Error()}
	// record, not recordOnThread: a first start may hold no thread, and the empty thread is where its
	// messages show from.
	id := note.record(te.store, taskID, task.CurrentThreadID)
	note.show(te.appStreamMgr, task.ProjectID, taskID, id, nil)
}
