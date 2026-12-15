package git

// The untracked half of a task's diff: the files `git status` lists that no patch carries,
// judged for size and for binary content before the panel is told about them.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetTaskDiff_UntrackedDirectory(t *testing.T) {
	_, taskID, _, _, wm := setupTestRepo(t)

	_, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	worktreePath, _ := wm.WorktreePath(taskID)

	// Create a new directory with files (simulating "?? js/" from git status)
	os.MkdirAll(filepath.Join(worktreePath, "js"), 0o755)
	writeFile(t, filepath.Join(worktreePath, "js"), "app.js", "console.log('hello');\n")
	writeFile(t, filepath.Join(worktreePath, "js"), "utils.js", "export fn() {}\n")

	writeFile(t, worktreePath, "index.html", "<html></html>\n")

	result, err := wm.GetTaskDiff(taskID, "", "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}

	if len(result.Untracked) != 3 {
		t.Fatalf("expected 3 untracked files, got %d: paths=%v",
			len(result.Untracked),
			func() []string {
				paths := make([]string, len(result.Untracked))
				for i, u := range result.Untracked {
					paths[i] = u.Path
				}
				return paths
			}())
	}

	pathSet := make(map[string]bool)
	for _, u := range result.Untracked {
		pathSet[u.Path] = true
	}
	if !pathSet["js/app.js"] {
		t.Error("expected js/app.js in untracked files")
	}
	if !pathSet["js/utils.js"] {
		t.Error("expected js/utils.js in untracked files")
	}
	if !pathSet["index.html"] {
		t.Error("expected index.html in untracked files")
	}
}

func TestGetTaskDiff_BinaryUntrackedFile_NoDiff(t *testing.T) {
	_, taskID, _, _, wm := setupTestRepo(t)

	_, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	worktreePath, _ := wm.WorktreePath(taskID)
	// Write binary content (null bytes trigger isBinaryContent detection)
	binaryContent := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00}
	if err := os.WriteFile(filepath.Join(worktreePath, "binary-file.bin"), binaryContent, 0o644); err != nil {
		t.Fatalf("write binary file: %v", err)
	}

	result, err := wm.GetTaskDiff(taskID, "", "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}

	if len(result.Untracked) != 1 {
		t.Fatalf("expected 1 untracked file, got %d", len(result.Untracked))
	}

	untracked := result.Untracked[0]
	if untracked.Path != "binary-file.bin" {
		t.Errorf("expected path binary-file.bin, got %s", untracked.Path)
	}
	if len(untracked.Lines) != 0 {
		t.Error("expected binary file to have no lines content")
	}
	if untracked.FileSize == 0 {
		t.Error("expected binary file to have FileSize set")
	}
	if !untracked.IsBinary {
		t.Error("expected IsBinary to be true for binary file")
	}
}

func TestGetTaskDiff_TrackedBinaryFile(t *testing.T) {
	repoDir, taskID, _, _, wm := setupTestRepo(t)

	binaryContent := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
	writeFile(t, repoDir, "logo.png", string(binaryContent))
	runGit(t, repoDir, "add", "logo.png")
	runGit(t, repoDir, "commit", "-m", "Add logo")

	_, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	worktreePath, _ := wm.WorktreePath(taskID)
	newContent := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03}
	if err := os.WriteFile(filepath.Join(worktreePath, "logo.png"), newContent, 0o644); err != nil {
		t.Fatalf("write binary file: %v", err)
	}

	result, err := wm.GetTaskDiff(taskID, "", "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}

	if result.Tracked == nil {
		t.Fatal("expected Tracked map to be non-nil")
	}
	file, ok := result.Tracked["logo.png"]
	if !ok {
		t.Fatal("expected logo.png in Tracked map")
	}
	if !file.IsBinary {
		t.Error("expected IsBinary to be true")
	}
	if file.FileSize == nil || *file.FileSize == 0 {
		t.Error("expected FileSize to be set")
	}
	if len(file.Rows) != 0 {
		t.Errorf("expected 0 rows for binary file, got %d", len(file.Rows))
	}
}

func TestGetTaskDiff_DeletedBinaryFile(t *testing.T) {
	repoDir, taskID, _, _, wm := setupTestRepo(t)

	binaryContent := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
	writeFile(t, repoDir, "logo.png", string(binaryContent))
	runGit(t, repoDir, "add", "logo.png")
	runGit(t, repoDir, "commit", "-m", "Add logo")

	_, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	worktreePath, _ := wm.WorktreePath(taskID)
	if err := os.Remove(filepath.Join(worktreePath, "logo.png")); err != nil {
		t.Fatalf("remove binary file: %v", err)
	}

	result, err := wm.GetTaskDiff(taskID, "", "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}

	if result.Tracked == nil {
		t.Fatal("expected Tracked map to be non-nil")
	}
	file, ok := result.Tracked["logo.png"]
	if !ok {
		t.Fatal("expected logo.png in Tracked map (deleted binary)")
	}
	if !file.IsBinary {
		t.Error("expected IsBinary to be true for deleted binary file")
	}
}

func TestIsBinaryExtension(t *testing.T) {
	// Known binary extensions
	for _, ext := range []string{"image.png", "file.jpg", "archive.zip", "font.woff2", "video.mp4", "doc.pdf"} {
		if !isBinaryExtension(ext) {
			t.Errorf("expected %s to be detected as binary extension", ext)
		}
	}
	// Text extensions
	for _, ext := range []string{"file.go", "script.py", "style.css", "data.json", "page.html", "notes.txt", "logo.svg", "page.xhtml"} {
		if isBinaryExtension(ext) {
			t.Errorf("expected %s to NOT be detected as binary extension", ext)
		}
	}
	if isBinaryExtension("Makefile") {
		t.Error("expected Makefile (no extension) to NOT be detected as binary")
	}
}

// A new file the size of a build artifact must not ship whole: the diff is capped, the panel is told the file
// was cut and what it held, and `skipTruncate` answers the rest on demand.
func TestGetTaskDiffTruncatesLargeUntrackedFiles(t *testing.T) {
	worktreeWith := func(t *testing.T, lines int) (*WorktreeManager, string) {
		t.Helper()
		_, taskID, _, _, wm := setupTestRepo(t)
		if _, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", ""); err != nil {
			t.Fatalf("create worktree: %v", err)
		}
		wt, _ := wm.WorktreePath(taskID)
		if lines == 3 {
			writeFile(t, wt, "small-new-file.txt", "line1\nline2\nline3\n")
			return wm, taskID
		}
		var b strings.Builder
		for i := 1; i <= lines; i++ {
			fmt.Fprintf(&b, "line %d\n", i)
		}
		writeFile(t, wt, "large-new-file.txt", b.String())
		return wm, taskID
	}

	t.Run("over the limit", func(t *testing.T) {
		wm, taskID := worktreeWith(t, 80)

		result, err := wm.GetTaskDiff(taskID, "", "")
		if err != nil {
			t.Fatalf("GetTaskDiff: %v", err)
		}
		if len(result.Untracked) != 1 {
			t.Fatalf("expected 1 untracked file, got %d", len(result.Untracked))
		}
		untracked := result.Untracked[0]
		if untracked.Path != "large-new-file.txt" {
			t.Errorf("path = %s, want large-new-file.txt", untracked.Path)
		}
		if !untracked.Truncated {
			t.Error("expected the untracked file to be truncated")
		}
		if untracked.OrigAdded != 80 {
			t.Errorf("origAdded = %d, want 80", untracked.OrigAdded)
		}
		if len(untracked.Lines) != defaultMaxChangeLines {
			t.Errorf("expected %d lines, got %d", defaultMaxChangeLines, len(untracked.Lines))
		}

		full, err := wm.GetTaskDiff(taskID, "", "", true)
		if err != nil {
			t.Fatalf("GetTaskDiff(full): %v", err)
		}
		if len(full.Untracked) != 1 || full.Untracked[0].Truncated || len(full.Untracked[0].Lines) != 80 {
			t.Errorf("expected the full diff to hold all 80 untruncated lines, got %+v", full.Untracked)
		}
	})

	t.Run("under the limit", func(t *testing.T) {
		wm, taskID := worktreeWith(t, 3)

		result, err := wm.GetTaskDiff(taskID, "", "")
		if err != nil {
			t.Fatalf("GetTaskDiff: %v", err)
		}
		if len(result.Untracked) != 1 {
			t.Fatalf("expected 1 untracked file, got %d", len(result.Untracked))
		}
		if result.Untracked[0].Truncated {
			t.Error("a small untracked file must not be marked truncated")
		}
	})
}

// An untracked file's content ships to the browser, so what counts as opaque decides whether a person
// can read what the agent wrote. An .svg is XML source, not a blob; a .png is a blob whatever it holds.
func TestGetTaskDiffClassifiesUntrackedContent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		file     string
		body     string
		wantBin  bool
		wantRows bool
	}{
		{"a png is binary even when it holds text", "image.png", "fake png content", true, false},
		{"an svg is source", "logo.svg", `<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16"><rect width="16" height="16"/></svg>`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, taskID, _, _, wm := setupTestRepo(t)
			if _, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", ""); err != nil {
				t.Fatalf("create worktree: %v", err)
			}
			wt, _ := wm.WorktreePath(taskID)
			if err := os.WriteFile(filepath.Join(wt, tc.file), []byte(tc.body), 0o644); err != nil {
				t.Fatalf("write file: %v", err)
			}

			result, err := wm.GetTaskDiff(taskID, "", "")
			if err != nil {
				t.Fatalf("GetTaskDiff: %v", err)
			}
			if len(result.Untracked) != 1 {
				t.Fatalf("expected 1 untracked file, got %d", len(result.Untracked))
			}
			file := result.Untracked[0]
			if file.IsBinary != tc.wantBin {
				t.Errorf("IsBinary = %v, want %v", file.IsBinary, tc.wantBin)
			}
			if got := len(file.Lines) > 0; got != tc.wantRows {
				t.Errorf("lines present = %v, want %v", got, tc.wantRows)
			}
		})
	}
}

// The card asks this hash whether an untracked file changed. A file whose content moved while its line
// count stayed the same must answer differently, or the browser keeps showing the stale file.
func TestComputeUntrackedHashPricesTheContentNotTheShape(t *testing.T) {
	sameShape := UntrackedFile{Path: "test.txt", Lines: []string{"todo"}}
	changed := UntrackedFile{Path: "test.txt", Lines: []string{"todo app"}}
	if ComputeUntrackedHash(sameShape) == ComputeUntrackedHash(changed) {
		t.Errorf("one hash %s for different content of one line — delta detection would skip the refetch",
			ComputeUntrackedHash(sameShape))
	}
}
