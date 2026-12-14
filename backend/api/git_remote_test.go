package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

// TestHandleGitRemoteAnswersTheRepositoryNotItsCredential: Settings asks where a project's origin points,
// because publishing a branch and the draft that follows it mean something only for a GitHub remote. What a
// person wrote into that address as a credential stays out of the answer.
func TestHandleGitRemoteAnswersTheRepositoryNotItsCredential(t *testing.T) {
	for _, tt := range []struct {
		name              string
		url               string
		host, owner, repo string
		github            bool
		credential        string
	}{
		{name: "https with a credential", url: "https://bot:ghp_secretvalue@github.com/acme/widgets.git",
			host: "github.com", owner: "acme", repo: "widgets", github: true, credential: "ghp_secretvalue"},
		{name: "ssh form", url: "git@github.com:acme/widgets.git",
			host: "github.com", owner: "acme", repo: "widgets", github: true},
		{name: "enterprise server", url: "git@octacode.ghe.com:acme/widgets.git",
			host: "octacode.ghe.com", owner: "acme", repo: "widgets", github: true},
		{name: "another forge", url: "https://git.example.com/acme/widgets.git",
			host: "git.example.com", owner: "acme", repo: "widgets"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, s, _, _ := newTestGitHandler(t)
			projPath := t.TempDir()
			initGitRepo(t, projPath)
			mustRun(t, projPath, "git", "remote", "add", "origin", tt.url)
			if err := s.CreateProject(&types.Project{ID: "remote-proj", Name: "remote-proj", Path: projPath}); err != nil {
				t.Fatal(err)
			}

			body := serveGitRemote(t, h)

			var got struct {
				Host   string `json:"host"`
				Owner  string `json:"owner"`
				Repo   string `json:"repo"`
				GitHub bool   `json:"github"`
			}
			if err := json.UnmarshalRead(strings.NewReader(body), &got); err != nil {
				t.Fatalf("read the answer: %v (%s)", err, body)
			}
			if got.Host != tt.host || got.Owner != tt.owner || got.Repo != tt.repo || got.GitHub != tt.github {
				t.Errorf("the remote answered %s, want %s/%s/%s github=%v", body, tt.host, tt.owner, tt.repo, tt.github)
			}
			if tt.credential != "" && strings.Contains(body, tt.credential) {
				t.Errorf("the answer repeated the credential the URL carried: %s", body)
			}
		})
	}
}

// TestHandleGitRemoteOnAProjectWithoutARemote: a local-only repository is not a GitHub remote, and the
// settings tab hides the draft answers on that answer rather than offering a push git would refuse.
func TestHandleGitRemoteOnAProjectWithoutARemote(t *testing.T) {
	h, s, _, _ := newTestGitHandler(t)
	projPath := t.TempDir()
	initGitRepo(t, projPath)
	if err := s.CreateProject(&types.Project{ID: "remote-proj", Name: "remote-proj", Path: projPath}); err != nil {
		t.Fatal(err)
	}

	body := serveGitRemote(t, h)

	var got struct {
		Host   string `json:"host"`
		Owner  string `json:"owner"`
		Repo   string `json:"repo"`
		GitHub bool   `json:"github"`
	}
	if err := json.UnmarshalRead(strings.NewReader(body), &got); err != nil {
		t.Fatalf("read the answer: %v (%s)", err, body)
	}
	if got.GitHub || got.Host != "" {
		t.Errorf("a project with no origin answered %+v, want no host and github=false", got)
	}
}

func serveGitRemote(t *testing.T, h *GitHandler) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{projectID}/git/remote", h.HandleGitRemote)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/projects/remote-proj/git/remote", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}
