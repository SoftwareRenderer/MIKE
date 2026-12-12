package git

// Reverting one change inside a file cuts a patch rather than a file: the request names runs of changed
// rows by their spans, this package finds those runs in a patch it is handed, and emits them without
// context so `git apply --reverse` writes exactly them
// (docs/git-operations.md → Revert one change block).
//
// The runs are located in the patch's own bytes, never in the parsed rows: a row's text went through
// fsutil.ToText, which replaces bytes that are not UTF-8, and a patch line rebuilt from it would fail to
// apply — or apply somewhere else.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The refusals a caller turns into its own sentence. A refusal is an answer rather than a fault, so none of
// them carries git's words, which stay at the call that ran git.
var (
	// ErrNoChanges says the patch holds nothing to revert.
	ErrNoChanges = errors.New("the patch holds no change")
	// ErrNotPlainEdit says the change is not a modified file: a creation, a deletion, a move or a binary
	// file has no HEAD side to take lines back to, or no lines to take back.
	ErrNotPlainEdit = errors.New("only a modified file can be reverted by block")
	// ErrPatchTooLarge says the cut patch outgrew the bound it was asked to stay inside.
	ErrPatchTooLarge = errors.New("the selected change is too large to revert")
)

// ValidBlock reports whether a request names a run that a patch could hold. A side with no lines may name
// line 0 — that is how a change at the very start of a file is written — but a side with lines has to name
// one from 1 up.
func ValidBlock(b DiffBlock) bool {
	if b.OldLines < 0 || b.NewLines < 0 || b.OldStart < 0 || b.NewStart < 0 {
		return false
	}
	if b.OldLines == 0 && b.NewLines == 0 {
		return false
	}
	if b.OldLines > 0 && b.OldStart < 1 {
		return false
	}
	return !(b.NewLines > 0 && b.NewStart < 1)
}

// RestrictedPatch is one file's patch cut to the runs a request named.
type RestrictedPatch struct {
	// Text is a patch of its own: the file header git wrote, then one context-free hunk per matched run,
	// in the order the patch held them. It is empty exactly when Missing is not.
	Text string
	// Missing names the spans the patch does not hold. A caller writes only when it is empty.
	Missing []DiffBlock
}

// blockRun is one contiguous run of changed rows as it sits in the patch.
type blockRun struct {
	span  DiffBlock
	lines []string
}

// RestrictPatchToBlocks cuts a one-file patch to the runs want names, matched by their spans exactly. A
// span the patch does not hold is reported in Missing rather than approximated: a panel that has fallen
// behind git's answer costs a reload, never a write to lines nobody was looking at. maxBytes bounds the
// cut patch before anything is handed to git.
func RestrictPatchToBlocks(patch string, want []DiffBlock, maxBytes int) (*RestrictedPatch, error) {
	if len(want) == 0 {
		return nil, ErrNoChanges
	}
	for _, b := range want {
		if !ValidBlock(b) {
			return nil, fmt.Errorf("%w: %+v names no run a patch can hold", ErrNotPlainEdit, b)
		}
	}

	segments, err := oneFileSegment(patch)
	if err != nil {
		return nil, err
	}
	header, hunks := splitHunks(segments)

	runs := blockRuns(hunks)
	if len(runs) == 0 {
		return nil, ErrNoChanges
	}

	wanted := make(map[DiffBlock]bool, len(want))
	for _, b := range want {
		wanted[b] = true
	}
	matched := make(map[DiffBlock]bool, len(want))

	var body strings.Builder
	for _, r := range runs {
		if !wanted[r.span] {
			continue
		}
		matched[r.span] = true
		fmt.Fprintf(&body, "@@ -%d,%d +%d,%d @@\n", r.span.OldStart, r.span.OldLines, r.span.NewStart, r.span.NewLines)
		for _, l := range r.lines {
			body.WriteString(l)
			body.WriteByte('\n')
		}
	}

	missing := make([]DiffBlock, 0, len(want))
	for _, b := range want {
		if !matched[b] {
			missing = append(missing, b)
		}
	}
	res := &RestrictedPatch{Missing: missing}
	if len(missing) > 0 {
		return res, nil
	}

	var text strings.Builder
	for _, l := range header {
		text.WriteString(l)
		text.WriteByte('\n')
	}
	text.WriteString(body.String())
	if text.Len() > maxBytes {
		return nil, ErrPatchTooLarge
	}
	res.Text = text.String()
	return res, nil
}

// oneFileSegment returns the patch's one file section. Two of them means the request is not one file's
// edit — a merge diff, or a patch that was never cut to a path — and cutting it by position would attribute
// one file's lines to another.
func oneFileSegment(patch string) ([]string, error) {
	lines := strings.Split(patch, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	first, seen := -1, 0
	for i, l := range lines {
		if !strings.HasPrefix(l, "diff --git ") {
			continue
		}
		seen++
		if first < 0 {
			first = i
		}
	}
	if seen == 0 {
		return nil, ErrNoChanges
	}
	if seen > 1 {
		return nil, ErrNotPlainEdit
	}
	segment := lines[first:]
	// git's own markers for a change with no HEAD side, or no text side to take back at all.
	for _, l := range segment {
		switch {
		case strings.HasPrefix(l, "new file mode "),
			strings.HasPrefix(l, "deleted file mode "),
			strings.HasPrefix(l, "old mode "),
			strings.HasPrefix(l, "rename from "), strings.HasPrefix(l, "rename to "),
			strings.HasPrefix(l, "copy from "), strings.HasPrefix(l, "copy to "),
			strings.HasPrefix(l, "Binary files "),
			l == "--- /dev/null", l == "+++ /dev/null":
			return nil, ErrNotPlainEdit
		}
		if strings.HasPrefix(l, "@@") {
			break
		}
	}
	return segment, nil
}

// splitHunks separates the file header, written verbatim into the cut patch so the result stays a patch git
// recognises, from the hunk body lines.
func splitHunks(segment []string) (header, hunks []string) {
	for i, l := range segment {
		if strings.HasPrefix(l, "@@") {
			return segment[:i], segment[i:]
		}
	}
	return segment, nil
}

// blockRuns walks the hunk body and returns every contiguous run of changed rows with the spans the grammar
// gives them. revert_blocks_test.go pins these spans against ParseUnifiedDiff's, which is what keeps the
// two walks from drifting apart on what "one change" means.
func blockRuns(hunks []string) []blockRun {
	var runs []blockRun
	var open *blockRun

	closeOpen := func() {
		if open != nil && open.span.OldLines+open.span.NewLines > 0 {
			runs = append(runs, *open)
		}
		open = nil
	}

	var oldLine, newLine int
	inHunk := false
	for _, line := range hunks {
		if strings.HasPrefix(line, "@@") {
			closeOpen()
			m := hunkRe.FindStringSubmatch(line)
			if m == nil {
				inHunk = false
				continue
			}
			inHunk = true
			oldLine, _ = strconv.Atoi(m[1])
			newLine, _ = strconv.Atoi(m[3])
			// The counters name the next line each side has left, so a side the header wrote with 0 lines
			// starts one past the line its change sits against. ParseUnifiedDiff normalizes the same way.
			if m[2] == "0" {
				oldLine++
			}
			if m[4] == "0" {
				newLine++
			}
			continue
		}
		if !inHunk {
			continue
		}
		if line == `\ No newline at end of file` {
			// The marker belongs to the line before it, and the cut patch needs it: dropping it from a
			// run that ends the file asks git to write a newline the file does not have.
			if open != nil {
				open.lines = append(open.lines, line)
			}
			continue
		}
		if line == "" {
			// An unchanged empty line is sometimes written bare rather than as one space.
			closeOpen()
			oldLine++
			newLine++
			continue
		}
		switch line[0] {
		case '-':
			if open == nil {
				open = &blockRun{span: DiffBlock{OldStart: oldLine, NewStart: newLine}}
			}
			open.span.OldLines++
			open.lines = append(open.lines, line)
			oldLine++
		case '+':
			if open == nil {
				open = &blockRun{span: DiffBlock{OldStart: oldLine, NewStart: newLine}}
			}
			open.span.NewLines++
			open.lines = append(open.lines, line)
			newLine++
		case ' ':
			closeOpen()
			oldLine++
			newLine++
		default:
			// What the grammar has no name for is skipped rather than trusted, and does not end the hunk.
			continue
		}
	}
	closeOpen()

	// A run with nothing on one side names the line it sits against, which the counters left one past.
	for i := range runs {
		if runs[i].span.OldLines == 0 {
			runs[i].span.OldStart--
		}
		if runs[i].span.NewLines == 0 {
			runs[i].span.NewStart--
		}
	}
	return runs
}
