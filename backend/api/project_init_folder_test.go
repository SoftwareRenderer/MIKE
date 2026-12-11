package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/store"
	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// Only the create path that writes a project's folder itself may stamp the row `initialized`, and only
// that stamp lets a deletion remove the folder.

// setCommitIdentity sets the identity the first commit is authored as, and restores the server's own
// afterwards.
func setCommitIdentity(t *testing.T) {
	t.Helper()
	origName, origEmail := git.AuthorIdentity()
	t.Cleanup(func() { git.SetAuthorIdentity(origName, origEmail) })
	git.SetAuthorIdentity("MIKE Operator", "operator@example.invalid")
}

func postCreate(t *testing.T, h *ProjectHandler, req types.CreateProjectRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(req)
	httpReq := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(string(body)))
	httpReq.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.HandleCreate(rr, httpReq)
	return rr
}

// sandboxedInit is a create request for a folder this server writes.
func sandboxedInit(path string) types.CreateProjectRequest {
	isolation := true
	return types.CreateProjectRequest{Path: path, InitRepo: true, SandboxEnabled: true, SandboxNetworkIsolation: &isolation}
}

// createOneProject posts a create and returns the stored row, failing the test when the server refused.
func createOneProject(t *testing.T, h *ProjectHandler, st *store.Store, req types.CreateProjectRequest) *types.Project {
	t.Helper()
	rr := postCreate(t, h, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rr.Code, rr.Body.String())
	}
	var created types.Project
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	stored, err := st.GetProject(created.ID)
	if err != nil {
		t.Fatalf("read the row back: %v", err)
	}
	return stored
}

func TestCreateProjectFolderWritesTheRepositoryAndItsGrant(t *testing.T) {
	setCommitIdentity(t)
	h, _, st := testProjectHandlerWithStore(t)
	target := filepath.Join(t.TempDir(), "fresh-repo")

	stored := createOneProject(t, h, st, sandboxedInit(target))

	if !stored.Initialized {
		t.Error("the folder this server wrote was stored without the init grant")
	}
	if stored.Cloned {
		t.Error("a folder this server initialized was stored as cloned")
	}
	if !git.IsGitRepo(target) {
		t.Fatal("the create path wrote no repository")
	}
	if _, err := os.Stat(filepath.Join(target, git.ReadmeName)); err != nil {
		t.Errorf("the README this server writes is missing: %v", err)
	}
	if got := testgit.GitOutput(t, target, "rev-list", "--count", "HEAD"); got != "1" {
		t.Errorf("the new repository holds %s commits, want the one this server wrote", got)
	}
	if got := testgit.GitOutput(t, target, "log", "-1", "--format=%s"); got != git.InitialCommitMessage {
		t.Errorf("the first commit's subject = %q, want %q", got, git.InitialCommitMessage)
	}
}

// The Remove dialog asks about the folder only from what the row answered, so the grant is on the wire too.
func TestCreateProjectFolderAnswersWithItsGrant(t *testing.T) {
	setCommitIdentity(t)
	h, _, _ := testProjectHandlerWithStore(t)

	rr := postCreate(t, h, sandboxedInit(filepath.Join(t.TempDir(), "answered-repo")))
	if !strings.Contains(rr.Body.String(), `"initialized":true`) {
		t.Errorf("the created project answered without its grant: %s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `"cloned"`) {
		t.Errorf("a folder this server never cloned answered as a clone: %s", rr.Body.String())
	}
}

// A folder the person made and left empty holds no file of theirs, so this server may write it and delete
// it again.
func TestCreateProjectFolderGrantsAnEmptyFolderThatAlreadyExists(t *testing.T) {
	setCommitIdentity(t)
	h, _, st := testProjectHandlerWithStore(t)
	target := filepath.Join(t.TempDir(), "empty-repo")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if stored := createOneProject(t, h, st, sandboxedInit(target)); !stored.Initialized {
		t.Error("the folder this server initialized was stored without the grant")
	}
}

func TestCreateProjectFolderRefusesAFolderItDidNotWrite(t *testing.T) {
	h, _, st := testProjectHandlerWithStore(t)
	target := filepath.Join(t.TempDir(), "person-repo")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	theirs := filepath.Join(target, "notes.txt")
	if err := os.WriteFile(theirs, []byte("the person's own\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	rr := postCreate(t, h, sandboxedInit(target))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create over the person's files = %d: %s, want 400", rr.Code, rr.Body.String())
	}
	if out, err := os.ReadFile(theirs); err != nil || string(out) != "the person's own\n" {
		t.Errorf("the person's file did not survive the refused create: %q %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); !os.IsNotExist(err) {
		t.Error("the refused create wrote a repository into the person's folder")
	}
	if rows, _ := st.ListProjects(); len(rows) != 1 {
		t.Errorf("the refused create left a project row: %d rows, want the fixture's 1", len(rows))
	}
}

func TestCreateProjectFolderRefusesALinkAtThePath(t *testing.T) {
	h, _, _ := testProjectHandlerWithStore(t)
	real := filepath.Join(t.TempDir(), "real-folder")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	link := filepath.Join(t.TempDir(), "linkname")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	rr := postCreate(t, h, sandboxedInit(link))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create at a link = %d: %s, want 400", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(real, git.ReadmeName)); !os.IsNotExist(err) {
		t.Error("the create wrote into the folder the link pointed at")
	}
}

func TestCreateProjectFolderRefusesAFileAtThePath(t *testing.T) {
	h, _, _ := testProjectHandlerWithStore(t)
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	rr := postCreate(t, h, sandboxedInit(file))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create at a file = %d: %s, want 400", rr.Code, rr.Body.String())
	}
	if out, err := os.ReadFile(file); err != nil || string(out) != "x" {
		t.Errorf("the file did not survive the refused create: %q %v", out, err)
	}
}

func TestCreateProjectFolderRefusesAnExistingRepository(t *testing.T) {
	h, _, _ := testProjectHandlerWithStore(t)
	repo := testgit.Repo(t)

	rr := postCreate(t, h, sandboxedInit(repo))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create over a repository = %d: %s, want 400", rr.Code, rr.Body.String())
	}
	if got := testgit.GitOutput(t, repo, "rev-list", "--count", "HEAD"); got != "1" {
		t.Errorf("the refused create rewrote the person's history: %s commits", got)
	}
}

func TestCreateProjectFolderRefusesAPathOutsideTheJail(t *testing.T) {
	h, _, _ := testProjectHandlerWithStore(t)
	inside := t.TempDir()
	t.Setenv("HOME", inside)
	h.hostRoot = fsutil.NewHostRoot(false, inside)
	target := filepath.Join(t.TempDir(), "outside-repo")

	rr := postCreate(t, h, sandboxedInit(target))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("create outside the jail = %d: %s, want 403", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("the refused create wrote a folder outside the jail")
	}
}

// With no identity the first commit cannot be written, and a create that cannot finish leaves no folder.
func TestCreateProjectFolderWithoutTheGitIdentityLeavesNoFolder(t *testing.T) {
	origName, origEmail := git.AuthorIdentity()
	t.Cleanup(func() { git.SetAuthorIdentity(origName, origEmail) })
	git.SetAuthorIdentity("", "")
	h, _, st := testProjectHandlerWithStore(t)
	target := filepath.Join(t.TempDir(), "no-identity-repo")

	// Nothing may name the identity: neither the server's pair nor any git config level.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-such-config"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "no-such-system-config"))

	rr := postCreate(t, h, sandboxedInit(target))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create with no identity = %d: %s, want 400", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "user.name") {
		t.Errorf("the refusal does not name what is missing: %s", rr.Body.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("the refused create left a folder standing")
	}
	if rows, _ := st.ListProjects(); len(rows) != 1 {
		t.Errorf("the refused create left a project row: %d rows", len(rows))
	}
}

// A refusal after the write removes the folder this server created, so a retry starts where the first
// attempt did. Here the row is refused by the sandbox gate, which the fixture leaves closed.
func TestCreateProjectFolderRefusedByTheRowRemovesTheFolderItCreated(t *testing.T) {
	setCommitIdentity(t)
	h, _, st := testProjectHandlerWithStore(t)
	target := filepath.Join(t.TempDir(), "refused-repo")

	rr := postCreate(t, h, types.CreateProjectRequest{Path: target, InitRepo: true})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("create with the sandbox gate closed = %d: %s, want 403", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("the folder this server created survived the refusal: %v", err)
	}
	if rows, _ := st.ListProjects(); len(rows) != 1 {
		t.Errorf("the refused create left a project row: %d rows", len(rows))
	}
}

// The same refusal leaves a folder the person made, and leaves it empty.
func TestCreateProjectFolderRefusedByTheRowLeavesThePersonsFolder(t *testing.T) {
	setCommitIdentity(t)
	h, _, _ := testProjectHandlerWithStore(t)
	target := filepath.Join(t.TempDir(), "persons-empty-folder")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	rr := postCreate(t, h, types.CreateProjectRequest{Path: target, InitRepo: true})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("create with the sandbox gate closed = %d: %s, want 403", rr.Code, rr.Body.String())
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatalf("read the folder back: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("the refused create left %v in the person's folder", entries)
	}
}

func TestCreateProjectFolderRefusesGitURLTogether(t *testing.T) {
	h, _, _ := testProjectHandlerWithStore(t)
	req := sandboxedInit(filepath.Join(t.TempDir(), "both-repo"))
	req.GitURL = "https://example.invalid/repo.git"

	rr := postCreate(t, h, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create asking for both = %d: %s, want 400", rr.Code, rr.Body.String())
	}
}

func TestProjectDeleteTakesTheFolderItInitialized(t *testing.T) {
	h, _, st := testProjectHandlerWithStore(t)
	dir := filepath.Join(t.TempDir(), "init")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir folder: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, git.ReadmeName), []byte("# init\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := st.CreateProject(&types.Project{ID: "init-proj", Name: "init", Path: dir, Initialized: true}); err != nil {
		t.Fatalf("create project row: %v", err)
	}

	if rr := deleteProjectGivingUpFolder(t, h, "init-proj", "init"); rr.Code != http.StatusNoContent {
		t.Fatalf("delete = %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the folder this server initialized survived the delete it was named into (%v)", err)
	}
	if _, err := st.GetProject("init-proj"); err == nil {
		t.Error("the row survived the delete")
	}
}
