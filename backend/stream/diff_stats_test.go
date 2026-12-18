package stream

// computeDiffStats is the one place the diff panel's numbers are computed: every producer of a
// task_diff_stats frame (the worktree watcher, the executor, the done-task snapshot) reads them from
// here, so a field must mean the same thing whichever of them sent it. A file is priced by
// git.TrackedDiffFile.ChangedLines, so the card's `+a -d` is the sum of the panel's three section headers.

import (
	"strconv"
	"strings"
	"testing"

	"mike/backend/git"
	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

func TestDiffStatsCountsVisibleFilesOnly(t *testing.T) {
	tests := []struct {
		name                 string
		tracked              map[string]*git.TrackedDiffFile
		untracked            []git.UntrackedFile
		wantTracked          int
		wantUntracked        int
		wantVisibleTracked   int
		wantVisibleUntracked int
		wantUntrackedLines   int
	}{
		{
			name: "empty",
		},
		{
			name: "single tracked file",
			tracked: map[string]*git.TrackedDiffFile{
				"a.txt": {Path: "a.txt", Added: 5, Removed: 3},
			},
			wantTracked:        5,
			wantUntracked:      3,
			wantVisibleTracked: 1,
		},
		{
			name: "multiple tracked files",
			tracked: map[string]*git.TrackedDiffFile{
				"a.txt": {Path: "a.txt", Added: 5, Removed: 3},
				"b.txt": {Path: "b.txt", Added: 2, Removed: 1},
			},
			wantTracked:        7,
			wantUntracked:      4,
			wantVisibleTracked: 2,
		},
		{
			name: "a truncated tracked file counts the lines the whole patch held",
			tracked: map[string]*git.TrackedDiffFile{
				// The rows are a payload budget; OrigAdded is git's count of the whole file.
				"large.txt": {Path: "large.txt", Added: 6, Removed: 0, Truncated: true, OrigAdded: 90},
			},
			wantTracked:        90,
			wantVisibleTracked: 1,
		},
		{
			name: "a file changed in a commit and again in the worktree counts both halves",
			tracked: map[string]*git.TrackedDiffFile{
				"both.go": {
					Path: "both.go", Rows: addedRows(5), Added: 5, HasWorking: true,
					CommittedRows: addedRows(40), CommittedAdded: 40, HasCommitted: true,
				},
			},
			wantTracked:        45,
			wantVisibleTracked: 1,
		},
		{
			name: "a committed half with no rows adds no lines",
			tracked: map[string]*git.TrackedDiffFile{
				// A move git paired at 100% similarity, and a new file with no bytes: neither has a changed row.
				"moved.go":  {Path: "moved.go", OrigPath: "old.go", HasCommitted: true},
				"blank.txt": {Path: "blank.txt", IsNew: true, HasWorking: true},
			},
			wantTracked:        0,
			wantVisibleTracked: 2,
		},
		{
			name: "excludes internal files from the tracked side",
			tracked: map[string]*git.TrackedDiffFile{
				"a.txt":        {Path: "a.txt", Added: 5, Removed: 3},
				".git/config":  {Path: ".git/config", Added: 100, Removed: 200},
				"kanban.trace": {Path: "kanban.trace", Added: 7, Removed: 7},
			},
			wantTracked:        5, // only a.txt
			wantUntracked:      3,
			wantVisibleTracked: 1,
		},
		{
			name: "excludes internal files from the untracked side",
			tracked: map[string]*git.TrackedDiffFile{
				"a.txt": {Path: "a.txt", Added: 1, Removed: 1},
			},
			untracked: []git.UntrackedFile{
				{Path: "new.txt", Lines: []string{"line1"}},
				{Path: ".git/new", Lines: []string{"spam1", "spam2", "spam3", "spam4"}},
			},
			wantTracked:          1,
			wantUntracked:        1,
			wantVisibleTracked:   1,
			wantVisibleUntracked: 1,
			wantUntrackedLines:   1, // new.txt, NOT .git/new
		},
		{
			name: "a truncated untracked file counts its original lines",
			untracked: []git.UntrackedFile{
				{Path: "new.txt", Lines: []string{"line1"}, OrigAdded: 100, Truncated: true},
			},
			wantVisibleUntracked: 1,
			wantUntrackedLines:   100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := computeDiffStats(&git.TaskDiff{Tracked: tt.tracked, Untracked: tt.untracked})
			if got.TrackedAdd != tt.wantTracked || got.TrackedDel != tt.wantUntracked {
				t.Errorf("tracked add/del = %d/%d, want %d/%d",
					got.TrackedAdd, got.TrackedDel, tt.wantTracked, tt.wantUntracked)
			}
			if got.VisibleTracked != tt.wantVisibleTracked || got.VisibleUntracked != tt.wantVisibleUntracked {
				t.Errorf("visible tracked/untracked = %d/%d, want %d/%d",
					got.VisibleTracked, got.VisibleUntracked, tt.wantVisibleTracked, tt.wantVisibleUntracked)
			}
			if got.UntrackedLines != tt.wantUntrackedLines {
				t.Errorf("UntrackedLines = %d, want %d", got.UntrackedLines, tt.wantUntrackedLines)
			}
		})
	}
}

func addedRows(n int) []git.DiffRow {
	rows := make([]git.DiffRow, n)
	for i := range rows {
		rows[i] = git.DiffRow{Variant: "added", Text: "line"}
	}
	return rows
}

// TestDiffStatsEqualGitsOwnCounts is the card against git. One file crosses the change-line budget, so the
// rows the panel received are a cut of the patch, and git's own --numstat is the answer both lanes owe.
func TestDiffStatsEqualGitsOwnCounts(t *testing.T) {
	const untrackedLines = 120

	f := newWatcherFixture(t, "count-project", "count")
	taskID := "count-task"
	taskBranch := "task/" + taskID
	if err := f.Store.CreateTask(&types.Task{
		ID: taskID, ProjectID: "count-project", Title: "counts", Status: types.StatusInProgress,
		Branch: taskBranch, BaseRef: f.MainBranch,
	}); err != nil {
		t.Fatal(err)
	}
	wm := git.NewWorktreeManager(f.Store, f.Config)
	if _, _, err := wm.CreateWorktree("count-project", taskID, taskBranch, ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	wt, err := wm.WorktreePath(taskID)
	if err != nil {
		t.Fatal(err)
	}

	// The committed half, the same file rewritten past the row budget, and a file no patch carries.
	testgit.WriteFile(t, wt, "feature.go", strings.Repeat("committed\n", 40))
	testgit.Git(t, wt, "add", "feature.go")
	testgit.Git(t, wt, "commit", "-m", "the run's commit")
	testgit.WriteFile(t, wt, "feature.go", strings.Repeat("worktree\n", 150))
	testgit.WriteFile(t, wt, "notes.md", strings.Repeat("note\n", untrackedLines))

	diffResult, err := wm.Diff(taskID, f.MainBranch, "")
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	if entry := diffResult.Tracked["feature.go"]; entry == nil || !entry.Truncated {
		t.Fatalf("the fixture must cross the change-line budget, got %+v", diffResult.Tracked["feature.go"])
	}

	ev := BuildDiffStatsEvent("count-project", taskID, diffResult)
	wantAdd, wantDel := gitNumstat(t, wt, "diff", "--numstat", f.MainBranch+"..HEAD")
	workAdd, workDel := gitNumstat(t, wt, "diff", "--numstat", "HEAD")
	// git diff names no untracked file, and the frame keeps its lines apart from TrackedAdd.
	wantAdd += workAdd + untrackedLines
	wantDel += workDel

	if got := ev.TrackedAdd + ev.UntrackedLines; got != wantAdd || ev.TrackedDel != wantDel {
		t.Errorf("card counts +%d -%d, git counts +%d -%d", got, ev.TrackedDel, wantAdd, wantDel)
	}
	if ev.UntrackedLines != untrackedLines {
		t.Errorf("UntrackedLines = %d, want %d", ev.UntrackedLines, untrackedLines)
	}
}

// gitNumstat sums git's own per-file added and removed counts for one comparison.
func gitNumstat(t *testing.T, dir string, args ...string) (added, removed int) {
	t.Helper()
	for line := range strings.SplitSeq(testgit.GitOutput(t, dir, args...), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		if fields[0] == "-" && fields[1] == "-" {
			continue
		}
		a, aerr := strconv.Atoi(fields[0])
		r, rerr := strconv.Atoi(fields[1])
		if aerr != nil || rerr != nil {
			t.Fatalf("unparsable numstat line %q", line)
		}
		added += a
		removed += r
	}
	return added, removed
}
