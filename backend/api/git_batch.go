package api

// The bulk path write behind the Review Changes panel's staging and discard buttons: one request names
// many paths, and git answers for the group or not at all. A refused group is retried path by path, so the
// answer the panel reads counts each path — `applied` and `failed`, never a status code that averages them
// (docs/git-operations.md → Discard).

import (
	"fmt"
	"os"
	"path/filepath"

	"mike/backend/git"
	"mike/pkg/logging"
)

// gitBatchFailure is one path a batch write did not land on. Error is MIKE's own sentence; git's words go to
// the log.
type gitBatchFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// gitBatchAnswer is what a batch write answers. A refusal on some paths is still a 200, because the panel
// reports the counts and rereads git's own state; Applied and Failed are never null. The browser's copy of
// these keys is GitBatchResult in frontend/src/lib/api/git.ts.
type gitBatchAnswer struct {
	Status  string            `json:"status"`
	Action  string            `json:"action"`
	Applied []string          `json:"applied"`
	Failed  []gitBatchFailure `json:"failed"`
}

// batchPaths is a request's path list as this package uses it: at least one entry, none empty, duplicates
// collapsed so a repeated path is one write and one entry in the answer.
func batchPaths(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	paths := make([]string, 0, len(raw))
	for _, path := range raw {
		if path == "" {
			return nil, fmt.Errorf("paths must not contain an empty path")
		}
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("paths required")
	}
	return paths, nil
}

// stageOnce moves the paths between the index and HEAD in one git call. On failure the string is the sentence
// for the response and the error carries git's words for the log.
func stageOnce(dir string, paths []string, stage bool) (string, error) {
	step, argv := "add", []string{"-C", dir, "add", "--"}
	if !stage {
		step, argv = "reset", []string{"-C", dir, "reset", "HEAD", "--"}
	}
	out, err := git.Command("", append(argv, paths...)...).CombinedOutput()
	if err != nil {
		return "git " + step + " failed", gitStepError("git "+step, err, out)
	}
	return "", nil
}

// stagePaths applies one stage decision to every path in dir and says which ones landed. git refuses `add`
// outright when any pathspec matches nothing, so a refused group is retried path by path.
func stagePaths(dir string, paths []string, stage bool) ([]string, []gitBatchFailure) {
	log := logging.For(logging.Managers)
	var applied []string
	var failed []gitBatchFailure
	if _, err := stageOnce(dir, paths, stage); err != nil {
		log.Warnf("git stage refused the group, retrying each path: %v", err)
		for _, path := range paths {
			msg, err := stageOnce(dir, []string{path}, stage)
			if err != nil {
				log.Errorf("git stage failed: %v", err)
				failed = append(failed, gitBatchFailure{Path: path, Error: msg})
				continue
			}
			applied = append(applied, path)
		}
	} else {
		applied = append(applied, paths...)
	}
	// Unstaging a tracked file that is gone from disk brings it back from HEAD. A path staged as new is in no
	// commit, so git fails there and that error is ignored.
	if !stage {
		for _, path := range applied {
			if _, statErr := os.Stat(filepath.Join(dir, path)); !os.IsNotExist(statErr) {
				continue
			}
			_, _ = git.Command("", "-C", dir, "checkout", "HEAD", "--", path).CombinedOutput()
		}
	}
	return applied, failed
}

// stageActionName is the "action" field both stage endpoints report.
func stageActionName(stage bool) string {
	if stage {
		return "staged"
	}
	return "unstaged"
}

// discardFault is what every refused discard answers with; git's own words stay in the log.
const discardFault = "git discard failed"

// discardPaths reverts each path to HEAD, or removes the ones HEAD never held (docs/git-operations.md →
// Discard). A git call fails the whole group without naming the path that caused it, so a refused group is
// retried path by path.
func discardPaths(dir string, paths []string) ([]string, []gitBatchFailure) {
	log := logging.For(logging.Managers)
	inHead, err := headPaths(dir, paths)
	if err != nil {
		log.Errorf("git discard could not read HEAD: %v", err)
		// With HEAD unreadable nothing can be told a revert from a removal, so no path is touched.
		failed := make([]gitBatchFailure, 0, len(paths))
		for _, path := range paths {
			failed = append(failed, gitBatchFailure{Path: path, Error: discardFault})
		}
		return nil, failed
	}
	var revert, remove []string
	for _, path := range paths {
		if inHead[path] {
			revert = append(revert, path)
		} else {
			remove = append(remove, path)
		}
	}
	err = discardGrouped(dir, revert, remove)
	if err == nil {
		return paths, nil
	}
	log.Warnf("git discard refused the group, retrying each path: %v", err)
	var applied []string
	var failed []gitBatchFailure
	for _, path := range paths {
		if err := discardOne(dir, path, inHead[path]); err != nil {
			log.Errorf("git discard failed: %v", err)
			failed = append(failed, gitBatchFailure{Path: path, Error: discardFault})
			continue
		}
		applied = append(applied, path)
	}
	return applied, failed
}

// discardOne is a group of one: the per-path retry of whatever discardGrouped refused.
func discardOne(dir, path string, inHead bool) error {
	if inHead {
		return discardGrouped(dir, []string{path}, nil)
	}
	return discardGrouped(dir, nil, []string{path})
}

// discardGrouped reverts the inHead paths with `checkout HEAD`, which writes the index along with the
// worktree, so the staged half of an edit goes too. The rest are removed by `reset -q HEAD` (a file staged as
// new leaves the index here) and then `clean -f -q`.
func discardGrouped(dir string, inHead, notInHead []string) error {
	if len(inHead) > 0 {
		if out, err := git.Command("", append([]string{"-C", dir, "checkout", "HEAD", "--"}, inHead...)...).CombinedOutput(); err != nil {
			return gitStepError("git checkout", err, out)
		}
	}
	if len(notInHead) == 0 {
		return nil
	}
	// clean rather than deleting the path: it leaves ignored files alone, and a folder another repository
	// owns is not this one's to delete.
	for _, step := range [][]string{{"reset", "-q", "HEAD", "--"}, {"clean", "-f", "-q", "--"}} {
		argv := append([]string{"-C", dir}, step...)
		if out, err := git.Command("", append(argv, notInHead...)...).CombinedOutput(); err != nil {
			return gitStepError("git "+step[0], err, out)
		}
	}
	return nil
}
