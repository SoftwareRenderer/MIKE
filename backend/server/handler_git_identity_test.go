package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// TestGitIdentityAvailable covers the identity question the initialize-repository request answers
// before it writes anything. Each subtest sets the commit identity itself and points HOME at an
// empty directory, so the person running the test cannot answer through their own global git
// config.
func TestGitIdentityAvailable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	t.Run("the identity stamped at boot answers", func(t *testing.T) {
		stampTestIdentity(t, "Stamped Person", "stamped@example.com")
		name, email := resolveGitIdentity()
		if name != "Stamped Person" || email != "stamped@example.com" {
			t.Errorf("got %q <%q>, want the identity the boot stamped", name, email)
		}
	})

	t.Run("one stamped half survives the global config lookup", func(t *testing.T) {
		stampTestIdentity(t, "Stamped Person", "")
		if name, _ := resolveGitIdentity(); name != "Stamped Person" {
			t.Errorf("name=%q, want the unset email to leave the stamped name alone", name)
		}
	})

	t.Run("nothing configured answers nothing", func(t *testing.T) {
		stampTestIdentity(t, "", "")
		if name, email := resolveGitIdentity(); name != "" || email != "" {
			t.Errorf("got %q <%q>, want the empty pair the caller refuses on", name, email)
		}
	})
}

// TestHandleFSInitGitNeedsAnIdentity covers the identity check that runs before a repository is
// created, because otherwise the request would leave behind a repository that cannot be committed
// to.
func TestHandleFSInitGitNeedsAnIdentity(t *testing.T) {
	s := testServer(t)
	t.Setenv("HOME", t.TempDir())

	t.Run("succeeds with the identity the boot stamped", func(t *testing.T) {
		stampTestIdentity(t, "Test Author", "test@example.com")

		tmpDir := t.TempDir()
		req := testRequest(http.MethodPost, "/api/fs/init-git", map[string]string{"path": tmpDir})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		if _, err := os.Stat(filepath.Join(tmpDir, ".git")); os.IsNotExist(err) {
			t.Fatal("expected .git directory to exist")
		}
	})

	t.Run("refuses when nothing names an identity", func(t *testing.T) {
		stampTestIdentity(t, "", "")

		tmpDir := t.TempDir()
		req := testRequest(http.MethodPost, "/api/fs/init-git", map[string]string{"path": tmpDir})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)

		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "user.name") && !strings.Contains(rr.Body.String(), "user.email") {
			t.Fatalf("expected identity error, got: %s", rr.Body.String())
		}
		if _, err := os.Stat(filepath.Join(tmpDir, ".git")); err == nil {
			t.Fatal("a refused init left a repository behind")
		}
	})
}

func TestHandleStatus_IncludesAuthorInfo(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	project := &types.Project{
		ID:   "test-status-author",
		Name: "Status Author Test",
		Path: tmpDir,
	}
	s.store.CreateProject(project)

	initGitRepo(t, tmpDir)

	req := testRequest("GET", "/api/projects/test-status-author/git/status", nil)
	cookie, csrfToken := loginTestCSRF(t, s)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("git status: %d %s", rr.Code, rr.Body.String())
	}

	result := mustJSON[map[string]any](t, rr.Body)

	authorName, okName := result["authorName"].(string)
	authorEmail, okEmail := result["authorEmail"].(string)

	if !okName || authorName == "" {
		t.Fatalf("expected author_name in response, got: %v", result["author_name"])
	}
	if !okEmail || authorEmail == "" {
		t.Fatalf("expected author_email in response, got: %v", result["author_email"])
	}

	if authorName != "Test" {
		t.Fatalf("expected author_name 'Test', got '%s'", authorName)
	}
	if authorEmail != "test@test.com" {
		t.Fatalf("expected author_email 'test@test.com', got '%s'", authorEmail)
	}
}

// TestHandleStatus_ReportsTheStampedIdentity covers a server configured with an identity and a
// project that sets none of its own: the git status response has to name the configured person,
// because that is who the commit will belong to.
func TestHandleStatus_ReportsTheStampedIdentity(t *testing.T) {
	s := testServer(t)
	t.Setenv("HOME", t.TempDir())
	stampTestIdentity(t, "Compose User", "compose@example.com")

	tmpDir := t.TempDir()
	testgit.Init(t, tmpDir)
	s.store.CreateProject(&types.Project{ID: "stamped-author", Name: "Stamped Author", Path: tmpDir})

	req := testRequest("GET", "/api/projects/stamped-author/git/status", nil)
	cookie, csrfToken := loginTestCSRF(t, s)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("git status: %d %s", rr.Code, rr.Body.String())
	}

	result := mustJSON[map[string]any](t, rr.Body)
	if result["authorName"] != "Compose User" || result["authorEmail"] != "compose@example.com" {
		t.Errorf("got %v <%v>, want the identity the environment named", result["authorName"], result["authorEmail"])
	}
}
