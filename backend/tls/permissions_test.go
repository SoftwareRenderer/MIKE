package tls

import (
	"os"
	"path/filepath"
	"testing"
)

// A key must end up owner-only whether it is being created or replacing a file that was not.
func TestKeyFilesAreOwnerOnly(t *testing.T) {
	t.Run("created", func(t *testing.T) {
		dataDir := t.TempDir()
		cfg, err := LoadWithCert(dataDir, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		for _, path := range []string{cfg.KeyFile, filepath.Join(dataDir, "tls", caKeyName)} {
			if perm := mustPerm(t, path); perm != 0o600 {
				t.Errorf("%s: expected permissions 0600, got %o", path, perm)
			}
		}
	})

	t.Run("replacing_a_file_that_was_not_owner_only", func(t *testing.T) {
		dataDir := t.TempDir()
		if _, err := LoadWithCert(dataDir, "", ""); err != nil {
			t.Fatalf("first load: %v", err)
		}

		keyPath := filepath.Join(dataDir, "tls", caKeyName)
		if err := os.Chmod(keyPath, 0o644); err != nil {
			t.Fatal(err)
		}
		// Replacing the certificate is what makes the key get written again, over a file
		// this package did not create.
		if err := os.WriteFile(filepath.Join(dataDir, "tls", caCertName), []byte("not a certificate"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWithCert(dataDir, "", ""); err != nil {
			t.Fatalf("load after corrupting the CA: %v", err)
		}

		if perm := mustPerm(t, keyPath); perm != 0o600 {
			t.Errorf("a regenerated CA key kept the mode of the file it replaced: %o", perm)
		}
	})

	t.Run("a_link_is_not_a_target", func(t *testing.T) {
		dataDir := t.TempDir()
		if _, err := LoadWithCert(dataDir, "", ""); err != nil {
			t.Fatalf("first load: %v", err)
		}

		victim := filepath.Join(t.TempDir(), "someone-elses-file")
		if err := os.WriteFile(victim, []byte("do not clobber"), 0o600); err != nil {
			t.Fatal(err)
		}
		keyPath := filepath.Join(dataDir, "tls", caKeyName)
		if err := os.Remove(keyPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, keyPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "tls", caCertName), []byte("not a certificate"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := LoadWithCert(dataDir, "", ""); err == nil {
			t.Error("writing a key through a symlink must be refused")
		}
		content, err := os.ReadFile(victim)
		if err != nil || string(content) != "do not clobber" {
			t.Errorf("the link target was written to: %q (err %v)", content, err)
		}
	})
}

func mustPerm(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("failed to stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}
