package api

// ?full=1 un-truncates one path. It must answer exactly what the whole-task recompute answered for that
// path: the same rows, the same committed half, the same truncation answer, or the expand control would
// trade a bounded recompute for a different diff under the rows already on screen.

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"mike/backend/git"
)

// committedAs writes a file's lines with its own name on each, because git's rename detection pairs any two
// files whose bytes match, and a fixture whose files are interchangeable tests the wrong pairing.
func committedAs(name string) string {
	var lines []string
	for i := 1; i <= 8; i++ {
		lines = append(lines, fmt.Sprintf("%s:COMMITTED-%d", name, i))
	}
	return strings.Join(lines, "\n") + "\n"
}

// perPathFixture is a task whose worktree holds every shape a tracked file arrives in: a rewrite past the
// change-line budget, a rename, a deletion, and a staged addition. Its committed half holds one commit.
func perPathFixture(t *testing.T, suffix string) *taskDiffFixture {
	t.Helper()
	f := newTaskDiffFixture(t, suffix, "main")

	f.commitInWorktree(t, "big.txt", committedAs("big"), "task commits big.txt")
	f.commitInWorktree(t, "moved.txt", committedAs("moved"), "task commits moved.txt")
	f.commitInWorktree(t, "gone.txt", committedAs("gone"), "task commits gone.txt")
	f.commitInWorktree(t, "quiet.txt", committedAs("quiet"), "task commits quiet.txt")

	var work []string
	for i := 1; i <= 80; i++ {
		work = append(work, fmt.Sprintf("WORK-%d", i))
	}
	f.write(t, f.wtPath, "big.txt", strings.Join(work, "\n")+"\n")
	mustRun(t, f.wtPath, "git", "mv", "moved.txt", "renamed.txt")
	// A rename with no content change carries no hunk, so it is not what this fixture is here to exercise;
	// a change on both sides is what makes an unpaired rename observable.
	var renamed []string
	for i := 1; i <= 8; i++ {
		switch i {
		case 6:
			renamed = append(renamed, "moved:MODIFIED-6")
		case 7:
			continue
		default:
			renamed = append(renamed, fmt.Sprintf("moved:COMMITTED-%d", i))
		}
	}
	renamed = append(renamed, "moved:RENAMED-TOO")
	f.write(t, f.wtPath, "renamed.txt", strings.Join(renamed, "\n")+"\n")
	mustRun(t, f.wtPath, "git", "add", "renamed.txt")
	mustRun(t, f.wtPath, "rm", "gone.txt")
	f.write(t, f.wtPath, "new.txt", "FRESH\n")
	mustRun(t, f.wtPath, "git", "add", "new.txt")

	f.task.BaseCommit = f.base
	f.saveTask(t)
	return f
}

// The per-path answer is the whole-task answer for that path, for every file the panel lists.
func TestTaskDiffFileFullMatchesTheWholeTaskDiff(t *testing.T) {
	f := perPathFixture(t, "perpath")

	manifest := f.manifest(t)
	full, err := f.h.worktreeMgr.GetTaskDiff(f.taskID, f.base, "", true)
	if err != nil {
		t.Fatal(err)
	}

	shapes := []string{"big.txt", "renamed.txt", "gone.txt", "new.txt"}
	for _, path := range shapes {
		if _, ok := manifest.Files[path]; !ok {
			t.Fatalf("the manifest does not list %s, so this fixture no longer exercises a %s", path, path)
		}
		want := full.Tracked[path]
		if want == nil {
			t.Fatalf("the whole-task diff has no %s: %v", path, full.Tracked)
		}
		got := f.file(t, path, "&full=1")
		// Rows are compared as text: `rows: null` and `rows: []` are the same answer to every reader of
		// this response, so a nil slice and an empty one must not read as a difference here.
		if gotStr, wantStr := renderRows(got.Rows), renderRows(want.Rows); gotStr != wantStr {
			t.Errorf("%s: the per-path rows are not the whole-task rows\n got: %s\nwant: %s", path, gotStr, wantStr)
		}
		if len(got.CommittedRows) == 0 && len(want.CommittedRows) > 0 {
			t.Errorf("%s: the per-path answer dropped the committed half the whole-task answer carries", path)
		}
		if len(got.CommittedRows) > 0 && renderRows(got.CommittedRows) != renderRows(want.CommittedRows) {
			t.Errorf("%s: the per-path committed half differs from the whole-task one", path)
		}
		if got.Truncated {
			t.Errorf("%s: full=1 still reports truncation", path)
		}
	}
}

// A rename is the shape a pathspec bounds worst: naming only the new side pairs no rename, and the file
// arrives as an addition over a deletion — two badges where the panel showed one move.
func TestTaskDiffFileFullKeepsARenamePaired(t *testing.T) {
	f := perPathFixture(t, "rename")
	f.manifest(t)

	got := f.file(t, "renamed.txt", "&full=1")
	var added, removed int
	for _, r := range got.Rows {
		switch r.Variant {
		case "added":
			added++
		case "removed":
			removed++
		}
	}
	if added == 0 || removed == 0 {
		t.Fatalf("renamed.txt answers as one side of a move rather than a paired rename (%d added, %d removed): %s",
			added, removed, renderRows(got.Rows))
	}
}

// The rows already drawn come from the truncated diff; un-truncating may add rows below them but must not
// rewrite the ones above, or the file moves under the reader as they expand it.
func TestTaskDiffFileFullKeepsTheTruncatedPrefix(t *testing.T) {
	f := perPathFixture(t, "prefix")
	f.manifest(t)

	truncated := f.file(t, "big.txt", "")
	if !truncated.Truncated {
		t.Fatal("big.txt is not truncated, so nothing here exercises the expand path")
	}
	full := f.file(t, "big.txt", "&full=1")
	if len(full.Rows) <= len(truncated.Rows) {
		t.Fatalf("expanding added nothing: %d rows before, %d after", len(truncated.Rows), len(full.Rows))
	}
	if renderRows(full.Rows[:len(truncated.Rows)]) != renderRows(truncated.Rows) {
		t.Errorf("expanding rewrote the rows already on screen\n got prefix: %s\nwant prefix: %s",
			renderRows(full.Rows[:len(truncated.Rows)]), renderRows(truncated.Rows))
	}
}

func renderRows(rows []git.DiffRow) string {
	var sb strings.Builder
	for _, r := range rows {
		line := "-"
		if r.LineNumber != nil {
			line = strconv.Itoa(*r.LineNumber)
		}
		fmt.Fprintf(&sb, "%s|%s|%s\n", r.Variant, line, r.Text)
	}
	return sb.String()
}
