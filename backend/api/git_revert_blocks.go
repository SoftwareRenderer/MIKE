package api

import (
	"errors"
	"strings"

	"mike/backend/git"
	"mike/pkg/logging"
)

// Reverting one change inside a file — the Review Changes panel's per-block control — writes a run of lines
// back to HEAD while the rest of the file's edit stays. It is `git apply --reverse` over a patch cut to the
// runs the request named, so git is the one that matches the lines. The request carries no content: a run is
// named by the line spans the panel read out of the parsed diff, and a span the freshly-read patch does not
// hold is refused rather than rounded to the nearest thing that fits.
// docs/git-operations.md → Revert one change block.

const (
	// maxRevertBlocks bounds one click's selection. A file's whole change is a discard, which the panel
	// already offers per path, so a request naming more runs than this is not a person picking changes.
	maxRevertBlocks = 64
	// maxRevertPatchBytes bounds the cut patch before git sees it: a bound on bytes handed to a subprocess,
	// not on what the panel showed.
	maxRevertPatchBytes = 512 << 10
)

// revertApplyFlags are the only flags this write adds to `git apply`. Zero context keeps the write to the
// named run — a hunk carrying context would take the lines around it too — and nowarn keeps a file whose
// whitespace git would complain about from being read as a refusal.
var revertApplyFlags = []string{"--unidiff-zero", "--whitespace=nowarn"}

// changeHalf names which half of a file's change a git read answers.
type changeHalf int

const (
	indexHalf changeHalf = iota // HEAD against the index
	diskHalf                    // the index against the files on disk
)

// revertHalf reads one half of a file's change as git wrote it. The flags turn off every route by which
// a repository can rewrite its own patch text — an external diff driver, a textconv filter — because
// the cut patch has to be the bytes git applies back.
func revertHalf(dir, path string, half changeHalf) (string, error) {
	argv := []string{"-C", dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color"}
	if half == indexHalf {
		argv = append(argv, "--cached")
	}
	out, err := git.Command("", append(argv, "--", path)...).CombinedOutput()
	if err != nil && !diffExitedWithChanges(err) {
		return "", gitStepError("git diff", err, out)
	}
	return string(out), nil
}

// applyPatch is which `git apply` flags one call turns on. Each field is one of the command's own flags,
// so a call site reads as the command it runs.
type applyPatch struct {
	Cached  bool // --cached: write the index, leave the files on disk alone
	Reverse bool // --reverse: put the patch's lines back
	Check   bool // --check: say whether it would land, write nothing — what makes a refused request cost nothing
}

// applyReverted runs `git apply` over dir with patch on stdin.
func applyReverted(dir, patch string, opts applyPatch) error {
	argv := append([]string{"-C", dir, "apply"}, revertApplyFlags...)
	if opts.Cached {
		argv = append(argv, "--cached")
	}
	if opts.Reverse {
		argv = append(argv, "--reverse")
	}
	if opts.Check {
		argv = append(argv, "--check")
	}
	cmd := git.Command("", argv...)
	cmd.Stdin = strings.NewReader(patch)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return gitStepError("git apply", err, out)
	}
	return nil
}

// revertAnswer is a batch answer plus the token a revert's Undo is held under. An empty token means no Undo
// is offered, and the revert stands on its own.
type revertAnswer struct {
	gitBatchAnswer
	UndoToken string `json:"undo_token,omitempty"`
}

// revertBlocks writes the named runs of one file back to HEAD, in the index and in the worktree, and returns
// the steps that put them back.
//
// A file is written only when it holds one half of a change: with the index at HEAD the worktree alone
// moves, and with the index at the worktree both do. A checkout edited after staging has two answers to
// "which lines", and neither is the one a click named.
func revertBlocks(dir, path string, staged bool, blocks []git.DiffBlock) ([]revertUndoStep, *revertRefusal, error) {
	log := logging.For(logging.Git)
	// HEAD has to hold the path: a run can only be taken back to lines that are there. The index cannot
	// answer this, which is why `discard` asks the same question the same way.
	inHead, err := headPaths(dir, []string{path})
	if err != nil {
		return nil, nil, err
	}
	if !inHead[path] {
		return nil, revertRefusalShape, nil
	}
	indexSide, err := revertHalf(dir, path, indexHalf)
	if err != nil {
		return nil, nil, err
	}
	diskSide, err := revertHalf(dir, path, diskHalf)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case indexSide != "" && diskSide != "":
		return nil, revertRefusalSplit, nil
	case indexSide == "" && diskSide == "":
		return nil, revertRefusalBoth, nil
	}
	source := diskSide
	if staged {
		source = indexSide
	}
	if source == "" {
		// The half the panel drew this change in no longer holds it.
		return nil, revertRefusalStale, nil
	}

	cut, err := git.RestrictPatchToBlocks(source, blocks, maxRevertPatchBytes)
	if err != nil {
		switch {
		case errors.Is(err, git.ErrNotPlainEdit):
			return nil, revertRefusalShape, nil
		case errors.Is(err, git.ErrPatchTooLarge):
			return nil, revertRefusalSize, nil
		case errors.Is(err, git.ErrNoChanges):
			return nil, revertRefusalBoth, nil
		}
		return nil, nil, err
	}
	if len(cut.Missing) > 0 {
		// The spans did not match. Reverting the nearest run would write outside what the reader was shown.
		log.Warnf("git revert refused %s: %d of %d runs no longer match the patch", path, len(cut.Missing), len(blocks))
		return nil, revertRefusalStale, nil
	}

	// One patch text, applied to whichever sides hold it. Both sides of a staged change are written with the
	// same bytes, which is sound only because the disk half was read empty above.
	var steps []revertUndoStep
	if staged {
		steps = append(steps, revertUndoStep{cached: true, patch: cut.Text})
	}
	steps = append(steps, revertUndoStep{patch: cut.Text})

	// Nothing is written until every step is known to land, so a refused request leaves the tree as the panel
	// drew it rather than half-reverted.
	for _, s := range steps {
		if err := applyReverted(dir, s.patch, applyPatch{Cached: s.cached, Reverse: true, Check: true}); err != nil {
			log.Warnf("git revert refused %s: %v", path, err)
			return nil, revertRefusalStale, nil
		}
	}
	for _, s := range steps {
		if err := applyReverted(dir, s.patch, applyPatch{Cached: s.cached, Reverse: true}); err != nil {
			// The check passed under the same lock, so this is a fault rather than a refusal.
			return nil, nil, gitStepError("git revert", err, nil)
		}
	}
	return steps, nil, nil
}
