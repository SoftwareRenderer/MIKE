package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// --- token minting -------------------------------------------------------------

// previewTokenPattern is the only shape a preview token may take: 16 random bytes as lowercase hex. A
// time-derived or short token is guessable, which would expose the doc and every sibling under its asset
// root.
var previewTokenPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestPreviewToken_Minting(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		token, err := newPreviewToken()
		if err != nil {
			t.Fatalf("newPreviewToken: %v", err)
		}
		if !previewTokenPattern.MatchString(token) {
			t.Fatalf("token %q must match ^[0-9a-f]{32}$", token)
		}
		if seen[token] {
			t.Fatalf("token %q repeated — entropy is not random", token)
		}
		seen[token] = true
	}

	// End-to-end: the served token carries the same shape.
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{"content": "<html></html>"})
	if !previewTokenPattern.MatchString(token) {
		t.Fatalf("served token %q must match ^[0-9a-f]{32}$", token)
	}
}

// failingReader is the previewRand test seam: an entropy source that always fails.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("entropy source unavailable") }

// TestPreviewToken_MintFailureIsFatal fails the request when the entropy source fails: a time-derived
// token is never minted, stored, or served.
func TestPreviewToken_MintFailureIsFatal(t *testing.T) {
	oldRand := previewRand
	previewRand = failingReader{}
	t.Cleanup(func() { previewRand = oldRand })

	// Store level: put reports an error and registers nothing.
	ps := newPreviewStore()
	token, err := ps.put("<html></html>", "index.html", "", "", previewNoScript)
	if err == nil {
		t.Fatalf("expected put to fail when the entropy source fails, got token %q", token)
	}
	if token != "" {
		t.Fatalf("no token may be returned on mint failure, got %q", token)
	}
	ps.mu.Lock()
	stored := len(ps.docs)
	ps.mu.Unlock()
	if stored != 0 {
		t.Fatalf("no document may be registered on mint failure, got %d", stored)
	}

	// Handler level: POST /api/preview answers 500 with an empty store.
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest("POST", "/api/preview", map[string]any{"content": "<html></html>"})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when the token cannot be minted, got %d %s", rr.Code, rr.Body.String())
	}
	s.previewStore.mu.Lock()
	served := len(s.previewStore.docs)
	s.previewStore.mu.Unlock()
	if served != 0 {
		t.Fatalf("expected an empty preview store after a mint failure, got %d docs", served)
	}
}

// --- helpers -------------------------------------------------------------------

func previewTestProject(t *testing.T, s *Server) (projectID, dir string) {
	t.Helper()
	dir = t.TempDir()
	initGitRepo(t, dir)
	return createProjectRow(t, s, "preview-project", dir), dir
}

// servePreview POSTs /api/preview and returns the token.
func servePreview(t *testing.T, s *Server, cookie, csrfToken string, body map[string]any) (token, url string) {
	t.Helper()
	req := testRequest("POST", "/api/preview", body)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/preview: %d %s", rr.Code, rr.Body.String())
	}
	res := mustJSON[map[string]any](t, rr.Body)
	return res["token"].(string), res["url"].(string)
}

// getPreview sends an unauthenticated GET. A preview iframe never sends a session.
func getPreview(t *testing.T, s *Server, target string) *httptest.ResponseRecorder {
	return getPreviewWithHeaders(t, s, target, nil)
}

func getPreviewWithHeaders(t *testing.T, s *Server, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://localhost"+target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	handler := s.CORSMiddleware(s.SessionMiddleware(s.CSRFMiddleware(CompressMiddleware(s.mux))))
	handler.ServeHTTP(rr, req)
	return rr
}

// getPreviewFollowing follows up to 3 redirects, for example a missing trailing slash.
func getPreviewFollowing(t *testing.T, s *Server, target string) *httptest.ResponseRecorder {
	t.Helper()
	rr := getPreview(t, s, target)
	for i := 0; (rr.Code == http.StatusFound || rr.Code == http.StatusMovedPermanently) && i < 3; i++ {
		rr = getPreview(t, s, rr.Header().Get("Location"))
	}
	return rr
}

// --- auth -------------------------------------------------------------------

// TestPreviewRoutesAreGuardedByVerbAndSession guards one preview surface with two rules, and the verb
// rather than the prefix decides the public half: an opaque-origin frame cannot send a session cookie, so
// GET and HEAD under /api/preview/ answer on the token alone. Everything else under that prefix,
// including its DELETE, stays session-authed, as does the watchdog record beside the tree.
func TestPreviewRoutesAreGuardedByVerbAndSession(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)

	cases := []struct {
		name    string
		method  string
		path    string
		session bool
		csrf    bool
		want    int
	}{
		{"serve with no session", http.MethodPost, "/api/preview", false, false, http.StatusUnauthorized},
		{"serve with a session and no CSRF token", http.MethodPost, "/api/preview", true, false, http.StatusForbidden},
		{"serve with a verb it never registered", http.MethodPut, "/api/preview", true, true, http.StatusMethodNotAllowed},
		{"release with no session", http.MethodDelete, "/api/preview/some-token", false, false, http.StatusUnauthorized},
		{"the nav record with no session", http.MethodGet, "/api/preview-nav/some-token", false, false, http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(tc.method, tc.path, map[string]any{"content": "<html></html>"})
			if tc.session {
				withAuth(req, cookie)
			}
			if tc.csrf {
				req.Header.Set("X-CSRF-Token", csrfToken)
			}
			if rr := testResponse(t, s, req); rr.Code != tc.want {
				t.Fatalf("%s %s: got %d, want %d (%s)", tc.method, tc.path, rr.Code, tc.want, rr.Body.String())
			}
		})
	}
}

// --- serve + doc -------------------------------------------------------------

func TestPreviewServesDocWithoutSession(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	html := "<!DOCTYPE html><html><body><h1>hi</h1></body></html>"
	token, url := servePreview(t, s, cookie, csrfToken, map[string]any{"content": html})

	if !strings.HasPrefix(url, "/api/preview/"+token+"/") {
		t.Fatalf("unexpected url %q (want /api/preview/%s/)", url, token)
	}
	if !previewTokenPattern.MatchString(token) {
		t.Fatalf("token %q is not a 128-bit hex bearer", token)
	}

	rr := getPreview(t, s, "/api/preview/"+token+"/")
	if rr.Code != http.StatusOK {
		t.Fatalf("doc GET: expected 200, got %d %s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html…", ct)
	}
	// With no posture asked, the doc carries the no-script policy.
	csp := rr.Header().Get("Content-Security-Policy")
	if csp != previewDocCSPNoScript {
		t.Errorf("default doc must carry the no-script CSP, got:\n%s", csp)
	}
	if strings.Contains(csp, "frame-ancestors") {
		t.Errorf("preview doc must be frameable (no frame-ancestors), got:\n%s", csp)
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if body := rr.Body.String(); body != html {
		t.Errorf("body = %q, want %q", body, html)
	}
}

func TestPreviewServe_PathOutsideProjectRejected(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, _ := previewTestProject(t, s)
	req := testRequest("POST", "/api/preview", map[string]any{
		"content": "<html></html>",
		"project": projectID,
		"path":    "/etc/passwd",
	})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path outside project, got %d %s", rr.Code, rr.Body.String())
	}
}

// --- lifecycle ----------------------------------------------------------------

// TestPreviewMaxAge_ReadsCannotRenewADoc refreshes the idle TTL on every read, and a read costs only the
// URL, so a stolen token lives as long as whoever holds it keeps asking. The absolute cap is what ends
// that.
func TestPreviewMaxAge_ReadsCannotRenewADoc(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.WriteFile(filepath.Join(dir, "style.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	serve := func() string {
		tok, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
			"content": "<html></html>", "project": projectID, "path": "page.html",
		})
		// Both docs are already overdue on the idle rule, well inside the absolute cap.
		s.previewStore.mu.Lock()
		s.previewStore.docs[tok].lastAccess = time.Now().Add(-previewTTL - time.Second)
		s.previewStore.mu.Unlock()
		return tok
	}
	serves := func(tok string) bool {
		s.previewStore.sweep(time.Now())
		s.previewStore.mu.Lock()
		defer s.previewStore.mu.Unlock()
		d, ok := s.previewStore.docs[tok]
		return ok && !d.expired
	}

	read, idle := serve(), serve()
	getPreview(t, s, "/api/preview/"+read+"/style.css") // the holder renews it
	if !serves(read) {
		t.Fatal("a doc the holder read was swept — the read no longer renews the idle TTL, so this test's premise is gone")
	}
	if serves(idle) {
		t.Fatal("an idle doc survived the idle rule")
	}

	// Both are past the absolute cap, so the read does not save the doc this time.
	s.previewStore.mu.Lock()
	if d, ok := s.previewStore.docs[read]; ok {
		d.createdAt = time.Now().Add(-previewMaxAge - time.Second)
	}
	s.previewStore.mu.Unlock()
	getPreview(t, s, "/api/preview/"+read+"/style.css")
	if serves(read) {
		t.Error("a read renewed a doc past previewMaxAge — a leaked token stays readable for as long as it is used")
	}
}

// TestPreviewExpiredToken_AnswersExpiredNotNotFound answers an expired token apart from one never minted,
// because a caller can act on the difference: re-serve, or say the preview stopped.
func TestPreviewExpiredToken_AnswersExpiredNotNotFound(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.WriteFile(filepath.Join(dir, "style.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>", "project": projectID, "path": "page.html",
	})
	s.previewStore.mu.Lock()
	s.previewStore.docs[token].createdAt = time.Now().Add(-previewMaxAge - time.Second)
	s.previewStore.mu.Unlock()
	s.previewStore.sweep(time.Now())

	for _, target := range []string{"/api/preview/" + token + "/", "/api/preview/" + token + "/style.css"} {
		rr := getPreview(t, s, target)
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", target, rr.Code)
		}
		if body := rr.Body.String(); !strings.Contains(body, "preview expired") {
			t.Errorf("%s: %s, want the answer to say the token expired", target, body)
		}
	}

	// A token that was never minted answers with the other message.
	rr := getPreview(t, s, "/api/preview/"+strings.Repeat("e", 32)+"/")
	if body := rr.Body.String(); rr.Code != http.StatusNotFound || !strings.Contains(body, "preview not found") {
		t.Errorf("unknown token: %d %s, want 404 preview not found", rr.Code, body)
	}

	// The idle rule still retires the stub: a 404 does not renew it.
	s.previewStore.mu.Lock()
	s.previewStore.docs[token].lastAccess = time.Now().Add(-previewTTL - time.Second)
	s.previewStore.mu.Unlock()
	getPreview(t, s, "/api/preview/"+token+"/")
	s.previewStore.sweep(time.Now())
	s.previewStore.mu.Lock()
	_, stillThere := s.previewStore.docs[token]
	s.previewStore.mu.Unlock()
	if stillThere {
		t.Error("an expired stub survived a read plus the idle rule — a dead token would sit in the table for as long as anything asked for it")
	}
}

func TestPreviewCap_EvictsOldest(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	first := ""
	for i := 0; i < previewMaxLive+1; i++ {
		tok, _ := servePreview(t, s, cookie, csrfToken, map[string]any{"content": "<p>x</p>"})
		if i == 0 {
			first = tok
		}
	}
	rr := getPreview(t, s, "/api/preview/"+first+"/")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected oldest doc evicted (404), got %d", rr.Code)
	}
}

func TestPreviewDelete(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{"content": "<html></html>"})

	req := testRequest("DELETE", "/api/preview/"+token, nil)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE: expected 2xx, got %d %s", rr.Code, rr.Body.String())
	}
	rr = getPreview(t, s, "/api/preview/"+token+"/")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", rr.Code)
	}
}

// --- size limits ---------------------------------------------------------------

func TestPreviewServe_ContentTooLarge(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	big := strings.Repeat("a", previewMaxContent+1)
	req := testRequest("POST", "/api/preview", map[string]any{"content": big})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized content, got %d", rr.Code)
	}
}

// --- path resolution -------------------------------------------------------------

// TestResolveFSFilePathJailsToTheProjectAndItsWorktree decides here the asset root a preview token
// exposes: the checkout of the project plus the worktree of the task the request named, never the
// workspace dir. A relative path resolves against the worktree root, and anything that lands outside those
// roots, by name or by an absolute path elsewhere on the host, is refused rather than made readable.
func TestResolveFSFilePathJailsToTheProjectAndItsWorktree(t *testing.T) {
	cases := []struct {
		name     string
		project  string
		absolute bool // name the file by its host path rather than relative to the worktree
		path     string
		wantErr  bool
		wantDir  string // relative to the project dir; only read when the call succeeds
		wantHost string // relative to the project dir
	}{
		{name: "a nested page, named relatively", path: "nested/page.html", wantDir: "nested", wantHost: "nested/page.html"},
		{name: "the same page, named absolutely", absolute: true, path: "page.html", wantDir: ".", wantHost: "page.html"},
		{name: "a sibling's checkout", path: "../elsewhere/page.html", wantErr: true},
		{name: "a host file no project holds", path: "/etc/passwd", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			dir := t.TempDir()
			initGitRepo(t, dir)
			projectID := createTestProjectInDir(t, s, dir)
			if tc.project != "" {
				projectID = tc.project
			}
			path := tc.path
			if tc.absolute {
				path = filepath.Join(dir, tc.path)
			}

			root, got, host, err := s.resolveFSFilePath(projectID, "", path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveFSFilePath(%q) succeeded: root=%q dir=%q host=%q", path, root, got, host)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveFSFilePath(%q): %v", path, err)
			}
			if root != filepath.Clean(dir) {
				t.Errorf("worktree root = %q, want %q", root, dir)
			}
			if want := filepath.Join(filepath.Clean(dir), tc.wantDir); filepath.Clean(got) != want {
				t.Errorf("dir = %q, want %q", got, want)
			}
			if want := filepath.Join(filepath.Clean(dir), tc.wantHost); filepath.Clean(host) != want {
				t.Errorf("hostPath = %q, want %q", host, want)
			}
		})
	}

	// A call that names neither half has no root to derive, so it cannot be answered at all.
	t.Run("missing inputs", func(t *testing.T) {
		s := testServer(t)
		if _, _, _, err := s.resolveFSFilePath("", "", "page.html"); err == nil {
			t.Error("an empty project was accepted")
		}
		if _, _, _, err := s.resolveFSFilePath("some-id", "", ""); err == nil {
			t.Error("an empty path was accepted")
		}
	})
}

// TestPreviewDocDirectoryURLAndRouting answers the routes around the serve url, which is the directory of
// the doc under the token root: a root-level file has the token root as its directory, a file deeper down
// gets that subdirectory, and the token root is then the worktree root, which is the whole tree and so
// never a listing. Relative links resolve against the siblings of the doc, and `../` walks to the
// worktree root.
func TestPreviewDocDirectoryURLAndRouting(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, _ := previewTestProject(t, s)
	content := "<html><body>SERVED</body></html>"

	cases := []struct {
		name string
		path string // the previewed file, as the serve request names it
		url  string // the url the serve answers, under the token
		// rootStatus is what GET /api/preview/<token>/ answers: the doc itself for a root-level file,
		// and a 404 for a deeper one, whose directory is not the token root.
		rootStatus int
	}{
		{"a file at the worktree root", "index.html", "/", http.StatusOK},
		{"a file one directory down", "docs/page.html", "/docs/", http.StatusNotFound},
		{"a file three directories down", "a/b/c.html", "/a/b/", http.StatusNotFound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token, url := servePreview(t, s, cookie, csrfToken, map[string]any{
				"content": content, "project": projectID, "path": tc.path,
			})
			if want := "/api/preview/" + token + tc.url; url != want {
				t.Fatalf("serve url = %q, want %q", url, want)
			}

			// The doc at its directory URL.
			rr := getPreview(t, s, url)
			if rr.Code != http.StatusOK || rr.Body.String() != content {
				t.Fatalf("doc GET %s: %d %q, want 200 %q", url, rr.Code, rr.Body.String(), content)
			}
			if csp := rr.Header().Get("Content-Security-Policy"); csp != previewDocCSPNoScript {
				t.Errorf("doc CSP = %q, want the doc's posture policy", csp)
			}

			// The directory URL without its slash, and the bare token, both redirect to the directory
			// of the doc.
			for _, unslashed := range []string{strings.TrimSuffix(url, "/"), "/api/preview/" + token} {
				rr := getPreview(t, s, unslashed)
				if rr.Code != http.StatusMovedPermanently && rr.Code != http.StatusFound {
					t.Fatalf("GET %s: expected a redirect, got %d", unslashed, rr.Code)
				}
				if loc := rr.Header().Get("Location"); loc != url {
					t.Errorf("GET %s: Location = %q, want %q", unslashed, loc, url)
				}
			}
			if final := getPreviewFollowing(t, s, "/api/preview/"+token); final.Code != http.StatusOK {
				t.Errorf("after the bare-token redirect: %d, want 200", final.Code)
			}

			// The token root: the worktree root for a deeper doc, so 404 rather than a listing.
			if rr := getPreview(t, s, "/api/preview/"+token+"/"); rr.Code != tc.rootStatus {
				t.Errorf("token root GET: %d, want %d", rr.Code, tc.rootStatus)
			}
		})
	}
}

// TestPreviewServe_WorkspaceOnlyPathIsRefused refuses a path inside the workspace dir but inside neither
// the project nor the worktree of the named task.
//
// The workspace dir holds the task worktrees of every project, so the asset root is the whole reach of a
// preview token. The document itself is unauthenticated by design, because an iframe cannot carry a
// session. The checkout of the project plus the worktree of the request is the jail.
func TestPreviewServe_WorkspaceOnlyPathIsRefused(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, _ := previewTestProject(t, s)

	cfg, err := s.configStore.GetConfig()
	if err != nil || cfg.WorkspaceDir == "" {
		t.Fatalf("need a configured workspace dir, got %+v / %v", cfg.WorkspaceDir, err)
	}
	strayDir := filepath.Join(cfg.WorkspaceDir, "stray-"+randHex(4))
	if err := os.MkdirAll(strayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(strayDir, "page.html"), []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	req := testRequest("POST", "/api/preview", map[string]any{
		"content": "<html></html>", "project": projectID, "path": filepath.Join(strayDir, "page.html"),
	})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code == http.StatusOK {
		t.Fatalf("a path outside the project and its worktree was served: %s", rr.Body.String())
	}

	// The checkout of the project still serves, so this is the jail and not a broken resolver.
	if err := os.WriteFile(filepath.Join(strayDir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	token, url := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>", "project": projectID, "path": "index.html",
	})
	if url != "/api/preview/"+token+"/" {
		t.Fatalf("project-root preview url = %q, want the token root", url)
	}
}

// TestPreviewSelfReference_ServesServedContent answers the name of the served file with the content that
// was served, which may be unsaved, and never with the bytes on disk. It covers a doc at the worktree root
// and one deeper down, whose self name carries its directory as well.
func TestPreviewSelfReference_ServesServedContent(t *testing.T) {
	s := testServer(t)
	projectID, dir := previewTestProject(t, s)
	cookie, csrfToken := loginTestCSRF(t, s)

	cases := []struct {
		name        string
		onDisk      string
		path        string
		requestPath string
	}{
		{"a doc at the worktree root", "index.html", "index.html", "index.html"},
		{"a doc in a subdirectory", "docs/page.html", "docs/page.html", "docs/page.html"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, tc.onDisk)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tc.onDisk), []byte("ON-DISK"), 0o644); err != nil {
				t.Fatal(err)
			}
			content := "<html><body>EDITED</body></html>"
			token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
				"content": content, "project": projectID, "path": tc.path,
			})
			rr := getPreview(t, s, "/api/preview/"+token+"/"+tc.requestPath)
			if rr.Code != http.StatusOK {
				t.Fatalf("self-ref GET: %d %s", rr.Code, rr.Body.String())
			}
			if body := rr.Body.String(); body != content {
				t.Errorf("body = %q, want the served content %q, not the file on disk", body, content)
			}
			if csp := rr.Header().Get("Content-Security-Policy"); csp != previewDocCSPNoScript {
				t.Errorf("self-ref doc must carry the preview CSP, got %q", csp)
			}
		})
	}
}

// createTestProjectInDir is like createTestProject, in a directory the caller chooses.
func createTestProjectInDir(t *testing.T, s *Server, dir string) string {
	t.Helper()
	return createProjectRow(t, s, "preview-project-"+randHex(4), dir)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- root-relative rewrite ---------------------------------------------------

var rewriteTestRoot = "/api/preview/" + strings.Repeat("a", 32) + "/"
