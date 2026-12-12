package api

// The Undo beside a reverted change puts back the patch the revert cut — the same bytes, applied forward,
// under the same project lock. What is asserted here is that it puts back exactly those lines, once, for
// the project that was given the token, and that it declines when the file has moved on.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// postUndo is the toast's button: one token, one project.
func postUndo(t *testing.T, mux *http.ServeMux, projectID, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/projects/"+projectID+"/git/revert-blocks/undo",
		strings.NewReader(`{"token":"`+token+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestRevertBlocksUndoPutsBackTheLinesTheRevertTook: the Undo is the guard on a write that asks for no
// confirmation, so it has to put back exactly what was taken.
func TestRevertBlocksUndoPutsBackTheLinesTheRevertTook(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath,
		[2]string{revertEditA, revertEditATo},
		[2]string{revertEditB, revertEditBTo},
	)
	edited := testgit.ReadFile(t, repoPath, revertPath)
	rec := postRevert(t, mux, revertPath, false, panelBlocks(t, repoPath, false)[:1])
	answer := revertAnswerOf(t, rec)

	undo := postUndo(t, mux, "revert-proj", answer.UndoToken)
	if undo.Code != http.StatusOK {
		t.Fatalf("undo: %d %s", undo.Code, undo.Body.String())
	}
	if got := revertAnswerOf(t, undo); got.Action != "undone" || len(got.Applied) != 1 || got.Applied[0] != revertPath {
		t.Errorf("answer = %+v, want undone for the one path", got)
	}
	if got := testgit.ReadFile(t, repoPath, revertPath); got != edited {
		t.Errorf("undo did not restore the file it took from:\n%s\nwant\n%s", got, edited)
	}
	if out := testgit.GitOutput(t, repoPath, "diff", "--cached", "--", revertPath); out != "" {
		t.Errorf("an undo of an unstaged revert wrote the index: %q", out)
	}
}

// TestRevertBlocksUndoOfAStagedRevertWritesBothSides: a staged revert moves the index and the files, so
// the undo has to move both back or the change returns as an unstaged edit.
func TestRevertBlocksUndoOfAStagedRevertWritesBothSides(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath,
		[2]string{revertEditA, revertEditATo},
		[2]string{revertEditB, revertEditBTo},
	)
	testgit.Git(t, repoPath, "add", revertPath)
	rec := postRevert(t, mux, revertPath, true, panelBlocks(t, repoPath, true)[1:])
	answer := revertAnswerOf(t, rec)

	undo := postUndo(t, mux, "revert-proj", answer.UndoToken)
	if undo.Code != http.StatusOK {
		t.Fatalf("undo: %d %s", undo.Code, undo.Body.String())
	}
	if disk := testgit.GitOutput(t, repoPath, "diff", "--", revertPath); disk != "" {
		t.Errorf("the files on disk disagree with the index after the undo: %q", disk)
	}
	staged := testgit.GitOutput(t, repoPath, "diff", "--cached", "--", revertPath)
	if !strings.Contains(staged, revertEditATo) || !strings.Contains(staged, revertEditBTo) {
		t.Errorf("the undo did not bring both runs back to the index:\n%s", staged)
	}
}

// TestRevertBlocksUndoSpendsItsTokenOnce: two clicks of the button is one write. A second undo would
// apply the same patch again, and git would either refuse it or duplicate the change.
func TestRevertBlocksUndoSpendsItsTokenOnce(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo}, [2]string{revertEditB, revertEditBTo})
	edited := testgit.ReadFile(t, repoPath, revertPath)
	answer := revertAnswerOf(t, postRevert(t, mux, revertPath, false, panelBlocks(t, repoPath, false)[:1]))

	if code := postUndo(t, mux, "revert-proj", answer.UndoToken).Code; code != http.StatusOK {
		t.Fatalf("first undo: %d", code)
	}
	second := postUndo(t, mux, "revert-proj", answer.UndoToken)
	if second.Code != http.StatusGone {
		t.Errorf("second undo: %d %s, want 410", second.Code, second.Body.String())
	}
	if got := testgit.ReadFile(t, repoPath, revertPath); got != edited {
		t.Errorf("the spent token wrote the file again:\n%s", got)
	}
}

// TestRevertBlocksUndoRefusesATokenItDidNotMint: the project is part of the entry, so a token cannot be
// spent against another repository — and an unknown token is the same answer, because which of the two it
// was tells the caller nothing they can act on.
func TestRevertBlocksUndoRefusesATokenItDidNotMint(t *testing.T) {
	h, mux, repoPath := revertFixture(t)
	otherPath := testgit.Repo(t)
	if err := h.store.CreateProject(&types.Project{ID: "other-proj", Name: "other-proj", Path: otherPath}); err != nil {
		t.Fatalf("create the second project: %v", err)
	}
	editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo}, [2]string{revertEditB, revertEditBTo})
	answer := revertAnswerOf(t, postRevert(t, mux, revertPath, false, panelBlocks(t, repoPath, false)[:1]))
	reverted := testgit.ReadFile(t, repoPath, revertPath)

	for _, tt := range []struct {
		name  string
		token func() string
	}{
		{"another project's token", func() string { return answer.UndoToken }},
		{"a token this server never issued", func() string { return "00000000000000000000000000000000" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := postUndo(t, mux, "other-proj", tt.token())
			if rec.Code != http.StatusGone {
				t.Errorf("status = %d %s, want 410", rec.Code, rec.Body.String())
			}
			if out := testgit.GitOutput(t, otherPath, "status", "--porcelain"); out != "" {
				t.Errorf("the other repository was written: %q", out)
			}
			if got := testgit.ReadFile(t, repoPath, revertPath); got != reverted {
				t.Errorf("the refused undo wrote the repository the token belongs to:\n%s", got)
			}
		})
	}

	// The live token is still live: a refusal for the wrong project retires nothing.
	if code := postUndo(t, mux, "revert-proj", answer.UndoToken).Code; code != http.StatusOK {
		t.Errorf("the token was spent by a refusal it did not earn: %d", code)
	}
}

// TestRevertBlocksUndoRefusesAFileThatMovedOn: the patch is checked whole before anything is written, so
// an Undo that cannot land leaves the newer edit alone rather than overwriting it.
func TestRevertBlocksUndoRefusesAFileThatMovedOn(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo}, [2]string{revertEditB, revertEditBTo})
	answer := revertAnswerOf(t, postRevert(t, mux, revertPath, false, panelBlocks(t, repoPath, false)[:1]))

	// Someone edited the same lines after the revert, so the patch's own pre-image is gone.
	reverted := testgit.ReadFile(t, repoPath, revertPath)
	testgit.WriteFile(t, repoPath, revertPath, strings.Replace(reverted, "two\n", "changed by someone else\n", 1))
	moved := testgit.ReadFile(t, repoPath, revertPath)

	rec := postUndo(t, mux, "revert-proj", answer.UndoToken)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if got := testgit.ReadFile(t, repoPath, revertPath); got != moved {
		t.Errorf("an undo that could not land overwrote the newer edit:\n%s", got)
	}
}

// TestRevertBlocksUndoOffersNoTokenForAPatchOverTheBound: the revert stands on its own when its Undo
// cannot be held, rather than the whole click being refused.
func TestRevertBlocksUndoOffersNoTokenForAPatchOverTheBound(t *testing.T) {
	h := &GitHandler{}
	over := strings.Repeat("+a line of source\n", revertUndoMaxBytes/len("+a line of source\n")+1)
	if token := h.revertUndo.put("p", "f.txt", []revertUndoStep{{patch: over}}); token != "" {
		t.Errorf("a patch over the bound was stored anyway: token %q", token)
	}
	if token := h.revertUndo.put("p", "f.txt", []revertUndoStep{{patch: "+small\n"}}); token == "" {
		t.Error("an ordinary patch was refused a token")
	}
}

// TestRevertUndoStoreExpiresAndEvicts: the offers are held for the length of a toast and no longer, and a
// page of clicks does not grow the store past its bounds.
func TestRevertUndoStoreExpiresAndEvicts(t *testing.T) {
	var s revertUndoStore
	now := time.Now()
	s.byToken = map[string]revertUndoEntry{
		"stale": {projectID: "p", steps: []revertUndoStep{{patch: "+x\n"}}, expires: now.Add(-time.Second)},
		"fresh": {projectID: "p", steps: []revertUndoStep{{patch: "+y\n"}}, expires: now.Add(revertUndoTTL)},
	}
	if _, ok := s.get("stale", "p"); ok {
		t.Error("an expired token still opened an entry")
	}
	if _, ok := s.get("fresh", "p"); !ok {
		t.Error("a live entry was refused")
	}
	if _, ok := s.get("fresh", "another"); ok {
		t.Error("an entry opened for a project that did not mint it")
	}

	// Every put sweeps the expired ones, so an abandoned offer costs its slot until the next click rather
	// than until the store is full.
	s.put("p", "f.txt", []revertUndoStep{{patch: "+z\n"}})
	if _, ok := s.byToken["stale"]; ok {
		t.Error("the store holds an expired entry until it needs the room")
	}

	// The count bound holds, and the offer that goes is the one that has been on screen longest. The
	// expiries are written out rather than taken from the clock, so which offer is oldest is a fact of the
	// fixture.
	var s2 revertUndoStore
	base := time.Now()
	s2.byToken = map[string]revertUndoEntry{}
	for i := range revertUndoMaxEntries {
		s2.byToken[fmt.Sprintf("k%d", i)] = revertUndoEntry{
			projectID: "p",
			steps:     []revertUndoStep{{patch: "+x\n"}},
			expires:   base.Add(time.Duration(100+i) * time.Second),
		}
	}
	if s2.put("p", "f.txt", []revertUndoStep{{patch: "+new\n"}}) == "" {
		t.Fatal("a store at its bound refused a token")
	}
	if len(s2.byToken) > revertUndoMaxEntries {
		t.Errorf("the store holds %d entries, over the bound of %d", len(s2.byToken), revertUndoMaxEntries)
	}
	if _, ok := s2.byToken["k0"]; ok {
		t.Error("the eviction kept the oldest offer")
	}
	if _, ok := s2.byToken[fmt.Sprintf("k%d", revertUndoMaxEntries-1)]; !ok {
		t.Error("the newest offer was evicted instead of the oldest")
	}
}
