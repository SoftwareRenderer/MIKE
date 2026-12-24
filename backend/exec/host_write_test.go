package exec

import (
	"os"
	"path/filepath"
	"testing"

	"mike/backend/fsutil"
	"mike/backend/types"
)

// hostWriter is the writer a host tool call dispatches with: the state carries no sandbox callbacks.
func hostWriter(t *testing.T, worktree string) writeFunc {
	t.Helper()
	env := newToolEnv(&executionState{projectName: "proj"}, worktree, &types.Task{}, nil)
	return env.writer()
}

func assertNoAtomicTemps(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, e := range entries {
			if fsutil.IsAtomicTemp(e.Name()) {
				t.Errorf("%s left a temporary %s behind; it shows up in the task's git status", dir, e.Name())
			}
		}
	}
}

// TestHostWrite_RefusedWriteKeepsTheFileBytes: a tool call can be interrupted while its write is
// in flight, so the write is visible in one step: a refused or half-finished write must leave the
// bytes that were there, never a truncated file.
func TestHostWrite_RefusedWriteKeepsTheFileBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	w := hostWriter(t, dir)
	n, err := w(t.Context(), "link.txt", "replacement")
	if err == nil {
		t.Fatal("a write through a symlink was accepted; the containment check judged the link, not what it names")
	}
	if n != 0 {
		t.Errorf("refused write count = %d, want 0", n)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Errorf("the refused write changed what its target holds: got %q, want %q", got, "original")
	}
	assertNoAtomicTemps(t, dir)
}

func TestHostWrite_LeavesNoTempAndMakesParents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := hostWriter(t, dir)

	content := "hé🙂"
	n, err := w(t.Context(), filepath.Join("nested", "deep", "note.txt"), content)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if want := int64(len([]byte(content))); n != want {
		t.Errorf("write count = %d, want %d", n, want)
	}

	full := filepath.Join(dir, "nested", "deep", "note.txt")
	got, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Errorf("wrote %q, want %q", got, content)
	}
	// A file the agent writes is a file in the task's repository: its mode is the one git and the
	// reviewer expect, not whatever the temporary the atomic write went through happened to have.
	if info, err := os.Stat(full); err != nil {
		t.Fatal(err)
	} else if perm := info.Mode().Perm(); perm != 0o644 {
		t.Errorf("written file mode = %o, want 0644", perm)
	}
	for _, d := range []string{"nested", filepath.Join("nested", "deep")} {
		di, err := os.Stat(filepath.Join(dir, d))
		if err != nil {
			t.Fatalf("created dir %q missing: %v", d, err)
		}
		if !di.IsDir() {
			t.Errorf("%q is not a directory", d)
		}
	}
	assertNoAtomicTemps(t, dir, filepath.Join(dir, "nested"), filepath.Join(dir, "nested", "deep"))
}

// TestHostEdit_RefusedReplacementKeepsTheFileBytes: edit_file builds its whole result before
// writing, so an interrupted edit leaves the file as the read found it; only the write itself
// needs the atomic step.
func TestHostEdit_RefusedReplacementKeepsTheFileBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "code.txt")
	if err := os.WriteFile(target, []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "code-link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	r := newBareTestExecutor(t).tools
	env := newToolEnv(&executionState{projectName: "proj"}, dir, &types.Task{}, nil)
	args := map[string]any{
		"path":  "code-link.txt",
		"edits": []any{map[string]any{"oldText": "alpha", "newText": "beta"}},
	}
	if _, ok := r.runEditFile(t.Context(), args, env); ok {
		t.Fatal("an edit through a symlink was accepted")
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "alpha\n" {
		t.Errorf("the refused edit changed what its target holds: got %q, want %q", got, "alpha\n")
	}
	assertNoAtomicTemps(t, dir)
}
