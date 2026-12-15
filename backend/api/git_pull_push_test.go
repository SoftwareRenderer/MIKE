package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

func addBareRemote(t *testing.T, projPath string) string {
	t.Helper()
	bare := t.TempDir()
	mustRun(t, "", "git", "init", "--bare", bare)
	testgit.Git(t, projPath, "remote", "add", "origin", bare)
	testgit.Git(t, projPath, "push", "-u", "origin", "HEAD")
	return bare
}

// decodeGitError parses a JSON error response body and returns the message.
func decodeGitError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.UnmarshalRead(rec.Body, &body); err != nil {
		t.Fatalf("decode error response: %v: %s", err, rec.Body.String())
	}
	return body.Error
}

// newPullPushMux wires the pull/push routes exactly like the server does.
func newPullPushMux(h *GitHandler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/git/pull", h.HandlePull)
	mux.HandleFunc("POST /api/projects/{projectID}/git/push", h.HandlePush)
	return mux
}

// TestHandlePullPush_RoundTripsWithTheRemote: both verbs run through the one handleGitRemote path,
// and the answer means the repository moved — a push leaves the bare remote at the local commit, a
// pull leaves the remote's commit in the working tree.
func TestHandlePullPush_RoundTripsWithTheRemote(t *testing.T) {
	for _, tt := range []struct {
		name string
		op   string
		// advance moves the side the operation pulls from before the click.
		advance func(t *testing.T, projPath, bare string)
		// verify reads the result back off disk.
		verify func(t *testing.T, projPath string)
	}{
		{
			name: "push carries the local commit to the remote",
			op:   "push",
			advance: func(t *testing.T, projPath, _ string) {
				createFile(t, projPath, "pushed-file.txt", "pushed\n")
				testgit.Git(t, projPath, "add", "pushed-file.txt")
				testgit.Git(t, projPath, "commit", "-m", "commit to push")
			},
			verify: func(t *testing.T, projPath string) {
				bare := strings.TrimSpace(testgit.GitOutput(t, projPath, "remote", "get-url", "origin"))
				local := testgit.GitOutput(t, projPath, "rev-parse", "HEAD")
				if remote := testgit.GitOutput(t, bare, "rev-parse", "HEAD"); remote != local {
					t.Fatalf("remote HEAD %q != local HEAD %q", remote, local)
				}
			},
		},
		{
			name: "pull brings the remote's commit into the working tree",
			op:   "pull",
			advance: func(t *testing.T, _, bare string) {
				// Advance the remote via a second clone: the local repository must be behind.
				advanceRemoteWith(t, bare)
			},
			verify: func(t *testing.T, projPath string) {
				if _, err := os.Stat(filepath.Join(projPath, "remote-file.txt")); err != nil {
					t.Fatalf("expected remote-file.txt after pull: %v", err)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, s, _, _ := newTestGitHandler(t)
			projPath := t.TempDir()
			initGitRepo(t, projPath)
			bare := addBareRemote(t, projPath)
			if err := s.CreateProject(&types.Project{ID: "pullpush-proj", Name: "pullpush-proj", Path: projPath}); err != nil {
				t.Fatal(err)
			}
			tt.advance(t, projPath, bare)

			req := httptest.NewRequest("POST", "/api/projects/pullpush-proj/git/"+tt.op, nil)
			rec := httptest.NewRecorder()
			newPullPushMux(h).ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 for %s, got %d: %s", tt.op, rec.Code, rec.Body.String())
			}
			tt.verify(t, projPath)
		})
	}
}

// A plain directory (not a git repo) gives a deterministic git error whose wording is stable across
// git versions, and both verbs reach it through the same call.
func TestHandlePullPush_NonGitRepoAnswersWithTheGitOutput(t *testing.T) {
	for _, op := range []string{"pull", "push"} {
		t.Run(op, func(t *testing.T) {
			h, s, _, _ := newTestGitHandler(t)
			projPath := t.TempDir()
			if err := s.CreateProject(&types.Project{ID: "git-error-proj", Name: "git-error-proj", Path: projPath}); err != nil {
				t.Fatal(err)
			}

			rec := httptest.NewRecorder()
			newPullPushMux(h).ServeHTTP(rec, httptest.NewRequest("POST", "/api/projects/git-error-proj/git/"+op, nil))

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("expected 500 for %s on non-git dir, got %d: %s", op, rec.Code, rec.Body.String())
			}
			if msg := decodeGitError(t, rec); !strings.Contains(msg, "not a git repository") {
				t.Fatalf("error message should include git output, got %q", msg)
			}
		})
	}
}

// statusAheadBehind reads GET git/status over the route the server registers. The status code and the
// body shape are checked here so a handler that stopped answering cannot pass on two zero values.
func statusAheadBehind(t *testing.T, h *GitHandler, id string) (ahead, behind int) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{projectID}/git/status", h.HandleStatus)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/projects/"+id+"/git/status", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from git/status, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Ahead  *int `json:"ahead"`
		Behind *int `json:"behind"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode status body: %v: %s", err, rec.Body.String())
	}
	if body.Ahead == nil || body.Behind == nil {
		t.Fatalf("status body carries no ahead/behind pair: %s", rec.Body.String())
	}
	return *body.Ahead, *body.Behind
}

// postGitFetch runs git/fetch over the route the server registers and returns its answer: whether the
// pair means anything now, and the pair.
func postGitFetch(t *testing.T, h *GitHandler, id string) (ok bool, ahead, behind int) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/git/fetch", h.HandleFetch)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/projects/"+id+"/git/fetch", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from git/fetch, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		OK     *bool `json:"ok"`
		Ahead  *int  `json:"ahead"`
		Behind *int  `json:"behind"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode git/fetch body: %v: %s", err, rec.Body.String())
	}
	if body.OK == nil || body.Ahead == nil || body.Behind == nil {
		t.Fatalf("git/fetch body carries no ok/ahead/behind: %s", rec.Body.String())
	}
	return *body.OK, *body.Ahead, *body.Behind
}

// advanceRemoteWith commits on a second clone and pushes, so the remote holds a commit this
// repository has not fetched yet.
func advanceRemoteWith(t *testing.T, bare string) {
	t.Helper()
	clone := t.TempDir()
	testgit.Git(t, "", "clone", bare, clone)
	createFile(t, clone, "remote-file.txt", "from remote\n")
	testgit.Git(t, clone, "add", "remote-file.txt")
	testgit.Git(t, clone, "commit", "-m", "remote commit")
	testgit.Git(t, clone, "push")
}

// TestHandleStatus_CountsAgainstTheUpstream: the pair is counted against refs/remotes/…, which is
// what the three shapes a person can have are read from — unpushed work, work fetched from the
// remote, and no upstream at all, which answers 0/0 rather than an unresolvable-ref error.
func TestHandleStatus_CountsAgainstTheUpstream(t *testing.T) {
	for _, tt := range []struct {
		name       string
		withRemote bool
		advance    func(t *testing.T, projPath, bare string)
		ahead      int
		behind     int
	}{
		{
			name:       "one unpushed commit",
			withRemote: true,
			advance: func(t *testing.T, projPath, _ string) {
				createFile(t, projPath, "local.txt", "local\n")
				testgit.Git(t, projPath, "add", "local.txt")
				testgit.Git(t, projPath, "commit", "-m", "local commit")
			},
			ahead: 1,
		},
		{
			name:       "one commit fetched from the remote",
			withRemote: true,
			advance: func(t *testing.T, projPath, bare string) {
				// The fetch is what moves refs/remotes/…, which is where the count is read from.
				advanceRemoteWith(t, bare)
				testgit.Git(t, projPath, "fetch", "origin")
			},
			behind: 1,
		},
		{
			name: "a local-only repository has nothing to be ahead or behind",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, s, _, _ := newTestGitHandler(t)
			projPath := t.TempDir()
			initGitRepo(t, projPath)
			bare := ""
			if tt.withRemote {
				bare = addBareRemote(t, projPath)
			}
			if tt.advance != nil {
				tt.advance(t, projPath, bare)
			}

			storeGitProject(t, s, "status-proj", projPath)
			if ahead, behind := statusAheadBehind(t, h, "status-proj"); ahead != tt.ahead || behind != tt.behind {
				t.Fatalf("got ahead=%d behind=%d, want ahead=%d behind=%d", ahead, behind, tt.ahead, tt.behind)
			}
		})
	}
}

// TestHandleFetch_MovesTheBehindCountToWhatTheRemoteHolds: a remote that moved since the last fetch reads 0 until git/fetch runs.
func TestHandleFetch_MovesTheBehindCountToWhatTheRemoteHolds(t *testing.T) {
	h, s, _, _ := newTestGitHandler(t)
	projPath := t.TempDir()
	initGitRepo(t, projPath)
	bare := addBareRemote(t, projPath)

	clone := t.TempDir()
	testgit.Git(t, "", "clone", bare, clone)
	createFile(t, clone, "remote-file.txt", "from remote\n")
	testgit.Git(t, clone, "add", "remote-file.txt")
	testgit.Git(t, clone, "commit", "-m", "remote commit")
	testgit.Git(t, clone, "push")

	storeGitProject(t, s, "fetch-proj", projPath)
	if ahead, behind := statusAheadBehind(t, h, "fetch-proj"); ahead != 0 || behind != 0 {
		t.Fatalf("before any fetch: got ahead=%d behind=%d, want 0/0", ahead, behind)
	}
	ok, ahead, behind := postGitFetch(t, h, "fetch-proj")
	if !ok || ahead != 0 || behind != 1 {
		t.Fatalf("git/fetch answered ok=%v ahead=%d behind=%d, want ok=true ahead=0 behind=1", ok, ahead, behind)
	}
	if a, b := statusAheadBehind(t, h, "fetch-proj"); a != ahead || b != behind {
		t.Fatalf("git/status says ahead=%d behind=%d after the fetch answered %d/%d", a, b, ahead, behind)
	}
}

func TestHandleFetch_WithoutUpstreamDeclinesWithoutAFetch(t *testing.T) {
	h, s, _, _ := newTestGitHandler(t)
	projPath := t.TempDir()
	initGitRepo(t, projPath)
	storeGitProject(t, s, "fetch-noupstream-proj", projPath)

	// Nothing to count against, so the answer comes before any remote is contacted: FETCH_HEAD is what a
	// fetch leaves behind.
	if ok, _, _ := postGitFetch(t, h, "fetch-noupstream-proj"); ok {
		t.Fatal("git/fetch reported a fresh count for a local-only repository")
	}
	if _, err := os.Stat(filepath.Join(projPath, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("git/fetch contacted a remote that does not exist (FETCH_HEAD err=%v)", err)
	}
}
