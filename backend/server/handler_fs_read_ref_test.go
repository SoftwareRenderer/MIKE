package server

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// fsReadRefRepo creates a git repo registered as a project, with one committed
// file, a branch and a known HEAD sha — the fixture for the `?ref=` tests.
// Returns the absolute file path, the HEAD sha and the branch name.
func fsReadRefRepo(t *testing.T, s *Server, projectID string) (string, string, string) {
	t.Helper()
	repo := t.TempDir()
	if err := s.store.CreateProject(&types.Project{
		ID:   projectID,
		Name: "FS Ref Project",
		Path: repo,
	}); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, repo, "init")
	testgit.Git(t, repo, "config", "user.email", "test@test.com")
	testgit.Git(t, repo, "config", "user.name", "Test")
	file := filepath.Join(repo, "f.txt")
	if err := os.WriteFile(file, []byte(fsReadRefContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dir", "inner.txt"), []byte("inner\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, repo, "add", "f.txt", "dir/inner.txt")
	testgit.Git(t, repo, "commit", "-m", "init")
	sha := testgit.GitOutput(t, repo, "rev-parse", "HEAD")
	testgit.Git(t, repo, "branch", "feature/ref-check")
	return file, sha, "feature/ref-check"
}

// fsReadAt issues GET /api/fs/read for the fixture file at the given ref.
func fsReadAt(t *testing.T, s *Server, cookie, csrfToken, projectID, file, ref string) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{"path": {file}, "project": {projectID}}
	if ref != "" {
		q.Set("ref", ref)
	}
	req := testRequest(http.MethodGet, "/api/fs/read?"+q.Encode(), nil)
	withAuthCSRF(req, cookie, csrfToken)
	return testResponse(t, s, req)
}

// TestFSReadRefRejectsGitOptions refuses a `?ref=` shaped like a git option with 400, and passes the rev
// after --end-of-options. An option-shaped ref handed to `git show "--output=X:p"` would create or truncate
// a file anywhere the server user can write.
func TestFSReadRefRejectsGitOptions(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	fsReadRefRepo(t, s, "fs-ref-inject")

	// The payload names ref="--output=/tmp/pwn" plus ":" plus the relative path, which would write
	// /tmp/pwn:f.txt. A leftover from an earlier run is removed first, so the assertions below describe
	// this request.
	targets := []string{"/tmp/pwn", "/tmp/pwn:f.txt"}
	for _, p := range targets {
		_ = os.Remove(p)
		p := p
		t.Cleanup(func() { _ = os.Remove(p) })
	}

	rr := fsReadAt(t, s, cookie, csrfToken, "fs-ref-inject", "f.txt", "--output=/tmp/pwn")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an option-shaped ref, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "ref") {
		t.Errorf("error should mention the offending parameter, got %s", rr.Body.String())
	}
	for _, p := range targets {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("injection succeeded: %s was created by the request", p)
		}
	}

	// An option-shaped ref carrying syntax is refused the same way.
	for _, ref := range []string{
		"-C/tmp",
		"--exec-path=/tmp",
		"--output=/tmp/pwn",
		"HEAD~1",      // revision syntax
		"HEAD^{}",     // revision syntax
		"HEAD:f.txt",  // the colon is added by the handler, not the client
		"main..HEAD",  // range syntax
		"-",           // stdin
		"feat branch", // whitespace
		"feat$(touch /tmp/pwn)",
	} {
		rr := fsReadAt(t, s, cookie, csrfToken, "fs-ref-inject", "f.txt", ref)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("ref %q: expected 400, got %d: %s", ref, rr.Code, rr.Body.String())
		}
	}
	for _, p := range targets {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("injection succeeded: %s was created by a rejected request", p)
		}
	}
}

// TestFSReadRefValidRefsStillWork keeps the reading: a file at HEAD, at a hex SHA and at a branch name each
// answer with the committed content.
func TestFSReadRefValidRefsStillWork(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	file, sha, branch := fsReadRefRepo(t, s, "fs-ref-valid")

	// The working tree copy is modified: a ref read still returns the committed content, which shows the
	// read goes through `git show`.
	if err := os.WriteFile(file, []byte("dirty working tree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, ref := range []string{"HEAD", sha, branch, "refs/heads/" + branch} {
		rr := fsReadAt(t, s, cookie, csrfToken, "fs-ref-valid", "f.txt", ref)
		if rr.Code != http.StatusOK {
			t.Fatalf("ref %q: expected 200, got %d: %s", ref, rr.Code, rr.Body.String())
		}
		var resp fsReadResponse
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("ref %q: decode: %v", ref, err)
		}
		if resp.Content != fsReadRefContent {
			t.Errorf("ref %q: expected committed content %q, got %q", ref, fsReadRefContent, resp.Content)
		}
		if resp.GutterMarkers != nil {
			t.Errorf("ref %q: expected no gutter markers, got %v", ref, resp.GutterMarkers)
		}
	}

	// A directory is not a blob: a well-formed ref over a name git holds as a tree is refused, not
	// answered, and a name missing at that ref is a 404 rather than a 400.
	rr := fsReadAt(t, s, cookie, csrfToken, "fs-ref-valid", "dir", "HEAD")
	if rr.Code == http.StatusOK {
		t.Fatal("expected the directory read at a ref to fail")
	}
	missing := "nope.txt"
	if rr := fsReadAt(t, s, cookie, csrfToken, "fs-ref-valid", missing, "HEAD"); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for a file missing at the ref, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestFSReadRefInTaskWorktree covers the task-scoped branch of the handler (GitRunInWorktreeOutput()), which
// resolves the worktree from the database before the ref reaches git. The same rule holds: an option-shaped
// ref is refused before git runs, and a valid ref still reads from the history of the worktree.
func TestFSReadRefInTaskWorktree(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)

	repo := t.TempDir()
	projID := "fs-ref-task"
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Ref Task Project", Path: repo}); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, repo, "init")
	testgit.Git(t, repo, "config", "user.email", "test@test.com")
	testgit.Git(t, repo, "config", "user.name", "Test")
	writeAndCommit := func(dir, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		testgit.Git(t, dir, "add", "f.txt")
		testgit.Git(t, dir, "commit", "-m", "commit")
	}
	writeAndCommit(repo, "base commit\n")

	taskID := createTestTask(t, s, projID, "worktree ref task")
	worktreePath := addTaskWorktree(t, s, projID, taskID)
	writeAndCommit(worktreePath, "worktree commit\n")

	read := func(ref string) *httptest.ResponseRecorder {
		q := url.Values{
			"path":    {"f.txt"},
			"project": {projID},
			"task":    {taskID},
		}
		if ref != "" {
			q.Set("ref", ref)
		}
		req := testRequest(http.MethodGet, "/api/fs/read?"+q.Encode(), nil)
		withAuthCSRF(req, cookie, csrfToken)
		return testResponse(t, s, req)
	}

	canary := "/tmp/pwt-pwn:f.txt"
	_ = os.Remove(canary)
	t.Cleanup(func() { _ = os.Remove(canary) })

	if rr := read("--output=/tmp/pwt-pwn"); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an option-shaped ref in a worktree read, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(canary); err == nil {
		t.Error("injection succeeded in the worktree branch: /tmp/pwt-pwn:f.txt was created")
	}

	// A valid ref still resolves inside the worktree's history.
	sha := testgit.GitOutput(t, worktreePath, "rev-parse", "HEAD")
	for _, ref := range []string{"HEAD", sha, "task/" + taskID} {
		rr := read(ref)
		if rr.Code != http.StatusOK {
			t.Fatalf("ref %q: expected 200, got %d: %s", ref, rr.Code, rr.Body.String())
		}
		var resp fsReadResponse
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("ref %q: decode: %v", ref, err)
		}
		if resp.Content != "worktree commit\n" {
			t.Errorf("ref %q: got %q, want the worktree commit content", ref, resp.Content)
		}
	}
}
