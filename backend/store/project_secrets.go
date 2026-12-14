package store

import (
	"database/sql"
	"errors"

	"mike/backend/crypto"
	"mike/pkg/logging"
)

// githubTokenPurpose is the sealing purpose of a project's GitHub token, so one project's token does not
// open under another project's row, nor under a provider key or an extension secret.
const githubTokenPurpose = "project-github-token"

// ProjectSecrets holds the project text a read must never return. It sits apart from the project accessors
// because the row a caller receives is never the answer: only this type opens a secret, and only for the
// call that spends it.
type ProjectSecrets struct {
	s   *Store
	box *crypto.Box // nil drops a secret rather than storing it in the clear
}

// NewProjectSecrets is the accessor for one store's stored secrets, sealed under this process's one key.
// box comes from the same startup derivation the provider keys and the extension secrets use; a nil box
// drops a token where it would otherwise be stored in the clear.
func (s *Store) NewProjectSecrets(box *crypto.Box) *ProjectSecrets {
	return &ProjectSecrets{s: s, box: box}
}

// SetGitHubToken seals token into the project's row. An empty token clears the column, which is why the
// column holds NULL rather than "".
func (ps *ProjectSecrets) SetGitHubToken(projectID, token string) error {
	sealed := ""
	if token != "" {
		if ps.box == nil {
			logging.For(logging.Store).Warnf("project %s: no encryption key configured, its GitHub token was not stored", projectID)
		} else {
			var err error
			sealed, err = ps.box.Encrypt(githubTokenPurpose, crypto.Record(projectID), token)
			if err != nil {
				return err
			}
		}
	}
	return ps.s.updateProjectColumn(projectID, "github_token", ptrStr(sealed))
}

// GitHubToken opens the token stored for this project. ok is false when none is stored and when the stored
// record does not open — the passphrase changed, or the bytes were never a record — which is the answer the
// caller needs: there is nothing to spend.
func (ps *ProjectSecrets) GitHubToken(projectID string) (token string, ok bool) {
	if ps.box == nil {
		return "", false
	}
	ps.s.mu.RLock()
	sealed, err := ps.s.queryProjectGitHubToken(projectID)
	ps.s.mu.RUnlock()
	if err != nil || sealed == "" {
		return "", false
	}
	opened, err := ps.box.Decrypt(githubTokenPurpose, crypto.Record(projectID), sealed)
	if err != nil && !errors.Is(err, crypto.ErrNotRecord) {
		logging.For(logging.Store).Warnf("project %s: its GitHub token did not open: %v", projectID, err)
	}
	return opened, opened != ""
}

// queryProjectGitHubToken reads the sealed column of one project. Callers must hold s.mu.
func (s *Store) queryProjectGitHubToken(id string) (string, error) {
	var sealed sql.NullString
	if err := s.db.QueryRow(`SELECT github_token FROM projects WHERE id = ?`, id).Scan(&sealed); err != nil {
		return "", err
	}
	return sealed.String, nil
}
