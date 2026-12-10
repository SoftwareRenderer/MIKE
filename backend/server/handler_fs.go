package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"mike/backend/errs"
	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/sandbox"
	"mike/backend/types"
	"mike/pkg/logging"
)

// fsReadResponse is the JSON response for GET /api/fs/read.
type fsReadResponse struct {
	Content       string           `json:"content"`
	GutterMarkers map[int][]string `json:"gutter_markers,omitempty"`
}

// maxEditorBufferBytes is the largest buffer the editor holds in either direction: what GET /api/fs/read
// returns as `content` and what POST /api/fs/write accepts are one number, so a file a person can open is one
// they can save. It is not a security boundary, and it does not move with the file limit: this text is held
// whole, where the file limit bounds what this server forwards.
//
// Checking it before the read is the point: one request for a 4 GB file, in the working tree or in any
// commit, then costs one stat or one `cat-file -s` instead of 4 GB of memory.
const maxEditorBufferBytes int64 = 1_000_000

// fsTooLargeMessage is the answer both size checks give. A test pins it to the caps it
// describes, because a cap raised without its sentence tells the person something false.
const fsTooLargeMessage = "file too large (max 1MB)"

// gitInContext answers how to run git for a file request: in the task's worktree when
// the request named one, in the resolved checkout otherwise. The size probe and the
// read that follows must ask the same repository, so they share this rather than each
// picking a GitRunIn* variant. dir is where a streaming read of the same object runs —
// a blob cannot come back through a string return — and ok is false when there is no
// checkout to ask.
func (s *Server) gitInContext(taskID, worktreePath string) (run func(args ...string) (string, error), dir string, ok bool) {
	var wm *git.WorktreeManager
	if s.executor != nil {
		wm = s.executor.WorktreeMgr()
	}
	if wm == nil {
		return nil, "", false
	}
	if taskID != "" {
		root, err := wm.WorktreePath(taskID)
		if err != nil {
			return nil, "", false
		}
		return func(args ...string) (string, error) { return wm.GitRunInWorktreeOutput(taskID, args...) }, root, true
	}
	return func(args ...string) (string, error) { return wm.GitRunInDirOutput(worktreePath, args...) }, worktreePath, true
}

// readSized reads a body whose length was learned before the read — from a stat, or from `cat-file -s` —
// into one buffer of that size plus the one byte that catches a source longer than it promised.
// io.ReadAll cannot do this: it doubles a buffer up from nothing, so the read costs 2.3x the bytes it
// returns. The contract is that a body longer than size is read to one byte past limit and left to the
// caller's check: never a short read answered as a whole one, because a truncated file the editor can
// save back is a corrupted file.
func readSized(r io.Reader, size, limit int64) ([]byte, error) {
	if size < 0 || size > limit {
		// Nothing sized the read; grow, but stop one byte past the ceiling.
		return io.ReadAll(io.LimitReader(r, limit+1))
	}
	buf := make([]byte, size+1)
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return buf[:n], nil
	}
	if err != nil {
		return nil, err
	}
	// The promised bytes plus one arrived, so the source grew since its size was taken. Read on to the
	// byte past the ceiling and let the caller's check refuse the whole thing.
	rest, err := io.ReadAll(io.LimitReader(r, limit-int64(n)+1))
	if err != nil {
		return nil, err
	}
	return append(buf[:n], rest...), nil
}

// gitBlobSize asks git for the size of the object a "<ref>:<path>" spec names, which is
// the only way to cap a historical read before performing it. ok is false when git
// cannot answer, and the caller then reads and caps the result: the probe is the
// optimisation, the length check is the guarantee.
func gitBlobSize(runGit func(args ...string) (string, error), spec string) (int64, bool) {
	out, err := runGit("cat-file", "-s", "--end-of-options", spec)
	if err != nil {
		return 0, false
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil || size < 0 {
		return 0, false
	}
	return size, true
}

// computeGutterMarkers runs `git diff HEAD -- <path>` for one repository-relative path and marks the lines
// of the current working-tree file that diff touched, indexed 1-based. It answers nil when the file is
// untracked, the repository has no commits, or git cannot answer.
func computeGutterMarkers(s *Server, worktreePath, relPath, taskID string) map[int][]string {
	runGit, _, ok := s.gitInContext(taskID, worktreePath)
	if !ok {
		return nil
	}
	patch, err := runGit("diff", "HEAD", "--", relPath)
	if err != nil || patch == "" {
		return nil
	}
	return gutterMarkers(patch)
}

// gutterMarkers turns a patch into the editor's per-line marks: "added", "removed", "modified".
//
// It reads `git.ParseUnifiedDiff()` rather than a grammar of its own, because that is the grammar the
// diff panel's `?parsed=1` contract is written against — a second parser here would drift from it in
// exactly the cases nobody re-tests (renames, binary notices, "\ No newline at end of file").
//
// A run of removed rows owns no working-tree line, so it is marked on the line it follows; a removal
// immediately followed by an addition is a modification of the added line. A new-side row whose number
// is not the next one is the start of a new hunk, and the line before it is the last one the previous
// hunk could have marked.
func gutterMarkers(patch string) map[int][]string {
	marks := make(map[int][]string)
	for _, file := range git.ParseUnifiedDiff(patch) {
		prev := 0    // working-tree line of the last new-side row; 0 before the first
		removed := 0 // removals awaiting the row that decides added-or-modified
		for _, row := range file.Rows {
			if row.LineNumber == nil {
				continue // a binary or large-file notice: text the editor must not number
			}
			line := *row.LineNumber
			if row.Variant == "removed" {
				removed++
				continue
			}
			if line != prev+1 {
				prev = line - 1
			}
			switch row.Variant {
			case "added":
				if removed > 0 {
					marks[line] = append(marks[line], "modified")
					removed = 0
				} else {
					marks[line] = append(marks[line], "added")
				}
			default: // context
				if removed > 0 && prev > 0 {
					marks[prev] = append(marks[prev], "removed")
					removed = 0
				}
			}
			prev = line
		}
		if removed > 0 && prev > 0 {
			marks[prev] = append(marks[prev], "removed")
		}
	}
	if len(marks) == 0 {
		return nil
	}
	return marks
}

func (s *Server) handleFSWrite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		// A create rather than a save: the name must be free. See `refuseExistingTarget()`.
		Exclusive bool `json:"exclusive"`
	}
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	// The trim is a test, not a rewrite: a name of only whitespace names no file, while one that ends
	// in a space is legal and must be written as typed.
	if strings.TrimSpace(req.Path) == "" {
		JSONError(w, http.StatusBadRequest, "path is required")
		return
	}
	if int64(len(req.Content)) > maxEditorBufferBytes {
		JSONError(w, http.StatusRequestEntityTooLarge, fsTooLargeMessage)
		return
	}
	project, ok := s.requiredProject(w, r)
	if !ok {
		return
	}
	target, ok := s.fsWriteTarget(w, r, project, req.Path)
	if !ok {
		return
	}
	if req.Exclusive && !s.refuseExistingTarget(w, target) {
		return
	}
	if !s.writeContainedFile(w, target, []byte(req.Content)) {
		return
	}
	JSONResponse(w, http.StatusOK, map[string]string{"status": "written", "path": target.path})
}

// fsEntry is one row of a GET /api/fs listing.
type fsEntry struct {
	Name      string `json:"name"`
	IsDir     bool   `json:"isDir"`
	Path      string `json:"path"`
	IsGitRepo bool   `json:"isGitRepo"`
	// Ignored is git's answer about the path; the explorer dims such a row instead of hiding it.
	Ignored bool `json:"ignored"`
}

// fsContainerScope gives a sandboxed project's path the spelling its browser navigates by, and refuses
// one with no spelling inside the container. An empty worktreeRoot means the checkout, as in
// validateFSPath; ok is false after writing the response.
func (s *Server) fsContainerScope(w http.ResponseWriter, project *types.Project, worktreeRoot, path string) (string, bool) {
	if project == nil || !project.SandboxEnabled {
		return "", true
	}
	if worktreeRoot == "" {
		worktreeRoot = project.Path
	}
	spelling, ok := fsSandboxPath(worktreeRoot, project, path)
	if !ok {
		refuseNoContainerPath(w, path)
		return "", false
	}
	return spelling, true
}

// listingParent answers the `..` row: a sandboxed project stops at its container's mount root, every
// other request at the host jail's root (and at no root at all when the jail is widened). The sandboxed
// row carries no git verdict, because that parent is not a tree this request may open.
func (s *Server) listingParent(project *types.Project, sandboxPath, hostPath string) (fsEntry, bool) {
	if sandboxPath != "" {
		if sandboxPath == sandbox.MountPath(project.Name) {
			return fsEntry{}, false
		}
		return fsEntry{Name: "..", IsDir: true, Path: filepath.Dir(sandboxPath)}, true
	}
	if hostPath == string(os.PathSeparator) || s.hostRoot.IsRoot(hostPath) {
		return fsEntry{}, false
	}
	parent := filepath.Dir(hostPath)
	return fsEntry{Name: "..", IsDir: true, Path: parent, IsGitRepo: git.IsGitRepo(parent)}, true
}

// listingIsDir answers whether a row opens as a directory. A symlink is followed only while the jail
// resolves it inside the tree, so no row offers a browse the next request refuses.
func (s *Server) listingIsDir(project *types.Project, worktreeRoot, fullPath string, e fs.DirEntry) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&fs.ModeSymlink == 0 {
		return false
	}
	target := fullPath
	if project != nil {
		resolved, err := s.validateFSPath(project, worktreeRoot, fullPath)
		if err != nil {
			return false
		}
		target = resolved
	} else if _, err := s.hostRoot.Stat(fullPath); err != nil {
		return false
	}
	info, err := os.Stat(target)
	return err == nil && info.IsDir()
}

// listingSkipsName reports whether a listing offers no row for this name. `.git` is the repository's own
// state, and a row is a click target: the add-project picker would otherwise take it as a project path.
func listingSkipsName(name string) bool {
	return name == fsutil.GitDirName
}

// markIgnored fills in Ignored for the rows of a listing of dir, in one check-ignore process. The `..` row
// stays unmarked: git calls it "outside the repository", a fatal that blanks the batch.
func markIgnored(entries []fsEntry, dir string) {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name == ".." {
			continue
		}
		names = append(names, e.Name)
	}
	ignored := git.IgnoredPaths(dir, names)
	for i := range entries {
		entries[i].Ignored = ignored[entries[i].Name]
	}
}

func (s *Server) handleFS(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		path = string(os.PathSeparator)
	}
	includeFiles := r.URL.Query().Get("files") == "1"
	project, _ := s.optionalProject(r)
	var err error

	worktreePath, rootOK := s.fsWorktreeRoot(w, r, project)
	if !rootOK {
		return
	}
	// Use the form validateFSPath() returns for the host listing below, so a
	// symlinked directory cannot expose anything outside the root.
	if worktreePath != "" {
		resolved, err := s.validateFSPath(project, worktreePath, path)
		if err != nil {
			JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		path = resolved
	}

	var result struct {
		Path      string    `json:"path"`
		IsGitRepo bool      `json:"isGitRepo"`
		Entries   []fsEntry `json:"entries"`
	}
	result.Path = path
	result.Entries = []fsEntry{}

	// A browse must not start a container, so this reads the host directory; the sandbox is still
	// required to exist.
	if !s.requireSandboxAvailable(w, project) {
		return
	}
	sandboxPath, scoped := s.fsContainerScope(w, project, worktreePath, path)
	if !scoped {
		return
	}
	if sandboxPath != "" {
		result.Path = sandboxPath
	}

	var entries []fs.DirEntry
	if project == nil {
		entries, err = s.hostRoot.ReadDir(path)
		if err != nil && fsutil.IsHostRootRefusal(err) {
			JSONError(w, http.StatusForbidden, err.Error())
			return
		}
	} else {
		entries, err = os.ReadDir(path)
	}
	if err != nil {
		logging.For(logging.HTTP).Errorf("fs readdir failed: %v", err)
		JSONError(w, http.StatusNotFound, "directory not found")
		return
	}

	// One git process for the directory itself answers it for every entry too:
	// `git rev-parse` walks up the tree, so if this directory is inside a
	// repository so is everything in it. Otherwise an entry qualifies only by
	// carrying a .git of its own, which is a stat. (A rev-parse per entry cost
	// 200+ git processes for a 200-directory listing.)
	isGit := git.IsGitRepo(path)
	result.IsGitRepo = isGit

	if parent, ok := s.listingParent(project, sandboxPath, path); ok {
		result.Entries = append(result.Entries, parent)
	}

	for _, e := range entries {
		if listingSkipsName(e.Name()) {
			continue
		}
		fullPath := filepath.Join(path, e.Name())
		isDir := s.listingIsDir(project, worktreePath, fullPath, e)
		if !includeFiles && !isDir {
			continue
		}
		shown := fullPath
		if sandboxPath != "" {
			shown = filepath.Join(sandboxPath, e.Name())
		}
		result.Entries = append(result.Entries, fsEntry{
			Name:      e.Name(),
			IsDir:     isDir,
			Path:      shown,
			IsGitRepo: isGit || git.HasGitDir(fullPath),
		})
	}

	// The directory picker (no project) asks no question of git.
	if project != nil && isGit {
		markIgnored(result.Entries, path)
	}

	slices.SortStableFunc(result.Entries, func(a, b fsEntry) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})

	JSONResponse(w, http.StatusOK, result)
}

// searchWalkConcurrency is how many searches this process walks at once, so several readers cannot take the
// machine from the containers that do the work.
const searchWalkConcurrency = 2

type searchSlots chan struct{}

var fsWalkSlots = make(searchSlots, searchWalkConcurrency)

// acquire takes a slot, or answers ctx.Err() when the request that asked for one is already gone.
//
// The release is good once: running it twice would free a slot this call never held.
func (s searchSlots) acquire(ctx context.Context) (release func(), err error) {
	got := func() func() {
		var done sync.Once
		return func() { done.Do(func() { <-s }) }
	}
	select {
	case s <- struct{}{}:
		return got(), nil
	default:
	}
	started := time.Now()
	select {
	case s <- struct{}{}:
		logging.For(logging.HTTP).Debugf("fs search waited %s for a walk slot", time.Since(started).Round(time.Millisecond))
		return got(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// handleFSSearch recursively searches for files by name and, with content=1, by content.
//
// Query parameters:
//   - q: search query (required)
//   - project: project ID (required)
//   - task: optional task ID for a worktree-scoped search
//   - content: "1" to search file contents in addition to filenames
//   - case, word, regex: "1" to match case-sensitively, whole words, or a regular expression
//
// Either half answers at most searchLimit results, with truncated=true when that ceiling is why it stopped.
// A dot-prefixed file or directory is never searched; see `searchSkipsName()`.
func (s *Server) handleFSSearch(w http.ResponseWriter, r *http.Request) {

	projectID := r.URL.Query().Get("project")
	if projectID == "" {
		JSONError(w, http.StatusBadRequest, "project parameter is required")
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	taskID := r.URL.Query().Get("task")
	searchContent := r.URL.Query().Get("content") == "1"
	matchCase := r.URL.Query().Get("case") == "1"
	wholeWord := r.URL.Query().Get("word") == "1"
	useRegex := r.URL.Query().Get("regex") == "1"

	var contentRe *regexp.Regexp
	if searchContent && useRegex && q != "" {
		flags := ""
		if !matchCase {
			flags = "(?i)"
		}
		var err error
		contentRe, err = regexp.Compile(flags + q)
		if err != nil {
			JSONError(w, http.StatusBadRequest, "invalid regex: "+err.Error())
			return
		}
	}

	// The project bounds the walk whichever root is used, so one lookup covers both branches.
	project, ok := ResolveProjectID(w, s.store, projectID)
	if !ok {
		return
	}
	// projectRoot is the project directory as a search root. `validateFSPath()` decides whether this server
	// may read that directory — the same check every file request makes of the path it was handed.
	projectRoot := func() (string, error) {
		return s.validateFSPath(project, "", project.Path)
	}

	var searchRoot string

	if taskID != "" {
		// The task must exist and belong to this project.
		if _, taskErr := s.store.GetTask(projectID, taskID); taskErr != nil {
			Fail(w, taskErr, "get task", "task not found")
			return
		}
		wtPath, err := s.executor.WorktreeMgr().WorktreePath(taskID)
		if err != nil {
			logging.For(logging.HTTP).Warnf("fs resolve worktree failed: %v", err)
			Fail(w, err, "resolve worktree", "failed to resolve worktree path")
			return
		}
		// The path comes from the server rather than from the request, so the one thing left to check is that
		// it stays under the workspace dir.
		searchRoot = filepath.Clean(wtPath)
		if cleanWT := s.configStore.WorkspaceDir(); cleanWT != "" {
			if !strings.HasPrefix(searchRoot, cleanWT+string(filepath.Separator)) && searchRoot != cleanWT {
				JSONError(w, http.StatusForbidden, "worktree path outside allowed workspace")
				return
			}
		}
		// The executor creates the worktree when the task first runs, so a task that has not run has no
		// directory of its own yet. The files its chat input can name are the ones in the project directory.
		if info, statErr := os.Stat(searchRoot); statErr != nil || !info.IsDir() {
			if searchRoot, err = projectRoot(); err != nil {
				JSONError(w, http.StatusForbidden, err.Error())
				return
			}
		}
	} else {
		var err error
		if searchRoot, err = projectRoot(); err != nil {
			JSONError(w, http.StatusForbidden, err.Error())
			return
		}
	}
	if !s.requireSandboxAvailable(w, project) {
		return
	}

	release, slotErr := fsWalkSlots.acquire(r.Context())
	if slotErr != nil {
		Fail(w, slotErr, "fs search", "request cancelled")
		return
	}
	defer release()

	// The predicate is compiled once and the walk owns the walk order, the ignores and the limit; the
	// handler keeps the part only it can do, which is deciding what directory the request may see.
	results, truncated := fsSearch{
		root:      searchRoot,
		query:     q,
		matchCase: matchCase,
		wholeWord: wholeWord,
		useRegex:  useRegex,
		content:   searchContent,
		contentRe: contentRe,
		limit:     searchLimit,
	}.walk(r.Context())

	if results == nil {
		results = []searchResult{}
	}
	JSONResponse(w, http.StatusOK, map[string]any{
		"root":      searchRoot,
		"results":   results,
		"truncated": truncated,
	})
}

// searchMaxFileBytes: with no matches to stop at, a content search would read the whole file.
const searchMaxFileBytes int64 = 2 << 20

// searchMaxTextBytes caps the line text a content result carries, so the answer's size follows searchLimit
// rather than the tree's largest file. A match is still judged on the whole line.
const searchMaxTextBytes = 4 << 10

// searchBinarySniffBytes is how much of a file decides that it is binary and unreadable.
const searchBinarySniffBytes = 8192

// searchLimit is how many results either half of a search answers; a content result is one matching line.
const searchLimit = 1000

// lineMatcher is a search request's content predicate, built once for the whole walk. It answers questions
// about bytes, so matching a line copies nothing.
type lineMatcher struct {
	query     []byte // folded to lower case unless matchCase
	matchCase bool
	wholeWord bool
	useRegex  bool
	re        *regexp.Regexp // set for a pattern search; the handler compiled it or answered 400
	scratch   []byte         // fold buffer, reused for every line
}

func newLineMatcher(q string, matchCase, wholeWord, useRegex bool, re *regexp.Regexp) *lineMatcher {
	if !matchCase {
		q = strings.ToLower(q)
	}
	return &lineMatcher{query: []byte(q), matchCase: matchCase, wholeWord: wholeWord, useRegex: useRegex, re: re}
}

// matchesLine reports whether one line answers the query. An empty query matches every line.
func (m *lineMatcher) matchesLine(line []byte) bool {
	if len(m.query) == 0 {
		return true
	}
	if m.useRegex {
		if !m.wholeWord {
			return m.re.Match(line)
		}
		return matchesWholeWord(m.re, line)
	}
	hay := line
	if !m.matchCase {
		hay = m.fold(line)
	}
	if !m.wholeWord {
		return bytes.Contains(hay, m.query)
	}
	for idx := 0; idx+len(m.query) <= len(hay); {
		pos := bytes.Index(hay[idx:], m.query)
		if pos < 0 {
			return false
		}
		if wordBounded(hay, idx+pos, idx+pos+len(m.query)) {
			return true
		}
		idx += pos + 1
	}
	return false
}

// wordBounded is the whole-word rule the edit tool applies to the same bytes, so a replacement is never
// offered for a match the search did not list.
func wordBounded(hay []byte, start, end int) bool {
	return (start == 0 || !types.IsWordByte(hay[start-1])) &&
		(end >= len(hay) || !types.IsWordByte(hay[end]))
}

// matchesWholeWord reports whether a pattern lands inside word boundaries of hay anywhere. Both halves of a
// search answer a whole-word query here.
func matchesWholeWord(re *regexp.Regexp, hay []byte) bool {
	for _, span := range re.FindAllIndex(hay, -1) {
		if wordBounded(hay, span[0], span[1]) {
			return true
		}
	}
	return false
}

// fold lower-cases a line into the matcher's buffer, which allocates nothing once grown. It decodes runes
// itself rather than calling strings.ToLower, which allocates a copy per line; the two answer differently
// only for the final-sigma rule.
func (m *lineMatcher) fold(line []byte) []byte {
	m.scratch = append(m.scratch[:0], line...)
	for i, b := range line {
		if b >= utf8.RuneSelf {
			return m.foldRunes(line, i)
		}
		if b >= 'A' && b <= 'Z' {
			m.scratch[i] = b + ('a' - 'A')
		}
	}
	return m.scratch
}

// foldRunes finishes the fold from line's first non-ASCII byte, appending what it decodes: a folded rune is
// not the same length as the rune it replaces.
func (m *lineMatcher) foldRunes(line []byte, i int) []byte {
	out := m.scratch[:i]
	for i < len(line) {
		r, size := utf8.DecodeRune(line[i:])
		if r == utf8.RuneError && size == 1 {
			out = append(out, line[i]) // keep an invalid byte as it is
			i++
			continue
		}
		out = utf8.AppendRune(out, unicode.ToLower(r))
		i += size
	}
	m.scratch = out
	return out
}

// contentReader holds the one buffer a content search reads whole files through, so a walk allocates once
// and every line is a slice of it rather than a copy.
type contentReader struct {
	data []byte
}

// scanFile reports one file's matching lines through onMatch, which returns false to stop reading.
func (c *contentReader) scanFile(path string, m *lineMatcher, onMatch func(lineNum int, line []byte) bool) {
	// Opened by identity: the walk refused a link at this name, and the task owns the directory holding it.
	// The size below is read from that same open, and a refusal skips one file, not the search.
	f, info, err := fsutil.OpenChecked(path)
	if err != nil {
		return
	}
	defer f.Close()

	if info.Size() > searchMaxFileBytes {
		return
	}
	size := int(info.Size())

	buf := c.buffer(size)
	n, _ := io.ReadFull(f, buf[:min(size, searchBinarySniffBytes)])
	// A null byte in the first 8KB means the file is binary and skipped. The head is read on its own so a
	// large binary is not paid for in full only to learn what it is.
	if bytes.IndexByte(buf[:n], 0) < 0 {
		if n < size {
			more, _ := io.ReadFull(f, buf[n:size])
			n += more
		}
		c.scan(buf[:n], m, onMatch)
	}
}

// buffer returns the walk's one read buffer, grown to the largest file it has seen. A file that shrank
// after the stat is searched as far as it goes.
func (c *contentReader) buffer(size int) []byte {
	if cap(c.data) < size {
		c.data = make([]byte, size)
	}
	return c.data[:size]
}

// scan walks the buffer line by line. Every line is a subslice, so nothing is copied to find a match.
func (c *contentReader) scan(data []byte, m *lineMatcher, onMatch func(lineNum int, line []byte) bool) {
	lineNum := 0
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i+1], data[i+1:]
		} else {
			data = nil
		}
		lineNum++
		line = trimEOL(line)
		if !m.matchesLine(line) {
			continue
		}
		if !onMatch(lineNum, truncateLine(line)) {
			return
		}
	}
}

// trimEOL drops the line terminator from a line of a file, whose convention is not known here.
func trimEOL(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r"))
}

func truncateLine(line []byte) []byte {
	if len(line) <= searchMaxTextBytes {
		return line
	}
	for i := searchMaxTextBytes; i > 0; i-- {
		if utf8.RuneStart(line[i]) {
			return line[:i]
		}
	}
	return line[:searchMaxTextBytes]
}

// errStopWalk is a sentinel error to stop filepath.WalkDir early.
var errStopWalk = fmt.Errorf("stop walk: limit reached")

// optionalProject resolves the optional `project` query parameter, and answers nil when it is absent.
func (s *Server) optionalProject(r *http.Request) (*types.Project, error) {
	projectID := r.URL.Query().Get("project")
	if projectID == "" {
		return nil, nil
	}
	project, err := s.store.GetProject(projectID)
	if err != nil {
		return nil, fmt.Errorf("project not found")
	}
	return project, nil
}

// requiredProject is `optionalProject()` for the file endpoints that cannot work without one: the
// project is what the path is jailed to, so a request naming none has nothing to jail against.
// ok is false after writing the response.
func (s *Server) requiredProject(w http.ResponseWriter, r *http.Request) (*types.Project, bool) {
	project, err := s.optionalProject(r)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if project == nil {
		JSONError(w, http.StatusBadRequest, "project parameter is required")
		return nil, false
	}
	return project, true
}

// fsWorktreeRoot answers which host directory a file request operates on: the task's
// worktree when ?task names one, otherwise the project checkout. An empty root means
// neither was supplied, which /api/fs allows for a bare browse. ok is false after
// writing the response.
func (s *Server) fsWorktreeRoot(w http.ResponseWriter, r *http.Request, project *types.Project) (root string, ok bool) {
	return s.fsWorktreeRootForTask(w, project, r.URL.Query().Get("task"))
}

// fsWorktreeRootForTask is `fsWorktreeRoot()` with the task as an argument: a paste across projects names
// two trees and only one can be the request's own ?task=. The ownership check runs here for both.
func (s *Server) fsWorktreeRootForTask(w http.ResponseWriter, project *types.Project, taskID string) (root string, ok bool) {
	if taskID == "" {
		if project != nil {
			return project.Path, true
		}
		return "", true
	}
	if err := s.requireTaskOwnership(project, taskID); err != nil {
		if errs.IsNotFound(err) {
			Fail(w, err, "get task", "task not found in project")
			return "", false
		}
		JSONError(w, http.StatusBadRequest, err.Error())
		return "", false
	}
	wtPath, err := s.executor.WorktreeMgr().WorktreePath(taskID)
	if err != nil {
		Fail(w, err, "resolve worktree", "task worktree not found")
		return "", false
	}
	return wtPath, true
}

// requireTaskOwnership ties the two independent query parameters of a file request together: ?project
// and ?task arrive uncorrelated, so without this check a request could name one of its projects and
// another project's task, and aim every file operation — and, for a sandboxed project, every command — at
// that task's worktree and container.
func (s *Server) requireTaskOwnership(project *types.Project, taskID string) error {
	if taskID == "" {
		return nil
	}
	if project == nil {
		return fmt.Errorf("the task parameter requires a project")
	}
	if _, err := s.store.GetTask(project.ID, taskID); err != nil {
		return fmt.Errorf("task %q not found in project %q: %w", taskID, project.ID, err)
	}
	return nil
}

// requireSandboxAvailable refuses a request whose project wants a sandbox the server cannot run — it
// gates availability, not the jail. The file routes answer from the host directory the container
// bind-mounts (docs/api-contract.md → The Explorer's file routes act on the host bytes); ok is false
// after writing the response.
func (s *Server) requireSandboxAvailable(w http.ResponseWriter, project *types.Project) bool {
	if project == nil || !project.SandboxEnabled {
		return true
	}
	if !s.sandboxMgr.IsAvailable() {
		JSONError(w, http.StatusBadGateway, "sandbox is enabled but not available")
		return false
	}
	return true
}

// fsSandboxPath returns the in-container path for p, which may arrive either as a host path under the
// worktree or as a container path under the project's mount, and reports false when p names no file in
// this project's container. The host half resolves the root first: validateFSPath() answers a
// symlink-resolved path, and a filepath.Rel() against the unresolved root lands between two trees.
func fsSandboxPath(worktreePath string, project *types.Project, p string) (string, bool) {
	clean := filepath.Clean(p)
	if _, ok := sandbox.TrimMountPrefix(project.Name, clean); ok {
		return clean, true // already a container path
	}
	root := worktreePath
	if resolved, err := filepath.EvalSymlinks(worktreePath); err == nil {
		root = resolved
	}
	return sandbox.HostToContainer(root, project.Name, clean)
}

// refuseNoContainerPath answers a path the file jail accepted but that no container path names — a file
// of the checkout named by a request that also named a task, whose container mounts only the worktree.
// The browser sees one containment refusal either way.
func refuseNoContainerPath(w http.ResponseWriter, path string) {
	logging.For(logging.HTTP).Warnf("no container path names %s: it is not under the tree the request named", path)
	JSONError(w, http.StatusBadRequest, fsutil.ErrOutside.Error())
}

// projectFSRoots is what a project-scoped file request is contained to: the checkout plus,
// when the request names a task, that task's worktree. Never the workspace dir.
func projectFSRoots(project *types.Project, worktreeRoot string) []string {
	roots := []string{filepath.Clean(project.Path)}
	if worktreeRoot == "" {
		return roots
	}
	if wt := filepath.Clean(worktreeRoot); wt != roots[0] {
		roots = append(roots, wt)
	}
	return roots
}

// fsDeletionProtections is the set no file operation may remove or move away: the request's own trees,
// every registered project's checkout, the worktree directory, the database directory and the working
// directory. It is not the jail and must never feed it — the jail answers what a request may touch, not
// what MIKE owns.
func (s *Server) fsDeletionProtections(scopeRoots ...[]string) []string {
	protected := []string{}
	for _, roots := range scopeRoots {
		protected = append(protected, roots...)
	}
	projects, err := s.store.ListProjects()
	if err != nil {
		// Keep the scope's own roots rather than refuse every delete.
		logging.For(logging.HTTP).Warnf("deletion protections incomplete, project list unreadable: %v", err)
	} else {
		for _, p := range projects {
			protected = append(protected, p.Path)
		}
	}
	if s.configStore != nil {
		protected = append(protected, s.configStore.WorkspaceDir(), s.configStore.DatabaseDir())
	}
	if cwd, err := os.Getwd(); err == nil {
		protected = append(protected, cwd)
	}
	return protected
}

// validateFSPath returns the host form of path, jailed to `projectFSRoots()` with every symlink resolved.
// The caller opens the returned path; a container operation converts it with `fsSandboxPath()`, which
// takes the host form.
//
// A refusal is logged with both paths and returned as fsutil.ErrOutside alone, because every caller
// answers the browser with err.Error(): the host path a symlink committed into a repository resolves to
// is the server's to read, not the requester's.
func (s *Server) validateFSPath(project *types.Project, worktreeRoot, path string) (string, error) {
	if project == nil {
		return path, nil // no project constraint
	}
	cleanPath := filepath.Clean(path)

	// A container spelling becomes the host file it stands for before the jail looks at it: a checkout
	// can sit at /home/sandbox/<its own name>, where the two spellings are one string.
	if strings.HasPrefix(cleanPath, sandbox.MountRootPath()+string(filepath.Separator)) {
		host, ok := "", false
		if project.SandboxEnabled {
			// The tree the request names — the task's worktree when it named one. ContainerToHost()
			// on an empty root answers ".", which names no file and jails to nothing.
			root := worktreeRoot
			if root == "" {
				root = project.Path
			}
			host, ok = sandbox.ContainerToHost(root, project.Name, cleanPath)
		}
		// Also the refusal for a project with no container, another project's mount and a lookalike
		// mount name.
		if !ok {
			return "", fmt.Errorf("path outside allowed project directory")
		}
		cleanPath = filepath.Clean(host)
	}

	resolved, err := fsutil.Contained(cleanPath, projectFSRoots(project, worktreeRoot))
	if err != nil {
		logging.For(logging.HTTP).Warnf("file path refused: %v", err)
		return "", fsutil.ErrOutside
	}
	return resolved, nil
}

// refusePathJail answers a path that changed after the containment check: whoever owns the directory
// moved other bytes under that name.
func refusePathJail(w http.ResponseWriter, hostPath string) {
	logging.For(logging.HTTP).Warnf("file refused, path changed after containment: %s", hostPath)
	JSONError(w, http.StatusBadRequest, fsutil.ErrOutside.Error())
}

// openJailedFile is the second half of `validateFSPath()`: it opens the path that check returned through
// `fsutil.OpenVerified()` and maps the refusal onto the response. The caller closes the file.
func openJailedFile(w http.ResponseWriter, hostPath string, before os.FileInfo) (*os.File, os.FileInfo, bool) {
	f, info, err := fsutil.OpenVerified(hostPath, before)
	if err != nil {
		switch {
		case errors.Is(err, fsutil.ErrSwapped):
			refusePathJail(w, hostPath)
		case errors.Is(err, fsutil.ErrNotRegular):
			JSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, os.ErrNotExist):
			JSONError(w, http.StatusNotFound, safeNotFoundError())
		default:
			Fault(w, "read file", err)
		}
		return nil, nil, false
	}
	return f, info, true
}

// fsTarget is a contained write destination and the roots its parent creation stays inside.
type fsTarget struct {
	path  string
	roots []string
}

// fsScope is what a request settles before touching any path: which tree it names, and which
// roots nothing may leave.
type fsScope struct {
	project      *types.Project
	worktreePath string
	roots        []string
}

// fsBatchPaths reads the `path` keys of a request that takes several paths — one per Explorer row — in
// the order the caller named them. It answers the request when there are none, or more than
// maxFSOpsBatch; ok is false after the response is written.
func fsBatchPaths(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	asked := r.URL.Query()["path"]
	if len(asked) == 0 {
		JSONError(w, http.StatusBadRequest, "path is required")
		return nil, false
	}
	if len(asked) > maxFSOpsBatch {
		JSONError(w, http.StatusBadRequest, "too many paths (max "+strconv.Itoa(maxFSOpsBatch)+")")
		return nil, false
	}
	return asked, true
}

// fsRequestScope answers the request-level questions every file request shares, read or write: which tree
// it names (?task= must belong to ?project=), and whether the host can run that tree's sandbox. The order
// matters, because each check is a precondition of the next. project must not be nil, and ok is false
// after the response is written.
func (s *Server) fsRequestScope(w http.ResponseWriter, r *http.Request, project *types.Project) (fsScope, bool) {
	return s.fsScopeForTask(w, project, r.URL.Query().Get("task"))
}

// fsScopeForTask is `fsRequestScope()` for a tree named by an id rather than by the query — the second
// tree of a cross-project paste. Every scope a request honours is built here, so no call site can skip the
// ownership and sandbox checks.
func (s *Server) fsScopeForTask(w http.ResponseWriter, project *types.Project, taskID string) (fsScope, bool) {
	worktreePath, ok := s.fsWorktreeRootForTask(w, project, taskID)
	if !ok {
		return fsScope{}, false
	}
	if !s.requireSandboxAvailable(w, project) {
		return fsScope{}, false
	}
	return fsScope{project: project, worktreePath: worktreePath, roots: projectFSRoots(project, worktreePath)}, true
}

// fsScopeTarget resolves one path of a scope to the host file it names, or an error when that file is
// outside the scope's roots once symlinks are followed. The caller opens the returned path.
func (s *Server) fsScopeTarget(scope fsScope, path string) (fsTarget, error) {
	// Convert the container path first: only a host path can be checked.
	if scope.project.SandboxEnabled {
		if host, ok := sandbox.ContainerToHost(scope.worktreePath, scope.project.Name, path); ok {
			path = host
		}
	}
	// Writing through a symlink planted in the project would land wherever it points, so the write uses
	// the path `validateFSPath()` resolved.
	resolved, err := s.validateFSPath(scope.project, scope.worktreePath, path)
	if err != nil {
		return fsTarget{}, err
	}
	return fsTarget{path: resolved, roots: scope.roots}, nil
}

// gitSegmentRefusal refuses a path inside .git, because a repository's own files are not what these
// endpoints edit. Check the resolved path, since a symlink can point into .git without naming it, and
// keep this out of `fsScopeTarget()` so that reads can still open .git.
func gitSegmentRefusal(path string) error {
	if fsutil.HasGitSegment(path) {
		return fsutil.ErrGitPath
	}
	return nil
}

// requireNoGitSegment answers the request when its target is inside .git.
// ok is false after the response is written.
func requireNoGitSegment(w http.ResponseWriter, target fsTarget) bool {
	if err := gitSegmentRefusal(target.path); err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// fsWriteTarget is one path through both halves: the request's scope, then the target inside it.
// ok is false after the response is written.
func (s *Server) fsWriteTarget(w http.ResponseWriter, r *http.Request, project *types.Project, path string) (fsTarget, bool) {
	scope, ok := s.fsRequestScope(w, r, project)
	if !ok {
		return fsTarget{}, false
	}
	target, err := s.fsScopeTarget(scope, path)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return fsTarget{}, false
	}
	if !requireNoGitSegment(w, target) {
		return fsTarget{}, false
	}
	return target, true
}

// refuseExistingTarget answers a create whose name already belongs to something. The name is asked of
// the jail the write itself walks, so a link planted at it is refused rather than followed. ok is false
// after writing the response.
func (s *Server) refuseExistingTarget(w http.ResponseWriter, target fsTarget) bool {
	_, err := fsutil.NewContainedRoots(target.roots...).Stat(target.path)
	if err == nil {
		JSONError(w, http.StatusBadRequest, "path already exists")
		return false
	}
	if s.hostRefused(w, err) {
		return false
	}
	return true
}

// writeContainedFile writes content to a target that `fsWriteTarget()` already contained, creating its
// parent directories on the way. The target must come from `fsWriteTarget()`: the parent creation resolves
// ".." on the host and the task owns that directory, so the walk is contained rather than a mkdir. ok is
// false after writing the response.
func (s *Server) writeContainedFile(w http.ResponseWriter, target fsTarget, content []byte) bool {
	jailed := fsutil.NewContainedRoots(target.roots...)
	if err := jailed.MkdirAll(filepath.Dir(target.path), 0755); err != nil {
		if fsutil.IsHostRootRefusal(err) {
			JSONError(w, http.StatusForbidden, err.Error())
			return false
		}
		logging.For(logging.HTTP).Errorf("fs mkdir failed: %v", err)
		JSONError(w, http.StatusInternalServerError, "create directory failed")
		return false
	}
	// Not a plain write: a save that dies halfway must not leave a truncated file.
	if err := fsutil.WriteFileAtomic(target.path, content); err != nil {
		logging.For(logging.HTTP).Errorf("fs write failed: %v", err)
		JSONError(w, http.StatusInternalServerError, "write file failed")
		return false
	}
	return true
}

// resolveGitIdentity returns the identity a new repository's first commit would carry, falling back to the
// operator's global git config. An empty result makes the caller refuse the request, because the
// repository it is about to create could never be committed to.
func resolveGitIdentity() (string, string) {
	return git.ResolveAuthorIdentity(git.GlobalConfig)
}

// hostStat is the stat a file request uses: the host jail when no project is named, the host itself when one is.
func (s *Server) hostStat(project *types.Project) func(string) (fs.FileInfo, error) {
	if project == nil {
		return s.hostRoot.Stat
	}
	return os.Stat
}

// hostRefused writes the 403 for a host jail refusal and returns true when the caller must return. A
// jailed fsutil helper says the same thing for a project's own roots, so no project check gates it.
func (s *Server) hostRefused(w http.ResponseWriter, err error) bool {
	if err != nil && fsutil.IsHostRootRefusal(err) {
		JSONError(w, http.StatusForbidden, err.Error())
		return true
	}
	return false
}

// decodeTrimmedPath reads the `path` field of a JSON body, trims it, and answers the request when
// nothing is left. ok is false after the response is written.
func decodeTrimmedPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		Path string `json:"path"`
	}
	if !httputil.DecodeJSON(w, r, &req) {
		return "", false
	}
	req.Path = strings.TrimSpace(req.Path)
	if req.Path == "" {
		JSONError(w, http.StatusBadRequest, "path is required")
		return "", false
	}
	return req.Path, true
}

func (s *Server) handleFSInitGit(w http.ResponseWriter, r *http.Request) {
	reqPath, ok := decodeTrimmedPath(w, r)
	if !ok {
		return
	}

	project, err := s.optionalProject(r)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// With a project the path is jailed to it like every other fs endpoint; with none the host
	// jail decides.
	stat := s.hostStat(project)
	if project != nil {
		resolved, err := s.validateFSPath(project, "", reqPath)
		if err != nil {
			JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		reqPath = resolved
	}

	if !s.requireSandboxAvailable(w, project) {
		return
	}
	if _, scopeOK := s.fsContainerScope(w, project, "", reqPath); !scopeOK {
		return
	}
	info, err := stat(reqPath)
	if s.hostRefused(w, err) {
		return
	}
	if err != nil {
		JSONError(w, http.StatusBadRequest, "path does not exist")
		return
	}
	if !info.IsDir() {
		JSONError(w, http.StatusBadRequest, "path is not a directory")
		return
	}
	if git.IsGitRepo(reqPath) {
		JSONError(w, http.StatusBadRequest, "path is already a git repository")
		return
	}

	name, email := resolveGitIdentity()
	if name == "" {
		JSONError(w, http.StatusBadRequest, "git user.name is not set — set GIT_AUTHOR_NAME, or run: git config --global user.name '<value>'")
		return
	}
	if email == "" {
		JSONError(w, http.StatusBadRequest, "git user.email is not set — set GIT_AUTHOR_EMAIL, or run: git config --global user.email '<value>'")
		return
	}

	cmd := git.Command("", "-C", reqPath, "init")
	if _, err := cmd.CombinedOutput(); err != nil {
		Fault(w, "git init", err)
		return
	}

	// This directory belongs to the person rather than to the server, so the write goes through the
	// atomic writer, which refuses a symlink standing at the name.
	readmePath := filepath.Join(reqPath, "README.md")
	if err := fsutil.WriteFileAtomic(readmePath, []byte("# "+filepath.Base(reqPath)+"\n")); err != nil {
		Fault(w, "create README.md", err)
		return
	}

	cmd = git.Command("", "-C", reqPath, "add", "README.md")
	if _, err := cmd.CombinedOutput(); err != nil {
		Fault(w, "git add", err)
		return
	}
	// The pair the check above insisted on goes to both places git reads an identity from, which is
	// `git.RunWithIdentity()`'s job rather than this call site's.
	if _, err := git.RunWithIdentity("", git.Identity{Name: name, Email: email},
		"-C", reqPath, "commit", "-m", "Initial commit"); err != nil {
		Fault(w, "git commit", err)
		return
	}

	JSONResponse(w, http.StatusOK, map[string]string{"status": "ok", "path": reqPath})
}

func (s *Server) handleFSMkdir(w http.ResponseWriter, r *http.Request) {
	reqPath, ok := decodeTrimmedPath(w, r)
	if !ok {
		return
	}

	project, err := s.optionalProject(r)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	worktreePath, rootOK := s.fsWorktreeRoot(w, r, project)
	if !rootOK {
		return
	}

	if !s.requireSandboxAvailable(w, project) {
		return
	}
	// A path with no project behind it is the picker's, which fsutil.HostRoot contains; a project's path
	// is contained to the roots the request named.
	stat := s.hostStat(project)
	var mkdir func(string) error
	if project != nil {
		resolved, err := s.validateFSPath(project, worktreePath, reqPath)
		if err != nil {
			JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		reqPath = resolved
		if _, scopeOK := s.fsContainerScope(w, project, worktreePath, reqPath); !scopeOK {
			return
		}
		if err := gitSegmentRefusal(reqPath); err != nil {
			JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// MkdirAll resolves the path it is given, so the walk goes through the jail rather than the
		// host: a link planted after the check above cannot carry the new directory out of the tree.
		jailed := fsutil.NewContainedRoots(projectFSRoots(project, worktreePath)...)
		mkdir = func(p string) error { return jailed.MkdirAll(p, 0755) }
	} else {
		mkdir = func(p string) error { return s.hostRoot.MkdirAll(p, 0755) }
		// Stat the requested path before its parent so a jail refusal is not blamed on the parent.
		if _, err := stat(reqPath); s.hostRefused(w, err) {
			return
		}
	}
	parent := filepath.Dir(reqPath)
	info, err := stat(parent)
	if s.hostRefused(w, err) {
		return
	}
	if err != nil || !info.IsDir() {
		JSONError(w, http.StatusBadRequest, "parent directory does not exist")
		return
	}

	if _, err := stat(reqPath); err == nil {
		JSONError(w, http.StatusBadRequest, "path already exists")
		return
	}

	if err := mkdir(reqPath); err != nil {
		if s.hostRefused(w, err) {
			return
		}
		Fault(w, "create directory", err)
		return
	}

	JSONResponse(w, http.StatusOK, map[string]string{"status": "ok", "path": reqPath})
}

// searchResult is one matching file, or one matching line of one file when the search reads contents.
type searchResult struct {
	Path string `json:"path"`           // relative to search root
	Line int    `json:"line,omitzero"`  // 1-based line number (content search)
	Text string `json:"text,omitempty"` // matching line content (content search)
}

// fsSearch is one search request: a root the handler already decided the caller may see, plus the
// predicate compiled once for the whole walk. The patterns are built up front because the walk asks them
// per file, and an invalid filename pattern has no safe answer mid-walk — it matches nothing, which is the
// same answer an empty result gives.
type fsSearch struct {
	root      string
	query     string
	matchCase bool
	wholeWord bool
	useRegex  bool
	content   bool
	contentRe *regexp.Regexp // content+regex: compiled by the caller, which answers 400 when it fails
	nameRe    *regexp.Regexp // nil when the pattern does not compile
	limit     int
}

// matchesFile is the filename half of the predicate.
func (f fsSearch) matchesFile(rel string) bool {
	if f.query == "" {
		return true
	}
	if f.useRegex {
		if f.nameRe == nil {
			return false // invalid pattern
		}
		if f.wholeWord {
			return matchesWholeWord(f.nameRe, []byte(rel))
		}
		return f.nameRe.MatchString(rel)
	}
	checkStr := rel
	searchStr := f.query
	if !f.matchCase {
		checkStr = strings.ToLower(checkStr)
		searchStr = strings.ToLower(searchStr)
	}
	if f.wholeWord {
		// A whole word must equal one path segment.
		for _, part := range strings.Split(checkStr, "/") {
			if part == searchStr {
				return true
			}
		}
		return false
	}
	return strings.Contains(checkStr, searchStr)
}

// searchSkipsName reports whether a search stops at an entry: a dot-prefixed name is tool or editor
// state, and the file picker hides those behind its own option (FileBrowser.svelte). The rule covers
// .git, .vscode and .idea, which stay out of git.ignoredDirs because the watchers and the diff
// broadcasts also read that set, where a person's editor settings must remain reviewable.
func searchSkipsName(name string) bool {
	return strings.HasPrefix(name, ".")
}

// walk collects the matches under the root, in a stable order, stopping at the limit or when ctx ends. The
// second result says whether the limit is why it stopped.
//
// It reads the host filesystem even for a sandboxed task, because the worktree is bind-mounted and both
// sides see the same files.
func (f fsSearch) walk(ctx context.Context) ([]searchResult, bool) {
	if f.useRegex && !f.content && f.query != "" {
		flags := ""
		if !f.matchCase {
			flags = "(?i)"
		}
		// An invalid pattern matches nothing. Only the content half reports a bad pattern, because it is
		// compiled before the walk starts.
		f.nameRe, _ = regexp.Compile(flags + f.query)
	}

	var results []searchResult
	truncated := false
	var m *lineMatcher
	var reader *contentReader
	if f.content {
		m = newLineMatcher(f.query, f.matchCase, f.wholeWord, f.useRegex, f.contentRe)
		reader = &contentReader{}
	}
	_ = filepath.WalkDir(f.root, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return errStopWalk
		}
		if err != nil {
			return nil // skip unreadable entries
		}
		rel, _ := filepath.Rel(f.root, path)
		if rel == "." {
			return nil
		}

		// WalkDir reports a link without following it, so both linked files and
		// linked directories land here; opening one would read through the host.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		if searchSkipsName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if git.ShouldIgnorePath(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			return nil
		}

		// Content search ignores the filename filter.
		if f.content {
			reader.scanFile(path, m, func(lineNum int, line []byte) bool {
				results = append(results, searchResult{Path: rel, Line: lineNum, Text: string(line)})
				return len(results) < f.limit
			})
		} else if f.matchesFile(rel) {
			results = append(results, searchResult{Path: rel})
		}

		if len(results) >= f.limit {
			truncated = true
			return errStopWalk
		}
		return nil
	})

	slices.SortStableFunc(results, func(a, b searchResult) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path)), cmp.Compare(a.Line, b.Line))
	})
	return results, truncated
}
