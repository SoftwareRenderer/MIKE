package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A move git pairs at 100% similarity has no hunk, so its two names are all the panel is told.
func TestGetTaskDiff_ListsAMoveThatChangedNoContent(t *testing.T) {
	repoDir, taskID, _, _, wm := setupTestRepo(t)
	writeFile(t, repoDir, "notes.txt", "one\ntwo\nthree\n")
	writeFile(t, repoDir, "keep.txt", "keep\n")
	runGit(t, repoDir, "add", "-A")
	runGit(t, repoDir, "commit", "-m", "base")
	base := strings.TrimSpace(runGitOutput(t, repoDir, "rev-parse", "HEAD"))

	if _, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	wt, err := wm.WorktreePath(taskID)
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt, "mv", "notes.txt", "docs/notes.txt")

	res, err := wm.GetTaskDiff(taskID, base, "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}
	moved := res.Tracked["docs/notes.txt"]
	if moved == nil {
		t.Fatalf("the moved file is not in the diff at all: %v", keysOf(res.Tracked))
	}
	if moved.OrigPath != "notes.txt" {
		t.Errorf("OrigPath = %q, so the row cannot say where the file came from", moved.OrigPath)
	}
	if !moved.HasWorking {
		t.Error("HasWorking = false, so no section of the panel lists the move")
	}
	if len(moved.Rows) != 0 {
		t.Errorf("Rows = %d on a move that changed no line; git has no hunk to give", len(moved.Rows))
	}
	if _, ok := res.GetPerFileHashes()["docs/notes.txt"]; !ok {
		t.Error("the stats frame names no hash for the moved path, so a panel holding nothing never asks for it")
	}
	if res.ShortStat != "1 file changed" {
		t.Errorf("ShortStat = %q; a move is a change the reader counts", res.ShortStat)
	}

	otherMove := &TrackedDiffFile{Path: "docs/notes.txt", OrigPath: "elsewhere/notes.txt"}
	if ComputeFileHash(moved) == ComputeFileHash(otherMove) {
		t.Error("two moves of one file hash the same, so a frame naming the other one changes nothing")
	}
	if ComputeFileHash(moved) == ComputeFileHash(&TrackedDiffFile{Path: "docs/notes.txt"}) {
		t.Error("a move hashes the same as no move, so nothing refetches the row")
	}
}

// A committed move leaves the tree clean, so only the committed half can carry the entry.
func TestGetTaskDiff_ListsACommittedMoveWithNothingElse(t *testing.T) {
	repoDir, taskID, _, _, wm := setupTestRepo(t)
	writeFile(t, repoDir, "notes.txt", "one\ntwo\nthree\n")
	runGit(t, repoDir, "add", "-A")
	runGit(t, repoDir, "commit", "-m", "base")
	base := strings.TrimSpace(runGitOutput(t, repoDir, "rev-parse", "HEAD"))

	if _, _, err := wm.CreateWorktree("test-project", taskID, "task/test-task", ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	wt, err := wm.WorktreePath(taskID)
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt, "mv", "notes.txt", "docs/notes.txt")
	runGit(t, wt, "commit", "-m", "moved the note")

	res, err := wm.GetTaskDiff(taskID, base, "")
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}
	moved := res.Tracked["docs/notes.txt"]
	if moved == nil {
		t.Fatalf("the committed move is not in the diff at all: %v", keysOf(res.Tracked))
	}
	if moved.OrigPath != "notes.txt" {
		t.Errorf("OrigPath = %q, so the committed section cannot say where the file came from", moved.OrigPath)
	}
	if !moved.HasCommitted {
		t.Error("HasCommitted = false, so the committed section cannot list the move")
	}
	if moved.HasWorking {
		t.Error("HasWorking = true on a move the tree does not change; that is what files it under Unstaged")
	}
	if !res.HasCommittedWork() {
		t.Error("HasCommittedWork = false, so the stats frame calls a moved tree unchanged")
	}
}
