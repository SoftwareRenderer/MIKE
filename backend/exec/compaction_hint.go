package exec

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/logging"
)

const (
	compactionHintKind       = "compaction_hint"
	compactionHintCycleLimit = 2
)

// compactionNotesPath is the scratch file the agent is asked to use before a compaction.
func compactionNotesPath(taskID string) string {
	return fmt.Sprintf("/tmp/notes_%s.md", taskID)
}

// compactionHintText is persisted as a user row so a restarted run reads the same instruction.
func compactionHintText(taskID string) string {
	return fmt.Sprintf("Context compaction will interrupt this conversation on the next turn. Before then, write relevant facts you need to continue in %s using your file tools. Ensure the content is up to date; trim facts that don't support upcoming work. If there are no notes to write, continue normally.", compactionNotesPath(taskID))
}

// compactionHintStatus reports whether the notes phase is complete and the hint remains active.
func compactionHintStatus(messages []types.ChatMessage, taskID string) (answered, found bool) {
	_, answered, found = activeCompactionHint(messages, taskID)
	return answered, found
}

// activeCompactionHint returns the current hint's position as well as its state. Keeping the position
// lets cancellation remove that hint without deleting older hints from earlier compactions.
func activeCompactionHint(messages []types.ChatMessage, taskID string) (index int, answered, found bool) {
	hint := compactionHintText(taskID)
	index = -1
	candidate := false
	cycles := 0
	for i, message := range messages {
		switch message.Role {
		case "summarization":
			candidate = false
			index = -1
			answered = false
			found = false
			cycles = 0
		case "user":
			if message.Content == hint {
				candidate = true
				index = i
				answered = false
				found = true
				cycles = 0
			} else if candidate {
				candidate = false
				index = -1
				answered = false
				found = false
				cycles = 0
			}
		case "assistant":
			if !candidate {
				continue
			}
			cycles++
			if cycles >= compactionHintCycleLimit || (cycles == 1 && compactionHintWriteSucceeded(messages, i, taskID)) {
				answered = true
			}
		}
	}
	return index, answered, found && candidate
}

// compactionHintWriteSucceeded reports a successful notes-file write in the first response.
func compactionHintWriteSucceeded(messages []types.ChatMessage, assistant int, taskID string) bool {
	notesPath := compactionNotesPath(taskID)
	for _, call := range messages[assistant].ToolCalls {
		if call.Function.Name != types.ToolWriteFile && call.Function.Name != types.ToolEditFile {
			continue
		}
		if extractPathFromArgs(call.Function.Arguments) != notesPath {
			continue
		}
		for i := assistant + 1; i < len(messages) && messages[i].Role == "tool"; i++ {
			result := messages[i]
			if result.ToolCallID == call.ID && result.ToolResultSuccess != nil && *result.ToolResultSuccess {
				return true
			}
		}
	}
	return false
}

// realUserTurnPending reports whether the conversation's newest message is a person's unanswered
// input. The hint must not be inserted ahead of that turn merely because the request is over budget.
func realUserTurnPending(messages []types.ChatMessage, taskID string) bool {
	if len(messages) == 0 {
		return false
	}
	last := messages[len(messages)-1]
	return last.Role == "user" && last.Content != compactionHintText(taskID)
}

// activeCompactionHintRow is the persisted-row counterpart of activeCompactionHint. Kind identifies
// rows written by this feature; the content fallback also recognizes a row from an interrupted write.
func activeCompactionHintRow(rows []types.TaskMessage, taskID string) *types.TaskMessage {
	hint := compactionHintText(taskID)
	var active *types.TaskMessage
	candidate := false
	for i := range rows {
		row := &rows[i]
		switch row.Role {
		case "summarization":
			candidate = false
			active = nil
		case "user":
			if row.Content == hint && (row.Kind == "" || row.Kind == compactionHintKind) {
				candidate = true
				active = row
			} else if candidate {
				candidate = false
				active = nil
			}
		}
	}
	if !candidate {
		return nil
	}
	return active
}

// startIdleCompaction persists the hint and starts the notes phase. The request remains associated
// with the run until compaction answers it.
func (s *summarizeOrchestrator) startIdleCompaction(projectID string, task *types.Task, parent context.Context) error {
	reqCtx, reqCancel := s.newRequestContext(parent)
	req := &summarizeRequest{ctx: reqCtx, resultCh: make(chan error, 1), cancel: reqCancel}

	taskMsgs, err := s.store.TaskMessages(task.ID, task.CurrentThreadID)
	if err != nil {
		reqCancel()
		return err
	}
	project, _ := s.store.Project(projectID)
	worktreePath, _ := s.worktreeMgr.WorktreePath(task.ID)
	messages := buildMessagesFromDB(task, taskMsgs, worktreePath, promptScopeOf(project))
	setup := &taskExecSetup{task: task, projectID: projectID}
	lc := &loopContext{messages: messages}
	if !s.queueCompactionHint(setup, lc, req) {
		reqCancel()
		return fmt.Errorf("store compaction hint")
	}

	s.dbSummarizeCancel.mu.Lock()
	s.dbSummarizeCancel.tasks[task.ID] = reqCancel
	s.dbSummarizeCancel.mu.Unlock()
	s.putManualRequest(task.ID, req)

	go func() {
		defer reqCancel()
		defer func() {
			s.dbSummarizeCancel.mu.Lock()
			delete(s.dbSummarizeCancel.tasks, task.ID)
			s.dbSummarizeCancel.mu.Unlock()
			s.manualRequests.mu.Lock()
			if s.manualRequests.tasks[task.ID] == req {
				delete(s.manualRequests.tasks, task.ID)
			}
			s.manualRequests.mu.Unlock()
		}()

		s.lazyStart(projectID, task.ID, "", "", "", "", false)
		// A running executor consumes the request if another start won the race.
		if s.pendingManualRequest(task.ID) == req {
			if state := s.runningState(task.ID); state != nil {
				s.manualRequests.mu.Lock()
				if s.manualRequests.tasks[task.ID] == req {
					delete(s.manualRequests.tasks, task.ID)
				}
				s.manualRequests.mu.Unlock()
				select {
				case state.summarizeCh <- req:
				default:
					reqCancel()
					req.resultCh <- context.Canceled
				}
			}
		}

		select {
		case err := <-req.resultCh:
			if err != nil {
				logging.For(logging.Summarize).With(logging.TaskID, task.ID).Warnf("manual compaction failed: %v", err)
			}
		case <-reqCtx.Done():
			logging.For(logging.Summarize).With(logging.TaskID, task.ID).Warnf("manual compaction ended: %v", reqCtx.Err())
			s.retireCompactionHint(&taskExecSetup{task: task, projectID: projectID}, &loopContext{})
		}

		if fresh, err := s.store.TaskByID(task.ID); err == nil && fresh != nil {
			publishStoredSummarizing(s.store, s.appStreamMgr, projectID, fresh)
		}
		s.resumeBlockedMessage(projectID, task.ID)
	}()
	return nil
}

// dbSummaryInFlight reports whether a DB-started request is inside its provider summary call.
// Hint turns are outside this window so a real message can supersede them.
func (s *summarizeOrchestrator) dbSummaryInFlight(taskID string) bool {
	s.dbSummarizeCancel.mu.Lock()
	_, dbRequest := s.dbSummarizeCancel.tasks[taskID]
	s.dbSummarizeCancel.mu.Unlock()
	if !dbRequest {
		return false
	}
	s.dbSummaryActive.mu.Lock()
	defer s.dbSummaryActive.mu.Unlock()
	_, active := s.dbSummaryActive.tasks[taskID]
	return active
}

func (s *summarizeOrchestrator) resumeBlockedMessage(projectID, taskID string) {
	s.blockedMessages.mu.Lock()
	_, blocked := s.blockedMessages.tasks[taskID]
	delete(s.blockedMessages.tasks, taskID)
	s.blockedMessages.mu.Unlock()
	if !blocked {
		return
	}
	if state := s.runningState(taskID); state != nil {
		// The row already holds the person's message. An empty trigger rebuilds from that row and
		// resumes the existing idle executor instead of starting a second one.
		select {
		case state.userMsgChan <- stream.UserMessage{}:
		default:
			logging.For(logging.Summarize).With(logging.TaskID, taskID).Warnf("blocked message channel is full")
		}
		return
	}
	if !s.lazyStart(projectID, taskID, "", "", "", "", false) {
		s.resumeBlockedMessage(projectID, taskID)
	}
}

// retireCompactionHint removes a hint whose request was cancelled, so a restart cannot revive it as
// an automatic compaction.
func (s *summarizeOrchestrator) retireCompactionHint(setup *taskExecSetup, lc *loopContext) {
	if index, _, found := activeCompactionHint(lc.messages, setup.task.ID); found {
		lc.messages = append(lc.messages[:index], lc.messages[index+1:]...)
	}
	rows, err := s.store.TaskMessages(setup.task.ID, setup.task.CurrentThreadID)
	if err != nil {
		return
	}
	if row := activeCompactionHintRow(rows, setup.task.ID); row != nil {
		if err := s.store.DeleteTaskMessageByID(row.ID); err != nil {
			logging.For(logging.Summarize).With(logging.TaskID, setup.task.ID).Warnf("compaction hint not removed: %v", err)
		}
	}
	lc.compactionHintFailedLen = 0
}

func (s *summarizeOrchestrator) putManualRequest(taskID string, req *summarizeRequest) {
	s.manualRequests.mu.Lock()
	s.manualRequests.tasks[taskID] = req
	s.manualRequests.mu.Unlock()
}

func (s *summarizeOrchestrator) takeManualRequest(taskID string) *summarizeRequest {
	s.manualRequests.mu.Lock()
	defer s.manualRequests.mu.Unlock()
	req := s.manualRequests.tasks[taskID]
	delete(s.manualRequests.tasks, taskID)
	return req
}

func (s *summarizeOrchestrator) pendingManualRequest(taskID string) *summarizeRequest {
	s.manualRequests.mu.Lock()
	defer s.manualRequests.mu.Unlock()
	return s.manualRequests.tasks[taskID]
}

// The request is retained on the live context until compaction answers it.
func (s *summarizeOrchestrator) queueCompactionHint(setup *taskExecSetup, lc *loopContext, req *summarizeRequest) bool {
	if _, found := compactionHintStatus(lc.messages, setup.task.ID); found {
		if req != nil {
			lc.manualCompaction = req
		}
		return true
	}

	hint := compactionHintText(setup.task.ID)
	row := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
	if err := s.store.CreateTaskMessage(&types.TaskMessage{
		ID:        row.id,
		TaskID:    setup.task.ID,
		ThreadID:  setup.task.CurrentThreadID,
		Role:      "user",
		Content:   hint,
		Kind:      compactionHintKind,
		CreatedAt: row.at,
	}); err != nil {
		logging.For(logging.Summarize).With(logging.TaskID, setup.task.ID).Warnf("compaction hint not stored: %v", err)
		if req != nil && req.resultCh != nil {
			req.resultCh <- err
		}
		return false
	}

	lc.messages = append(lc.messages, types.ChatMessage{Role: "user", Content: hint})
	if req != nil {
		lc.manualCompaction = req
	}
	lc.compactionHintFailedLen = 0
	s.appStreamMgr.DurableThrough(setup.projectID, setup.task.ID)
	data := map[string]any{
		"id":         row.id,
		"role":       "user",
		"content":    hint,
		"kind":       compactionHintKind,
		"created_at": frameInstant(row.at),
	}
	if setup.task.CurrentThreadID != "" {
		data["thread_id"] = setup.task.CurrentThreadID
	}
	s.appStreamMgr.SendTaskEvent(setup.projectID, setup.task.ID, types.StreamEvent{Type: types.WSTypeHint, Data: data})
	return true
}
