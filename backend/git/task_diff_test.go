package git

// GetTaskDiff's own answer: what one comparison carries, which half of it is the committed work,
// and what a base ref the caller invented must not become.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetTaskDiff_RejectsFatalBaseRef(t *testing.T) {
	_, taskID, _, _, wm := setupTestRepo(t)

	branchName := "task/" + taskID
	_, _, err := wm.CreateWorktree("test-project", taskID, branchName, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	wtPath, _ := wm.WorktreePath(taskID)
	writeFile(t, wtPath, "README.md", "# Test changed\n")

	// With a "fatal:" baseRef, it should fall back to HEAD and succeed
	result, err := wm.GetTaskDiff(taskID, "fatal: Needed a single revision", "")
	if err != nil {
		t.Fatalf("GetTaskDiff should succeed with fatal baseRef (fallback to HEAD): %v", err)
	}
	// The file was modified, so the comparison holds content.
	if result.Diff == "" {
		t.Error("expected diff content after modifying file, got empty diff")
	}
}

func TestGetTaskDiff_LargeTextFile(t *testing.T) {
	_, taskID, _, _, wm := setupTestRepo(t)

	_, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	worktreePath, _ := wm.WorktreePath(taskID)
	largeContent := strings.Repeat("line of text\n", 81000) // 81000*13 = 1053000 bytes
	if err := os.WriteFile(filepath.Join(worktreePath, "large.txt"), []byte(largeContent), 0o644); err != nil {
		t.Fatalf("write large file: %v", err)
	}

	result, err := wm.GetTaskDiff(taskID, "", "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}

	if len(result.Untracked) != 1 {
		t.Fatalf("expected 1 untracked file, got %d", len(result.Untracked))
	}
	untracked := result.Untracked[0]
	if untracked.IsBinary {
		t.Error("expected IsBinary to be false for large text file")
	}
	if untracked.FileSize == 0 {
		t.Error("expected FileSize to be set for large file")
	}
}

func TestGetTaskDiff_StagedFileWithBaseRef(t *testing.T) {
	repoDir, taskID, _, _, wm := setupTestRepo(t)

	writeFile(t, repoDir, "hello.txt", "line1\nline2\n")
	runGit(t, repoDir, "add", "hello.txt")
	runGit(t, repoDir, "commit", "-m", "Initial")

	_, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	worktreePath, _ := wm.WorktreePath(taskID)
	writeFile(t, worktreePath, "hello.txt", "line1\nline2\nline3\nline4\nline5\nline6\n")
	runGit(t, worktreePath, "add", "hello.txt")

	unstaged, _ := Run(worktreePath, "diff")
	staged, _ := Run(worktreePath, "diff", "--staged", "master")
	t.Logf("unstaged diff:\n%s", unstaged)
	t.Logf("staged diff:\n%s", staged)

	// Use "master" as baseRef (like resolveDiffBaseline returns)
	result, err := wm.GetTaskDiff(taskID, "master", "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}

	file, ok := result.Tracked["hello.txt"]
	if !ok {
		t.Fatal("expected hello.txt in Tracked map")
	}
	if file.Added != 4 {
		t.Errorf("expected 4 added lines, got %d", file.Added)
	}
	if file.Removed != 0 {
		t.Errorf("expected 0 removed lines, got %d", file.Removed)
	}
}

// The panel's counts come from here: a staged file belongs to the tracked map (a staged new file is not
// "untracked"), and a file with both a staged and an unstaged half counts both.
func TestGetTaskDiffCountsStagedAndUnstagedWork(t *testing.T) {
	// taskWorktreeWith commits `committed`, then writes `now` in the task's worktree, staging staged.
	taskWorktreeWith := func(t *testing.T, committed map[string]string, staged map[string]string, unstaged map[string]string) (*WorktreeManager, string) {
		t.Helper()
		repoDir, taskID, _, _, wm := setupTestRepo(t)
		for name, body := range committed {
			writeFile(t, repoDir, name, body)
			runGit(t, repoDir, "add", name)
		}
		if len(committed) > 0 {
			runGit(t, repoDir, "commit", "-m", "Initial")
		}
		if _, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", ""); err != nil {
			t.Fatalf("create worktree: %v", err)
		}
		wt, err := wm.WorktreePath(taskID)
		if err != nil {
			t.Fatalf("worktree path: %v", err)
		}
		for name, body := range staged {
			writeFile(t, wt, name, body)
			runGit(t, wt, "add", name)
		}
		for name, body := range unstaged {
			writeFile(t, wt, name, body)
		}
		return wm, taskID
	}

	t.Run("a staged modification", func(t *testing.T) {
		wm, taskID := taskWorktreeWith(t,
			map[string]string{"hello.txt": "line1\nline2\n"},
			map[string]string{"hello.txt": "line1\nline2\nline3\nline4\n"}, nil)

		result, err := wm.GetTaskDiff(taskID, "", "")
		if err != nil {
			t.Fatalf("GetTaskDiff: %v", err)
		}
		file, ok := result.Tracked["hello.txt"]
		if !ok {
			t.Fatalf("expected hello.txt in the Tracked map, got %v", keysOf(result.Tracked))
		}
		if file.Added != 2 || file.Removed != 0 {
			t.Errorf("added/removed = %d/%d, want 2/0", file.Added, file.Removed)
		}
	})

	t.Run("a staged new file is tracked, not untracked", func(t *testing.T) {
		wm, taskID := taskWorktreeWith(t,
			map[string]string{"readme.md": "# README\n"},
			map[string]string{"new.txt": "new line 1\nnew line 2\nnew line 3\n"}, nil)

		result, err := wm.GetTaskDiff(taskID, "", "")
		if err != nil {
			t.Fatalf("GetTaskDiff: %v", err)
		}
		file, ok := result.Tracked["new.txt"]
		if !ok {
			for _, u := range result.Untracked {
				if u.Path == "new.txt" {
					t.Fatal("a staged new file must be in Tracked, not Untracked — the panel stages from Tracked")
				}
			}
			t.Fatalf("expected new.txt in the Tracked map, got %v", keysOf(result.Tracked))
		}
		if file.Added != 3 {
			t.Errorf("added = %d, want 3", file.Added)
		}
	})

	t.Run("a staged and an unstaged half both count", func(t *testing.T) {
		wm, taskID := taskWorktreeWith(t,
			map[string]string{"hello.txt": "line1\nline2\n"},
			map[string]string{"hello.txt": "line1\nline2\nline3\n"},
			map[string]string{"hello.txt": "line1\nline2\nline3\nline4\n"})

		result, err := wm.GetTaskDiff(taskID, "", "")
		if err != nil {
			t.Fatalf("GetTaskDiff: %v", err)
		}
		file, ok := result.Tracked["hello.txt"]
		if !ok {
			t.Fatalf("expected hello.txt in the Tracked map, got %v", keysOf(result.Tracked))
		}
		if file.Added != 2 {
			t.Errorf("added = %d, want 2 (the staged line3 and the unstaged line4)", file.Added)
		}
	})
}

// A file with nothing in it is still a file the task made: dropping it from both shapes would hide it
// from the panel entirely.
func TestGetTaskDiffKeepsABlankNewFile(t *testing.T) {
	t.Run("staged", func(t *testing.T) {
		repoDir, taskID, _, _, wm := setupTestRepo(t)
		writeFile(t, repoDir, "readme.md", "# README\n")
		runGit(t, repoDir, "add", "readme.md")
		runGit(t, repoDir, "commit", "-m", "Initial")
		if _, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", ""); err != nil {
			t.Fatalf("create worktree: %v", err)
		}
		wt, _ := wm.WorktreePath(taskID)
		writeFile(t, wt, "blank.txt", "")
		runGit(t, wt, "add", "blank.txt")

		result, err := wm.GetTaskDiff(taskID, "", "")
		if err != nil {
			t.Fatalf("GetTaskDiff: %v", err)
		}
		file, ok := result.Tracked["blank.txt"]
		if !ok {
			t.Fatalf("expected blank.txt in the Tracked map, got %v", keysOf(result.Tracked))
		}
		if !file.IsNew {
			t.Error("expected IsNew to be true for a staged blank file")
		}
		if len(file.Rows) != 0 {
			t.Errorf("expected 0 rows for a blank file, got %d", len(file.Rows))
		}
	})

	t.Run("untracked", func(t *testing.T) {
		repoDir, taskID, _, _, wm := setupTestRepo(t)
		writeFile(t, repoDir, "readme.md", "# README\n")
		runGit(t, repoDir, "add", "readme.md")
		runGit(t, repoDir, "commit", "-m", "Initial")
		if _, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", ""); err != nil {
			t.Fatalf("create worktree: %v", err)
		}
		wt, _ := wm.WorktreePath(taskID)
		writeFile(t, wt, "blank_untracked.txt", "")

		result, err := wm.GetTaskDiff(taskID, "", "")
		if err != nil {
			t.Fatalf("GetTaskDiff: %v", err)
		}
		for _, u := range result.Untracked {
			if u.Path == "blank_untracked.txt" {
				if len(u.Lines) != 0 {
					t.Errorf("expected 0 lines for a blank file, got %d", len(u.Lines))
				}
				return
			}
		}
		t.Error("expected blank_untracked.txt in the Untracked slice")
	})
}
