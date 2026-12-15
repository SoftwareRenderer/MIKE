package server

import (
	"encoding/json/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// fsSearchContent asks the content half of a search and reports each match. The helpers above decode the
// filename half only, which is all the @ picker reads.
func fsSearchContent(t *testing.T, s *Server, projectID, taskID, query string) []searchResult {
	t.Helper()
	v := url.Values{"project": {projectID}, "task": {taskID}, "q": {query}, "content": {"1"}}
	req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
	cookie, csrf := loginTestCSRF(t, s)
	withAuthCSRF(req, cookie, csrf)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("content search of task %s: %d %s", taskID, rr.Code, rr.Body.String())
	}
	return mustJSON[struct {
		Results []searchResult `json:"results"`
	}](t, rr.Body).Results
}

// TestFSSearchContentDoesNotFollowASymlinkOutOfTheTree reads no bytes through a link planted in the worktree
// a content search walks. docs/confinement.md owns why a followed link there is a read primitive.
func TestFSSearchContentDoesNotFollowASymlinkOutOfTheTree(t *testing.T) {
	s := testServer(t)
	const projID = "fs-search-content-symlink"
	repo := testgit.Repo(t)
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Search Content Symlink", Path: repo}); err != nil {
		t.Fatal(err)
	}
	taskID, worktree := fsSearchWorktreeOf(t, s, projID, "search a planted link")

	const marker = "outside-tree-secret"
	secret := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(secret, []byte("first line\n"+marker+"\nthird line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(worktree, "linked.txt")); err != nil {
		t.Fatalf("plant the link this search must refuse: %v", err)
	}
	testgit.WriteFile(t, worktree, "notes.txt", "first line\nneedle here\n")

	// The query matches the linked file's first line and the ordinary file's, so an answer naming only the
	// ordinary file is the link being refused, not a search that read nothing.
	hits := fsSearchContent(t, s, projID, taskID, "first line")
	for _, h := range hits {
		if h.Path != "notes.txt" {
			t.Errorf("match %+v came from outside the walked tree, want only the ordinary file", h)
		}
	}
	if len(hits) == 0 {
		t.Error("the ordinary file was not searched either")
	}
	if hits := fsSearchContent(t, s, projID, taskID, marker); len(hits) != 0 {
		t.Errorf("content search of the secret's line = %+v, want no result", hits)
	}
}

// TestFSSearchContentSkipsANameThatIsNotARegularFile searches past a named pipe. Opening one waits for a
// writer that never comes, so the pipe a task created would hold one of the two search slots for good.
func TestFSSearchContentSkipsANameThatIsNotARegularFile(t *testing.T) {
	s := testServer(t)
	const projID = "fs-search-content-fifo"
	repo := testgit.Repo(t)
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Search Content FIFO", Path: repo}); err != nil {
		t.Fatal(err)
	}
	taskID, worktree := fsSearchWorktreeOf(t, s, projID, "search a planted pipe")
	testgit.WriteFile(t, worktree, "notes.txt", "first line\nneedle here\n")
	mkFifo(t, filepath.Join(worktree, "pipe"))

	// The request answering is the other half of this test: an open of the name, rather than of the file the
	// walk recognised, never returns.
	hits := fsSearchContent(t, s, projID, taskID, "needle")
	if len(hits) != 1 || hits[0].Path != "notes.txt" || hits[0].Text != "needle here" {
		t.Errorf("content search = %+v, want the ordinary file's one match", hits)
	}
}

// TestContentReaderRefusesALinkOrAnIrregularNameAtItsPath asks scanFile the question the walk cannot answer
// for it: a DirEntry reported the entry's type when the directory was read, and the task owns the directory
// that name sits in, so by the open it can hold anything.
func TestContentReaderRefusesALinkOrAnIrregularNameAtItsPath(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("needle outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "linked.txt")); err != nil {
		t.Fatalf("plant the link this open must refuse: %v", err)
	}
	mkFifo(t, filepath.Join(dir, "pipe"))
	testgit.WriteFile(t, dir, "notes.txt", "needle inside\n")

	m := newLineMatcher("needle", false, false, false, nil)
	rows := []struct {
		name string
		want []searchResult
	}{
		{"linked.txt", nil},
		{"pipe", nil},
		{"notes.txt", []searchResult{{Path: "notes.txt", Line: 1, Text: "needle inside"}}},
	}
	for _, row := range rows {
		var got []searchResult
		(&contentReader{}).scanFile(filepath.Join(dir, row.name), m, func(lineNum int, line []byte) bool {
			got = append(got, searchResult{Path: row.name, Line: lineNum, Text: string(line)})
			return true
		})
		if !slices.Equal(got, row.want) {
			t.Errorf("scanFile(%s) reported %v, want %v", row.name, got, row.want)
		}
	}
}

// TestFSSearchLongLine keeps one long line from ending the scan of its file, so a match after a minified
// line is still found.
func TestFSSearchLongLine(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	base := t.TempDir()
	long := strings.Repeat("x", 300_000) // a minified line is this long
	if err := os.WriteFile(filepath.Join(base, "min.css"), []byte("needle before\n"+long+"\nneedle after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateProject(&types.Project{ID: "fs-longline", Name: "FS Long Line", Path: base}); err != nil {
		t.Fatal(err)
	}

	v := url.Values{"project": {"fs-longline"}, "q": {"needle"}, "content": {"1"}}
	req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
	withAuthCSRF(req, cookie, csrf)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("search: %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Results []struct {
			Line int    `json:"line"`
			Text string `json:"text"`
		} `json:"results"`
	}
	if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("a long line ended the file's scan: got %d results, want the line before and after it", len(resp.Results))
	}
	if resp.Results[0].Line != 1 || resp.Results[1].Line != 3 {
		t.Errorf("line numbers after a long line: got %d and %d, want 1 and 3", resp.Results[0].Line, resp.Results[1].Line)
	}
}

// TestFSSearchFoldsNonASCII gives a line with a non-ASCII byte the same fold the rest of the product uses;
// otherwise case-insensitive search is ASCII-only.
func TestFSSearchFoldsNonASCII(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "notes.txt"), []byte("café ÉCOLE\nplain ASCII LINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateProject(&types.Project{ID: "fs-fold", Name: "FS Fold", Path: base}); err != nil {
		t.Fatal(err)
	}

	search := func(q string, params ...string) map[int]bool {
		t.Helper()
		v := url.Values{"project": {"fs-fold"}, "q": {q}, "content": {"1"}}
		for i := 0; i+1 < len(params); i += 2 {
			v.Set(params[i], params[i+1])
		}
		req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
		withAuthCSRF(req, cookie, csrf)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("search %q: %d %s", q, rr.Code, rr.Body.String())
		}
		var resp struct {
			Results []struct {
				Line int `json:"line"`
			} `json:"results"`
		}
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatal(err)
		}
		got := map[int]bool{}
		for _, r := range resp.Results {
			got[r.Line] = true
		}
		return got
	}

	if lines := search("école"); !lines[1] {
		t.Errorf("a non-ASCII line was not folded for a case-insensitive search: %v", lines)
	}
	if lines := search("line"); !lines[2] {
		t.Errorf("an ASCII line was not folded: %v", lines)
	}
	if lines := search("école", "case", "1"); lines[1] {
		t.Errorf("case-sensitive search matched a differently-cased non-ASCII line: %v", lines)
	}
}
