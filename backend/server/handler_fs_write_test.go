package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/types"
)

func TestHandleFSWrite(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	project := &types.Project{
		ID:   "test-project-write",
		Name: "FS Write Test",
		Path: tmpDir,
	}
	if err := s.store.CreateProject(project); err != nil {
		t.Fatal(err)
	}

	t.Run("writes file content", func(t *testing.T) {
		filePath := filepath.Join(tmpDir, "test.txt")
		content := "hello world\nline two\n"

		req := testRequest(http.MethodPost, "/api/fs/write?project=test-project-write", map[string]string{
			"path":    filePath,
			"content": content,
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		if result["status"] != "written" {
			t.Fatalf("expected status=written, got %v", result["status"])
		}

		data, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("read file: %v", err)
		}
		if string(data) != content {
			t.Fatalf("expected %q, got %q", content, string(data))
		}
	})

	t.Run("creates parent directories", func(t *testing.T) {
		filePath := filepath.Join(tmpDir, "a", "b", "c", "test.txt")
		content := "nested content"

		req := testRequest(http.MethodPost, "/api/fs/write?project=test-project-write", map[string]string{
			"path":    filePath,
			"content": content,
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		data, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("read file: %v", err)
		}
		if string(data) != content {
			t.Fatalf("expected %q, got %q", content, string(data))
		}
	})

	t.Run("rejects missing path", func(t *testing.T) {
		req := testRequest(http.MethodPost, "/api/fs/write?project=test-project-write", map[string]string{
			"path":    "",
			"content": "test",
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)

		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects method other than POST", func(t *testing.T) {
		tmpDir := t.TempDir()
		filePath := filepath.Join(tmpDir, "test.txt")

		req := testRequest(http.MethodGet, "/api/fs/write?path="+filePath+"&project=test-project-write", nil)
		cookie := loginTest(t, s)
		withAuth(req, cookie)
		rr := testResponse(t, s, req)

		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("expected 405, got %d", rr.Code)
		}
	})

	t.Run("rejects files larger than 1MB", func(t *testing.T) {
		filePath := filepath.Join(tmpDir, "large.txt")
		largeContent := strings.Repeat("x", 1_000_001)

		req := testRequest(http.MethodPost, "/api/fs/write?project=test-project-write", map[string]string{
			"path":    filePath,
			"content": largeContent,
		})
		cookie, csrfToken := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)

		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413, got %d: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestHandleFSPathValidation(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	project := &types.Project{
		ID:   "test-project-fs",
		Name: "FS Test Project",
		Path: tmpDir,
	}
	if err := s.store.CreateProject(project); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(tmpDir, "allowed.txt"), "ok")

	cookie, csrfToken := loginTestCSRF(t, s)

	t.Run("allows file within project root", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/read?path=allowed.txt&project=test-project-fs", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects file outside project root", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/read?path=/etc/passwd&project=test-project-fs", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects path traversal via ..", func(t *testing.T) {
		// The name is repository-relative, so a walk out of the project is refused by the shape rule
		// before any tree is named — the same answer as an absolute path, and neither reaches a path.
		req := testRequest(http.MethodGet, "/api/fs/read?path=../../../etc/passwd&project=test-project-fs", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("allows write within project root", func(t *testing.T) {
		req := testRequest(http.MethodPost, "/api/fs/write?project=test-project-fs", map[string]string{
			"path":    filepath.Join(tmpDir, "new-file.txt"),
			"content": "hello",
		})
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects write outside project root", func(t *testing.T) {
		req := testRequest(http.MethodPost, "/api/fs/write?project=test-project-fs", map[string]string{
			"path":    "/tmp/escape.txt",
			"content": "escaped",
		})
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("allows fs listing within project root", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs?path="+tmpDir+"&files=1&project=test-project-fs", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects fs listing outside project root", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs?path=/tmp&files=1&project=test-project-fs", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("requires project param", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/read?path="+filepath.Join(tmpDir, "allowed.txt"), nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})
}
