package store

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"

	"mike/backend/crypto"
	"mike/backend/types"
)

func testBox(t *testing.T) *crypto.Box {
	t.Helper()
	box, err := crypto.New("project-secret-test-passphrase", bytes.Repeat([]byte("k"), crypto.SaltSize))
	if err != nil {
		t.Fatalf("derive a box: %v", err)
	}
	return box
}

// TestProjectPushLaneColumnsRoundTrip: the two answers a project gives about how its finished work
// leaves the repository survive create, read and list, and a row that never wrote one reads back off.
func TestProjectPushLaneColumnsRoundTrip(t *testing.T) {
	s := testStore(t)

	p := newProject("proj-push", "Push", "/tmp/push")
	p.PushInsteadOfMerge = true
	p.GithubDraftPR = true
	if err := s.CreateProject(p); err != nil {
		t.Fatalf("create project: %v", err)
	}

	got, err := s.Project("proj-push")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if !got.PushInsteadOfMerge || !got.GithubDraftPR {
		t.Errorf("push lane reads %v/%v, want on/on", got.PushInsteadOfMerge, got.GithubDraftPR)
	}

	listed, err := s.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(listed) != 1 || !listed[0].PushInsteadOfMerge || !listed[0].GithubDraftPR {
		t.Errorf("ListProjects = %+v, want both answers back", listed)
	}

	// A row written before either column existed, and one created without them, both read as off.
	if _, err := s.Exec(`INSERT INTO projects (id, name, path, created_at, updated_at) VALUES ('proj-old', 'Old', '/tmp/old', '2024-01-01T00:00:00Z', '2024-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert row without the columns: %v", err)
	}
	if err := s.CreateProject(newProject("proj-plain", "Plain", "/tmp/plain")); err != nil {
		t.Fatalf("create the plain project: %v", err)
	}
	for _, id := range []string{"proj-old", "proj-plain"} {
		row, err := s.Project(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if row.PushInsteadOfMerge || row.GithubDraftPR {
			t.Errorf("%s: push lane reads on, want off", id)
		}
	}

	if err := s.UpdateProjectPushInsteadOfMerge("proj-push", false); err != nil {
		t.Fatalf("turn the push lane off: %v", err)
	}
	if err := s.UpdateProjectGithubDraftPR("proj-push", false); err != nil {
		t.Fatalf("turn the draft answer off: %v", err)
	}
	if got, err = s.Project("proj-push"); err != nil {
		t.Fatalf("get project: %v", err)
	}
	if got.PushInsteadOfMerge || got.GithubDraftPR {
		t.Errorf("after the writes push lane reads %v/%v, want off/off", got.PushInsteadOfMerge, got.GithubDraftPR)
	}
}

// TestProjectGitHubTokenIsSealedWhereItLies: the token is stored sealed, opens only for the project
// that stored it, and never travels on the row a caller reads — which carries the answer whether one
// exists and nothing else.
func TestProjectGitHubTokenIsSealedWhereItLies(t *testing.T) {
	s := testStore(t)
	secrets := s.NewProjectSecrets(testBox(t))
	const token = "ghp_0123456789abcdef0123456789abcdef0123"

	if err := s.CreateProject(newProject("proj-gh", "GH", "/tmp/gh")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := s.CreateProject(newProject("proj-other", "Other", "/tmp/other")); err != nil {
		t.Fatalf("create the neighbouring project: %v", err)
	}

	row, err := s.Project("proj-gh")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if row.GithubTokenSet {
		t.Error("a project that stored no token says it has one")
	}
	if _, ok := secrets.GitHubToken("proj-gh"); ok {
		t.Error("a project that stored no token hands one out")
	}

	if err := secrets.SetGitHubToken("proj-gh", token); err != nil {
		t.Fatalf("store the token: %v", err)
	}

	var stored string
	if err := s.QueryRow(`SELECT github_token FROM projects WHERE id = 'proj-gh'`, func(row *sql.Row) error {
		return row.Scan(&stored)
	}); err != nil {
		t.Fatalf("read the column: %v", err)
	}
	if stored == "" {
		t.Fatal("the token column is empty")
	}
	if strings.Contains(stored, token) {
		t.Error("the token is stored in the clear")
	}

	opened, ok := secrets.GitHubToken("proj-gh")
	if !ok || opened != token {
		t.Errorf("GitHubToken = %q/%v, want the stored token back", opened, ok)
	}

	// The row answers that a token exists, and carries nothing of the token itself.
	row, err = s.Project("proj-gh")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if !row.GithubTokenSet {
		t.Error("a project with a stored token says it has none")
	}
	if encoded, err := marshalRow(row); err != nil || strings.Contains(encoded, token) || strings.Contains(encoded, stored) {
		t.Errorf("the project row carries the token: %v", err)
	}

	// The neighbour holds nothing, and does not open a record sealed for another project's row.
	if _, ok := secrets.GitHubToken("proj-other"); ok {
		t.Error("the neighbouring project hands out a token")
	}
	if _, err := s.Exec(`UPDATE projects SET github_token = (SELECT github_token FROM projects WHERE id = 'proj-gh') WHERE id = 'proj-other'`); err != nil {
		t.Fatalf("move the sealed bytes: %v", err)
	}
	if _, ok := secrets.GitHubToken("proj-other"); ok {
		t.Error("a token sealed for one project opened under another")
	}

	// Clearing it stores NULL, the spelling a row that never had one carries.
	if err := secrets.SetGitHubToken("proj-gh", ""); err != nil {
		t.Fatalf("clear the token: %v", err)
	}
	var cleared *string
	if err := s.QueryRow(`SELECT github_token FROM projects WHERE id = 'proj-gh'`, func(row *sql.Row) error {
		return row.Scan(&cleared)
	}); err != nil {
		t.Fatalf("read the column: %v", err)
	}
	if cleared != nil {
		t.Errorf("clearing the token stored %q, want NULL", *cleared)
	}
	if row, err = s.Project("proj-gh"); err != nil {
		t.Fatalf("get project: %v", err)
	}
	if row.GithubTokenSet {
		t.Error("after clearing, the row still says a token is stored")
	}
}

// TestProjectGitHubTokenWithoutAKeyDropsTheSecret: with no encryption key the write succeeds and the
// token is not stored — a secret that cannot be sealed is not kept in the clear, and the row keeps
// saying it holds nothing.
func TestProjectGitHubTokenWithoutAKeyDropsTheSecret(t *testing.T) {
	s := testStore(t)
	secrets := s.NewProjectSecrets(nil)

	if err := s.CreateProject(newProject("proj-nokey", "NoKey", "/tmp/nokey")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := secrets.SetGitHubToken("proj-nokey", "ghp_plaintext_without_a_key"); err != nil {
		t.Fatalf("store the token: %v", err)
	}
	if _, ok := secrets.GitHubToken("proj-nokey"); ok {
		t.Error("with no key, a token was handed out")
	}
	if row, err := s.Project("proj-nokey"); err != nil {
		t.Fatalf("get project: %v", err)
	} else if row.GithubTokenSet {
		t.Error("with no key, the row claims a stored token")
	}
}

// marshalRow is the JSON a project read would answer with, which is where a token must never appear.
func marshalRow(p *types.Project) (string, error) {
	encoded, err := json.Marshal(p)
	return string(encoded), err
}
