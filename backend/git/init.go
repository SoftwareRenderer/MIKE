package git

import (
	"fmt"
	"path/filepath"

	"mike/backend/fsutil"
)

// ReadmeName is the only file in the first commit of a new repository.
const ReadmeName = "README.md"

// InitialCommitMessage is the subject of that first commit.
const InitialCommitMessage = "Initial commit"

// InitRepository writes a new repository at dir: `git init`, one README, and the initial commit authored
// and committed as id. dir must already exist. Both writers of a new repository call it — the file
// endpoint that initializes a folder, and the project create path that owns the folder — so the folder a
// deletion's grant describes always holds exactly what this wrote.
func InitRepository(dir string, id Identity) error {
	if _, err := Run(dir, "init"); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if _, err := fsutil.WriteFileAtomic(filepath.Join(dir, ReadmeName), []byte("# "+filepath.Base(dir)+"\n")); err != nil {
		return fmt.Errorf("write %s: %w", ReadmeName, err)
	}
	if _, err := Run(dir, "add", ReadmeName); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	if _, err := RunWithIdentity(dir, id, "commit", "-m", InitialCommitMessage); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	return nil
}
