package server

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"mike/backend/errs"
	"mike/backend/httputil"
	"mike/backend/store"
	"mike/pkg/logging"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"mike/backend/toolresult"
	"mike/backend/types"
)

// messageInTask returns the row when the message belongs to the task the path names. ok is false after
// a response was written.
func (s *Server) messageInTask(w http.ResponseWriter, projectID, taskID, messageID string) (*types.TaskMessage, bool) {
	if _, ok := s.taskInPath(w, projectID, taskID); !ok {
		return nil, false
	}
	msg, err := s.store.GetTaskMessageByID(messageID)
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

// truncateMessagesFrom deletes a message and every message after it in its thread, releasing the
// snapshots they pinned, cleaning up orphan forks and clearing the replay buffer. No caller may state a
// subset of those steps.
//
// regenerate says the thread is about to be answered again, so the executor re-syncs and fork cleanup is
// skipped.
func (s *Server) truncateMessagesFrom(ctx context.Context, projectID, taskID string, msg *types.TaskMessage, regenerate bool) error {
	// Deleting the conversation rewinds the files, which is the same rewrite a thread switch performs, so this
	// holds the worktree lock for all of it. The diff broadcast at the end goes out under the same lock.
	unlockWorktree, ok := s.lockWorktreeWatched(ctx, projectID, taskID)
	if !ok {
		return ctx.Err()
	}
	defer unlockWorktree()

	// Read before anything goes: the fork cleanup and every broadcast below speak for this row, so a read
	// that fails must fail the request while the rows it can no longer account for are still there.
	task, err := s.store.GetTask(projectID, taskID)
	if err != nil {
		return err
	}
	msgCreatedAt, err := s.store.GetMessageCreatedAt(msg.ID)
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
	if !regenerate && s.executor != nil && task.ExecutionState == types.ExecStateRunning {
		s.executor.NotifyContextChanged(taskID)
	}
	s.appStreamMgr.ClearTaskBuffer(projectID, taskID)
	// Removing rows moved the conversation too.
	s.appStreamMgr.DurableThrough(projectID, taskID)
	if !regenerate && msg.Role != "summarization" {
		if err := s.cleanupDeletedMessageForks(task, msg.ThreadID, msg.ID, msgCreatedAt, msg.Role); err != nil {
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
	msg, err := s.store.GetTaskMessageByID(messageID)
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
	return s.truncateMessagesFrom(ctx, projectID, taskID, msg, false)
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
				task, _ := s.store.GetTask(projectID, taskID)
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
		if err := s.truncateMessagesFrom(r.Context(), projectID, taskID, msg, req.Regenerate); err != nil {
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
			task, _ := s.store.GetTask(projectID, taskID)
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
	task, taskErr := s.store.GetTask(projectID, taskID)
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
		head, err := s.store.GetTaskMessageHeadPage(taskID, threadID, limit)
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
		page, err := s.store.GetTaskMessagePage(taskID, threadID, limit, q.Get("before"), floor)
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
	page, err := s.store.GetUserTurnPage(taskID, task.CurrentThreadID, limit, r.URL.Query().Get("before"))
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
		checkpointThreads, _ := s.store.GetThreadsByCheckpointMessageID(messageID)
		if len(checkpointThreads) == 0 {
			if msgTime, err := s.store.GetMessageCreatedAt(messageID); err == nil && msgTime != nil {
				checkpointThreads, _ = s.store.GetThreadsByCheckpointMessageTime(msgTime.Format(time.RFC3339))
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
			task, taskErr := s.store.GetTask(projectID, taskID)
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
	task, _ := s.store.GetTask(projectID, taskID)
	if task != nil && task.ExecutionState == types.ExecStateRunning {
		s.executor.NotifyContextChanged(taskID)
	}
}

// cleanupDeletedMessageForks removes the fork threads whose checkpoint row was deleted, and moves the task
// onto a surviving thread when the deleted one was its active one. A summarization row owns no files, so
// its deletion resets no worktree.
//
// Two errors come back from here, both named by `errs.Operation`: no task row to speak for, and the switch
// onto a surviving thread refused. The deleted rows carried the task's active flag, so a task left naming a
// deleted thread has no active thread at all, and nothing after the switch may speak for it.
func (s *Server) cleanupDeletedMessageForks(task *types.Task, threadID, messageID string, msgCreatedAt *time.Time, msgRole string) error {
	if task == nil {
		return errs.Operation("clean up deleted forks", store.ErrTaskNotFound)
	}
	projectID, taskID := task.ProjectID, task.ID
	// A fork's copied messages carry new ids but keep the checkpoint row's timestamp, so a miss by id is
	// asked again by created_at.
	checkpointThreads, _ := s.store.GetThreadsByCheckpointMessageID(messageID)
	if len(checkpointThreads) == 0 && msgCreatedAt != nil {
		checkpointThreads, _ = s.store.GetThreadsByCheckpointMessageTime(msgCreatedAt.Format(time.RFC3339))
	}
	if len(checkpointThreads) == 0 {
		// No fork thread was affected; the file state still follows the remaining conversation.
		if msgRole != "summarization" {
			s.resetWorktreeToCommit(taskID, s.resolveRollbackCommit(task, threadID))
		}
		s.broadcastTaskDiff(taskID)
		return nil
	}

	activeWasDeleted := false
	// Collect branches to delete before removing threads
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
		// The deleted rows held the task's active flag, so the task moves onto a thread that survived the
		// delete: its nearest ancestor still standing, else the root thread. A deleted ancestor took its own
		// parent with it, so a chain broken below the root has nothing left to walk.
		allThreads, _ := s.store.GetThreadsByTask(taskID)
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
			// Check out the new active thread's branch before the orphaned ones go (git will not delete a
			// checked-out branch), and record where the worktree ended up.
			branch := s.checkoutThreadBranch(projectID, taskID, task, &target)
			if err := s.store.SwitchActiveThread(task, target.ID); err != nil {
				return errs.Operation("switch active thread", err)
			}
			if branch != "" && task.Branch != branch {
				task.Branch = branch
				if err := s.store.SetTaskBranch(taskID, projectID, branch); err != nil {
					// The worktree is on the branch and only the row says otherwise, which
					// recoverMissingBranch() repairs.
					logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("thread=%s could not record its branch %s: %v", target.ID, branch, err)
				}
			}
		}
	}
	for _, branch := range branchesToDelete {
		s.deleteThreadBranch(taskID, branch)
	}
	// File state follows the active thread's conversation.
	if msgRole != "summarization" {
		lastCommit := s.resolveRollbackCommit(task, task.CurrentThreadID)
		s.resetWorktreeToCommit(taskID, lastCommit)
	}
	s.broadcastTaskDiff(taskID)
	// The board's copy needs the new currentThreadID before the diff loads.
	s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeThreadSwitch, Data: map[string]string{"thread_id": task.CurrentThreadID, "task_id": taskID}})
	return nil
}

// resolveRollbackCommit picks the commit a worktree resets to after a delete: the thread's last commit,
// else the thread's checkpoint, else the task's base commit.
func (s *Server) resolveRollbackCommit(task *types.Task, threadID string) string {
	if c := s.getLastCommitHashInThread(threadID); c != "" {
		return c
	}
	if th, err := s.store.GetThread(threadID); err == nil && th != nil && th.CheckpointCommitHash != "" {
		return th.CheckpointCommitHash
	}
	if task.BaseCommit != "" {
		return task.BaseCommit
	}
	return ""
}

// redactWriteFileContent redacts the content field from write_file tool calls.
func redactWriteFileContent(toolCallsJSON string) string {
	var tc map[string]any
	if err := json.Unmarshal([]byte(toolCallsJSON), &tc); err != nil {
		return toolCallsJSON
	}
	if tc["tool_name"] != "write_file" {
		return toolCallsJSON
	}
	if args, ok := tc["args"].(map[string]any); ok {
		if _, hasContent := args["content"]; hasContent {
			args["content"] = "[REDACTED]"
		}
	}
	if _, hasRawArgs := tc["raw_args"]; hasRawArgs {
		tc["raw_args"] = "[REDACTED]"
	}
	redacted, err := json.Marshal(tc)
	if err != nil {
		return toolCallsJSON
	}
	return string(redacted)
}

// truncateToolResult replaces a bash or read_file result with the shared preview, and reports whether it
// changed.
func truncateToolResult(msg *types.TaskMessage) bool {
	var tc map[string]any
	if err := json.Unmarshal([]byte(msg.ToolCalls), &tc); err != nil {
		return false
	}
	toolName := tc["tool_name"].(string)
	if toolName != "bash" && toolName != "read_file" {
		return false
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(msg.ToolResult), &result); err != nil {
		return false
	}
	output, ok := result["output"].(string)
	if !ok {
		return false
	}
	preview, originalLines, originalBytes, truncated := toolresult.Truncate(output)
	if !truncated {
		return false
	}
	result["output"] = preview
	result["original_lines"] = originalLines
	result["original_bytes"] = originalBytes
	data, err := json.Marshal(result)
	if err != nil {
		return false
	}
	msg.ToolResult = string(data)
	return true
}
