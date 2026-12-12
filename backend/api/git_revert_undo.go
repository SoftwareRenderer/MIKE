package api

// The Undo beside a reverted change parks nothing in git: no stash entry, no checkpoint ref, no file under
// data/. What it needs to put back is the patch text the revert cut, so that is what is kept — in this
// process, under a token. A revert nobody undoes leaves nothing behind; a restart loses the open offers.

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"mike/pkg/logging"
)

const (
	// revertUndoTTL outlives the toast that offers the Undo by a wide margin, so an offer cannot expire
	// under a reader who means to take it, while a token nobody spends still stops being a way to write.
	revertUndoTTL = 10 * time.Minute
	// revertUndoMaxEntries and revertUndoMaxBytes bound the store. Its payload is the operator's own source
	// held in the server's memory, so the bound keeps a page of clicks from becoming a pile of source nobody
	// asked to keep.
	revertUndoMaxEntries = 32
	revertUndoMaxBytes   = 4 << 20
)

// revertUndoStep is one `git apply` of the patch a revert cut: to the index when cached, to the files on
// disk otherwise. Undo runs the same steps forward.
type revertUndoStep struct {
	cached bool
	patch  string
}

// revertUndoEntry is one click's worth of patch text. The project is part of the entry rather than of the
// token, so a token cannot be spent against another repository.
type revertUndoEntry struct {
	projectID string
	path      string
	steps     []revertUndoStep
	expires   time.Time
}

func (e revertUndoEntry) bytes() int {
	total := 0
	for _, s := range e.steps {
		total += len(s.patch)
	}
	return total
}

// revertUndoStore holds the open Undo offers. It is one mutex over a small map rather than a keyed lock
// domain: the entries are this package's own, they expire, and no caller waits on a held one.
type revertUndoStore struct {
	mu      sync.Mutex
	byToken map[string]revertUndoEntry
}

// put stores one click's steps and answers with the token that spends them. An entry over the byte bound is
// refused: the caller then offers no Undo, and the revert stands on its own.
func (s *revertUndoStore) put(projectID, path string, steps []revertUndoStep) string {
	entry := revertUndoEntry{projectID: projectID, path: path, steps: steps, expires: time.Now().Add(revertUndoTTL)}
	if entry.bytes() > revertUndoMaxBytes {
		logging.For(logging.Git).Warnf("git revert offers no undo: %d bytes of patch over the bound", entry.bytes())
		return ""
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		// The write has landed and cannot be taken back from here, so the request reports the revert without
		// an Undo rather than failing.
		logging.For(logging.Git).Errorf("git revert undo token: %v", err)
		return ""
	}
	key := hex.EncodeToString(token)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byToken == nil {
		s.byToken = make(map[string]revertUndoEntry)
	}
	now := time.Now()
	for t, e := range s.byToken {
		if now.After(e.expires) {
			delete(s.byToken, t)
		}
	}
	for len(s.byToken) >= revertUndoMaxEntries {
		// The oldest offer goes: the one whose toast has been on screen longest.
		oldestToken, oldest := "", time.Time{}
		for t, e := range s.byToken {
			if oldest.IsZero() || e.expires.Before(oldest) {
				oldestToken, oldest = t, e.expires
			}
		}
		delete(s.byToken, oldestToken)
	}
	s.byToken[key] = entry
	return key
}

// get returns a live entry minted for this project. It does not spend it: an Undo the file now refuses is a
// refusal the operator can read, not a lost chance to try again after reloading.
func (s *revertUndoStore) get(token, projectID string) (revertUndoEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.byToken[token]
	if !ok || entry.projectID != projectID || time.Now().After(entry.expires) {
		return revertUndoEntry{}, false
	}
	return entry, true
}

// spend retires an entry once its steps have landed.
func (s *revertUndoStore) spend(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byToken, token)
}
