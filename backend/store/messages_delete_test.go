package store

import (
	"testing"
	"time"

	"mike/backend/types"
)

// The cut runs from the named row onward, inside the scope the request names: the whole task when no
// thread is given, and one thread of it when one is — a fork's rows are not the parent's to lose.
func TestDeleteTaskMessagesAfterCutsItsScope(t *testing.T) {
	baseTime := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		cut    string
		thread string
		seed   func(t *testing.T, s *Store)
		want   map[string][]string // read scope -> the ids left
		unread []string            // read scope -> the rows that must be gone
	}{
		{
			name:   "of a whole task",
			cut:    "msg-2",
			thread: "",
			seed: func(t *testing.T, s *Store) {
				for i, id := range []string{"msg-1", "msg-2", "msg-3", "msg-4"} {
					m := newMessage(id, "task-1", "user", "content "+id)
					m.CreatedAt = baseTime.Add(time.Duration(i+1) * time.Second)
					if err := s.CreateTaskMessage(m); err != nil {
						t.Fatalf("create %s: %v", id, err)
					}
				}
			},
			want: map[string][]string{"": {"msg-1"}},
		},
		{
			name:   "of one thread, leaving the other alone",
			cut:    "m1",
			thread: "thread-1",
			seed: func(t *testing.T, s *Store) {
				for _, th := range []*types.TaskThread{newThread("thread-1", "task-1", "Main"), newThread("thread-2", "task-1", "Fork")} {
					if err := s.CreateThread(th); err != nil {
						t.Fatalf("create %s: %v", th.ID, err)
					}
				}
				rows := []struct {
					id, thread, role string
					offset           time.Duration
				}{
					{"m1", "thread-1", "user", 0},
					{"m2", "thread-1", "assistant", time.Second},
					{"m3", "thread-2", "user", 2 * time.Second},
					{"m4", "thread-2", "assistant", 3 * time.Second},
				}
				for _, r := range rows {
					m := newMessage(r.id, "task-1", r.role, r.id)
					m.ThreadID = r.thread
					m.CreatedAt = baseTime.Add(r.offset)
					if err := s.CreateTaskMessage(m); err != nil {
						t.Fatalf("create %s: %v", r.id, err)
					}
				}
			},
			want: map[string][]string{"thread-1": {}, "thread-2": {"m3", "m4"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStoreWithTask(t, "proj-1", "task-1")
			tc.seed(t, s)

			if _, err := s.DeleteTaskMessagesAfter("task-1", tc.cut, tc.thread); err != nil {
				t.Fatalf("delete messages after: %v", err)
			}

			for scope, want := range tc.want {
				got, err := s.GetTaskMessages("task-1", scope)
				if err != nil {
					t.Fatalf("read %q: %v", scope, err)
				}
				if len(got) != len(want) {
					t.Fatalf("scope %q keeps %d rows, want %v", scope, len(got), want)
				}
				for i, id := range want {
					if got[i].ID != id {
						t.Fatalf("scope %q row %d is %s, want %s", scope, i, got[i].ID, id)
					}
				}
			}
		})
	}
}

// A summarization row is not a turn of the conversation: it is what the turns before it are remembered
// by, and it is the cut point the LLM context is built around. So it survives as collateral — and only
// as collateral: naming one as the target removes it, while a later one still stands.
func TestDeleteTaskMessagesAfterTreatsSummarizationRowsAsCollateral(t *testing.T) {
	baseTime := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		seed []struct{ id, role string }
		cut  string
		want []string
	}{
		{
			name: "a cut below a summary leaves the summary standing in for what it folded away",
			seed: []struct{ id, role string }{
				{"msg-1", "user"},
				{"msg-2", "assistant"},
				{"sum-1", "summarization"},
				{"msg-3", "user"},
				{"msg-4", "assistant"},
			},
			cut:  "msg-1",
			want: []string{"sum-1"},
		},
		{
			name: "naming the target removes that summary and every ordinary row after it",
			seed: []struct{ id, role string }{
				{"msg-1", "user"},
				{"sum-1", "summarization"},
				{"msg-2", "user"},
				{"sum-2", "summarization"},
				{"msg-3", "user"},
			},
			cut:  "sum-1",
			want: []string{"msg-1", "sum-2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStoreWithTask(t, "proj-1", "task-1")
			for i, m := range tc.seed {
				msg := newMessage(m.id, "task-1", m.role, "content "+m.id)
				msg.CreatedAt = baseTime.Add(time.Duration(i+1) * time.Second)
				if err := s.CreateTaskMessage(msg); err != nil {
					t.Fatalf("create %s: %v", m.id, err)
				}
			}

			if _, err := s.DeleteTaskMessagesAfter("task-1", tc.cut, ""); err != nil {
				t.Fatalf("delete messages after: %v", err)
			}

			remaining, err := s.GetTaskMessages("task-1", "")
			if err != nil {
				t.Fatalf("get messages: %v", err)
			}
			if len(remaining) != len(tc.want) {
				t.Fatalf("survivors = %d rows %v, want %v", len(remaining), idsOf(remaining), tc.want)
			}
			for i, id := range tc.want {
				if remaining[i].ID != id {
					t.Fatalf("survivor %d is %s, want %s (all: %v)", i, remaining[i].ID, id, idsOf(remaining))
				}
			}
		})
	}
}

// The delete reports which of the rows it removed held a snapshot — only its own predicate knows what
// went, since summarization rows stay and rows inside a turn share a created_at. Guessing could release a
// snapshot a surviving row still names.
func TestDeleteTaskMessagesAfter_ReportsDeletedCheckpoints(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	base := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
	seed := []struct {
		id, role, hash string
	}{
		{"early-user", "user", ""},
		{"early-checkpoint", "assistant", "hash-survives"},
		{"anchor", "user", ""},
		{"deleted-checkpoint", "assistant", "hash-gone"},
		{"deleted-tool-call", "tool_call", ""},
		{"summary", "summarization", "hash-summary-stays"},
		{"last-checkpoint", "assistant", "hash-last"},
	}
	for i, m := range seed {
		msg := newMessage(m.id, "task-1", m.role, "content "+m.id)
		msg.GitCommitHash = m.hash
		msg.CreatedAt = base.Add(time.Duration(i+1) * time.Second)
		if err := s.CreateTaskMessage(msg); err != nil {
			t.Fatalf("create %s: %v", m.id, err)
		}
	}

	reported, err := s.DeleteTaskMessagesAfter("task-1", "anchor", "")
	if err != nil {
		t.Fatalf("delete messages after: %v", err)
	}
	want := []string{"deleted-checkpoint", "last-checkpoint"}
	if len(reported) != len(want) {
		t.Fatalf("reported %v, want %v", reported, want)
	}
	for i := range want {
		if reported[i] != want[i] {
			t.Fatalf("reported %v, want %v", reported, want)
		}
	}

	remaining, err := s.GetTaskMessages("task-1", "")
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(remaining) != 3 {
		t.Fatalf("expected 3 surviving rows, got %d: %+v", len(remaining), remaining)
	}
	if remaining[1].ID != "early-checkpoint" || remaining[2].ID != "summary" {
		t.Errorf("the earlier checkpoint and the summary must survive: %+v", remaining)
	}
}
