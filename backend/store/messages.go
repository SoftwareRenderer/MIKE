package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"mike/backend/types"
	"mike/pkg/logging"
)

// taskMessageCols is the column list every task_messages read uses, kept next to
// scanTaskMessage so a new column cannot be selected in one query and missed in another. The two
// whole-row INSERTs name the same list, so a column cannot reach the table on one path and be
// unreadable on the others.
const taskMessageCols = `id, task_id, thread_id, role, severity, content, reasoning_content, tool_calls, tool_result, attachments, model_name, provider_name, prompt_tokens, predicted_tokens, cache_tokens, prompt_ms, predicted_ms, duration, git_commit_hash, is_loop_hint, assistant_msg_id, kind, created_at`

// messageInsertPlaceholders is one `?` per column of taskMessageCols.
const messageInsertPlaceholders = `?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`

// messageTimeLayout is the storage form of a task message's created_at, and the reason chat reads back
// in the order it was written. SQL orders these rows and cuts them at a message by comparing that text,
// and time.RFC3339Nano trims the zeros off the end of the fraction: 'Z' (0x5A) sorts above every digit,
// so the earlier "…:05.3892121Z" sorts *after* the later "…:05.38921216Z". A fixed-width fraction makes
// the text order the time order — for text in one zone, which is why the instant is stored in UTC: an
// hour of wall-clock time repeats at a fall-back, and two offsets would order it backwards.
const messageTimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

// formatMessageTime renders a timestamp for task_messages.created_at.
func formatMessageTime(t time.Time) string { return t.UTC().Format(messageTimeLayout) }

// messageOrder lists messages oldest first. rowid breaks a tie inside one turn, where an assistant row
// and its tool_call rows share a created_at.
const messageOrder = "ORDER BY created_at ASC, rowid ASC"

// newestFirstOrder is the same walk backwards, which is how a window is cut: SQL drops the oldest rows
// at the LIMIT.
const newestFirstOrder = "ORDER BY created_at DESC, rowid DESC"

// scanTaskMessage scans one row of taskMessageCols into a TaskMessage.
func scanTaskMessage(s interface{ Scan(...any) error }) (types.TaskMessage, error) {
	var m types.TaskMessage
	var createdAt string
	var threadID, modelName, providerName, toolCalls, toolResult, reasoningContent, gitCommitHash, attachments, severity, assistantMsgID, kind sql.NullString
	if err := s.Scan(&m.ID, &m.TaskID, &threadID, &m.Role, &severity, &m.Content, &reasoningContent, &toolCalls, &toolResult, &attachments, &modelName, &providerName, &m.PromptTokens, &m.PredictedTokens, &m.CacheTokens, &m.PromptMs, &m.PredictedMs, &m.Duration, &gitCommitHash, &m.IsLoopHint, &assistantMsgID, &kind, &createdAt); err != nil {
		return m, err
	}
	m.ThreadID = optStr(threadID)
	m.Severity = optStr(severity)
	m.ReasoningContent = optStr(reasoningContent)
	m.ModelName = optStr(modelName)
	m.ProviderName = optStr(providerName)
	m.ToolCalls = optStr(toolCalls)
	m.ToolResult = optStr(toolResult)
	m.GitCommitHash = optStr(gitCommitHash)
	m.Attachments = optStr(attachments)
	m.AssistantMsgID = optStr(assistantMsgID)
	m.Kind = optStr(kind)
	m.CreatedAt = scanTime(createdAt)
	return m, nil
}

// CreateTaskMessage inserts a task chat message and accumulates token stats. The message row is the
// statement that must land, so it is not one tx with the counters: a counter that misses leaves the
// project's rollup short by one turn's tokens, and the turn itself is not owed back over it.
func (s *Store) CreateTaskMessage(m *types.TaskMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO task_messages (`+taskMessageCols+`) VALUES (`+messageInsertPlaceholders+`)`,
		m.ID, m.TaskID, ptrStr(m.ThreadID), m.Role, ptrStr(m.Severity), m.Content, m.ReasoningContent, m.ToolCalls, m.ToolResult, ptrStr(m.Attachments), m.ModelName, m.ProviderName, m.PromptTokens, m.PredictedTokens, m.CacheTokens, m.PromptMs, m.PredictedMs, m.Duration, ptrStr(m.GitCommitHash), B2I(m.IsLoopHint), ptrStr(m.AssistantMsgID), ptrStr(m.Kind), formatMessageTime(m.CreatedAt),
	)
	if err != nil {
		return err
	}
	if m.Role == "assistant" || m.Role == "title" {
		_, _ = s.db.Exec(`
			INSERT INTO project_token_stats (project_id, model_name, provider_name, prompt_tokens, cache_tokens, predicted_tokens, prompt_ms, predicted_ms)
			SELECT t.project_id, ?, ?, ?, ?, ?, ?, ?
			FROM tasks t WHERE t.id = ?
			ON CONFLICT(project_id, model_name, provider_name)
			DO UPDATE SET
				prompt_tokens = project_token_stats.prompt_tokens + excluded.prompt_tokens,
				cache_tokens = project_token_stats.cache_tokens + excluded.cache_tokens,
				predicted_tokens = project_token_stats.predicted_tokens + excluded.predicted_tokens,
				prompt_ms = project_token_stats.prompt_ms + excluded.prompt_ms,
				predicted_ms = project_token_stats.predicted_ms + excluded.predicted_ms
		`, m.ModelName, m.ProviderName, m.PromptTokens, m.CacheTokens, m.PredictedTokens, m.PromptMs, m.PredictedMs, m.TaskID)
		// The insert is idempotent per task.
		_, _ = s.db.Exec(`
			INSERT INTO project_token_tasks (project_id, model_name, provider_name, task_id)
			SELECT t.project_id, ?, ?, ?
			FROM tasks t WHERE t.id = ?
			ON CONFLICT(project_id, model_name, provider_name, task_id) DO NOTHING
		`, m.ModelName, m.ProviderName, m.TaskID, m.TaskID)
	}
	return nil
}

// Named so a plan test reads the SQL text these paths run.
const (
	taskThreadMessagesSQL = `SELECT ` + taskMessageCols + ` FROM task_messages WHERE task_id = ? AND thread_id = ? ` + messageOrder
	threadMessagesSQL     = `SELECT ` + taskMessageCols + ` FROM task_messages WHERE thread_id = ? ` + messageOrder
	taskMessagesAllSQL    = `SELECT ` + taskMessageCols + ` FROM task_messages WHERE task_id = ? ` + messageOrder
)

// GetTaskMessages retrieves all messages for a task, optionally filtered by thread.
func (s *Store) GetTaskMessages(taskID, threadID string) ([]types.TaskMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var rows *sql.Rows
	var err error
	if threadID != "" {
		// A thread belongs to exactly one task, so thread_id alone identifies its messages. A filled
		// taskID keeps both filters for callers that expect them.
		if taskID != "" {
			rows, err = s.db.Query(taskThreadMessagesSQL, taskID, threadID)
		} else {
			rows, err = s.db.Query(threadMessagesSQL, threadID)
		}
	} else {
		// The task-only read also answers the legacy rows that carry no thread_id.
		rows, err = s.db.Query(taskMessagesAllSQL, taskID)
	}
	if err != nil {
		return nil, err
	}
	return scanRows(rows, func(r *sql.Rows) (types.TaskMessage, error) {
		return scanTaskMessage(r)
	})
}

// newestSummarizationSQL names the summarization row in effect for a thread: the newest one, which
// is where extractPrevSummary and buildLLMContext cut a conversation. Starting later than it loses
// the summary the system prompt carries.
const newestSummarizationSQL = `SELECT id, created_at, rowid FROM task_messages WHERE thread_id = ? AND role = 'summarization' ` + newestFirstOrder + ` LIMIT 1`

// newestSummarization is that row's position in the conversation order, or nil when no thread is
// named or it holds no summary.
func (s *Store) newestSummarization(threadID string) (*messageKey, error) {
	if threadID == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var k messageKey
	err := s.db.QueryRow(newestSummarizationSQL, threadID).Scan(&k.id, &k.at, &k.rowid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read summarization row of thread %s: %w", threadID, err)
	}
	return &k, nil
}

// conversationRowsSQL opens a conversation read over the whole column list.
const conversationRowsSQL = `SELECT ` + taskMessageCols + ` FROM task_messages WHERE `

// GetTaskMessagesFromSummary reads a thread from its newest summarization row onward, or the whole
// thread when it has none: everything older was folded into that row. A caller that counts rows
// rather than sending them wants GetTaskMessages.
func (s *Store) GetTaskMessagesFromSummary(taskID, threadID string) ([]types.TaskMessage, error) {
	floor, err := s.newestSummarization(threadID)
	if err != nil {
		// The window is an optimisation over the whole-thread read, so a failed lookup answers
		// with that read rather than with an empty conversation.
		logging.For(logging.Store).Warnf("summarization row of thread %s unreadable, reading the whole thread: %v", threadID, err)
		return s.GetTaskMessages(taskID, threadID)
	}
	if floor == nil {
		return s.GetTaskMessages(taskID, threadID)
	}

	where, args := conversationWhere(taskID, threadID, nil, floor)
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(conversationRowsSQL+where+` `+messageOrder, args...)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, func(r *sql.Rows) (types.TaskMessage, error) {
		return scanTaskMessage(r)
	})
}

// CountTaskMessages counts a task's conversation rows. A write no durability seam sees — a fork copying a
// thread's rows — moves this count and no revision.
func (s *Store) CountTaskMessages(taskID string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM task_messages WHERE task_id = ?`, taskID).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// GetTaskMessageByID retrieves a single message by its ID.
func (s *Store) GetTaskMessageByID(messageID string) (*types.TaskMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row := s.db.QueryRow(`SELECT `+taskMessageCols+` FROM task_messages WHERE id = ?`, messageID)
	m, err := scanTaskMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMessageNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// DeleteTaskMessageByID deletes a single message by its ID.
func (s *Store) DeleteTaskMessageByID(messageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM task_messages WHERE id = ?`, messageID)
	return err
}

// DeleteTaskMessagesAfter deletes the message with the given ID and all messages after it, optionally
// scoped to a thread, and reports the ids of the deleted rows that held a worktree checkpoint.
//
// The ids come from the delete's own predicate. Which rows go is a created_at/role rule that spares
// summarization rows and breaks ties by rowid, so a caller that re-derived the set could release a
// snapshot a surviving row still names — one git is then free to prune.
func (s *Store) DeleteTaskMessagesAfter(taskID, messageID, threadID string) ([]string, error) {
	return txValue(s, func(tx *sql.Tx) ([]string, error) {
		return s.deleteTaskMessagesAfterLocked(tx, taskID, messageID, threadID)
	})
}

// deleteTaskMessagesAfterLocked reads the checkpointed ids and deletes the rows against one handle, so the
// set the caller is told to release is the set the delete removed: read on one statement and delete on the
// next, with a failure between them, the caller would be handed ids for rows that are still there (or left
// holding ids for rows that are not), and the snapshot a surviving row names is a snapshot git can prune.
func (s *Store) deleteTaskMessagesAfterLocked(db execer, taskID, messageID, threadID string) ([]string, error) {
	var createdAt string
	if err := db.QueryRow(`SELECT created_at FROM task_messages WHERE id = ?`, messageID).Scan(&createdAt); err != nil {
		return nil, err
	}
	// The message itself plus everything after it in the thread. Matching the ID explicitly covers
	// timestamps shared inside one turn.
	where := `task_id = ? AND (id = ? OR (created_at >= ? AND role != 'summarization'))`
	args := []any{taskID, messageID, createdAt}
	if threadID != "" {
		where = `task_id = ? AND thread_id = ? AND (id = ? OR (created_at >= ? AND role != 'summarization'))`
		args = []any{taskID, threadID, messageID, createdAt}
	}
	rows, err := db.Query(`SELECT id, git_commit_hash FROM task_messages WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	// Collected and closed before the DELETE: the pool is one connection, and the
	// checkpointed ids must all be known before any row that names them is gone.
	checkpointedRows, err := scanRows(rows, func(r *sql.Rows) (checkpointRef, error) {
		var ref checkpointRef
		err := r.Scan(&ref.id, &ref.hash)
		return ref, err
	})
	if err != nil {
		return nil, err
	}
	var checkpointed []string
	for _, ref := range checkpointedRows {
		if ref.hash.String != "" {
			checkpointed = append(checkpointed, ref.id.String)
		}
	}

	if _, err := db.Exec(`DELETE FROM task_messages WHERE `+where, args...); err != nil {
		return nil, err
	}
	return checkpointed, nil
}

// checkpointRef is one row's id plus the snapshot its git_commit_hash names.
type checkpointRef struct {
	id, hash sql.NullString
}

// EditTaskMessage writes the columns an edit of a message changes: its prose and its pictures. A nil pointer
// leaves its column alone. An emptied tray is stored as no tray, the value a message without pictures already
// holds.
func (s *Store) EditTaskMessage(messageID string, content, attachments *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sets []string
	args := make([]any, 0, 3)
	if content != nil {
		sets = append(sets, "content = ?")
		args = append(args, *content)
	}
	if attachments != nil {
		sets = append(sets, "attachments = ?")
		args = append(args, ptrStr(*attachments))
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, messageID)
	_, err := s.db.Exec(`UPDATE task_messages SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	return err
}

// GetLastUserMessageInThread returns the ID of the last user message in a thread.
func (s *Store) GetLastUserMessageInThread(threadID string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var id string
	err := s.db.QueryRow(`
		SELECT id FROM task_messages
		WHERE thread_id = ? AND role = 'user'
		ORDER BY created_at DESC, rowid DESC
		LIMIT 1
	`, threadID).Scan(&id)
	return id, err
}

// LastSummarizationMessageID returns the id of the newest summarization row of a thread, or "" when the
// thread has none.
func (s *Store) LastSummarizationMessageID(threadID string) (string, error) {
	k, err := s.newestSummarization(threadID)
	if k == nil {
		return "", err
	}
	return k.id, nil
}

// lastMessageInThreadSQL is the newest row of a thread.
const lastMessageInThreadSQL = `SELECT ` + taskMessageCols + ` FROM task_messages WHERE thread_id = ? ` + newestFirstOrder + ` LIMIT 1`

// GetLastMessageInThread returns the newest row of a thread, or nil when it has none.
// It ignores role, so callers can ask "has anything happened since this message?". rowid
// breaks ties inside one turn, where an assistant row and its tool_call rows share a
// created_at.
func (s *Store) GetLastMessageInThread(threadID string) (*types.TaskMessage, error) {
	if threadID == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, err := scanTaskMessage(s.db.QueryRow(lastMessageInThreadSQL, threadID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &m, nil
}

// GetMessageCreatedAt returns the created_at time of a message by ID.
func (s *Store) GetMessageCreatedAt(messageID string) (*time.Time, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var createdAt string
	err := s.db.QueryRow(`SELECT created_at FROM task_messages WHERE id = ?`, messageID).Scan(&createdAt)
	if err != nil {
		return nil, err
	}
	t, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		t, err = time.Parse(time.RFC3339, createdAt)
		if err != nil {
			return nil, err
		}
	}
	return &t, nil
}

// UpdateTaskMessageCommitHash updates the git_commit_hash of a message.
func (s *Store) UpdateTaskMessageCommitHash(messageID, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE task_messages SET git_commit_hash = ? WHERE id = ?`, hash, messageID)
	return err
}

// UpdateTaskMessageToolResult updates the tool_result of a tool_call message.
func (s *Store) UpdateTaskMessageToolResult(messageID, toolResult string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE task_messages SET tool_result = ? WHERE id = ?`, toolResult, messageID)
	return err
}

// GetLastCommitHashBeforeMessage walks backward from the given message to the last message
// (in any role) with a non-empty git_commit_hash. The answer is the empty string when none is
// found.
func (s *Store) GetLastCommitHashBeforeMessage(messageID, threadID string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var cutoffTime string
	err := s.db.QueryRow(`SELECT created_at FROM task_messages WHERE id = ?`, messageID).Scan(&cutoffTime)
	if err != nil {
		return "", err
	}
	var hash string
	query := `SELECT git_commit_hash FROM task_messages WHERE task_id = (SELECT task_id FROM task_messages WHERE id = ?) AND thread_id = ? AND created_at < ? AND git_commit_hash IS NOT NULL AND git_commit_hash != '' ORDER BY created_at DESC LIMIT 1`
	err = s.db.QueryRow(query, messageID, threadID, cutoffTime).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hash, err
}

// FixPostSummaryTimestamps moves messages created between anchorTime and summaryTime to
// sort after the summary: they were sent during the summarization window, so their
// created_at predates the summary but they belong after it.
func (s *Store) FixPostSummaryTimestamps(taskID, threadID string, anchorTime, summaryTime time.Time) error {
	newTime := summaryTime.Add(time.Millisecond)
	_, err := s.db.Exec(
		`UPDATE task_messages SET created_at = ? WHERE task_id = ? AND thread_id = ? AND created_at > ? AND created_at < ?`,
		formatMessageTime(newTime), taskID, threadID,
		formatMessageTime(anchorTime), formatMessageTime(summaryTime),
	)
	if err != nil {
		return fmt.Errorf("fix post-summary timestamps: %w", err)
	}
	return nil
}
