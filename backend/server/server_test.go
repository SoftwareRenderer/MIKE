package server

import (
	"bytes"
	stdtls "crypto/tls"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"mike/backend/git"
	"mike/backend/startup"
	"mike/backend/testutil/testgit"
	"mike/backend/tls"
)

// testServer is the one place the suite builds a server, on a temporary database that t.Cleanup
// removes. It receives a resolved configuration, never an environment, so one test cannot change what
// another test's server does. mutate is how a test asks for a different decision (see testServerWith).
func testServer(t *testing.T) *Server {
	t.Helper()
	return testServerWith(t, nil)
}

// fileExecutable answers whether a path is the regular executable file a test means to run.
func fileExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable file", path)
	}
	return nil
}

// fileLimit is the ceiling this server moves a file at, so a test builds one byte over what is enforced.
func fileLimit(s *Server) int64 { return s.settings.FileSizeLimitBytes() }

// testServerWith builds a server with one test's change to the resolved configuration. The mutate hook
// is how a test pins a decision that would otherwise come from the environment: a refusal test asks
// for DangerZone=false, a jail test for AllowRootFS=false, a proxy test for TrustProxy=true.
func testServerWith(t *testing.T, mutate func(*startup.Config)) *Server {
	t.Helper()
	return testServerWithAssets(t, testAssets(), mutate)
}

// testAssets is the frontend a test server serves: a stamped document, one hashed asset, and the worker's
// own companion script, which a test asks for with no session to present.
func testAssets() fs.FS {
	return fstest.MapFS{
		"index.html":             &fstest.MapFile{Data: []byte(`<!doctype html><html><head><script nonce="{{.Nonce}}"></script></head><body>board</body></html>`)},
		"assets/app-12345678.js": &fstest.MapFile{Data: []byte(`console.log("app")`)},
		"sw-notifications.js":    &fstest.MapFile{Data: []byte(`self.addEventListener("notificationclick", () => {})`)},
	}
}

// testServerWithAssets is testServerWith with the frontend under the test's control too.
func testServerWithAssets(t *testing.T, assets fs.FS, mutate func(*startup.Config)) *Server {
	t.Helper()
	dir := t.TempDir()
	worktreesDir := filepath.Join(dir, "worktrees")
	if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
		t.Fatalf("create worktrees dir: %v", err)
	}

	// Absolute path, because the test CWD is backend/server/, not the project root: the bridge binary
	// sits beside the source tree, not beside the temporary test executable.
	agentPath, _ := filepath.Abs("../../sandbox/sandbox-bridge")

	cfg := startup.Config{
		Port:    0,
		Listen:  "127.0.0.1",
		Addr:    ":0",
		DataDir: dir,
		DBPath:  filepath.Join(dir, "test.db"),
		// Every fixture here is a t.TempDir() directory under /tmp, outside the jail, so the suite
		// runs widened; a test that pins the jailed behaviour asks for AllowRootFS=false.
		AllowRootFS:       true,
		DangerZone:        true,
		WorktreesOverride: worktreesDir,
		EncryptionKey:     "test-encryption-key",
		AgentPath:         agentPath,
		// Left false on purpose, and named rather than omitted: the boot sweep deletes every stale
		// kanban-* container family, which is a host-wide delete and not a test server's to run.
		SweepStaleContainersAtBoot: false,
		// Login rate limiting stays on but is effectively unlimited: 0 and any unparsable value do not
		// disable it, and tests make many rapid login attempts that would hit the 5/minute default. A
		// rate-limit test lowers it deliberately.
		LoginRateLimit: 100000,
	}
	if mutate != nil {
		mutate(&cfg)
	}

	s, err := NewServer(cfg, testTLSConfig(t, dir), assets, nil)
	if err != nil {
		t.Fatalf("create test server: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	return s
}

// testTLSConfig is the certificate pair main.go builds, generated into the test's own data directory.
// A server is never wired without one, so no test can read a nil config as "serve plainly".
func testTLSConfig(t *testing.T, dataDir string) *tls.Config {
	t.Helper()
	cfg, err := tls.LoadWithCert(dataDir, "", "")
	if err != nil {
		t.Fatalf("test TLS material: %v", err)
	}
	return cfg
}

// secureRequest marks a request as arrived over TLS, which is how a browser reaches this server. The
// chain redirects a request that did not, so a test that wants the redirect says so with plainRequest.
func secureRequest(req *http.Request) *http.Request {
	req.TLS = &stdtls.ConnectionState{}
	return req
}

// plainRequest is the one request the chain is asked to answer without TLS: the redirect is what it gets.
func plainRequest(method, target string, body any) *http.Request {
	return rawRequest(method, target, body)
}

// testRequest creates an http.Request for testing, on the connection a browser uses — the suite's
// default, because this server has no plain-HTTP answer to give.
func testRequest(method, path string, body any) *http.Request {
	return secureRequest(rawRequest(method, path, body))
}

func rawRequest(method, path string, body any) *http.Request {
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// testResponse runs a request through the whole middleware chain in front of the API mux
// (CORS + Session + CSRF + Compress) — the answer a browser gets. routerResponse is the same chain
// in front of the router, for the cases where the SPA fallback is what is under test.
func testResponse(t *testing.T, s *Server, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	handler := s.CORSMiddleware(s.SessionMiddleware(s.CSRFMiddleware(CompressMiddleware(s.mux))))
	handler.ServeHTTP(rr, req)
	return rr
}

// loginTest opens a session and returns the cookie string. It goes through the session manager rather
// than the HTTP ceremony: a passkey is a browser's credential, and a test about some other route has no
// business driving one. The ceremony itself is what handler_passkey_test.go exercises.
func loginTest(t *testing.T, s *Server) string {
	t.Helper()
	cookie, _ := loginTestCSRF(t, s)
	return cookie
}

// loginTestCSRF opens a session and returns the session cookie and the CSRF token that was stored
// beside it — the two things a browser is handed when a ceremony finishes.
func loginTestCSRF(t *testing.T, s *Server) (cookie, csrfToken string) {
	t.Helper()
	_, token, csrfToken, err := s.sessionMgr.StartSession(t.Context(), "10.0.0.1", "test harness")
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	return sessionCookieName + "=" + token, csrfToken
}

// withAuth adds the session cookie to a request and hands it back, so a request can be built inside the
// expression that runs it.
func withAuth(req *http.Request, cookie string) *http.Request {
	parts := strings.Split(cookie, ";")[0]
	req.Header.Set("Cookie", strings.TrimSpace(parts))
	return req
}

// withAuthCSRF adds the session cookie and CSRF token to a request and hands it back.
func withAuthCSRF(req *http.Request, cookie, csrfToken string) *http.Request {
	withAuth(req, cookie)
	req.Header.Set("X-CSRF-Token", csrfToken)
	return req
}

// testResponseAuth logs in and runs one request against the server with auth, through the full
// middleware chain (CORS + Session + CSRF + Compress).
func testResponseAuth(t *testing.T, s *Server, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	cookie, csrfToken := loginTestCSRF(t, s)
	withAuthCSRF(req, cookie, csrfToken)
	rr := httptest.NewRecorder()
	handler := s.CORSMiddleware(s.SessionMiddleware(s.CSRFMiddleware(CompressMiddleware(s.mux))))
	handler.ServeHTTP(rr, req)
	return rr
}

// mustJSON decodes a response body into a destination struct.
func mustJSON[T any](t *testing.T, body io.Reader) T {
	t.Helper()
	var dest T
	if err := json.UnmarshalRead(body, &dest); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	return dest
}

// toAnySlice converts a nil value or a []any into []any.
func toAnySlice(v any) []any {
	if v == nil {
		return []any{}
	}
	return v.([]any)
}

// createProjectRow is the one POST /api/projects a test makes: what a person typed into the new-project
// form, answered with the row's id. A project a test needs arrives through the route, so its 201 and its
// id are read the same way everywhere.
func createProjectRow(t *testing.T, s *Server, name, dir string) string {
	t.Helper()
	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest("POST", "/api/projects", map[string]any{"name": name, "path": dir})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create project: %d %s", rr.Code, rr.Body.String())
	}
	return mustJSON[map[string]any](t, rr.Body)["id"].(string)
}

// createTestProject creates a project through the API and returns its ID. The project path is
// initialized as a git repository.
func createTestProject(t *testing.T, s *Server) string {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	return createProjectRow(t, s, "test-project", dir)
}

// initGitRepo initializes a directory as a git repository with one committed file.
// The subject is "Initial": divergence_baseline_test.go identifies the root commit by it.
func initGitRepo(t *testing.T, path string) {
	t.Helper()
	testgit.RepoAtMessage(t, path, "Initial")
}

// writeTestFile puts bytes where a test needs them and answers the failure. A write that failed leaves the
// tree the test believes it owns, and every assertion after it reads a file nobody wrote.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// mkdirTestTree creates the directory a test plants files in.
func mkdirTestTree(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
}

// createTestTask creates a task via the API and returns its ID — the prompt the person typed, answered
// with the row's id.
func createTestTask(t *testing.T, s *Server, projectID string, prompt string) string {
	t.Helper()
	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest("POST", "/api/projects/"+projectID+"/tasks", map[string]any{"prompt": prompt})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", rr.Code, rr.Body.String())
	}
	return mustJSON[map[string]any](t, rr.Body)["id"].(string)
}

// addTaskWorktree makes the checkout a started task owns and answers git's refusal for the test.
func addTaskWorktree(t *testing.T, s *Server, projID, taskID string) string {
	t.Helper()
	worktreePath, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	return worktreePath
}

// startTaskWorktree is addTaskWorktree plus the pair the row carries once the executor has made the
// checkout: the task's own branch and the base its diff is read against. A fixture that makes the
// worktree without the pair leaves the task answering a diff from no baseline.
func startTaskWorktree(t *testing.T, s *Server, projID, taskID string) string {
	t.Helper()
	worktreePath := addTaskWorktree(t, s, projID, taskID)
	task, err := s.store.Task(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Branch = "task/" + taskID
	task.BaseRef = "master"
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task: %v", err)
	}
	return worktreePath
}

// startTaskWorktreeAt is startTaskWorktree with the baseline the task diverged from pinned, which is what
// a done task's diff is computed against when the branch has moved since.
func startTaskWorktreeAt(t *testing.T, s *Server, projID, taskID, baseCommit string) string {
	t.Helper()
	worktreePath := startTaskWorktree(t, s, projID, taskID)
	task, err := s.store.Task(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.BaseCommit = baseCommit
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task: %v", err)
	}
	return worktreePath
}

// stampTestIdentity sets the commit identity the way the server's startup does, and restores the
// previous one when the test ends.
func stampTestIdentity(t *testing.T, name, email string) {
	t.Helper()
	origName, origEmail := git.AuthorIdentity()
	t.Cleanup(func() { git.SetAuthorIdentity(origName, origEmail) })
	git.SetAuthorIdentity(name, email)
}

func join(parts ...string) string {
	return filepath.Join(parts...)
}
