package server

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"mike/backend/errs"
	"mike/backend/httputil"
	"mike/backend/store"
	"mike/backend/toolresult"
	"mike/backend/types"
	"mike/pkg/logging"
)

// messageInTask returns the row when the message belongs to the task the path names. ok is false after
// a response was written.
func (s *Server) messageInTask(w http.ResponseWriter, projectID, taskID, messageID string) (*types.TaskMessage, bool) {
	if _, ok := s.taskInPath(w, projectID, taskID); !ok {
		return nil, false
	}
	msg, err := s.store.TaskMessageByID(messageID)
	if err != nil {
		Fail(w, err, "get message", "message not found")
		return nil, false
	}
	if msg.TaskID != taskID {
		JSONError(w, http.StatusNotFound, "message not found")
		return nil, false
	}
	return msg, true
}

// truncateKind is why a conversation is being truncated, which decides who is told the tail moved.
type truncateKind int

const (
	// plainDelete removes the tail for good: a running executor is told the conversation moved, and the
	// deleted rows' forks are cleaned up.
	plainDelete truncateKind = iota
	// regenerating removes the tail a new answer is about to replace: the send that follows wakes the
	// executor itself, and the deleted rows keep the checkpoints their forks were made from.
	regenerating
)

// truncateMessagesFrom deletes a message and every message after it in its thread, releasing the
// snapshots they pinned, cleaning up orphan forks and clearing the replay buffer. No caller may state a
// subset of those steps.
func (s *Server) truncateMessagesFrom(ctx context.Context, projectID, taskID string, msg *types.TaskMessage, kind truncateKind) error {
	// Deleting the conversation rewinds the files, which is the same rewrite a thread switch performs, so this
	// holds the worktree lock for all of it. The diff broadcast at the end goes out under the same lock.
	unlockWorktree, ok := s.lockWorktreeWatched(ctx, projectID, taskID)
	if !ok {
		return ctx.Err()
	}
	defer unlockWorktree()

	// Read before the delete below: the fork cleanup and every broadcast speak for this row.
	task, err := s.store.Task(projectID, taskID)
	if err != nil {
		return err
	}
	msgCreatedAt, err := s.store.MessageCreatedAt(msg.ID)
	if err != nil {
		// The by-timestamp fork lookup has no instant to ask with; the lookup by row id still runs.
		msgCreatedAt = nil
	}
	// The message's own thread_id, in case the task's active thread has moved on since the row was written.
	deletedCheckpoints, err := s.store.DeleteTaskMessagesAfter(taskID, msg.ID, msg.ThreadID)
	if err != nil {
		return err
	}
	// The delete returns the ids: only it knows which rows went.
	s.releaseMessageSnapshots(taskID, deletedCheckpoints)
	// Waking an idle executor would start an unwanted LLM call; a running one picks the change up before its
	// next call anyway, so this only resets the loop detector.
	if kind == plainDelete && s.executor != nil && task.ExecutionState == types.ExecStateRunning {
		s.executor.NotifyContextChanged(taskID)
	}
	s.appStreamMgr.ClearTaskBuffer(projectID, taskID)
	// Removing rows moved the conversation too.
	s.appStreamMgr.DurableThrough(projectID, taskID)
	if kind == plainDelete && msg.Role != "summarization" {
		if err := s.cleanupDeletedMessageForks(task, msg.ThreadID, msg.ID, msgCreatedAt); err != nil {
			return err
		}
	} else {
		s.broadcastTaskDiff(taskID)
	}
	return nil
}

// rewindConversationForRow is the executor's way onto the delete path above: it names a row and the
// truncation stays in truncateMessagesFrom. A row of another task is refused.
func (s *Server) rewindConversationForRow(projectID, taskID, messageID string) error {
	msg, err := s.store.TaskMessageByID(messageID)
	if err != nil {
		return err
	}
	if msg.TaskID != taskID {
		return fmt.Errorf("message %s belongs to task %s, not %s", messageID, msg.TaskID, taskID)
	}
	// Truncating a conversation rewinds the files, and a stop must not leave that half done: `Detached`
	// bounds this by the server rather than by the turn that asked for it.
	ctx, cancel := s.Detached()
	defer cancel()
	return s.truncateMessagesFrom(ctx, projectID, taskID, msg, plainDelete)
}

func (s *Server) handleTaskMessages(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	if r.Method == http.MethodDelete {
		var req struct {
			MessageID    string `json:"message_id"`
			DeleteSingle bool   `json:"delete_single"`
			Regenerate   bool   `json:"regenerate"`
		}
		if !httputil.DecodeJSON(w, r, &req) {
			return
		}
		if req.MessageID == "" {
			JSONError(w, http.StatusBadRequest, "message_id required")
			return
		}
		// delete_single removes that one row alone, as when a person dismisses an error.
		if req.DeleteSingle {
			// Read the row first: it may be the one naming a checkpoint, and once it is gone nothing
			// in the database says so.
			msg, ok := s.messageInTask(w, projectID, taskID, req.MessageID)
			if !ok {
				return
			}
			var released []string
			if msg.GitCommitHash != "" {
				released = []string{msg.ID}
			}
			if err := s.store.DeleteTaskMessageByID(req.MessageID); err != nil {
				Fail(w, err, "delete message", "message not found")
				return
			}
			s.releaseMessageSnapshots(taskID, released)
			// Only a running executor is told; see `truncateMessagesFrom()` for why an idle one is left alone.
			if s.executor != nil {
				task, _ := s.store.Task(projectID, taskID)
				if task != nil && task.ExecutionState == types.ExecStateRunning {
					s.executor.NotifyContextChanged(taskID)
				}
			}
			JSONResponse(w, http.StatusOK, map[string]string{"status": "deleted"})
			return
		}
		msg, ok := s.messageInTask(w, projectID, taskID, req.MessageID)
		if !ok {
			return
		}
		truncate := plainDelete
		if req.Regenerate {
			truncate = regenerating
		}
		if err := s.truncateMessagesFrom(r.Context(), projectID, taskID, msg, truncate); err != nil {
			Fail(w, err, "delete messages", "message not found")
			return
		}
		JSONResponse(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if r.Method == http.MethodPost {
		var msg types.TaskMessage
		if !httputil.DecodeJSON(w, r, &msg) {
			return
		}
		if msg.Role == "" || msg.Content == "" {
			JSONError(w, http.StatusBadRequest, "role and content required")
			return
		}
		// Only a role a person can author may be created over HTTP.
		switch msg.Role {
		case "user", "error":
		default:
			JSONError(w, http.StatusBadRequest, "invalid role: "+msg.Role)
			return
		}
		const maxMessageContentBytes = 1 << 20 // 1MB
		if len(msg.Content) > maxMessageContentBytes {
			JSONError(w, http.StatusRequestEntityTooLarge, "message too large (max 1MB)")
			return
		}
		msg.TaskID = taskID
		msg.ID = uuid.New().String()
		msg.CreatedAt = time.Now().UTC()
		if msg.ThreadID == "" {
			task, _ := s.store.Task(projectID, taskID)
			if task != nil {
				msg.ThreadID = task.CurrentThreadID
			}
		}
		if err := s.store.CreateTaskMessage(&msg); err != nil {
			Fail(w, err, "create message", "task not found")
			return
		}
		JSONResponse(w, http.StatusCreated, msg)
		return
	}
	if r.Method != http.MethodGet {
		httputil.MethodNotAllowed(w)
		return
	}
	task, taskErr := s.store.Task(projectID, taskID)
	threadID := ""
	if taskErr == nil && task != nil {
		threadID = task.CurrentThreadID
	}
	// A window, not the whole thread: the read, the redaction pass below and the response are all bounded
	// by it. The body stays the array of rows; the window rides the X-Messages-* headers.
	limit, err := pageLimit(r, store.MessageWindowDefault, store.MessageWindowMax)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// head=1 is the other direction from a window, not a window with a floor: the two cut from opposite
	// ends, so a request naming both answers rows the reader holds and skips the ones between.
	// (docs/api-contract.md → The conversation is a window, not the thread)
	q := r.URL.Query()
	var messages []types.TaskMessage
	if q.Get("head") == "1" {
		for _, cut := range []string{"before", "from"} {
			if q.Get(cut) != "" {
				JSONError(w, http.StatusBadRequest, fmt.Sprintf("head reads from the conversation's first row; %s names where a window stops", cut))
				return
			}
		}
		// No paging header: a head answer is not a step of a walk, and a client that read a cursor out of it
		// would page in the wrong direction.
		head, err := s.store.TaskMessageHeadPage(taskID, threadID, limit)
		if err != nil {
			Fail(w, err, "get messages", "task not found")
			return
		}
		messages = head.Messages
	} else {
		floor, err := messageFloor(r)
		if err != nil {
			JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		page, err := s.store.TaskMessagePage(taskID, threadID, limit, q.Get("before"), floor)
		if err != nil {
			if errors.Is(err, store.ErrMessageCursor) {
				JSONError(w, http.StatusBadRequest, "before is not a cursor this endpoint issued")
				return
			}
			if errors.Is(err, store.ErrMessageFloor) {
				JSONError(w, http.StatusBadRequest, "from is not a cursor this endpoint issued")
				return
			}
			Fail(w, err, "get messages", "task not found")
			return
		}
		messages = page.Messages
		w.Header().Set("X-Messages-More", strconv.FormatBool(page.HasMore))
		if page.Before != "" {
			w.Header().Set("X-Messages-Before", page.Before)
		}
	}
	// Without full=1 the heavy fields are cut: write_file content, reasoning, and tool results.
	if q.Get("full") != "1" {
		for i := range messages {
			if messages[i].ToolCalls != "" {
				messages[i].ToolCalls = redactWriteFileContent(messages[i].ToolCalls)
			}
			if messages[i].ReasoningContent != "" {
				if types.ShouldHideReasoning(
					messages[i].ReasoningContent,
					messages[i].Content,
					messages[i].ToolCalls != "",
				) {
					messages[i].ReasoningContent = "[HIDDEN]"
					messages[i].HasReasoning = true
				}
			}
			if messages[i].Role == "tool_call" && messages[i].ToolResult != "" {
				truncated := truncateToolResult(&messages[i])
				if truncated {
					messages[i].ResultTruncated = true
				}
			}
		}
	}
	// A thread that has not moved answers as the same bytes, so a reopened task revalidates instead of
	// refetching. CompressMiddleware computes the ETag, so this handler sets none of its own
	// (docs/api-contract.md → Response headers). The revision describes the newest window, which a head
	// answer is not — a head read sends no If-None-Match.
	w.Header().Set("Cache-Control", "no-cache")
	JSONResponse(w, http.StatusOK, messages)
}

// handleTaskTurns answers the prompt history of a conversation, which is paged by a window of its own,
// apart from the message window.
func (s *Server) handleTaskTurns(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	task, ok := s.taskInPath(w, projectID, taskID)
	if !ok {
		return
	}
	limit, err := pageLimit(r, store.TurnWindowDefault, store.TurnWindowMax)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.store.UserTurns(taskID, task.CurrentThreadID, limit, r.URL.Query().Get("before"))
	if err != nil {
		if errors.Is(err, store.ErrMessageCursor) {
			JSONError(w, http.StatusBadRequest, "before is not a cursor this endpoint issued")
			return
		}
		Fail(w, err, "get turns", "task not found")
		return
	}
	// The cursors of the two reads share one encoding but not one meaning: this one names a prompt.
	w.Header().Set("X-Turns-More", strconv.FormatBool(page.HasMore))
	if page.Before != "" {
		w.Header().Set("X-Turns-Before", page.Before)
	}
	w.Header().Set("Cache-Control", "no-cache")
	JSONResponse(w, http.StatusOK, page.Turns)
}

// messageFloor is the oldest cursor a window may include. It travels with a `before` cursor.
func messageFloor(r *http.Request) (string, error) {
	floor := r.URL.Query().Get("from")
	if floor != "" && r.URL.Query().Get("before") == "" {
		return "", errors.New("from travels with before")
	}
	return floor, nil
}

// pageLimit is the requested page size: def when the query names none, and an error above ceiling.
func pageLimit(r *http.Request, def, ceiling int) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return def, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > ceiling {
		return 0, fmt.Errorf("limit must be between 1 and %d", ceiling)
	}
	return limit, nil
}

func (s *Server) handleTaskMessageByID(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	messageID := r.PathValue("messageID")
	msg, ok := s.messageInTask(w, projectID, taskID, messageID)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		// full=1 answers the whole row, with reasoning and tool calls unsuppressed.
		if r.URL.Query().Get("full") == "1" {
			JSONResponse(w, http.StatusOK, msg)
			return
		}
		// A delete that would take a fork's branch is warned about in the delete dialog.
		checkpointThreads, _ := s.store.ThreadsByCheckpointMessageID(messageID)
		if len(checkpointThreads) == 0 {
			if msgTime, err := s.store.MessageCreatedAt(messageID); err == nil && msgTime != nil {
				checkpointThreads, _ = s.store.ThreadsByCheckpointMessageTime(msgTime.Format(time.RFC3339))
			}
		}
		willDeleteBranch := false
		var branchName string
		if len(checkpointThreads) > 0 {
			willDeleteBranch = true
			if checkpointThreads[0].GitBranch != "" {
				branchName = checkpointThreads[0].GitBranch
			}
		}
		// Deleting the conversation also moves files: the worktree is rewound to the state the remaining
		// conversation describes (cleanupDeletedMessageForks), and a summarized row owns no files. A branch
		// and a pinned base commit together are what say there is a worktree and a state to rewind to.
		resetsFiles := msg.Role != "summarization"
		if resetsFiles {
			task, taskErr := s.store.Task(projectID, taskID)
			resetsFiles = taskErr == nil && task != nil && task.Branch != "" && task.BaseCommit != ""
		}
		JSONResponse(w, http.StatusOK, map[string]any{
			"will_delete_branch": willDeleteBranch,
			"branch_name":        branchName,
			"resets_files":       resetsFiles,
		})
		return
	}
	if r.Method == http.MethodPatch {
		var req struct {
			Content     *jsontext.Value `json:"content"`
			Attachments *jsontext.Value `json:"attachments"`
			CommitHash  string          `json:"git_commit_hash"`
		}
		// A message body: an edit carries the row's pictures.
		if !httputil.DecodeMessageJSON(w, r, &req) {
			return
		}
		// Absent leaves the row alone. A present value is written as given, but never a blank one: a
		// summarization row's content is the whole conversation for everything before it, which
		// buildLLMContext drops on the strength of that row existing.
		var content *string
		if req.Content != nil {
			var written string
			if err := json.Unmarshal(*req.Content, &written); err != nil {
				JSONError(w, http.StatusBadRequest, "content must be a string")
				return
			}
			if strings.TrimSpace(written) == "" {
				JSONError(w, http.StatusBadRequest, "content must not be empty")
				return
			}
			content = &written
		}
		var attachments *string
		if req.Attachments != nil {
			tray, err := readTray(*req.Attachments)
			if err != nil {
				JSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			attachments = &tray
		}
		if err := s.store.EditTaskMessage(messageID, content, attachments); err != nil {
			Fail(w, err, "update message", "message not found")
			return
		}
		if content != nil && msg.Role == "summarization" {
			s.publishSummaryEdit(projectID, taskID, msg, *content)
		}
		if req.CommitHash != "" {
			// This hash is later handed to reset-worktree, so a forged one stored here reaches git as
			// surely as one sent to that route.
			if err := types.ValidateCommitHash(req.CommitHash); err != nil {
				JSONError(w, http.StatusBadRequest, err.Error())
				return
			}
			if err := s.store.UpdateTaskMessageCommitHash(messageID, req.CommitHash); err != nil {
				Fault(w, "update message commit hash", err)
				return
			}
		}
		JSONResponse(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	httputil.MethodNotAllowed(w)
}

// readTray decodes a request's `attachments` field into the text the column holds. The tray travels as the
// JSON-encoded array the browser's tray holds, so the body, the row and the provider's image part are one
// picture. An emptied tray is stored as no tray, the value a message without pictures already holds.
func readTray(field jsontext.Value) (string, error) {
	var written string
	if err := json.Unmarshal(field, &written); err != nil {
		return "", errors.New("attachments must be a string")
	}
	if written = strings.TrimSpace(written); written == "" {
		return "", nil
	}
	var tray []any
	if err := json.Unmarshal([]byte(written), &tray); err != nil || tray == nil {
		return "", errors.New("attachments must be a JSON array")
	}
	if len(tray) == 0 {
		return "", nil
	}
	return written, nil
}

// publishSummaryEdit broadcasts a summary edit and notifies the executor when the edited row is the
// thread's current summary.
func (s *Server) publishSummaryEdit(projectID, taskID string, msg *types.TaskMessage, content string) {
	s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeSummarization, Data: map[string]any{
		"id":      msg.ID,
		"summary": content,
	}})
	latest, err := s.store.LastSummarizationMessageID(msg.ThreadID)
	if err != nil {
		logging.For(logging.HTTP).With(logging.TaskID, taskID).Warnf("thread=%s could not find its current summary: %v", msg.ThreadID, err)
		return
	}
	if latest != msg.ID {
		return
	}
	task, _ := s.store.Task(projectID, taskID)
	if task != nil && task.ExecutionState == types.ExecStateRunning {
		s.executor.NotifyContextChanged(taskID)
	}
}

// cleanupDeletedMessageForks removes the fork threads whose checkpoint row was deleted, and moves the task
// onto a surviving thread when the deleted one was its active one. The caller has already refused a
// summarization row, so every path here rewinds the files. A refused switch returns here: nothing after it
// may speak for a task left naming a deleted thread.
func (s *Server) cleanupDeletedMessageForks(task *types.Task, threadID, messageID string, msgCreatedAt *time.Time) error {
	if task == nil {
		return errs.Operation("clean up deleted forks", store.ErrTaskNotFound)
	}
	projectID, taskID := task.ProjectID, task.ID
	// A fork's copied messages carry new ids but keep the checkpoint row's timestamp, so a miss by id is
	// asked again by created_at.
	checkpointThreads, _ := s.store.ThreadsByCheckpointMessageID(messageID)
	if len(checkpointThreads) == 0 && msgCreatedAt != nil {
		checkpointThreads, _ = s.store.ThreadsByCheckpointMessageTime(msgCreatedAt.Format(time.RFC3339))
	}
	if len(checkpointThreads) == 0 {
		// No fork thread was affected; the file state still follows the remaining conversation.
		s.resetWorktreeToCommit(taskID, s.resolveRollbackCommit(task, threadID))
		s.broadcastTaskDiff(taskID)
		return nil
	}

	activeWasDeleted := false
	var branchesToDelete []string
	for _, th := range checkpointThreads {
		if th.IsActive {
			activeWasDeleted = true
		}
		if th.GitBranch != "" {
			branchesToDelete = append(branchesToDelete, th.GitBranch)
		}
		// Release its worktree state while its rows are still there to say which snapshots those were.
		s.releaseThreadSnapshots(taskID, th.ID)
		_ = s.store.DeleteThread(th.ID)
	}
	if activeWasDeleted {
		// The task moves onto a thread that survived the delete: the nearest ancestor still standing, else
		// the root. A deleted ancestor took its own parent with it, so a chain broken below the root has
		// nothing left to walk.
		allThreads, _ := s.store.ThreadsByTask(taskID)
		threadMap := make(map[string]types.TaskThread, len(allThreads))
		for i := range allThreads {
			threadMap[allThreads[i].ID] = allThreads[i]
		}
		target, ok := threadMap[checkpointThreads[0].ParentThreadID]
		if !ok {
			for i := range allThreads {
				if allThreads[i].Name == "Main" || allThreads[i].ParentThreadID == "" {
					target, ok = allThreads[i], true
					break
				}
			}
		}
		if !ok {
			// Nothing survived to be switched onto, so the row keeps naming the deleted thread and the board
			// reads that absence from the store.
			logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("no thread survived deleting %d fork(s)", len(checkpointThreads))
		} else {
			// Checked out here, before the orphaned branches are deleted below.
			branch := s.checkoutThreadBranch(projectID, taskID, task, &target)
			if err := s.applyThreadSwitch(task, target.ID, branch); err != nil {
				return errs.Operation("switch active thread", err)
			}
		}
	}
	for _, branch := range branchesToDelete {
		s.deleteThreadBranch(taskID, branch)
	}
	// File state follows the active thread's conversation.
	s.resetWorktreeToCommit(taskID, s.resolveRollbackCommit(task, task.CurrentThreadID))
	s.broadcastTaskDiff(taskID)
	// The board's copy needs the new currentThreadID before the diff loads.
	s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeThreadSwitch, Data: map[string]string{"thread_id": task.CurrentThreadID, "task_id": taskID}})
	return nil
}

// resolveRollbackCommit picks the commit a worktree resets to after a delete: the thread's last commit,
// else the thread's checkpoint, else the task's base commit. Only the executor's start records that commit, so
// a row that never ran its own turn names none — and rewinding a parent's worktree would delete what its
// subtasks merged there.
func (s *Server) resolveRollbackCommit(task *types.Task, threadID string) string {
	if c := s.getLastCommitHashInThread(threadID); c != "" {
		return c
	}
	if th, err := s.store.Thread(threadID); err == nil && th != nil && th.CheckpointCommitHash != "" {
		return th.CheckpointCommitHash
	}
	if task.BaseCommit != "" {
		return task.BaseCommit
	}
	return ""
}

// The tool-call and tool-result blobs a window carries are JSON stored as text. The window reads them
// to decide two things: which tool ran, and whether the output is too large to send whole. Neither
// decision needs the blob decoded, and decoding them was where the route spent its bytes, so both are
// taken from the bytes directly and the rewrites copy what they do not change.

// The members those two decisions read or rewrite.
const (
	toolNameKey   = "tool_name"
	toolArgsKey   = "args"
	toolRawArgs   = "raw_args"
	toolContent   = "content"
	toolOutputKey = "output"
)

// redactedValue is what a redacted member becomes. The rewrites pass raw JSON around, so it is stored
// as raw JSON rather than encoded on every call.
var redactedValue = jsontext.Value(`"[REDACTED]"`)

// jsonWalkers holds the decoders these walks run on.
//
// A jsontext.Decoder reads through an io.Reader and keeps its own buffer, so building one per member
// costs more than the answer: the lane measured about twenty extra allocations per message for the
// walks alone. Reset clears what a decoder held of the previous blob, and the reader is emptied on the
// way back so a parked walker does not retain a 400 KB tool result.
var jsonWalkers = sync.Pool{New: func() any {
	reader := new(strings.Reader)
	return &jsonWalker{reader: reader, dec: jsontext.NewDecoder(reader)}
}}

// jsonWalker is one reusable pass over a tool blob.
type jsonWalker struct {
	reader *strings.Reader
	dec    *jsontext.Decoder
}

// walkToolJSON points a borrowed decoder at blob. Every caller defers done() immediately; a walker
// that is never returned is only slow, never wrong.
func walkToolJSON(blob string) *jsonWalker {
	w := jsonWalkers.Get().(*jsonWalker)
	w.reader.Reset(blob)
	w.dec.Reset(w.reader)
	return w
}

// done releases the blob and hands the walker back.
func (w *jsonWalker) done() {
	w.reader.Reset("")
	jsonWalkers.Put(w)
}

// The four calls the walks make, passed through so they read like the decoder's own.
func (w *jsonWalker) ReadToken() (jsontext.Token, error) { return w.dec.ReadToken() }
func (w *jsonWalker) ReadValue() (jsontext.Value, error) { return w.dec.ReadValue() }
func (w *jsonWalker) SkipValue() error                   { return w.dec.SkipValue() }
func (w *jsonWalker) InputOffset() int64                 { return w.dec.InputOffset() }

// wholeJSON reports whether nothing but whitespace follows offset in blob. Without it, a walk that
// stopped early would let a second value behind the object decide what a reader that stops at the first
// one sees.
func wholeJSON(blob string, offset int64) bool {
	if offset < 0 || offset > int64(len(blob)) {
		return false
	}
	return strings.TrimRight(blob[offset:], " \t\n\r") == ""
}

// toolJSONMember returns the bytes of one member of a top-level JSON object without decoding the values
// it passes over. The bytes are a copy, because what the decoder returns points into a buffer its next
// call reuses.
//
// ok is false when the blob is not a single well-formed object: not an object, trailing bytes after it,
// or a member named twice. Such a row is left alone, as the full decode left it. found says whether the
// member exists.
func toolJSONMember(blob, member string) (value jsontext.Value, found, ok bool) {
	dec := walkToolJSON(blob)
	defer dec.done()
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil, false, false
	}
	for {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, false, false
		}
		if name.Kind() == '}' {
			if !wholeJSON(blob, dec.InputOffset()) {
				return nil, false, false
			}
			return value, found, true
		}
		if name.Kind() != '"' {
			return nil, false, false
		}
		// The name is read here, before the value beside it: the next decoder call voids this token.
		key := name.String()
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, false, false
		}
		if key != member {
			continue
		}
		if found {
			return nil, false, false // a repeated member: a walk cannot say which one wins
		}
		value, found = raw.Clone(), true
	}
}

// toolNameOf reads the tool a call blob names without decoding the blob. An edit_file call carries a
// file's new contents under "args", and decoding them to find out which tool ran was, after the
// compressor, the largest allocator on the message-window route. The walk stops at the member it wants
// and skips every other value as bytes.
//
// ok is false when the walk cannot settle the name, and both callers then leave the row as stored. That
// costs nothing: the walk declines on a blob that is not an object, has bytes after the object, repeats
// a member, or holds an escape it cannot read, and json.Unmarshal refuses each of those too. It answers
// for one case the decode rejected, a member whose value cannot be stored in a Go type (1e999), and the
// safe direction there is to still redact and still preview the row.
func toolNameOf(toolCalls string) (name string, ok bool) {
	name, found, ok := toolJSONStringMember(toolCalls, toolNameKey)
	return name, ok && found && name != ""
}

// toolJSONStringMember returns the text of a member that is a JSON string. The value is read as a token
// rather than as raw bytes, so the only work done on it is the unescaping jsontext performs anyway; it
// is read before the walk continues, because continuing is what voids a token.
//
// ok is false for a blob that is not a single well-formed object, and for a member that exists but is
// not a string; found tells the two apart.
func toolJSONStringMember(blob, member string) (text string, found, ok bool) {
	dec := walkToolJSON(blob)
	defer dec.done()
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return "", false, false
	}
	for {
		name, err := dec.ReadToken()
		if err != nil {
			return "", false, false
		}
		if name.Kind() == '}' {
			if !wholeJSON(blob, dec.InputOffset()) {
				return "", false, false
			}
			return text, found, true
		}
		if name.Kind() != '"' {
			return "", false, false
		}
		key := name.String() // before the next decoder call, which voids the token
		if key != member {
			if err := dec.SkipValue(); err != nil {
				return "", false, false
			}
			continue
		}
		if found {
			return "", false, false
		}
		value, err := dec.ReadToken()
		if err != nil || value.Kind() != '"' {
			return "", false, false // the member exists and is not a string
		}
		text, found = value.String(), true
	}
}

// toolJSONEdit names one member of a top-level object to rewrite. A member the blob does not carry is
// left out unless add is set: neither rewrite below adds a member the stored row did not have.
type toolJSONEdit struct {
	member string
	value  jsontext.Value
	add    bool
}

// rewriteToolJSON rebuilds a top-level JSON object with a few members replaced, copying every other
// member's bytes through unchanged.
//
// Decoding into a map and re-marshalling is not equivalent: encoding/json/v2 leaves map order to the
// map, and Go randomizes it, so one redacted write_file call answered the same unmoved thread with
// different bytes on every request and the ETag that should make a reopened task revalidate never
// matched (docs/api-contract.md → Response headers). Copying is also cheaper: no map, no boxed values,
// no second copy of a read_file result.
//
// Members keep the order the row stores, and added ones come last, so a row answers as one byte string
// however often it is read. ok is false for a blob that is not a single well-formed object or that
// repeats a member; such a row is left as stored.
func rewriteToolJSON(blob string, edits ...toolJSONEdit) (string, bool) {
	dec := walkToolJSON(blob)
	defer dec.done()
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return "", false
	}

	var (
		out     bytes.Buffer
		seen    = make(map[string]bool, len(edits)+4)
		applied = make(map[string]bool, len(edits))
		first   = true
	)
	out.WriteByte('{')
	member := func(name string, raw jsontext.Value) bool {
		if !first {
			out.WriteByte(',')
		}
		first = false
		encoded, err := json.Marshal(name)
		if err != nil {
			return false
		}
		out.Write(encoded)
		out.WriteByte(':')
		out.Write(raw)
		return true
	}

	for {
		name, err := dec.ReadToken()
		if err != nil {
			return "", false
		}
		if name.Kind() == '}' {
			if !wholeJSON(blob, dec.InputOffset()) {
				return "", false
			}
			break
		}
		if name.Kind() != '"' {
			return "", false
		}
		key := name.String() // before the next decoder call, which voids the token
		raw, err := dec.ReadValue()
		if err != nil {
			return "", false
		}
		if seen[key] {
			return "", false
		}
		seen[key] = true
		if edit, wanted := editFor(edits, key); wanted {
			applied[key] = true
			if !member(key, edit.value) {
				return "", false
			}
			continue
		}
		if !member(key, raw) {
			return "", false
		}
	}

	for _, edit := range edits {
		if !edit.add || applied[edit.member] || seen[edit.member] {
			continue
		}
		if !member(edit.member, edit.value) {
			return "", false
		}
	}

	out.WriteByte('}')
	return out.String(), true
}

// editFor finds the edit naming a member, if one does.
func editFor(edits []toolJSONEdit, member string) (toolJSONEdit, bool) {
	for _, edit := range edits {
		if edit.member == member {
			return edit, true
		}
	}
	return toolJSONEdit{}, false
}

// outputOverhead is the smallest tool-result blob that can carry an output member: {"output":""}.
const outputOverhead = len(`{"output":""}`)

// outputMayBeTruncated reports whether a tool-result blob can hold an output long enough for
// toolresult.Truncate to cut it, without decoding the blob — for a read_file result that is the whole
// file the row stored.
//
// It answers false only when certain. Truncate leaves an output of at most MaxPreviewLines lines and
// MaxPreviewBytes bytes alone, and both bounds follow from the blob's own bytes: the encoded output is
// never longer than the blob carrying it, and a line break inside a JSON string is written \n, so a blob
// with fewer than MaxPreviewLines-1 of those cannot hold MaxPreviewLines+1 lines. Other members and
// escaped backslashes only raise the count, which fails safe: the function says yes and Truncate
// declines.
func outputMayBeTruncated(blob string) bool {
	if len(blob) > outputOverhead+toolresult.MaxPreviewBytes {
		return true
	}
	return strings.Count(blob, `\n`) >= toolresult.MaxPreviewLines-1
}

// redactWriteFileContent removes the file body a write_file call carried and keeps everything else the
// row stored.
func redactWriteFileContent(toolCallsJSON string) string {
	// The name check is what stops a window of bash and edit_file calls from being decoded to discover
	// that none of them is a write_file. A blob the walk cannot settle is left as stored; see
	// toolNameOf().
	if name, known := toolNameOf(toolCallsJSON); !known || name != "write_file" {
		return toolCallsJSON
	}

	edits := []toolJSONEdit{{member: toolRawArgs, value: redactedValue}}
	if args, found, ok := toolJSONMember(toolCallsJSON, toolArgsKey); ok && found && args.Kind() == '{' {
		redacted, ok := rewriteToolJSON(string(args), toolJSONEdit{member: toolContent, value: redactedValue})
		if !ok {
			return toolCallsJSON
		}
		edits = append(edits, toolJSONEdit{member: toolArgsKey, value: jsontext.Value(redacted)})
	}

	redacted, ok := rewriteToolJSON(toolCallsJSON, edits...)
	if !ok {
		return toolCallsJSON
	}
	return redacted
}

// truncateToolResult replaces a bash or read_file result with the shared preview and reports whether
// it changed. The members beside "output" are copied as the row stores them.
func truncateToolResult(msg *types.TaskMessage) bool {
	name, known := toolNameOf(msg.ToolCalls)
	if !known || (name != "bash" && name != "read_file") {
		return false
	}
	if !outputMayBeTruncated(msg.ToolResult) {
		return false
	}
	output, found, ok := toolJSONStringMember(msg.ToolResult, toolOutputKey)
	if !ok || !found {
		return false
	}
	preview, originalLines, originalBytes, truncated := toolresult.Truncate(output)
	if !truncated {
		return false
	}
	previewJSON, err := json.Marshal(preview)
	if err != nil {
		return false
	}
	rewritten, ok := rewriteToolJSON(msg.ToolResult,
		toolJSONEdit{member: toolOutputKey, value: previewJSON},
		toolJSONEdit{member: "original_lines", value: jsontext.Value(strconv.AppendInt(nil, int64(originalLines), 10)), add: true},
		toolJSONEdit{member: "original_bytes", value: jsontext.Value(strconv.AppendInt(nil, int64(originalBytes), 10)), add: true},
	)
	if !ok {
		return false
	}
	msg.ToolResult = rewritten
	return true
}
