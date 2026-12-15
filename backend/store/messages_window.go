package store

import (
	"database/sql"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"

	"mike/backend/types"
)

// A window counts answers, not rows: an assistant row and the tool_call rows under it are one answer.
// MessageRowCeiling bounds one response when the newest answers are long.
const (
	MessageWindowDefault = 5
	MessageWindowMax     = 25
	MessageRowCeiling    = 500
)

// A turn read answers where the prompts are, which is how far back the chat's sticky header can name a
// step up. TurnLabelChars bounds the quoted line: a prompt that is a pasted file must not ride the
// response just to name itself.
const (
	TurnWindowDefault = 10
	TurnWindowMax     = 50
	TurnLabelChars    = 200
)

// MessageHead is the conversation's opening page: its oldest rows, oldest first. It carries no cursor and no
// "more" flag because it is not a step of a walk — those two answer what lies below a page, and a head page
// has nothing below it.
type MessageHead struct {
	Messages []types.TaskMessage
}

// MessagePage is one window of a conversation: its newest rows, oldest first.
type MessagePage struct {
	Messages []types.TaskMessage
	// Before is the cursor for the next-older window, empty when this window reaches the first row.
	Before  string
	HasMore bool
}

// UserTurn is one prompt's position in the conversation and the line that names it. A loop hint is a
// user-role row the transcript draws among the prompts, so it is a turn here too.
type UserTurn struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
	// Text is the head of the prompt, bounded by TurnLabelChars — enough to name the turn, and a client
	// shows its first line.
	Text string `json:"text"`
	// Cursor is this prompt's own position, in the encoding the message window's `from` takes.
	Cursor string `json:"cursor"`
}

// UserTurnPage is the newest few prompts of a conversation, oldest first, with the cursor for the prompts
// above them.
type UserTurnPage struct {
	Turns []UserTurn
	// Before is the cursor for the next-older prompts, empty when this page reaches the first prompt.
	Before  string
	HasMore bool
}

// userTurnRow pairs a turn with the position its cursor names.
type userTurnRow struct {
	UserTurn
	key messageKey
}

func scanUserTurn(r *sql.Rows) (userTurnRow, error) {
	var t userTurnRow
	if err := r.Scan(&t.ID, &t.CreatedAt, &t.key.rowid, &t.Text); err != nil {
		return t, err
	}
	// A cursor is the pair the ORDER BY compares, so the row's id and role are not part of it.
	t.key.at = t.CreatedAt
	return t, nil
}

// messageKey is a row's position in the conversation order: the values the ORDER BY compares.
type messageKey struct {
	id    string
	at    string
	rowid int64
	role  string
}

// encodeMessageCursor renders a cursor. It is opaque: a position in this table's order, not a value a
// caller composes.
func encodeMessageCursor(k messageKey) string {
	return base64.RawURLEncoding.EncodeToString([]byte(k.at + "|" + strconv.FormatInt(k.rowid, 10)))
}

func decodeMessageCursor(s string) (messageKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return messageKey{}, ErrMessageCursor
	}
	at, rest, ok := strings.Cut(string(raw), "|")
	if !ok || at == "" {
		return messageKey{}, ErrMessageCursor
	}
	rowid, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return messageKey{}, ErrMessageCursor
	}
	return messageKey{at: at, rowid: rowid}, nil
}

// conversationWhere is the WHERE of a conversation read: one thread when one is named, otherwise the
// whole task, cut at the caller's cursor and stopped at its floor. A created_at alone cannot cut a turn —
// its rows share one instant — so both comparisons are the pair the ORDER BY uses.
func conversationWhere(taskID, threadID string, cursor, floor *messageKey) (string, []any) {
	var sb strings.Builder
	var args []any
	if threadID != "" {
		sb.WriteString("thread_id = ?")
		args = append(args, threadID)
	} else {
		sb.WriteString("task_id = ?")
		args = append(args, taskID)
	}
	if cursor != nil {
		sb.WriteString(" AND (created_at, rowid) < (?, ?)")
		args = append(args, cursor.at, cursor.rowid)
	}
	if floor != nil {
		sb.WriteString(" AND (created_at, rowid) >= (?, ?)")
		args = append(args, floor.at, floor.rowid)
	}
	return sb.String(), args
}

// messageKeyCols names the columns the key walk reads. The (scope, created_at) index carries the order but
// neither id nor role, so the walk looks every position up in the table — measured 3x the cost of the same
// walk over created_at and rowid alone. role is what newestUnits cuts an answer on, and id is what the row
// fetch below is keyed by.
const messageKeyCols = `SELECT id, created_at, rowid, role FROM task_messages WHERE `

// messageKeys reads the conversation's positions in `order` — `newestFirstOrder` from the end of the thread,
// which is how a window is cut, or `messageOrder` from its beginning, which is how the head read is — so the
// cut and the sort run over index entries rather than rows.
func (s *Store) messageKeys(taskID, threadID string, cursor, floor *messageKey, order string, n int) ([]messageKey, error) {
	where, args := conversationWhere(taskID, threadID, cursor, floor)
	rows, err := s.db.Query(messageKeyCols+where+` `+order+` LIMIT ?`,
		append(append([]any{}, args...), n)...)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, scanMessageKey)
}

// startsUnit is true for a row that opens an answer. A tool_call row belongs to the assistant row that
// announced it, so a window must not cut between the two.
func startsUnit(role string) bool { return role != "tool_call" }

// newestUnits keeps the newest `units` answers of a newest-first list of positions, cutting above the row
// that opens the oldest answer held. An answer longer than the read's bound is cut inside, so the page
// opens on a tool_call row and its opening rows arrive on the next page.
func newestUnits(keys []messageKey, units int) []messageKey {
	seen := 0
	for i, k := range keys {
		if !startsUnit(k.role) {
			continue
		}
		seen++
		if seen == units {
			return keys[:i+1]
		}
	}
	return keys
}

// oldestUnits keeps the oldest `units` answers of an oldest-first list of positions, cutting before the row
// that opens the answer past the count: a page that stopped inside an answer would hand the rows below it to
// a read that never saw the row that opened them.
//
// The thread's own first rows are always kept — a fork can leave a leading tool_call without the row that
// announced it, and nothing below it exists to deliver it.
func oldestUnits(keys []messageKey, units int) []messageKey {
	seen := 0
	for i, k := range keys {
		if !startsUnit(k.role) {
			continue
		}
		seen++
		if seen > units {
			return keys[:i]
		}
	}
	return keys
}

// windowLimit falls back to the default for a limit outside 1..MessageWindowMax. The route refuses one; this
// covers a caller that is not a request.
func windowLimit(limit int) int {
	if limit <= 0 || limit > MessageWindowMax {
		return MessageWindowDefault
	}
	return limit
}

// TaskMessagePage answers one window: the newest `limit` answers, oldest first, with before naming a
// cursor an earlier call returned and `from` an optional floor — the oldest row this page may answer.
// Positions are read before rows, so the cut and the sort run over index entries rather than the
// conversation's bytes.
//
// Together the pages hand over every row of the thread exactly once, which is why the cursor names the
// oldest row this page holds. A floor stops a page there; the rows below it come on a later page.
func (s *Store) TaskMessagePage(taskID, threadID string, limit int, before, from string) (*MessagePage, error) {
	limit = windowLimit(limit)
	cursor, err := messageCursor(before, ErrMessageCursor)
	if err != nil {
		return nil, err
	}
	floor, err := messageCursor(from, ErrMessageFloor)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	page := &MessagePage{}
	keys, err := s.messageKeys(taskID, threadID, cursor, floor, newestFirstOrder, MessageRowCeiling)
	if err != nil {
		return nil, err
	}
	keys = newestUnits(keys, limit)
	if len(keys) == 0 {
		return page, nil
	}
	// The oldest row here starts the next window: it answers both the cursor and whether one exists.
	oldest := keys[len(keys)-1]
	olderWhere, olderArgs := conversationWhere(taskID, threadID, &oldest, nil)
	var more int
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_messages WHERE `+olderWhere+`)`, olderArgs...).Scan(&more); err != nil {
		return nil, err
	}
	page.HasMore = more == 1
	if page.HasMore {
		page.Before = encodeMessageCursor(oldest)
	}

	messages, err := s.messagesByKeys(reverseKeys(keys))
	if err != nil {
		return nil, err
	}
	page.Messages = messages
	return page, nil
}

// TaskMessageHeadPage answers the conversation's opening page: the oldest `limit` answers, oldest first.
// The page is cut at an answer boundary, so the rows below it reach a later read whole, and no cursor rides
// back: the walk's cursor keeps naming the oldest row of the newest window.
func (s *Store) TaskMessageHeadPage(taskID, threadID string, limit int) (*MessageHead, error) {
	limit = windowLimit(limit)
	s.mu.RLock()
	defer s.mu.RUnlock()

	keys, err := s.messageKeys(taskID, threadID, nil, nil, messageOrder, MessageRowCeiling)
	if err != nil {
		return nil, err
	}
	messages, err := s.messagesByKeys(oldestUnits(keys, limit))
	if err != nil {
		return nil, err
	}
	return &MessageHead{Messages: messages}, nil
}

// reverseKeys turns a newest-first walk of positions into the oldest-first order a page is handed over in.
func reverseKeys(keys []messageKey) []messageKey {
	ordered := make([]messageKey, len(keys))
	for i, k := range keys {
		ordered[len(keys)-1-i] = k
	}
	return ordered
}

// messagesByKeys fetches the rows at these positions in one statement and returns them in the order the
// keys were given, so the order a read walked is the order its caller receives.
func (s *Store) messagesByKeys(keys []messageKey) ([]types.TaskMessage, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(keys))
	rowids := make([]any, len(keys))
	for i, k := range keys {
		placeholders[i] = "?"
		rowids[i] = k.rowid
	}
	rows, err := s.db.Query(`SELECT `+taskMessageCols+` FROM task_messages WHERE rowid IN (`+strings.Join(placeholders, ",")+`)`, rowids...)
	if err != nil {
		return nil, err
	}
	found, err := scanRows(rows, func(r *sql.Rows) (types.TaskMessage, error) { return scanTaskMessage(r) })
	if err != nil {
		return nil, err
	}
	byID := make(map[string]types.TaskMessage, len(found))
	for _, m := range found {
		byID[m.ID] = m
	}
	messages := make([]types.TaskMessage, 0, len(keys))
	for _, k := range keys {
		if m, ok := byID[k.id]; ok {
			messages = append(messages, m)
		}
	}
	return messages, nil
}

// messageCursor decodes a page cursor; an empty one means "from this end of the conversation". `bad` is
// the error to answer with, so a token sent in the wrong parameter names that parameter.
func messageCursor(before string, bad error) (*messageKey, error) {
	if before == "" {
		return nil, nil
	}
	c, err := decodeMessageCursor(before)
	if err != nil {
		return nil, bad
	}
	return &c, nil
}

// userTurnCols names the columns of a prompt read: the position a cursor names, beside the head of the
// prompt. The substr bound is the first placeholder, so a prompt is bounded before its bytes are read.
const userTurnCols = `SELECT id, created_at, rowid, substr(content, 1, ?) FROM task_messages WHERE `

// userTurnOnly is the partial user-row indexes' predicate: a read carrying it walks prompts, and the
// answers between them stay unread.
const userTurnOnly = ` AND role = 'user'`

// UserTurns answers where the prompts are without reading the answers under them. The chat's sticky
// header names the prompt above the rows it holds, and a turn counted in answers keeps that prompt out of
// the window. `role = 'user'` is the partial user-row index's predicate, so the read costs the prompts it
// returns rather than the rows between them. The page is not itself named `UserTurnPage`: that name
// belongs to the type.
func (s *Store) UserTurns(taskID, threadID string, limit int, before string) (*UserTurnPage, error) {
	// The route refuses a page outside 1..TurnWindowMax; this covers a caller that is not a request.
	if limit <= 0 || limit > TurnWindowMax {
		limit = TurnWindowDefault
	}
	cursor, err := messageCursor(before, ErrMessageCursor)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	page := &UserTurnPage{}
	where, args := conversationWhere(taskID, threadID, cursor, nil)
	// substr's bound is the first placeholder; the where's args follow it, the limit last.
	args = append(append([]any{TurnLabelChars}, args...), limit)
	rows, err := s.db.Query(userTurnCols+where+userTurnOnly+` `+newestFirstOrder+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	found, err := scanRows(rows, scanUserTurn)
	if err != nil {
		return nil, err
	}
	if len(found) > 0 {
		oldest := found[len(found)-1]
		olderWhere, olderArgs := conversationWhere(taskID, threadID, &oldest.key, nil)
		var more int
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_messages WHERE `+olderWhere+userTurnOnly+`)`, olderArgs...).Scan(&more); err != nil {
			return nil, err
		}
		page.HasMore = more == 1
		if page.HasMore {
			page.Before = encodeMessageCursor(oldest.key)
		}
	}
	// A page is an array even when the conversation holds no prompt: the route answers with this slice.
	page.Turns = make([]UserTurn, 0, len(found))
	for _, f := range slices.Backward(found) {
		turn := f.UserTurn
		turn.Cursor = encodeMessageCursor(f.key)
		page.Turns = append(page.Turns, turn)
	}
	return page, nil
}

func scanMessageKey(r *sql.Rows) (messageKey, error) {
	var k messageKey
	if err := r.Scan(&k.id, &k.at, &k.rowid, &k.role); err != nil {
		return k, err
	}
	return k, nil
}
