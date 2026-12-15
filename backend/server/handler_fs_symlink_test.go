package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/types"
)

// Symlink containment.
//
// A sandboxed task writes through the rw bind mount, so it can plant a symlink in
// the worktree that resolves against the host. The fs handlers resolve links,
// re-check containment, and open the resolved path.

// fsSymlinkProject creates a non-sandboxed project at <base>/repo with one
// regular file, plus <base>/outside (the escape target) holding a secret, and a
// symlink inside the repo pointing at it.
func fsSymlinkProject(t *testing.T, s *Server, id string) (repo, outside, secret, link string) {
	t.Helper()
	base := t.TempDir()
	repo = filepath.Join(base, "repo")
	outside = filepath.Join(base, "outside")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secret = filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("host secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ok.txt"), []byte("inside content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(repo, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateProject(&types.Project{ID: id, Name: "FS Symlink Project", Path: repo}); err != nil {
		t.Fatal(err)
	}
	return
}

func TestFSReadRejectsSymlinkEscape(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	_, _, secret, _ := fsSymlinkProject(t, s, "fs-link-read")

	rr := fsReadAt(t, s, cookie, csrf, "fs-link-read", "link/secret.txt", "")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("read through a symlink: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "host secret") {
		t.Error("escaped the project root: outside content was returned")
	}

	// The containment check leaves ordinary in-project reads working.
	rr = fsReadAt(t, s, cookie, csrf, "fs-link-read", "ok.txt", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "inside content") {
		t.Fatalf("ordinary in-project read broken: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("fixture disappeared: %v", err)
	}
}

func TestFSListRejectsSymlinkEscape(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	_, _, _, link := fsSymlinkProject(t, s, "fs-link-list")

	q := url.Values{"path": {link}, "project": {"fs-link-list"}, "files": {"1"}}
	req := testRequest(http.MethodGet, "/api/fs?"+q.Encode(), nil)
	withAuthCSRF(req, cookie, csrf)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("listing a symlinked directory: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "secret.txt") {
		t.Error("escaped the project root: outside directory was listed")
	}
}

func TestFSWriteRejectsSymlinkEscape(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	repo, outside, _, link := fsSymlinkProject(t, s, "fs-link-write")

	// A path whose existing components traverse the link.
	q := url.Values{"project": {"fs-link-write"}}
	req := testRequest(http.MethodPost, "/api/fs/write?"+q.Encode(), map[string]string{
		"path":    filepath.Join(link, "evil.txt"),
		"content": "pwned",
	})
	withAuthCSRF(req, cookie, csrf)
	if rr := testResponse(t, s, req); rr.Code != http.StatusBadRequest {
		t.Fatalf("write through a symlink: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(outside, "evil.txt")); err == nil {
		t.Error("escaped the project root: file written outside")
	}

	// The final component being a dangling symlink, whose target does not exist yet, is rejected too:
	// writing through it would create the target.
	dangling := filepath.Join(repo, "dangling")
	if err := os.Symlink(filepath.Join(outside, "new.txt"), dangling); err != nil {
		t.Fatal(err)
	}
	req = testRequest(http.MethodPost, "/api/fs/write?"+q.Encode(), map[string]string{
		"path":    dangling,
		"content": "pwned",
	})
	withAuthCSRF(req, cookie, csrf)
	if rr := testResponse(t, s, req); rr.Code != http.StatusBadRequest {
		t.Fatalf("write to a dangling symlink: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); err == nil {
		t.Error("escaped the project root: dangling-symlink write created its target")
	}

	// Ordinary in-project writes (including new files two levels below the root) still work.
	req = testRequest(http.MethodPost, "/api/fs/write?"+q.Encode(), map[string]string{
		"path":    filepath.Join(repo, "sub", "deeper", "new.txt"),
		"content": "fine",
	})
	withAuthCSRF(req, cookie, csrf)
	if rr := testResponse(t, s, req); rr.Code != http.StatusOK {
		t.Fatalf("ordinary in-project write broken: %d %s", rr.Code, rr.Body.String())
	}
	// The walk creates the parents and the save lands its bytes, not only its status.
	if got, err := os.ReadFile(filepath.Join(repo, "sub", "deeper", "new.txt")); err != nil || string(got) != "fine" {
		t.Errorf("the nested save holds %q (%v), want \"fine\"", got, err)
	}
}

// TestFSWriteRefusesSymlinkedParent contains parent creation the same way the path was contained. The task owns
// its worktree and can swap a directory for a link before the parent chain is created; the jail's answer is 403
// and the refused chain is not created on the way to that answer.
func TestFSWriteRefusesSymlinkedParent(t *testing.T) {
	s := testServer(t)
	projectDir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(projectDir, "swapped")); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	target := fsTarget{
		path:  filepath.Join(projectDir, "swapped", "deep", "payload.txt"),
		roots: []string{projectDir},
	}
	if s.writeContainedFile(rr, target, []byte("written through a link")) {
		t.Fatal("a write through a symlinked parent directory was accepted")
	}
	if rr.Code != 403 {
		t.Errorf("status = %d, want 403", rr.Code)
	}
	if _, err := os.Stat(filepath.Join(outside, "deep")); !os.IsNotExist(err) {
		t.Fatal("the write created a directory outside the project")
	}
	if _, err := os.Stat(filepath.Join(outside, "payload.txt")); !os.IsNotExist(err) {
		t.Fatal("the write landed outside the project")
	}
}

func TestFSMkdirRejectsSymlinkEscape(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	_, outside, _, link := fsSymlinkProject(t, s, "fs-link-mkdir")

	q := url.Values{"project": {"fs-link-mkdir"}}
	req := testRequest(http.MethodPost, "/api/fs/mkdir?"+q.Encode(), map[string]string{
		"path": filepath.Join(link, "newdir"),
	})
	withAuthCSRF(req, cookie, csrf)
	if rr := testResponse(t, s, req); rr.Code != http.StatusBadRequest {
		t.Fatalf("mkdir through a symlink: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(outside, "newdir")); err == nil {
		t.Error("escaped the project root: directory created outside")
	}
}

// TestFSMkdirRejectsAPathInsideTheRepository refuses a repository's own files as a folder target:
// `.git/hooks` is where the next thing an agent runs would live.
func TestFSMkdirRejectsAPathInsideTheRepository(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateProject(&types.Project{ID: "fs-mkdir-gitdir", Name: "FS Mkdir GitDir", Path: repo}); err != nil {
		t.Fatal(err)
	}

	req := testRequest(http.MethodPost, "/api/fs/mkdir?project=fs-mkdir-gitdir", map[string]string{
		"path": filepath.Join(repo, ".git", "hooks"),
	})
	withAuthCSRF(req, cookie, csrf)
	if rr := testResponse(t, s, req); rr.Code != http.StatusBadRequest {
		t.Fatalf("mkdir inside .git: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "hooks")); err == nil {
		t.Error("directory created inside .git")
	}
}

// TestFSSearchSkipsSymlinks keeps content search from opening a symlinked file: it walks the host tree, and
// the target of a link resolves against the host, which would leak or match content from outside the search
// root.
func TestFSSearchSkipsSymlinks(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	// The fixture itself is the point: a symlink inside the search root.
	fsSymlinkProject(t, s, "fs-link-search")

	search := func(q string) string {
		t.Helper()
		v := url.Values{"project": {"fs-link-search"}, "q": {q}, "content": {"1"}}
		req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
		withAuthCSRF(req, cookie, csrf)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("search %q: %d %s", q, rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}

	if got := search("host secret"); strings.Contains(got, "host secret") || strings.Contains(got, "link/") || strings.Contains(got, "link\"") {
		t.Errorf("content search followed a symlink out of the root: %s", got)
	}
	// In-tree search keeps working.
	if got := search("inside content"); !strings.Contains(got, "ok.txt") {
		t.Errorf("ordinary content search broken: %s", got)
	}
}
