package server

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/git"
	"mike/backend/types"
)

const fsReadRefContent = "hello from the commit\n"

// fsRow is one entry of a GET /api/fs listing.
type fsRow struct {
	isDir     bool
	isGitRepo bool
	ignored   bool
}

// fsListingBody asks for a listing and hands back the whole answer, so a test can read the path each row
// carries rather than only its name.
func fsListingBody(t *testing.T, s *Server, projectID, dir string) (string, bool, []fsEntry) {
	t.Helper()
	cookie, csrf := loginTestCSRF(t, s)
	q := url.Values{"path": {dir}, "files": {"1"}}
	if projectID != "" {
		q.Set("project", projectID)
	}
	req := testRequest(http.MethodGet, "/api/fs?"+q.Encode(), nil)
	withAuthCSRF(req, cookie, csrf)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/fs %s: %d %s", dir, rr.Code, rr.Body.String())
	}
	var body struct {
		Path      string    `json:"path"`
		IsGitRepo bool      `json:"isGitRepo"`
		Entries   []fsEntry `json:"entries"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Path, body.IsGitRepo, body.Entries
}

// fsListing lists one directory through `GET /api/fs` and answers whether that directory is a
// repository, with its entries keyed by name. An empty projectID leaves `project` off the request, the
// way the add-project picker's request does.
func fsListing(t *testing.T, s *Server, projectID, dir string) (bool, map[string]fsRow) {
	t.Helper()
	_, isGitRepo, entries := fsListingBody(t, s, projectID, dir)
	rows := make(map[string]fsRow, len(entries))
	for _, e := range entries {
		rows[e.Name] = fsRow{isDir: e.IsDir, isGitRepo: e.IsGitRepo, ignored: e.Ignored}
	}
	return isGitRepo, rows
}

// TestFSListIsEmptyMatchesTheInitRepoCreateCheck keeps two answers in step. The add-project
// picker offers its Create button from isEmpty, and the init_repo create must refuse a folder the
// same ReadDir called non-empty. If they drift, a files-only folder has no working button.
func TestFSListIsEmptyMatchesTheInitRepoCreateCheck(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	// The init_repo create refuses a folder until an identity answers for its first commit.
	// The identity is the server's own, stamped at startup, so a test sets it rather than the
	// environment.
	origName, origEmail := git.AuthorIdentity()
	t.Cleanup(func() { git.SetAuthorIdentity(origName, origEmail) })
	git.SetAuthorIdentity("MIKE Test", "test@kanban.local")

	base := t.TempDir()
	filesOnly := filepath.Join(base, "files-only")
	empty := filepath.Join(base, "empty")
	for _, d := range []string{filesOnly, empty} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(filesOnly, "README.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Ask the way the picker does: no files=1, so the rows list directories only.
	listing := func(dir string) (bool, []fsEntry) {
		t.Helper()
		req := testRequest(http.MethodGet, "/api/fs?path="+url.QueryEscape(dir), nil)
		withAuthCSRF(req, cookie, csrf)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/fs %s: %d %s", dir, rr.Code, rr.Body.String())
		}
		var body struct {
			IsEmpty bool      `json:"isEmpty"`
			Entries []fsEntry `json:"entries"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.IsEmpty, body.Entries
	}

	filesEmpty, filesRows := listing(filesOnly)
	if filesEmpty {
		t.Error("isEmpty = true for a folder holding README.txt: the picker would offer Create Project Here on a folder the create must refuse")
	}
	for _, e := range filesRows {
		if e.Name != ".." {
			t.Errorf("directories-only listing leaked %q", e.Name)
		}
	}
	if emptyEmpty, _ := listing(empty); !emptyEmpty {
		t.Error("isEmpty = false for a folder with nothing in it: the picker would hide Create Project Here")
	}

	initRepo := func(dir string) *httptest.ResponseRecorder {
		t.Helper()
		req := testRequest(http.MethodPost, "/api/projects", map[string]any{"path": dir, "init_repo": true})
		withAuthCSRF(req, cookie, csrf)
		return testResponse(t, s, req)
	}
	if rr := initRepo(filesOnly); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "is not empty") {
		t.Errorf("init_repo create on the files-only folder = %d %s, want 400 naming the emptiness refusal", rr.Code, rr.Body.String())
	}
	if rr := initRepo(empty); rr.Code != http.StatusCreated {
		t.Errorf("init_repo create on the empty folder = %d %s, want 201", rr.Code, rr.Body.String())
	}
}

// TestFSInitGitRejectsPathOutsideProject keeps POST /api/fs/init-git inside the project and the workspace,
// like every other fs endpoint.
func TestFSInitGitRejectsPathOutsideProject(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	base := t.TempDir()
	projDir := filepath.Join(base, "project")
	outside := filepath.Join(base, "elsewhere")
	for _, d := range []string{projDir, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.CreateProject(&types.Project{ID: "fs-initgit", Name: "FS InitGit Project", Path: projDir}); err != nil {
		t.Fatal(err)
	}

	initGit := func(path string) *httptest.ResponseRecorder {
		req := testRequest(http.MethodPost, "/api/fs/init-git?project=fs-initgit", map[string]string{"path": path})
		withAuthCSRF(req, cookie, csrf)
		return testResponse(t, s, req)
	}

	if rr := initGit(outside); rr.Code != http.StatusBadRequest {
		t.Fatalf("init-git outside the project: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if git.IsGitRepo(outside) {
		t.Error("git init ran outside the project root")
	}

	// A symlink inside the project that leads outside is rejected as well.
	link := filepath.Join(projDir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if rr := initGit(link); rr.Code != http.StatusBadRequest {
		t.Fatalf("init-git through a symlink: expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if git.IsGitRepo(outside) {
		t.Error("git init escaped through a symlink")
	}

	// The in-project flow keeps working.
	stampTestIdentity(t, "Test Author", "test@example.com")
	sub := filepath.Join(projDir, "subdir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if rr := initGit(sub); rr.Code != http.StatusOK {
		t.Fatalf("in-project init-git broken: %d %s", rr.Code, rr.Body.String())
	}
	if !git.IsGitRepo(sub) {
		t.Error("in-project git init did not create a repository")
	}
}

// --- Listing badges and search matching --------------------------------------

// TestFSListGitBadge answers the per-entry repository badge without a `git rev-parse` per entry. An entry
// qualifies when the listed directory is inside a repository (rev-parse walks up, so that covers every
// entry) or carries a .git of its own — a nested repository or a linked worktree.
func TestFSListGitBadge(t *testing.T) {
	s := testServer(t)
	base := t.TempDir()

	// A directory that is NOT a repository, holding a plain subdirectory and a
	// nested repository.
	plain := filepath.Join(base, "workspace")
	nested := filepath.Join(plain, "nested")
	inside := filepath.Join(plain, "plaindir")
	for _, d := range []string{nested, inside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A real repository, whose ordinary subdirectory still reads as being
	// inside one.
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{nested, repo} {
		if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v: %s", dir, err, out)
		}
	}
	for _, p := range []struct{ id, name, path string }{
		{"fs-badge-plain", "FS Badge Plain", plain},
		{"fs-badge-repo", "FS Badge Repo", repo},
	} {
		if err := s.store.CreateProject(&types.Project{ID: p.id, Name: p.name, Path: p.path}); err != nil {
			t.Fatal(err)
		}
	}

	// list returns the badge for the listed directory itself under the "" key.
	list := func(projectID, path string) map[string]bool {
		t.Helper()
		isGit, rows := fsListing(t, s, projectID, path)
		badges := map[string]bool{"": isGit}
		for name, row := range rows {
			badges[name] = row.isGitRepo
		}
		return badges
	}

	badges := list("fs-badge-plain", plain)
	if badges[""] {
		t.Error("a plain directory reported as a repository")
	}
	if !badges["nested"] {
		t.Error("nested repository not badged — carrying a .git must count")
	}
	if badges["plaindir"] {
		t.Error("a plain subdirectory of a non-repository was badged")
	}

	badges = list("fs-badge-repo", repo)
	if !badges[""] {
		t.Error("repository root not badged")
	}
	if !badges["internal"] {
		t.Error("a subdirectory inside a repository must stay badged (rev-parse walks up)")
	}
}
