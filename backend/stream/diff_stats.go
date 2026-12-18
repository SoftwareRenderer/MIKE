package stream

import (
	"strings"

	"mike/backend/git"
	"mike/backend/types"
)

// diffStats counts what a task's reader sees, internal files excluded.
type diffStats struct {
	VisibleTracked   int
	VisibleUntracked int
	UntrackedLines   int
	TrackedAdd       int
	TrackedDel       int
}

// computeDiffStats prices each tracked file by git.TaskDiffFile.ChangedLines, so the card's `+a -d` is the
// sum of the three headers the diff panel puts over its sections.
func computeDiffStats(diffResult *git.TaskDiff) *diffStats {
	var untrackedLines, trackedAdd, trackedDel, visibleTracked, visibleUntracked int
	for path, f := range diffResult.Tracked {
		if git.IsInternalFile(path) {
			continue
		}
		visibleTracked++
		added, removed := f.ChangedLines()
		trackedAdd += added
		trackedDel += removed
	}
	for _, u := range diffResult.Untracked {
		if git.IsInternalFile(u.Path) {
			continue
		}
		visibleUntracked++
		if u.OrigAdded > 0 {
			untrackedLines += u.OrigAdded
		} else {
			untrackedLines += len(u.Lines)
		}
	}

	return &diffStats{
		VisibleTracked:   visibleTracked,
		VisibleUntracked: visibleUntracked,
		UntrackedLines:   untrackedLines,
		TrackedAdd:       trackedAdd,
		TrackedDel:       trackedDel,
	}
}

// BuildDiffStatsEvent assembles the task_diff_stats keys every producer shares from one computed diff. A
// producer adds only what it alone holds: a watcher's removed_files delta, and already_merged, which needs
// the target branch.
func BuildDiffStatsEvent(projectID, taskID string, diffResult *git.TaskDiff) DiffStatsEvent {
	stats := computeDiffStats(diffResult)
	return DiffStatsEvent{
		ProjectID:           projectID,
		TaskID:              taskID,
		DiffHash:            DiffHash(diffResult),
		FilesN:              stats.VisibleTracked + stats.VisibleUntracked,
		UntrackedN:          stats.VisibleUntracked,
		UntrackedLines:      stats.UntrackedLines,
		TrackedAdd:          stats.TrackedAdd,
		TrackedDel:          stats.TrackedDel,
		ChangedHashes:       diffResult.PerFileHashes(),
		StagedPaths:         diffResult.StagedPaths,
		HasCommittedChanges: diffResult.HasCommittedWork(),
	}
}

// diffStatsKeys is the frame map of the keys every producer shares.
func diffStatsKeys(ev DiffStatsEvent) map[string]any {
	return map[string]any{
		"hash":                  ev.DiffHash,
		"files_n":               ev.FilesN,
		"untracked_n":           ev.UntrackedN,
		"untracked_lines":       ev.UntrackedLines,
		"tracked_add":           ev.TrackedAdd,
		"tracked_del":           ev.TrackedDel,
		"file_hashes":           filterInternalPathsFromHashes(ev.ChangedHashes),
		"staged_paths":          filterInternalPathsFromList(ev.StagedPaths),
		"has_committed_changes": ev.HasCommittedChanges,
	}
}

// CheckAlreadyMerged returns the target branch whose merge state the caller verifies with
// worktreeMgr.IsMergedInto(). An empty result means no check runs.
func CheckAlreadyMerged(task types.Task) (targetBranch string, shouldCheck bool) {
	targetBranch = task.BaseRef
	if strings.HasPrefix(targetBranch, "fatal:") {
		return "", false
	}
	if targetBranch == "" || task.Branch == "" {
		return "", false
	}
	return targetBranch, true
}
