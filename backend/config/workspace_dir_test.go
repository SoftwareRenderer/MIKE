package config

import (
	"path/filepath"
	"testing"
)

// TestWorkspaceDirIsTheConfiguredDirectory is the jail base every fs path check compares against. It is
// the configured directory, made absolute because callers compare it against absolute paths, and the same
// answer on both read paths: GetConfig publishes it to the board and WorkspaceDir() is what the fs-path
// checks ask for, so one drifting from the other jails paths to a directory the app neither shows nor
// writes to.
func TestWorkspaceDirIsTheConfiguredDirectory(t *testing.T) {
	defaultAbs, err := filepath.Abs(DefaultWorkspaceDir)
	if err != nil {
		t.Fatalf("abs %q: %v", DefaultWorkspaceDir, err)
	}
	relative := ".relative-worktrees"
	relativeAbs, err := filepath.Abs(relative)
	if err != nil {
		t.Fatalf("abs %q: %v", relative, err)
	}

	for _, tc := range []struct {
		name string
		// override hands SetWorkspaceDirOverride the directory a deployment would point the server at,
		// and the answer both readers must give. An empty set leaves the override unset, as startup does
		// when no flag or variable names a directory.
		override func(t *testing.T) (set, want string)
	}{
		{name: "unset is the compiled-in default", override: func(*testing.T) (string, string) {
			return "", defaultAbs
		}},
		{name: "an absolute override is the directory", override: func(t *testing.T) (string, string) {
			dir := t.TempDir()
			return dir, dir
		}},
		{name: "a relative override is made absolute", override: func(*testing.T) (string, string) {
			return relative, relativeAbs
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, want := tc.override(t)
			cs := testConfigStore(t)
			if set != "" {
				cs.SetWorkspaceDirOverride(set)
			}

			read, err := cs.GetConfig()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			if read.WorkspaceDir != want {
				t.Errorf("GetConfig().WorkspaceDir = %q, want %q", read.WorkspaceDir, want)
			}
			if got := cs.WorkspaceDir(); got != want {
				t.Errorf("WorkspaceDir() = %q, want %q — the two readers must agree", got, want)
			}
			if !filepath.IsAbs(cs.WorkspaceDir()) {
				t.Errorf("WorkspaceDir() = %q, want absolute — callers compare it against absolute paths", cs.WorkspaceDir())
			}
		})
	}
}
