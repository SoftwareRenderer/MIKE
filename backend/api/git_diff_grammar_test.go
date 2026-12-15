package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/git"
	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// requireParsedFilesIn reads a task diff answer's parsed_files and fails unless it holds exactly
// these paths — the key the panel renders and never re-parses.
func requireParsedFilesIn(t *testing.T, rr *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	var body struct {
		ParsedFiles []git.TrackedDiffFile `json:"parsed_files"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not a task diff answer: %v (%s)", err, rr.Body.String())
	}
	var got []string
	for _, f := range body.ParsedFiles {
		got = append(got, f.Path)
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("parsed_files = %q, want %q (%s)", strings.Join(got, "|"), strings.Join(want, "|"), rr.Body.String())
	}
}

// requireParsedDiffFiles reads /git/diff's answer and fails unless it holds exactly these paths.
func requireParsedDiffFiles(t *testing.T, rr *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	var files []git.TrackedDiffFile
	if err := json.Unmarshal(rr.Body.Bytes(), &files); err != nil {
		t.Fatalf("body is not []TrackedDiffFile: %v (%s)", err, rr.Body.String())
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Path)
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("diff files = %q, want %q", strings.Join(got, "|"), strings.Join(want, "|"))
	}
}

// TestHandleProjectDiffAnswersTheParsedGrammar is the wire contract for the single diff grammar on
// GET /projects/{id}/git/diff. The panel renders parsed files and never re-parses patch text, so
// this route answers git.ParseUnifiedDiff's shape unconditionally: `?parsed=1` is a contract every
// diff path honours, and here there is no raw mode for it to switch on, which is why both spellings
// must produce the same body. `git diff` exits 1 when there are changes, and that exit code must not
// be read as a failure. An unchanged tree is [] and never null, because the client reads
// files.length off it and an unchanged working tree is the ordinary case rather than an error.
func TestHandleProjectDiffAnswersTheParsedGrammar(t *testing.T) {
	for _, query := range []string{"", "parsed=1"} {
		t.Run("working tree changes/"+strings.TrimSuffix(query, "=1"), func(t *testing.T) {
			h, s, _, _ := newTestGitHandler(t)

			projPath := t.TempDir()
			initGitRepo(t, projPath)
			createFile(t, projPath, "tracked.txt", "one\ntwo\nthree\n")
			testgit.Git(t, projPath, "add", "tracked.txt")
			testgit.Git(t, projPath, "commit", "-m", "base")
			// Modify without committing: the default `git diff` (working tree vs index) now has content.
			createFile(t, projPath, "tracked.txt", "one\nTWO\nthree\nfour\n")

			if err := s.CreateProject(&types.Project{ID: "diff-parsed-proj", Name: "diff-parsed-proj", Path: projPath}); err != nil {
				t.Fatal(err)
			}
			mux := newTestGitMux(h)

			rr := doRequest(t, mux, "GET", "/api/projects/diff-parsed-proj/git/diff?"+query)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (git diff exits 1 when there are changes): %s", rr.Code, rr.Body.String())
			}
			if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}

			var files []git.TrackedDiffFile
			if err := json.Unmarshal(rr.Body.Bytes(), &files); err != nil {
				t.Fatalf("body is not []TrackedDiffFile: %v\n%s", err, rr.Body.String())
			}
			if len(files) != 1 {
				t.Fatalf("got %d files, want 1: %s", len(files), rr.Body.String())
			}
			f := files[0]
			if f.Path != "tracked.txt" {
				t.Errorf("path = %q, want tracked.txt", f.Path)
			}
			if f.Added != 2 || f.Removed != 1 {
				t.Errorf("added/removed = %d/%d, want 2/1", f.Added, f.Removed)
			}
			if len(f.Rows) == 0 {
				t.Error("rows is empty; the client would render a file with no content")
			}
			// The JSON field names are the frontend's contract (frontend/src/lib/types/diff.ts DiffFile).
			if !strings.Contains(rr.Body.String(), `"lineNumber"`) || !strings.Contains(rr.Body.String(), `"variant"`) {
				t.Errorf("response does not use the DiffFile/DiffRow field names the client binds to: %s", rr.Body.String())
			}
		})
	}

	t.Run("an unchanged tree is an empty array, not null", func(t *testing.T) {
		h, s, _, _ := newTestGitHandler(t)
		projPath := t.TempDir()
		initGitRepo(t, projPath)
		if err := s.CreateProject(&types.Project{ID: "diff-parsed-empty", Name: "diff-parsed-empty", Path: projPath}); err != nil {
			t.Fatal(err)
		}

		rr := doRequest(t, newTestGitMux(h), "GET", "/api/projects/diff-parsed-empty/git/diff?parsed=1")
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
		if body := strings.TrimSpace(rr.Body.String()); body != "[]" {
			t.Errorf("body = %q, want []", body)
		}
	})
}
