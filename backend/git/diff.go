package git

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"mike/backend/fsutil"
	"mike/backend/types"
	"mike/pkg/logging"
)

// maxDiffSize is the largest file diffed in full; a larger file is replaced by a size annotation.
const maxDiffSize = 1 << 20

// commitToCommitDiff runs `git diff baseRef..headRef` in dir, with baseRef defaulting to HEAD. shortStat
// comes from the unfiltered patch, so a file the binary filter stripped is still counted.
func (wm *WorktreeManager) commitToCommitDiff(dir, baseRef, headRef string) (diff string, shortStat string, annotations map[string]*fileAnnotation, err error) {
	target := baseRef
	if target == "" {
		target = "HEAD"
	}
	diff, err = Run(dir, "diff", fmt.Sprintf("%s..%s", target, headRef))
	if err != nil {
		return "", "", nil, fmt.Errorf("git diff: %w", err)
	}
	shortStat = shortStatFromDiff(diff)
	diff, annotations = wm.filterLargeBinaryDiffs(dir, diff)
	return diff, shortStat, annotations, nil
}

// Diff returns the diff of a task's worktree. With headRef it compares two refs; without it,
// the worktree against baseRef (or HEAD). The method is not named `TaskDiff`: that name belongs
// to the type it returns.
func (wm *WorktreeManager) Diff(taskID, baseRef, headRef string, skipTruncate ...bool) (*TaskDiff, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return nil, err
	}

	// A baseRef read back from git can be git's own error text, which names no ref.
	if strings.HasPrefix(baseRef, "fatal:") {
		baseRef = ""
	}

	var diffOut, shortStat string
	var untracked []UntrackedFile
	var annotations map[string]*fileAnnotation

	if headRef != "" {
		diffOut, shortStat, annotations, err = wm.commitToCommitDiff(worktreePath, baseRef, headRef)
		if err != nil {
			return nil, err
		}
	} else {
		// Only the uncommitted half: committed work is overlaid below. A checkpoint is `stash create`
		// pinned under a ref, so the working tree keeps the changes this comparison reads.
		diffOut, err = Run(worktreePath, "diff", "HEAD")
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				// git diff exits 1 when changes exist; diffOut still holds the patch.
			} else {
				return nil, fmt.Errorf("git diff: %w", err)
			}
		}
		shortStat = shortStatFromDiff(diffOut)
		diffOut, annotations = wm.filterLargeBinaryDiffs(worktreePath, diffOut)

		statusOut, err := Run(worktreePath, "status", "--porcelain")
		if err != nil {
			return nil, fmt.Errorf("git status: %w", err)
		}

		for line := range strings.SplitSeq(statusOut, "\n") {
			if len(line) >= 4 && strings.HasPrefix(line, "?? ") {
				path := strings.TrimSpace(line[3:])
				if path == "" {
					continue
				}
				filePaths := walkUntrackedEntries(worktreePath, path)
				for _, filePath := range filePaths {
					// A tracked file under an ignored directory still reaches this loop.
					if ShouldIgnorePath(filePath) {
						continue
					}
					// The read target, not the status path: an untracked symlink names a file
					// somewhere else, and "somewhere else" may be a private key.
					file, fileSize, err := UntrackedReadTarget(worktreePath, filePath)
					if err != nil {
						logging.For(logging.Git).Debugf("untracked %s: skipped: %v", filePath, err)
						continue
					}
					// Extension first, then the null-byte scan: the scan reads bytes.
					isBin := isBinaryExtension(filePath) || isBinaryContent(file, fileSize)
					if fileSize > maxDiffSize || isBin {
						_ = file.Close()
						untracked = append(untracked, UntrackedFile{
							Path:     filePath,
							FileSize: fileSize,
							IsBinary: isBin,
						})
						continue
					}
					data, err := io.ReadAll(io.LimitReader(file, maxDiffSize))
					// A read-only descriptor's Close reports nothing a diff can act on, and the bytes
					// it read are already the answer or already discarded.
					_ = file.Close()
					if err != nil {
						continue
					}
					fileLines := SplitLines(fsutil.ToText(string(data)))
					untracked = append(untracked, UntrackedFile{Path: filePath, Lines: fileLines})
				}
			}
		}
	}

	doTruncate := len(skipTruncate) == 0 || !skipTruncate[0]
	var truncatedFiles []string
	var originalStats map[string]FileChangeStats
	if doTruncate {
		originalStats = countFileChanges(diffOut)
		diffOut, truncatedFiles = truncateDiffLines(diffOut, defaultMaxChangeLines)
		for i := range untracked {
			if len(untracked[i].Lines) == 0 {
				continue
			}
			if len(untracked[i].Lines) > defaultMaxChangeLines {
				untracked[i].OrigAdded = len(untracked[i].Lines)
				untracked[i].Lines = untracked[i].Lines[:defaultMaxChangeLines]
				untracked[i].Truncated = true
			}
		}
	}

	// The staged hash is taken against HEAD, never baseRef: baseRef may name another branch, and
	// index-against-that-branch would report the whole branch divergence as staged.
	var stagedHash string
	var stagedPaths map[string]struct{}
	if headRef == "" {
		// git diff exits 1 when changes exist — output is still valid.
		stagedOut, stagedErr := Run(worktreePath, "diff", "--cached", "HEAD")
		if stagedErr != nil {
			if exitErr, ok := stagedErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				stagedHash = fmt.Sprintf("%x", sha256.Sum256([]byte(stagedOut)))
			}
		} else {
			stagedHash = fmt.Sprintf("%x", sha256.Sum256([]byte(stagedOut)))
		}
		stagedNames, namesErr := Run(worktreePath, "diff", "--cached", "--name-only", "HEAD")
		if namesErr != nil {
			if exitErr, ok := namesErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				// Exit 1 again: changes exist and the names are valid.
			} else {
				stagedNames = ""
			}
		}
		if stagedNames != "" {
			stagedPaths = make(map[string]struct{})
			for line := range strings.SplitSeq(stagedNames, "\n") {
				p := strings.TrimSpace(line)
				if p != "" {
					stagedPaths[p] = struct{}{}
				}
			}
		}
	}

	tracked := parseUnifiedDiffToFiles(diffOut, truncatedFiles, originalStats, annotations)
	if tracked == nil {
		tracked = make(map[string]*TrackedDiffFile)
	}
	if headRef == "" {
		for _, tf := range tracked {
			tf.HasWorking = true
		}
	}
	// The committed half belongs to the working-tree comparison, where HEAD is one of the two trees. A ref
	// comparison already names both trees, so merging HEAD in lists work done after the head ref.
	var committedDiff string
	if baseRef != "" && headRef == "" {
		committedOut, err := Run(worktreePath, "diff", fmt.Sprintf("%s..HEAD", baseRef))
		if err == nil && committedOut != "" {
			committedDiff = committedOut
			committedOut, committedAnnotations := wm.filterLargeBinaryDiffs(worktreePath, committedOut)
			committedFiles := parseUnifiedDiffToFiles(committedOut, nil, nil, committedAnnotations)
			for path, cf := range committedFiles {
				tf, ok := tracked[path]
				if !ok {
					// The worktree patch produced nothing for this path, so the committed patch's
					// counts stand as the entry's own.
					tf = &TrackedDiffFile{
						Path:        path,
						OrigPath:    cf.OrigPath,
						Added:       cf.Added,
						Removed:     cf.Removed,
						FileSize:    cf.FileSize,
						IsBinary:    cf.IsBinary,
						IsNew:       cf.IsNew,
						IsDeleted:   cf.IsDeleted,
						Truncated:   cf.Truncated,
						OrigAdded:   cf.OrigAdded,
						OrigRemoved: cf.OrigRemoved,
						BlobHash:    cf.BlobHash,
					}
					tracked[path] = tf
				}
				tf.adoptCommittedHalf(cf)
			}
		}
	}

	var stagedPathsList []string
	if stagedPaths != nil {
		stagedPathsList = make([]string, 0, len(stagedPaths))
		for p := range stagedPaths {
			stagedPathsList = append(stagedPathsList, p)
		}
	}

	return &TaskDiff{
		Diff:              diffOut,
		CommittedDiff:     committedDiff,
		ComparesRefs:      headRef != "",
		Tracked:           tracked,
		Untracked:         untracked,
		ShortStat:         shortStat,
		TruncatedFiles:    truncatedFiles,
		OriginalFileStats: originalStats,
		StagedHash:        stagedHash,
		StagedPaths:       stagedPathsList,
	}, nil
}

// diffRun runs one `git diff` and keeps the patch git printed on exit 1, which is how git says "there are
// changes" while printing them: a non-zero exit there is the answer, not a fault.
func diffRun(dir string, args ...string) (string, error) {
	out, err := Run(dir, args...)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return out, nil
	}
	return out, err
}

// literalPathspec asks git to treat one pathspec as a path and nothing else, so a checkout holding a file
// named like a pathspec magic — `:(exclude)foo` is a legal file name — is read as that file.
func literalPathspec(path string) string {
	return ":(literal)" + path
}

// TaskDiffFile answers one path's un-truncated diff, computed the way Diff computes that path's
// entry: the same working-tree comparison against HEAD, the same binary and size filter, and the
// baseRef..HEAD half only when the working tree is one of the two trees being compared. It exists because
// un-truncating one file by recomputing the whole task charges every file the reader is not looking at for
// the one they clicked; the truncated rows of a path still come from the cached comparison.
//
// origPath is the a/ side of a rename and joins the pathspec: a pathspec naming only the new name pairs no
// rename, and the entry arrives as an addition over a deletion instead of one moved file.
func (wm *WorktreeManager) TaskDiffFile(taskID, baseRef, path, origPath string) (*TrackedDiffFile, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return nil, err
	}
	// A baseRef read back from git can be git's own error text, which names no ref.
	if strings.HasPrefix(baseRef, "fatal:") {
		baseRef = ""
	}

	specs := []string{literalPathspec(path)}
	if origPath != "" && origPath != path {
		specs = append(specs, literalPathspec(origPath))
	}

	working, err := diffRun(worktreePath, append([]string{"diff", "HEAD", "--"}, specs...)...)
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	working, annotations := wm.filterLargeBinaryDiffs(worktreePath, working)
	tracked := parseUnifiedDiffToFiles(working, nil, nil, annotations)
	key := path
	entry := tracked[path]
	if entry == nil {
		entry = tracked[origPath]
		key = origPath
	}
	if entry != nil {
		entry.HasWorking = true
	}

	// The committed half belongs to the working-tree comparison, where HEAD is one of the two trees —
	// the same rule Diff applies, so the two answers agree on what this file's rows are.
	if baseRef != "" && entry != nil {
		committed, err := diffRun(worktreePath, append([]string{"diff", baseRef + "..HEAD", "--"}, specs...)...)
		if err == nil && committed != "" {
			committed, committedAnnotations := wm.filterLargeBinaryDiffs(worktreePath, committed)
			if cf, ok := parseUnifiedDiffToFiles(committed, nil, nil, committedAnnotations)[key]; ok {
				entry.adoptCommittedHalf(cf)
			}
		}
	}

	if entry == nil {
		return nil, nil
	}
	return entry, nil
}

// parseUnifiedDiffToFiles parses a unified diff into per-file entries, using annotations for binary or large
// files.
func parseUnifiedDiffToFiles(diff string, truncatedFiles []string, origStats map[string]FileChangeStats, annotations map[string]*fileAnnotation) map[string]*TrackedDiffFile {
	if diff == "" || !strings.Contains(diff, "\n") {
		// An empty patch can still carry the binary and large-file annotations.
		if len(annotations) > 0 {
			return annotationsToFiles(annotations)
		}
		return nil
	}

	truncatedSet := make(map[string]bool, len(truncatedFiles))
	for _, f := range truncatedFiles {
		truncatedSet[f] = true
	}

	// Repaired here because this is the only diff grammar: the patch carries the file's own bytes, and every
	// row a panel shows is parsed out of them.
	diff = fsutil.ToText(diff)

	files := make(map[string]*TrackedDiffFile)
	var current *TrackedDiffFile
	var oldLine, newLine int
	var inHunk bool

	// The run of changed rows being collected, and the row of `current.Rows` it opened.
	var blockRow = -1
	var blockOldStart, blockOldLines, blockNewStart, blockNewLines int

	// flushBlock closes the open run onto the row that started it — the row the panel draws the control on.
	// A run left open by the end of a hunk or of the patch closes the same way one ending in a context row
	// does, so a row never names rows the reader was not shown.
	flushBlock := func() {
		if blockRow < 0 || current == nil {
			return
		}
		// A side with no rows names the line the change sits against: the number the run opened on minus
		// one, which is how git's own @@ header writes a pure insertion or deletion.
		oldStart, newStart := blockOldStart, blockNewStart
		if blockOldLines == 0 {
			oldStart--
		}
		if blockNewLines == 0 {
			newStart--
		}
		current.Rows[blockRow].Block = &DiffBlock{OldStart: oldStart, OldLines: blockOldLines, NewStart: newStart, NewLines: blockNewLines}
		blockRow = -1
		blockOldLines, blockNewLines = 0, 0
	}

	lines := strings.Split(diff, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			// Closed before `current` moves, so a run never lands on the file that follows.
			flushBlock()
			aPath, bPath := extractDiffPaths(line)
			// A merge diff names one file per parent, so a later segment adds hunks to the entry the
			// first segment made rather than replacing it.
			if existing, ok := files[bPath]; ok {
				current = existing
			} else {
				current = &TrackedDiffFile{Path: bPath, Rows: nil}
				files[bPath] = current
			}
			if o := renamedFrom(aPath, bPath); o != "" {
				current.OrigPath = o
			}
			inHunk = false
			oldLine = 0
			newLine = 0
			continue
		}
		if strings.HasPrefix(line, "new file mode ") {
			if current != nil {
				current.IsNew = true
			}
			continue
		}
		if strings.HasPrefix(line, "deleted file mode ") {
			if current != nil {
				current.IsDeleted = true
			}
			continue
		}
		// A file that did not exist before has no old side to diff against. git usually also writes
		// `new file mode`, but not always, and the frontend parser reads /dev/null as a signal of its own:
		// a brand-new file shown as modified is a wrong badge, not a cosmetic miss.
		if line == "--- /dev/null" {
			if current != nil {
				current.IsNew = true
			}
			continue
		}
		if line == "+++ /dev/null" {
			if current != nil {
				current.IsDeleted = true
			}
			continue
		}
		// git's own verdict that the file cannot be diffed as text. Without this branch the notice is
		// dropped: a binary file in a commit-to-commit diff — which has no annotations, because only the
		// task-diff pipeline produces those — came back with no size, no flag and no rows, so the panel
		// showed an empty file that looks like a bug rather than a file git refuses to diff.
		if strings.HasPrefix(line, "Binary files ") {
			if current != nil {
				current.IsBinary = true
				// The row is emitted only where no annotation covers this file. filterLargeBinaryDiffs
				// keeps this line and appends `# binary-file: N`, and the task panel renders such a file
				// from FileSize/IsBinary — a row there would print the notice as prose under the size
				// label. With no annotation this line is the only explanation the file gets.
				if annotations[current.Path] == nil {
					current.Rows = append(current.Rows, DiffRow{LineNumber: nil, Variant: "context", Text: line})
				}
			}
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
			continue
		}
		// The first index line wins: a merge diff carries one per parent.
		if strings.HasPrefix(line, "index ") {
			if current != nil && current.BlobHash == "" {
				current.BlobHash = extractBlobHash(line)
			}
			continue
		}
		if strings.HasPrefix(line, "# binary-file: ") || strings.HasPrefix(line, "# large-file: ") {
			flushBlock()
			if current != nil {
				isBinary := strings.HasPrefix(line, "# binary-file: ")
				sizeStr := strings.TrimPrefix(line, "# binary-file: ")
				if !isBinary {
					sizeStr = strings.TrimPrefix(line, "# large-file: ")
				}
				if size, err := strconv.ParseInt(strings.TrimSpace(sizeStr), 10, 64); err == nil {
					current.FileSize = &size
					current.IsBinary = isBinary
				}
			}
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "@@") {
			flushBlock()
			m := hunkRe.FindStringSubmatch(line)
			if m == nil {
				// With no numbers there is nothing to number rows with, and the previous hunk's counters
				// would place them at lines the file does not have.
				inHunk = false
				continue
			}
			inHunk = true
			oldLine, _ = strconv.Atoi(m[1])
			newLine, _ = strconv.Atoi(m[3])
			// The counters name the next line each side has left to consume, so a side the header wrote with
			// 0 lines starts one past the line its change sits against. blockRuns normalizes the same way,
			// which is what makes a block's spans match the patch they came from.
			if m[2] == "0" {
				oldLine++
			}
			if m[4] == "0" {
				newLine++
			}
			continue
		}
		if !inHunk || current == nil {
			continue
		}

		if line == "\\ No newline at end of file" {
			continue
		}

		var variant string
		switch {
		case strings.HasPrefix(line, "+"):
			variant = "added"
			current.Added++
		case strings.HasPrefix(line, "-"):
			variant = "removed"
			current.Removed++
		case strings.HasPrefix(line, " "):
			variant = "context"
		case line == "":
			// An unchanged empty line is sometimes written as nothing rather than " "; dropping it would
			// shift every later number in the hunk.
			variant = "context"
		default:
			continue
		}

		ln := newLine
		if variant == "removed" {
			ln = oldLine
		}
		// A run opens on its first changed row, with each counter naming the next line on its side: the row's
		// own number where the run has rows, and one past the line it sits against where it has none.
		if variant == "context" {
			flushBlock()
		} else if blockRow < 0 {
			blockRow = len(current.Rows)
			blockOldStart, blockNewStart = oldLine, newLine
		}
		var text string
		if len(line) > 0 {
			text = line[1:]
		}
		row := DiffRow{
			LineNumber: &ln,
			Variant:    variant,
			Text:       text,
		}
		current.Rows = append(current.Rows, row)

		switch variant {
		case "removed":
			blockOldLines++
			oldLine++
		case "added":
			blockNewLines++
			newLine++
		default:
			oldLine++
			newLine++
		}
	}
	flushBlock()

	for path, f := range files {
		if len(f.Rows) == 0 && f.FileSize == nil && !f.IsNew && !f.IsDeleted && f.OrigPath == "" {
			// A blank new or deleted file has no rows, and neither has a move git pairs at 100%
			// similarity: its two names are the change, so it survives this cut.
			delete(files, path)
			continue
		}
		if truncatedSet[path] {
			f.Truncated = true
			if s, ok := origStats[path]; ok {
				f.OrigAdded = s.Added
				f.OrigRemoved = s.Removed
			}
		}
		if f.FileSize != nil {
			if ann := annotations[path]; ann != nil {
				if o := renamedFrom(ann.origPath, path); o != "" {
					f.OrigPath = o
				}
			}
		}
	}

	return files
}

// truncateDiffLines truncates a unified diff so each file holds at most maxChangeLines change lines. It
// drops lines from the end of hunks and rewrites the @@ header counts. It returns the truncated diff and the
// paths it cut.
func truncateDiffLines(diff string, maxChangeLines int) (string, []string) {
	if !strings.Contains(diff, "\n") {
		return diff, nil
	}

	lines := strings.Split(diff, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	type fileBlock struct {
		path  string
		lines []string
	}
	var blocks []fileBlock
	var cur *fileBlock

	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			if cur != nil {
				blocks = append(blocks, *cur)
			}
			// Named by diffBlockPath, so the truncation is reported to the right file.
			cur = &fileBlock{path: diffBlockPath(line), lines: []string{line}}
			continue
		}
		if cur != nil {
			cur.lines = append(cur.lines, line)
		}
	}
	if cur != nil {
		blocks = append(blocks, *cur)
	}

	var result []string
	var truncatedFiles []string

	for _, block := range blocks {
		totalChanges := 0
		for _, line := range block.lines {
			if len(line) > 0 && (line[0] == '+' || line[0] == '-') &&
				!strings.HasPrefix(line, "+++") && !strings.HasPrefix(line, "---") {
				totalChanges++
			}
		}

		needsTruncation := totalChanges > maxChangeLines
		if needsTruncation {
			truncatedFiles = append(truncatedFiles, block.path)
		}

		if !needsTruncation {
			result = append(result, block.lines...)
			continue
		}

		// The kept lines are the first maxChangeLines changes; when the limit is reached mid-hunk, the
		// @@ header counts are rewritten to what is kept and the block ends.
		keptChanges := 0
		inHunk := false
		var hunkResultIdx int
		var hunkOldStart, hunkNewStart int
		var hunkContext string
		var hunkOldLines, hunkNewLines int

		for _, line := range block.lines {
			if strings.HasPrefix(line, "@@") {
				if keptChanges >= maxChangeLines {
					break
				}
				m := hunkRe.FindStringSubmatch(line)
				if m == nil {
					// A header this function cannot read is one it must not rewrite.
					inHunk = false
					result = append(result, line)
					continue
				}
				inHunk = true
				hunkResultIdx = len(result)
				hunkOldLines = 0
				hunkNewLines = 0
				hunkOldStart, _ = strconv.Atoi(m[1])
				hunkNewStart, _ = strconv.Atoi(m[3])
				hunkContext = m[5]
				result = append(result, line)
				continue
			}
			if !inHunk {
				result = append(result, line)
				continue
			}

			if len(line) > 0 {
				if line[0] == ' ' || line[0] == '-' {
					hunkOldLines++
				}
				if line[0] == ' ' || line[0] == '+' {
					hunkNewLines++
				}
			}

			isChange := len(line) > 0 && (line[0] == '+' || line[0] == '-')
			if isChange {
				keptChanges++
				if keptChanges > maxChangeLines {
					// The overflow line is not appended, so it leaves the counts too before the
					// next file block is reached.
					if line[0] == '-' {
						hunkOldLines--
					} else {
						hunkNewLines--
					}
					break
				}
			}
			result = append(result, line)
		}

		if inHunk {
			result[hunkResultIdx] = fmt.Sprintf("@@ -%d,%d +%d,%d %s@@",
				hunkOldStart, hunkOldLines, hunkNewStart, hunkNewLines, hunkContext)
		}
	}

	return strings.Join(result, "\n"), truncatedFiles
}

// filterLargeBinaryDiffs replaces the hunks of a binary or oversize file with a size annotation, using git's
// binary marker and os.Stat for the large-file test.
func (wm *WorktreeManager) filterLargeBinaryDiffs(worktreePath, diffText string) (string, map[string]*fileAnnotation) {
	if diffText == "" {
		return diffText, nil
	}
	annotations := make(map[string]*fileAnnotation)
	var result strings.Builder
	lines := strings.Split(diffText, "\n")
	i := 0
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "diff --git ") {
			aPath, bPath := extractDiffPaths(line)

			// Scan the header for the "Binary files a/X and b/Y differ" marker and for the index line,
			// whose blob hash is the fallback size lookup.
			isBinary := false
			var binarySize int64
			var blobHash string
			result.WriteString(line + "\n")
			i++
			for i < len(lines) {
				l := lines[i]
				if strings.HasPrefix(l, "@@ ") || strings.HasPrefix(l, "diff --git ") {
					break
				}
				if strings.HasPrefix(l, "Binary files ") {
					isBinary = true
					binarySize = extractBinarySize(l)
				}
				if strings.HasPrefix(l, "index ") && blobHash == "" {
					// index abc123..def456 mode — grab the second hash (new blob)
					blobHash = extractBlobHash(l)
				}
				result.WriteString(l + "\n")
				i++
			}

			if isBinary {
				// Git confirmed binary — resolve size.
				if binarySize == 0 {
					checkPath := bPath
					if checkPath == "" || strings.Contains(line, "/dev/null") {
						checkPath = aPath
					}
					if size, ok := getFileSize(worktreePath, checkPath, blobHash, wm); ok {
						binarySize = size
					}
				}
				result.WriteString(fmt.Sprintf("# binary-file: %d\n", binarySize))
				for i < len(lines) && !strings.HasPrefix(lines[i], "diff --git ") {
					i++
				}
				annotations[bPath] = &fileAnnotation{
					path:     bPath,
					origPath: aPath,
					size:     binarySize,
					isBinary: true,
				}
				continue
			}

			// Not binary: decide whether it is a large text file.
			if size, ok := getFileSize(worktreePath, bPath, "", wm); ok && size > maxDiffSize {
				result.WriteString(fmt.Sprintf("# large-file: %d\n", size))
				for i < len(lines) && !strings.HasPrefix(lines[i], "diff --git ") {
					i++
				}
				annotations[bPath] = &fileAnnotation{
					path:     bPath,
					origPath: aPath,
					size:     size,
					isBinary: false,
				}
				continue
			}
			// Normal text file — headers already written by inner loop.
			// Continue outer loop to process hunk lines from current i position.
			continue
		}
		result.WriteString(line + "\n")
		i++
	}
	out := result.String()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, annotations
}

// walkUntrackedEntries expands "?? " entries from git status --porcelain into individual
// file paths, walking untracked directories.
func walkUntrackedEntries(worktreePath, path string) []string {
	fullPath := filepath.Join(worktreePath, path)
	// Lstat, not Stat: a symlink is neither a regular file nor a directory, so it is listed
	// neither here nor walked into. UntrackedReadTarget() judges its target.
	info, err := os.Lstat(fullPath)
	if err != nil {
		return nil
	}
	if info.Mode().IsRegular() {
		if ShouldIgnoreFile(path) {
			return nil
		}
		return []string{path}
	}
	if !info.IsDir() {
		return nil
	}
	// It's a directory — walk it recursively
	var files []string
	_ = filepath.Walk(fullPath, func(fp string, info os.FileInfo, err error) error {
		if err != nil || info == nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(worktreePath, fp)
		if err != nil {
			return nil
		}
		if ShouldIgnoreFile(rel) {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	return files
}

// TaskDiffFromRepo computes a commit-to-commit TaskDiff from a repository directory
// for a task with no worktree.
func (wm *WorktreeManager) TaskDiffFromRepo(repoPath, baseRef, headRef string, skipTruncate bool) (*TaskDiff, error) {
	if repoPath == "" || headRef == "" {
		return nil, errors.New("a commit-to-commit diff needs both a repository path and a head ref")
	}
	diffOut, shortStat, annotations, err := wm.commitToCommitDiff(repoPath, baseRef, headRef)
	if err != nil {
		return nil, err
	}

	var truncatedFiles []string
	var originalStats map[string]FileChangeStats
	if !skipTruncate {
		originalStats = countFileChanges(diffOut)
		diffOut, truncatedFiles = truncateDiffLines(diffOut, defaultMaxChangeLines)
	}
	tracked := parseUnifiedDiffToFiles(diffOut, truncatedFiles, originalStats, annotations)
	if tracked == nil {
		tracked = make(map[string]*TrackedDiffFile)
	}
	return &TaskDiff{
		Diff:              diffOut,
		ComparesRefs:      true,
		Tracked:           tracked,
		Untracked:         []UntrackedFile{},
		ShortStat:         shortStat,
		TruncatedFiles:    truncatedFiles,
		OriginalFileStats: originalStats,
	}, nil
}

// renamedFrom is the name a file moved from, or "" when it did not move. A file annotation holds the a/
// path whether or not the file moved, so each reader has to ask.
func renamedFrom(aPath, bPath string) string {
	if aPath == "" || aPath == bPath {
		return ""
	}
	return aPath
}

// extractDiffPaths extracts a/ and b/ paths from a "diff --git" header.
func extractDiffPaths(line string) (aPath, bPath string) {
	rest := strings.TrimPrefix(line, "diff --git ")

	// git C-quotes a path containing a double quote, backslash or control character, so the header
	// arrives as `diff --git "a/quo\"te.ts" "b/quo\"te.ts"`. Unhandled, the `a/` test fails and the
	// ` b/` separator sits inside the quoting, so every such file in a diff merges into one "" entry.
	if strings.HasPrefix(rest, `"`) {
		aTok, bTok := splitQuotedPathPair(rest)
		// The a/ and b/ prefixes are INSIDE the quoting (git quotes the whole `b/path` token), so they
		// are stripped after unquoting, not before.
		return stripDiffSide(unquoteGitPath(aTok), "a/"), stripDiffSide(unquoteGitPath(bTok), "b/")
	}

	// Parse "a/path b/path"
	if !strings.HasPrefix(rest, "a/") {
		return "", ""
	}
	path := rest[2:] // strip "a/"
	aPath = path
	if a, b, found := strings.Cut(path, " b/"); found {
		aPath, bPath = a, b
	} else {
		bPath = aPath
	}
	return aPath, bPath
}

// diffBlockPath returns the file path from a diff --git header, or "unknown" if unreadable.
func diffBlockPath(line string) string {
	if _, bPath := extractDiffPaths(line); bPath != "" {
		return bPath
	}
	return "unknown"
}

// TaskDiffBaseline returns the reference used to compute a task's diff and stats
// (pinned commit, divergence point, or merge-base).
func (wm *WorktreeManager) TaskDiffBaseline(task *types.Task) string {
	if wm == nil || wm.store == nil || task == nil {
		return ""
	}
	wm.refreshTaskBranch(task.ProjectID, task)
	projectPath, originBranch := "", ""
	if project, err := wm.store.Project(task.ProjectID); err == nil && project != nil {
		projectPath, originBranch = project.Path, project.OriginBranch
	}
	baseRef := wm.resolveTaskBaseline(projectPath, originBranch, task)
	forkBranch := ""
	if thread, err := wm.store.Thread(task.CurrentThreadID); err == nil && thread != nil {
		forkBranch = thread.GitBranch
	}
	return wm.resolveDiffBaseline(task.ID, baseRef, task.Branch, forkBranch)
}

// resolveDiffBaseline computes the ref to diff a task against (merge-base for forks,
// baseRef for original threads).
func (wm *WorktreeManager) resolveDiffBaseline(taskID, baseRef, taskBranch, forkBranch string) string {
	// Reject invalid baseRef values (e.g. git error messages like "fatal: ...")
	if strings.HasPrefix(baseRef, "fatal:") {
		baseRef = ""
	}
	if forkBranch == "" {
		// Original thread — diff against base_ref
		return baseRef
	}
	if forkBranch == taskBranch {
		// The task branch was switched to a thread branch, so the original baseline stands.
		return baseRef
	}
	// A forked thread: the divergence point comes from merge-base.
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return baseRef
	}
	mb, err := Run(worktreePath, "merge-base", forkBranch, taskBranch)
	if err != nil {
		return baseRef
	}
	return strings.TrimSpace(mb)
}

// shortStatFromDiff computes a git-style shortstat, omitting zero-value parts.
func shortStatFromDiff(diff string) string {
	stats := countFileChanges(diff)
	files := len(stats)
	var totalAdded, totalRemoved int
	for _, s := range stats {
		totalAdded += s.Added
		totalRemoved += s.Removed
	}
	if files == 0 {
		return ""
	}
	parts := make([]string, 0, 3)
	parts = append(parts, fmt.Sprintf("%d file%s changed", files, PluralS(files)))
	if totalAdded > 0 {
		parts = append(parts, fmt.Sprintf("%d insertion%s(+)", totalAdded, PluralS(totalAdded)))
	}
	if totalRemoved > 0 {
		parts = append(parts, fmt.Sprintf("%d deletion%s(-)", totalRemoved, PluralS(totalRemoved)))
	}
	return strings.Join(parts, ", ")
}

// UntrackedReadTarget opens a worktree-relative file and returns its size, verifying
// it is a regular file within the worktree.
func UntrackedReadTarget(worktreePath, rel string) (*os.File, int64, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return nil, 0, fmt.Errorf("path %q must be relative to the worktree", rel)
	}
	resolved, err := fsutil.Contained(filepath.Join(worktreePath, rel), []string{filepath.Clean(worktreePath)})
	if err != nil {
		return nil, 0, err
	}
	f, info, err := fsutil.OpenChecked(resolved)
	if err != nil {
		if errors.Is(err, fsutil.ErrNotRegular) {
			return nil, 0, fmt.Errorf("%s is not a regular file", rel)
		}
		return nil, 0, err
	}
	return f, info.Size(), nil
}

// stashUntrackedCommit returns the commit holding a stash's untracked files (-u).
// Git stores these in the third parent.
func (wm *WorktreeManager) stashUntrackedCommit(dir, hash string) (string, bool) {
	out, err := Run(dir, "rev-list", "--parents", "-n1", hash)
	if err != nil {
		return "", false
	}
	ancestors := strings.Fields(out)
	if len(ancestors) != 4 {
		return "", false // not a stash commit with an untracked parent
	}
	candidate := ancestors[3]
	files, err := Run(dir, "ls-tree", "-r", "--name-only", candidate)
	if err != nil || strings.TrimSpace(files) == "" {
		return "", false // nothing to overlay
	}
	return candidate, true
}

// extractBlobHash extracts the new hash from an "index" line.
func extractBlobHash(line string) string {
	line = strings.TrimPrefix(line, "index ")
	parts := strings.SplitN(line, "..", 2)
	if len(parts) == 2 {
		// Second hash may be followed by " mode..."
		hash := strings.SplitN(parts[1], " ", 2)[0]
		return hash
	}
	return ""
}

// ComputeUntrackedHash computes a SHA-256 hash for an untracked file.
func ComputeUntrackedHash(u UntrackedFile) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(u.Path+strings.Join(u.Lines, "\n"))))
}

// ParseUnifiedDiff parses raw git diff output into per-file entries, sorted by path.
func ParseUnifiedDiff(patch string) []TrackedDiffFile {
	return SortedParsedFiles(parseUnifiedDiffToFiles(patch, nil, nil, nil))
}

// stripDiffSide removes a leading "a/" or "b/" prefix.
func stripDiffSide(path, side string) string {
	return strings.TrimPrefix(path, side)
}

// SortedParsedFiles flattens a parsed map into path order for deterministic output.
func SortedParsedFiles(tracked map[string]*TrackedDiffFile) []TrackedDiffFile {
	out := make([]TrackedDiffFile, 0, len(tracked))
	for _, f := range tracked {
		if f != nil {
			out = append(out, *f)
		}
	}
	slices.SortFunc(out, func(a, b TrackedDiffFile) int {
		return strings.Compare(a.Path, b.Path)
	})
	return out
}

// annotationsToFiles creates entries from annotations for empty diffs with binary files.
func annotationsToFiles(annotations map[string]*fileAnnotation) map[string]*TrackedDiffFile {
	files := make(map[string]*TrackedDiffFile, len(annotations))
	for path, ann := range annotations {
		f := &TrackedDiffFile{
			Path:     ann.path,
			FileSize: &ann.size,
			IsBinary: ann.isBinary,
		}
		if o := renamedFrom(ann.origPath, path); o != "" {
			f.OrigPath = o
		}
		files[path] = f
	}
	return files
}

// UntrackedFile carries raw content lines: an untracked file is always new, so it has no diff.
type UntrackedFile struct {
	Path      string   `json:"path"`
	Lines     []string `json:"lines,omitempty"`     // file content lines (set for text files)
	LineCount int      `json:"line_count,omitzero"` // total line count (set when Lines is omitted)
	FileSize  int64    `json:"file_size,omitzero"`  // set when file is binary or >1MB (lines omitted)
	IsBinary  bool     `json:"is_binary,omitzero"`  // true when file is detected as binary
	Truncated bool     `json:"truncated,omitzero"`  // true when lines were truncated to maxChangeLines
	OrigAdded int      `json:"orig_added,omitzero"` // original line count before truncation
}

// DiffRow is one line of a parsed diff. Word-level inline highlighting is not modelled here: the
// frontend derives those segments itself from paired removed/added rows, in
// frontend/src/lib/utils/diff-parser.ts.
type DiffRow struct {
	LineNumber *int   `json:"lineNumber"` // null for non-code rows
	Variant    string `json:"variant"`    // "context", "added", "removed"
	Text       string `json:"text"`       // empty string for blank lines
	// Block names the run of changed rows this row starts, and sits on no other row: a row dropped by
	// truncation takes its block with it, so no control is left naming lines the reader never saw.
	Block *DiffBlock `json:"block,omitempty"`
}

// DiffBlock is one contiguous run of changed rows inside a hunk, in the coordinates the hunk's own @@
// header uses: a run with nothing on one side reports 0 lines there and a start naming the line it sits
// against. A block revert is asked for by these numbers, and the server matches them against the patch it
// reads itself (docs/git-operations.md → Revert one change block).
type DiffBlock struct {
	OldStart int `json:"oldStart"`
	OldLines int `json:"oldLines"`
	NewStart int `json:"newStart"`
	NewLines int `json:"newLines"`
}

// TrackedDiffFile holds the parsed diff of one tracked file.
//
// HasWorking and HasCommitted say which comparison the change is in — the working tree against HEAD, or
// HEAD against the base. A text file's rows say that by themselves; these two are for files that have
// none.
type TrackedDiffFile struct {
	Path          string    `json:"path"`
	OrigPath      string    `json:"origPath,omitempty"`      // original path for renames (a/ path when different from b/)
	CommittedRows []DiffRow `json:"committedRows,omitempty"` // changes committed to branch since baseRef
	Rows          []DiffRow `json:"rows"`
	Added         int       `json:"added"`
	Removed       int       `json:"removed"`
	// CommittedAdded and CommittedRemoved are the committed patch's own counts, written by
	// adoptCommittedHalf beside CommittedRows, so pricing a task need not walk those rows. A ref comparison
	// has no committed patch, so both stay 0 there.
	CommittedAdded   int    `json:"-"`
	CommittedRemoved int    `json:"-"`
	FileSize         *int64 `json:"fileSize,omitzero"`  // set for binary/large files
	IsBinary         bool   `json:"isBinary,omitzero"`  // true when file is binary (git-detected)
	IsNew            bool   `json:"isNew,omitzero"`     // true when file is newly created (from "new file mode" marker)
	IsDeleted        bool   `json:"isDeleted,omitzero"` // true when file is deleted (from "deleted file mode" marker)
	// Truncated and the two original counts are the truncation record: when the rows were cut to
	// maxChangeLines, they are what the full patch held. No Go reader — the panel shows "N of M" from them.
	Truncated    bool `json:"truncated,omitzero"`
	OrigAdded    int  `json:"origAdded,omitzero"`
	OrigRemoved  int  `json:"origRemoved,omitzero"`
	HasWorking   bool `json:"hasWorking,omitzero"`   // true when the working tree changes this file
	HasCommitted bool `json:"hasCommitted,omitzero"` // true when the branch changes this file since the base
	// BlobHash is the blob git names as the new side in the patch's index line. ComputeFileHash() hashes it.
	BlobHash string `json:"-"`
}

// TaskDiff carries two shapes: Tracked is a per-file map, for incremental updates, and Diff is the
// legacy monolithic unified diff string.
type TaskDiff struct {
	Diff          string                      `json:"diff"`
	CommittedDiff string                      `json:"-"` // committed half of a working-tree comparison: baseRef..HEAD
	Tracked       map[string]*TrackedDiffFile `json:"-"` // per-file parsed diffs (not JSON-serialized in legacy format)
	// ComparesRefs is set when the diff compares two named refs rather than the working tree. Such a
	// diff's patch is already the committed work.
	ComparesRefs bool `json:"-"`
	// ParsedFiles is the diff as an ordered array, present only when the caller asked for ?parsed=1, so
	// the browser does not run a second grammar over the same patch text. It is not named `files`: this
	// route's manifest response already uses that key for a keyed map of hashes.
	ParsedFiles       []TrackedDiffFile          `json:"parsed_files,omitempty"`
	Untracked         []UntrackedFile            `json:"untracked"`
	ShortStat         string                     `json:"short_stat"`
	TruncatedFiles    []string                   `json:"truncated_files,omitempty"`
	OriginalFileStats map[string]FileChangeStats `json:"original_file_stats,omitempty"`
	// BaseRef names the commit this comparison measured from. The panel shows it beside the head, so a
	// historical view says what it compared instead of leaving the reader to guess the baseline.
	BaseRef     string   `json:"base_ref,omitempty"`
	StagedHash  string   `json:"-"` // SHA-256 of staged state; changes diff hash when files are staged/unstaged
	StagedPaths []string `json:"-"` // paths currently staged in the index
}

// adoptCommittedHalf takes one file's committed patch — the rows the committed section draws, the counts
// parsed beside them, and the flag naming that half — so the counts can never lag the rows they came from.
func (f *TrackedDiffFile) adoptCommittedHalf(cf *TrackedDiffFile) {
	f.CommittedRows = cf.Rows
	f.CommittedAdded = cf.Added
	f.CommittedRemoved = cf.Removed
	f.HasCommitted = true
}

// ChangedLines counts the lines this file changed against the baseline: what the worktree comparison
// counted, plus what the committed patch counted — what the diff panel's sections add up to. A file the
// commit alone changed holds one number in both pairs, so it is counted once. The row budget cuts rows,
// never a count a reader is told. **docs/api-contract.md → The half a section draws is the half it counts**.
func (f *TrackedDiffFile) ChangedLines() (added, removed int) {
	added = wholeFileCount(f.OrigAdded, f.Added)
	removed = wholeFileCount(f.OrigRemoved, f.Removed)
	if len(f.CommittedRows) > 0 && (len(f.Rows) > 0 || f.HasWorking) {
		added += f.CommittedAdded
		removed += f.CommittedRemoved
	}
	return added, removed
}

// wholeFileCount is the panel's `origAdded ?? added`: a file whose patch was cut keeps the counts of the
// patch before the cut, and 0 there means no cut happened.
func wholeFileCount(whole, kept int) int {
	if whole > 0 {
		return whole
	}
	return kept
}

// CommittedHalf is the patch that counts as committed work: the baseRef..HEAD overlay of a
// working-tree diff, and the comparison itself for a ref comparison. Every task_diff_stats producer
// takes its one hash for one diff from this one answer.
func (d *TaskDiff) CommittedHalf() string {
	if d.ComparesRefs {
		return d.Diff
	}
	return d.CommittedDiff
}

// HasCommittedWork reports committed work past the baseline — what the stats frame answers as
// has_committed_changes.
func (d *TaskDiff) HasCommittedWork() bool { return d.CommittedHalf() != "" }

// HasChanges reports that the comparison holds anything to show.
func (d *TaskDiff) HasChanges() bool {
	return d.Diff != "" || d.CommittedHalf() != "" || len(d.Untracked) > 0
}

// FileChangeStats holds the added and removed line counts of one file's comparison.
type FileChangeStats struct {
	Added   int `json:"added"`
	Removed int `json:"removed"`
}

// ComputeFileHash hashes a tracked diff file's rows, so a panel reload refetches only what changed.
func ComputeFileHash(f *TrackedDiffFile) string {
	var sb strings.Builder
	// Without the blob, replacing a picture with one of the same size changes no hash, and nothing
	// refetches the new bytes.
	if f.IsBinary || f.FileSize != nil {
		fmt.Fprintf(&sb, "blob:%s\n", f.BlobHash)
		if f.FileSize != nil {
			fmt.Fprintf(&sb, "size:%d\n", *f.FileSize)
		}
	}
	// A hunkless move has no rows, so its old name is the only thing that can mark it changed.
	if f.OrigPath != "" {
		fmt.Fprintf(&sb, "rename:%s\n", f.OrigPath)
	}
	for _, row := range f.Rows {
		fmt.Fprintf(&sb, "%s:%s\n", row.Variant, row.Text)
	}
	for _, row := range f.CommittedRows {
		fmt.Fprintf(&sb, "c:%s:%s\n", row.Variant, row.Text)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(sb.String())))
}

// PerFileHashes returns one hash per file path for the tracked and untracked files. A tracked entry
// wins: an untracked file the tracked section already holds is skipped.
func (d *TaskDiff) PerFileHashes() map[string]string {
	hashes := make(map[string]string)
	for path, f := range d.Tracked {
		hashes[path] = ComputeFileHash(f)
	}
	for _, u := range d.Untracked {
		if _, exists := hashes[u.Path]; !exists {
			hashes[u.Path] = ComputeUntrackedHash(u)
		}
	}
	return hashes
}

// defaultMaxChangeLines is how many change lines of one file a diff carries before truncating.
const defaultMaxChangeLines = 60

// countFileChanges counts added and removed lines per file in a unified diff.
func countFileChanges(diff string) map[string]FileChangeStats {
	stats := make(map[string]FileChangeStats)
	if !strings.Contains(diff, "\n") {
		return stats
	}

	var currentPath string
	for line := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			// diffBlockPath keeps these counts and the parser's file keys agreeing.
			currentPath = diffBlockPath(line)
			continue
		}
		if currentPath == "" {
			continue
		}
		// A move or copy git pairs without a hunk carries no +/- row. git's --stat still counts it.
		if strings.HasPrefix(line, "rename from ") || strings.HasPrefix(line, "copy from ") {
			if _, ok := stats[currentPath]; !ok {
				stats[currentPath] = FileChangeStats{}
			}
		}
		if len(line) > 0 && line[0] == '+' && !strings.HasPrefix(line, "+++") {
			s := stats[currentPath]
			s.Added++
			stats[currentPath] = s
		} else if len(line) > 0 && line[0] == '-' && !strings.HasPrefix(line, "---") {
			s := stats[currentPath]
			s.Removed++
			stats[currentPath] = s
		}
	}
	return stats
}

// hunkRe parses a unified diff hunk header: 1=oldStart, 2=oldCount, 3=newStart, 4=newCount, 5=context.
var hunkRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))?(.*)@@`)

// fileAnnotation holds the metadata of a file whose diff was replaced with an annotation.
type fileAnnotation struct {
	path     string // b/ path (current name)
	origPath string // a/ path (empty if same as path)
	size     int64
	isBinary bool
}

// getFileSize returns the size of a diff-side file: from the working tree where the file exists, and
// from the blob otherwise.
func getFileSize(worktreePath, filePath, blobHash string, wm *WorktreeManager) (int64, bool) {
	if filePath != "" {
		fullPath := filepath.Join(worktreePath, filePath)
		if info, err := os.Stat(fullPath); err == nil && info.Mode().IsRegular() {
			return info.Size(), true
		}
	}
	if blobHash != "" {
		if size, err := wm.gitCatFileSize(blobHash); err == nil {
			return size, true
		}
	}
	return 0, false
}

// gitCatFileSize returns the size of a git blob object.
func (wm *WorktreeManager) gitCatFileSize(hash string) (int64, error) {
	out, err := Run("", "cat-file", "-s", hash)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// extractBinarySize exists because the "Binary files a/X and b/Y differ" line carries no size; the
// caller resolves the size through os.Stat() or git cat-file.
func extractBinarySize(_ string) int64 {
	return 0
}

// splitQuotedPathPair divides `"a/x" "b/x"` into its two raw quoted tokens, honouring backslash escapes
// so an escaped quote inside the first path is not mistaken for its end.
func splitQuotedPathPair(s string) (string, string) {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++ // the escaped byte is part of the token, whatever it is
		case '"':
			return s[:i+1], strings.TrimSpace(s[i+1:])
		}
	}
	return s, ""
}

// unquoteGitPath turns a git C-quoted path token into the path. strconv.Unquote speaks the same escape
// language git writes, so it is used rather than a hand-rolled subset.
func unquoteGitPath(tok string) string {
	tok = strings.TrimSpace(tok)
	if len(tok) < 2 || tok[0] != '"' || tok[len(tok)-1] != '"' {
		return tok
	}
	if unq, err := strconv.Unquote(tok); err == nil {
		return unq
	}
	// An escape strconv rejects (git writes \a, for instance) must not lose the path. The token without
	// its outer quotes is still a usable path, and beats the empty string.
	return tok[1 : len(tok)-1]
}

// binaryExts lists extensions unreadable as text; it is what labels a new file "Binary file — N bytes"
// in the diff panel. SVG is absent: it is XML source, and the separate imageExts allowlist
// in backend/exec/loop.go is what includes it.
var binaryExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".bmp": true, ".ico": true, ".tiff": true, ".tif": true,
	".avif": true, ".heic": true, ".heif": true, ".psd": true, ".ai": true,
	".raw": true, ".cr2": true, ".nef": true,
	".zip": true, ".tar": true, ".gz": true, ".bz2": true, ".xz": true,
	".7z": true, ".rar": true, ".tz": true, ".tgz": true, ".txz": true,
	".deb": true, ".rpm": true, ".jar": true, ".war": true, ".ear": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".mp3": true, ".mp4": true, ".avi": true, ".mov": true, ".wav": true,
	".webm": true, ".ogg": true, ".flac": true, ".m4a": true, ".wmv": true,
	".mkv": true, ".flv": true, ".wma": true, ".aac": true, ".ogv": true,
	".dll": true, ".so": true, ".dylib": true, ".exe": true, ".bin": true,
	".msi": true, ".dmg": true, ".appimage": true,
	".class": true, ".pyc": true, ".o": true, ".a": true, ".lib": true,
	".pdb": true, ".pyo": true,
	".pdf": true, ".doc": true, ".docx": true, ".xls": true, ".xlsx": true,
	".ppt": true, ".pptx": true,
	".sqlite": true, ".sqlite3": true, ".db": true,
	".DS_Store": true, ".git": true, ".lock": true,
}

// isBinaryExtension reports whether the path's extension is in binaryExts.
func isBinaryExtension(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return binaryExts[ext]
}

// isBinaryContent reports whether the first 1KB holds a null byte. It reads through the caller's open
// file at an offset, so the caller's own read still starts at the beginning.
func isBinaryContent(f io.ReaderAt, size int64) bool {
	if size == 0 {
		return false
	}
	buf := make([]byte, min(size, int64(1024)))
	n, _ := f.ReadAt(buf, 0)
	for i := range n {
		if buf[i] == 0 {
			return true
		}
	}
	return false
}
