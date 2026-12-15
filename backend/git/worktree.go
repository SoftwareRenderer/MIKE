// Package git is the version-control layer: one worktree and branch per task, plus the status,
// diff, stash, merge and checkpoint operations the UI needs. Client refs are validated and then
// fenced with --end-of-options, and clones are restricted to allowed transports (clone.go).
package git

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"mike/backend/config"
	"mike/backend/fsutil"
	"mike/backend/store"
	"mike/backend/types"
	"mike/pkg/keylock"
	"mike/pkg/logging"
)

// EmptyTreeHash is git's SHA-1 of "tree 0\0" — the empty tree object.
const EmptyTreeHash = "4b825dc642cb6eb9a060e54bf899d69f826635b6"

// hexRe matches a string of exactly 40 hex characters (a git SHA-1).
var hexRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// authorName and authorEmail hold the commit identity the whole server shares. An empty half means
// git falls back to whatever the repository configures. A writer holds authorMu because the server
// sets these while tasks are committing.
var (
	authorMu    sync.RWMutex
	authorName  string
	authorEmail string
)

// SetAuthorIdentity sets the commit identity the whole server shares. An empty half leaves that half
// to git's own configuration.
func SetAuthorIdentity(name, email string) {
	authorMu.Lock()
	authorName, authorEmail = name, email
	authorMu.Unlock()
}

// ResolveAuthorIdentity returns the identity for a commit outside any project: the one configured for
// this server, with whichever half it does not set looked up through fill. The caller supplies fill
// because only the caller knows which repository the commit lands in.
func ResolveAuthorIdentity(fill func(key string) string) (name, email string) {
	return ProjectAuthorIdentity("", "", fill)
}

// ProjectAuthorIdentity is ResolveAuthorIdentity for one project: the half the project's row names
// outranks the identity this server was stamped with, and a half neither names is answered by fill.
// Screens that name a committer answer from here, so what they show is what the commit carries.
func ProjectAuthorIdentity(name, email string, fill func(key string) string) (string, string) {
	id := ProjectIdentity(name, email)
	if id.Name == "" {
		id.Name = fill("user.name")
	}
	if id.Email == "" {
		id.Email = fill("user.email")
	}
	return id.Name, id.Email
}

// AuthorIdentityFromEnv reads the commit identity from GIT_COMMITTER_NAME, GIT_COMMITTER_EMAIL,
// GIT_AUTHOR_NAME and GIT_AUTHOR_EMAIL. The committer value wins for a half when both pairs set it,
// and a half none of them sets comes back empty.
func AuthorIdentityFromEnv(lookup func(string) string) (name, email string) {
	return firstNamed(lookup, "GIT_COMMITTER_NAME", "GIT_AUTHOR_NAME"),
		firstNamed(lookup, "GIT_COMMITTER_EMAIL", "GIT_AUTHOR_EMAIL")
}

func firstNamed(lookup func(string) string, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(lookup(name)); value != "" {
			return value
		}
	}
	return ""
}

// GlobalConfig reads one git configuration key from the operator's own config file. It returns an
// empty string when no level sets the key and when git cannot read the file.
func GlobalConfig(key string) string {
	return configValue("config", "--global", key)
}

// RepoConfig reads one git configuration key as the repository at dir sees it: that repository's own
// config first, then the operator's, then the system's. It returns an empty string when no level sets
// the key.
func RepoConfig(dir, key string) string {
	return configValue("-C", dir, "config", key)
}

func configValue(args ...string) string {
	out, err := Command("", args...).CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// AuthorIdentity returns the commit identity configured for this whole server. A project's row
// outranks either half of it; ProjectIdentity is where that layering happens.
func AuthorIdentity() (name, email string) {
	authorMu.RLock()
	defer authorMu.RUnlock()
	return authorName, authorEmail
}

// Identity is the pair a commit is authored and committed as. An empty half is left to the
// repository's own user.name or user.email.
type Identity struct {
	Name  string
	Email string
}

// serverIdentity is AuthorIdentity as an Identity.
func serverIdentity() Identity {
	name, email := AuthorIdentity()
	return Identity{Name: name, Email: email}
}

// ProjectIdentity is the identity a commit in one project carries: each half the project's row names,
// and each half it does not this server's. A project that names nothing leaves both halves to the
// repository.
func ProjectIdentity(name, email string) Identity {
	server := serverIdentity()
	if name == "" {
		name = server.Name
	}
	if email == "" {
		email = server.Email
	}
	return Identity{Name: name, Email: email}
}

// flags are the -c arguments naming this identity to git's config. An empty half sends no argument,
// so git answers that half rather than reading an empty value.
func (id Identity) flags() []string {
	var flags []string
	if id.Name != "" {
		flags = append(flags, "-c", "user.name="+id.Name)
	}
	if id.Email != "" {
		flags = append(flags, "-c", "user.email="+id.Email)
	}
	return flags
}

// envEntries are the environment half of the identity: git's own names, carrying the halves the
// identity names. A half it does not name sends no variable, which is what lets the repository's
// config answer — an empty GIT_AUTHOR_NAME is not unset to git, it is an ident git refuses.
func (id Identity) envEntries() []string {
	var entries []string
	if id.Name != "" {
		entries = append(entries, "GIT_AUTHOR_NAME="+id.Name, "GIT_COMMITTER_NAME="+id.Name)
	}
	if id.Email != "" {
		entries = append(entries, "GIT_AUTHOR_EMAIL="+id.Email, "GIT_COMMITTER_EMAIL="+id.Email)
	}
	return entries
}

// GitAuthorFlags returns the -c flags naming the identity this whole server was stamped with, and nil
// when it names neither half.
func GitAuthorFlags() []string {
	return serverIdentity().flags()
}

// ignoredDirs are build and dependency directories no diff view shows and the worktree watcher never
// reports, whatever the repository's own .gitignore says.
var ignoredDirs = map[string]struct{}{
	"node_modules":  {},
	".next":         {},
	"dist":          {},
	"build":         {},
	".cache":        {},
	"__pycache__":   {},
	".venv":         {},
	"target":        {},
	"vendor":        {},
	".gradle":       {},
	".mypy_cache":   {},
	".pytest_cache": {},
	"coverage":      {},
	".nuxt":         {},
	".output":       {},
	".svelte-kit":   {},
	".turbo":        {},
	".vercel":       {},
	".docker":       {},
}

// IgnoredDirs returns a copy of the always-skipped directory names. Handing out the live map would let
// one caller change what every other caller, the worktree watcher included, ignores.
func IgnoredDirs() map[string]struct{} {
	return maps.Clone(ignoredDirs)
}

// ShouldIgnorePath reports whether any path component names an ignored directory. A component must
// equal the name: "node_modules" matches "a/node_modules/b.js", not "my_node_modules/b.js".
func ShouldIgnorePath(path string) bool {
	for component := range strings.SplitSeq(path, string(filepath.Separator)) {
		if _, ok := ignoredDirs[component]; ok {
			return true
		}
	}
	return false
}

// ShouldIgnoreFile reports whether the file is an editor or tool scratch file, which must not trigger
// a diff broadcast.
func ShouldIgnoreFile(path string) bool {
	base := filepath.Base(path)

	if fsutil.IsAtomicTemp(base) {
		return true
	}
	// Vim swap/undo files: .file.swp, .file.swo, .file.ssn, .file.uno
	if strings.HasPrefix(base, ".") && (strings.HasSuffix(base, ".swp") || strings.HasSuffix(base, ".swo") || strings.HasSuffix(base, ".ssn") || strings.HasSuffix(base, ".uno")) {
		return true
	}
	// Emacs auto-save: #file# or .#file
	if strings.HasPrefix(base, "#") && strings.HasSuffix(base, "#") {
		return true
	}
	if strings.HasPrefix(base, ".#") {
		return true
	}
	if strings.HasSuffix(base, "~") || strings.HasSuffix(base, ".bak") {
		return true
	}
	if base == ".DS_Store" || base == "Thumbs.db" || base == "desktop.ini" {
		return true
	}
	return false
}

// IsGitIgnored reports whether git's ignore files exclude relPath, which is relative to repoRoot. A
// tracked path is never reported as ignored — git check-ignore's default — so its events are still
// broadcast. It reports false when git is unavailable, the repository is missing, or the path sits
// outside the repository.
func IsGitIgnored(repoRoot, relPath string) bool {
	if repoRoot == "" || relPath == "" {
		return false
	}
	if filepath.IsAbs(relPath) {
		rel, err := filepath.Rel(repoRoot, relPath)
		if err != nil || !fsutil.RelInsideRoot(rel) {
			return false
		}
	}
	cmd := Command(repoRoot, "check-ignore", "--quiet", "--", relPath)
	// git exits 0 only for an ignored path.
	return cmd.Run() == nil
}

// IgnoredPaths reports which of relPaths — paths under dir — git excludes, answering a whole directory
// listing from one check-ignore process. git finds the repository from dir, so a subdirectory is
// judged by the ignore files that reach it. A tracked path is never reported, and nothing is reported
// when there is no repository, no git, or git fails. Pass paths the directory holds: git matches
// `build/` only against a directory it sees.
func IgnoredPaths(dir string, relPaths []string) map[string]bool {
	ignored := make(map[string]bool, len(relPaths))
	if dir == "" || len(relPaths) == 0 {
		return ignored
	}
	// -z on both halves: a file name may hold a newline, which a line-separated batch would split.
	var batch strings.Builder
	for _, p := range relPaths {
		batch.WriteString(p)
		batch.WriteByte(0)
	}

	cmd := Command(dir, "check-ignore", "--stdin", "-z")
	cmd.Stdin = strings.NewReader(batch.String())
	var out strings.Builder
	cmd.Stdout = &out
	// Exit 1 means nothing in the batch is ignored; any other failure judged nothing at all.
	if err := cmd.Run(); err != nil {
		if code, ok := GitExitCode(err); !ok || code != 1 {
			logging.For(logging.Git).Warnf("check-ignore over %d paths failed: %v", len(relPaths), err)
		}
		return ignored
	}
	for name := range strings.SplitSeq(out.String(), "\x00") {
		if name != "" {
			ignored[name] = true
		}
	}
	return ignored
}

// IsInternalFile reports whether the path belongs to a repository or to this server rather than to the
// project, so no diff panel or card stat shows it. Any component named .git counts, not just the first.
func IsInternalFile(path string) bool {
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".git" {
			return true
		}
	}
	base := filepath.Base(path)
	if base == "kanban.trace" || base == "kanban.trace.old" {
		return true
	}
	return false
}

// WorktreeManager owns the per-task worktree, its branch, and the three per-project locks that keep
// git's shared state — the worktree registrations, the one stash stack and the main checkout — in one
// order.
type WorktreeManager struct {
	store       *store.Store
	configStore *config.ConfigStore

	// Three lock domains, all keyed by project, each a distinct named type over its own table. A task ID
	// and a project ID come from the same alphabet, so one shared table would let two domains fuse
	// silently; a type per domain makes that mistake fail to compile.
	worktree worktreeLocks // worktree creation
	stash    stashLocks    // the one stash stack, shared by every worktree and by the user's own entries
	merge    mergeLocks    // the main checkout, which has a single HEAD and index

	// taskSpaceWarn keeps the reason MeasureProjectTaskSpace could not price one project's worktrees to
	// one line: the measurement runs again on every refresh.
	taskSpaceWarn sync.Once
}

// Embedded by value, not by pointer: a domain is then usable at its zero value, and `go vet` copylocks
// refuses a copy of the owning struct instead of letting two callers hold two guards over one map.
type (
	worktreeLocks struct{ keylock.Table }
	stashLocks    struct{ keylock.Table }
	mergeLocks    struct{ keylock.Table }
)

// worktreeLockTimeout is how long a caller waits for a project's worktree lock. Creating a worktree
// runs a handful of git commands and waits on nothing else, so it is the one bounded git wait and a
// longer wait means something is wedged.
const worktreeLockTimeout = 30 * time.Second

// gitSlowWait is when a lock wait is worth a log line. The stash and merge sections can legitimately
// wait on a task's worktree lock — `exec/merge.go:654` takes mergeMu and then waits for the task's own
// tool lock at `:672`, which one tool call holds for up to 300 s — so a seconds-scale bound there would
// fail the merges and checkpoints it is meant to protect. The wait is reported instead of bounded.
const gitSlowWait = 2 * time.Second

// slowWaitReporter names the domain in the slow-wait line: a project can be contended on any of the
// three locks, and which one is the first thing the answer needs to say.
func slowWaitReporter(domain string) keylock.WaitReport {
	return func(projectID string, waited time.Duration) {
		logging.For(logging.Git).With(logging.ProjectID, projectID).Warnf(
			"waited %s for the project's %s lock - another git operation holds it",
			waited.Round(time.Millisecond), domain)
	}
}

func NewWorktreeManager(store *store.Store, configStore *config.ConfigStore) *WorktreeManager {
	wm := &WorktreeManager{store: store, configStore: configStore}
	wm.worktree.Configure(gitSlowWait, slowWaitReporter("worktree"))
	wm.stash.Configure(gitSlowWait, slowWaitReporter("stash"))
	wm.merge.Configure(gitSlowWait, slowWaitReporter("merge"))
	return wm
}

// GetTaskByID reads a task by its ID, which is unique across projects.
func (wm *WorktreeManager) GetTaskByID(taskID string) (*types.Task, error) {
	return wm.store.GetTaskByID(taskID)
}

// worktreesRoot is the directory every task worktree lives under.
func (wm *WorktreeManager) worktreesRoot() string {
	return wm.configStore.WorkspaceDir()
}

// projectWorktreesDir is the directory holding one project's task worktrees: <root>/<projectID>.
func (wm *WorktreeManager) projectWorktreesDir(projectID string) string {
	return filepath.Join(wm.worktreesRoot(), projectID)
}

// RemoveProjectWorktrees removes a project's worktree directory. Each task's own removal takes only its
// own directory, so this is what takes the parent and anything a failed removal left in it.
func (wm *WorktreeManager) RemoveProjectWorktrees(projectID string) error {
	return os.RemoveAll(wm.projectWorktreesDir(projectID))
}

// WorktreePath returns the path of a task's worktree: <worktreesDir>/<projectID>/<taskID>.
func (wm *WorktreeManager) WorktreePath(taskID string) (string, error) {
	task, err := wm.store.GetTaskByID(taskID)
	if err != nil {
		return "", err
	}
	return filepath.Join(wm.projectWorktreesDir(task.ProjectID), taskID), nil
}

// CreateWorktree creates the task's worktree and its branch, and returns the worktree path, the branch
// to merge back into, and an error. A worktree starts from a committed ref: an uncommitted edit in the
// project checkout is not carried into it.
func (wm *WorktreeManager) CreateWorktree(projectID, taskID, branchName, sourceBranch string) (string, string, error) {
	// A 40-hex branch name is ambiguous with a commit SHA, so such a name is never used.
	if branchName == "" || (len(branchName) == 40 && branchName == hexRe.FindString(branchName)) {
		branchName = "task/" + taskID
	}

	project, err := wm.store.GetProject(projectID)
	if err != nil {
		return "", "", fmt.Errorf("get project: %w", err)
	}

	worktreesDir := wm.worktreesRoot()
	worktreePath := filepath.Join(worktreesDir, projectID, taskID)

	unlockWorktree, locked := wm.tryLockProjectWorktree(projectID, worktreeLockTimeout)
	if !locked {
		return "", "", fmt.Errorf("timeout waiting for worktree lock (another task is initializing)")
	}
	defer unlockWorktree()

	// Keep worktree content out of the project's git state when the worktrees
	// dir lives inside the project directory.
	wm.ensureWorktreesExcluded(project, worktreesDir)

	if err := os.MkdirAll(filepath.Join(worktreesDir, projectID), 0o755); err != nil {
		return "", "", fmt.Errorf("create worktrees dir: %w", err)
	}

	originalBranch, _ := wm.gitCurrentBranch(project.Path)

	if _, err := os.Stat(worktreePath); err == nil {
		return worktreePath, originalBranch, nil
	}

	if originalBranch != "" {
		_ = wm.store.UpdateProjectOriginBranch(projectID, originalBranch)
	}

	sourceRef := "HEAD"
	if sourceBranch != "" {
		sourceRef = sourceBranch
	}

	// A registration a failed removal left behind is what `worktree add` refuses on, and it lives in the
	// common git dir.
	if common, err := CommonGitDir(project.Path); err == nil {
		_ = os.RemoveAll(filepath.Join(common, "worktrees", taskID))
	}

	cmd := Command(project.Path, "worktree", "add", "--detach", worktreePath, sourceRef)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("create worktree: %s: %w", string(out), err)
	}

	// A branch ensureParentBranch already made for a parent whose subtask started first is checked out
	// rather than recreated: -B would move it off the commit that branch holds.
	branchExists := wm.branchExistsInRepo(project.Path, branchName)
	var branchErr error
	if branchExists {
		_, branchErr = Run(worktreePath, "checkout", branchName)
	} else {
		_, branchErr = Run(worktreePath, "checkout", "-B", branchName)
	}
	if branchErr != nil {
		wm.gitRun(project.Path, "worktree", "remove", "--force", worktreePath)
		return "", "", fmt.Errorf("create branch %s: %w", branchName, branchErr)
	}

	// The returned ref is the merge target and diff baseline: the parent's branch for a child task,
	// otherwise the branch the project checkout stood on.
	baseRef := sourceBranch
	if baseRef == "" {
		baseRef = originalBranch
	}

	return worktreePath, baseRef, nil
}

// RemoveWorktree removes a task's worktree directory, its registration and its branch. The directory is
// named by the arguments, so no row has to survive for this to take it.
//
// The order is directory, prune, branch, and no other order deletes anything: the
// .git/worktrees/ registration, not the directory, is what stops git deleting the branch, and a prune
// run while the directory is on disk prunes nothing.
func (wm *WorktreeManager) RemoveWorktree(projectID, taskID, branchName string) error {
	worktreePath := filepath.Join(wm.projectWorktreesDir(projectID), taskID)

	// The prune and branch delete run even when the directory could not be removed, so a directory
	// this process cannot delete does not strand the branch.
	var errs []error
	// Each half stands on its own: a directory this process cannot delete does not strand the branch,
	// and a project row that is gone costs only the prune and the branch, not the directory above.
	if err := os.RemoveAll(worktreePath); err != nil {
		errs = append(errs, fmt.Errorf("remove worktree dir: %w", err))
	}
	project, err := wm.store.GetProject(projectID)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("get project: %w", err))...)
	}
	_ = wm.gitRun(project.Path, "worktree", "prune")
	// A populated submodule registered a worktree of its own under the project's shared store, and that
	// registration outlives this directory the project's own would.
	PruneSubmoduleWorktrees(project.Path)
	if branchName != "" {
		if err := wm.deleteBranch(project.Path, branchName); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// GitStatus returns the `git status --porcelain` output of a task's worktree.
func (wm *WorktreeManager) GitStatus(taskID string) (string, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return "", err
	}

	out, err := Run(worktreePath, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	return out, nil
}

// ParseStatusPaths reads `git status --porcelain` (v1) output into workspace-relative paths: two status
// columns, a space, then the path — "R  old -> new" for a rename, whose destination is the file that
// exists, quoted when it holds unusual characters. An untracked directory ("?? dir/") comes back
// unexpanded; use walkUntrackedEntries for the files inside it.
func ParseStatusPaths(out string) []string {
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		path := strings.TrimSpace(line[2:])
		if _, dest, found := strings.Cut(path, " -> "); found {
			path = dest // a rename is about its destination
		}
		path = strings.Trim(strings.ReplaceAll(path, "\\", "/"), `"`)
		if path != "" {
			files = append(files, path)
		}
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
	FileSize      *int64    `json:"fileSize,omitzero"`  // set for binary/large files
	IsBinary      bool      `json:"isBinary,omitzero"`  // true when file is binary (git-detected)
	IsNew         bool      `json:"isNew,omitzero"`     // true when file is newly created (from "new file mode" marker)
	IsDeleted     bool      `json:"isDeleted,omitzero"` // true when file is deleted (from "deleted file mode" marker)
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

// GetPerFileHashes returns one hash per file path for the tracked and untracked files. A tracked entry
// wins: an untracked file the tracked section already holds is skipped.
func (d *TaskDiff) GetPerFileHashes() map[string]string {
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

// PluralS returns "s" unless n is 1.
func PluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// SplitLines splits file content into lines, dropping the trailing empty entry a final newline leaves,
// which is how the file is conventionally counted.
func SplitLines(content string) []string {
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// hunkRe parses a unified diff hunk header: 1=oldStart, 2=oldCount, 3=newStart, 4=newCount, 5=context.
var hunkRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))?(.*)@@`)

// Stash message label prefixes MIKE writes.
const (
	stashLabelSwitch = "mike-switch-"
	stashLabelFork   = "mike-fork-"
	// Nothing writes this any more: a checkpoint is a snapshot pinned under a ref (snapshots.go). The
	// sweep still needs the prefix to clear the entries an older build left behind.
	stashLabelCheckpoint = "mike-checkpoint-"
	stashLabelSyncMerge  = "mike-sync-merge-"
	stashLabelAutoMerge  = "mike-auto-merge-"
)

// kanbanLabelPrefixes is every prefix in the group above, which is how a subject is recognised as
// MIKE's own.
var kanbanLabelPrefixes = []string{
	stashLabelSwitch,
	stashLabelFork,
	stashLabelCheckpoint,
	stashLabelSyncMerge,
	stashLabelAutoMerge,
}

// hasKanbanLabel reports whether the subject carries any prefix from kanbanLabelPrefixes, whatever task
// it names.
func hasKanbanLabel(subject string) bool { return matchKanbanTaskID(subject, "") }

// matchKanbanTaskID reports whether the subject is MIKE's stash label for taskID.
func matchKanbanTaskID(subject, taskID string) bool {
	for _, p := range kanbanLabelPrefixes {
		if strings.Contains(subject, p+taskID) {
			return true
		}
	}
	return false
}

// DropStashEntriesForTask drops the MIKE-labelled stash entries naming this task. It drops by commit
// hash, because a position names a different entry as soon as another worktree pushes.
func (wm *WorktreeManager) DropStashEntriesForTask(projectID, taskID string) error {
	defer wm.LockProjectStash(projectID)()
	return wm.dropMatchingStashes(projectID, func(subject string) bool {
		return matchKanbanTaskID(subject, taskID)
	})
}

// -- Helper functions --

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

func (wm *WorktreeManager) gitRun(dir string, args ...string) error {
	_, err := wm.gitRunInGitDir(dir, args...)
	return err
}

// gitRunInGitDir runs git against dir's own gitdir and returns what git printed, because git writes
// its reason for refusing to stderr and an exit code alone tells the user nothing. GIT_DIR goes in as
// an Env extra rather than an assignment to cmd.Env, which would replace the allowlisted environment.
func (wm *WorktreeManager) gitRunInGitDir(dir string, args ...string) (string, error) {
	cmd := Command(dir, args...)
	cmd.Env = Env("GIT_DIR=" + filepath.Join(dir, ".git"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// baselineUsable reports whether a recorded baseline ref is a meaningful
// diff baseline for the task's branch
func (wm *WorktreeManager) baselineUsable(projectPath, baseline, taskBranch string) bool {
	if baseline == "" {
		return false
	}
	if baseline == taskBranch {
		return false
	}
	if projectPath == "" {
		return true
	}
	out, err := Run(projectPath, "rev-parse", "--verify", "--quiet", baseline+"^{commit}")
	return err == nil && strings.TrimSpace(out) != ""
}

// baselineMoves reports whether a recorded baseline is a ref other work can move, rather than an object id
// that always names the same commit.
func baselineMoves(baseline string) bool {
	return baseline != "" && types.ValidateCommitHash(baseline) != nil
}

// resolveTaskBaseline returns the commit to diff a task against: the one pinned in BaseCommit, else where the
// task's branch left the branch BaseRef names, else where it left the project's origin branch. A task with no
// branch answers its recorded baseline as written. docs/git-operations.md → A task's diff has one baseline.
func (wm *WorktreeManager) resolveTaskBaseline(projectPath, originBranch string, task *types.Task) string {
	baseline := task.BaseRef
	if task.BaseCommit != "" {
		baseline = task.BaseCommit
	}
	if task.Branch == "" {
		return baseline
	}
	// A base_ref is also the merge target, so it stays a branch name, and a name only says where to look. Diffed
	// from its tip, another task's merged work shows as this task's deletions.
	if baselineMoves(baseline) && baseline != task.Branch {
		if fork := wm.DivergenceBase(projectPath, baseline, task.Branch); fork != "" {
			return fork
		}
	}
	if !wm.baselineUsable(projectPath, baseline, task.Branch) {
		return wm.DivergenceBase(projectPath, originBranch, task.Branch)
	}
	return baseline
}

// taskWorktree resolves the task's worktree directory and refuses one that is gone, so a task whose
// worktree was deleted never runs git somewhere else.
func (wm *WorktreeManager) taskWorktree(taskID string) (string, error) {
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
		return "", ErrWorktreeNotFound
	}
	return worktreePath, nil
}

// GitRunInWorktree runs a git command in the task's worktree directory.
func (wm *WorktreeManager) GitRunInWorktree(taskID string, args ...string) error {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return err
	}
	return wm.gitRun(worktreePath, args...)
}

// GitRunInWorktreeOutput runs a git command in the task's worktree directory and returns its output.
func (wm *WorktreeManager) GitRunInWorktreeOutput(taskID string, args ...string) (string, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return "", err
	}
	return Run(worktreePath, args...)
}

// GitRunInWorktreeOutputAs is GitRunInWorktreeOutput() for a command that creates a commit: it carries
// the project's own identity rather than whatever this process inherited.
func (wm *WorktreeManager) GitRunInWorktreeOutputAs(taskID string, id Identity, args ...string) (string, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return "", err
	}
	return RunWithIdentity(worktreePath, id, args...)
}

// StageIndexedFiles refreshes the index entries of the staged files from the working tree, so an edit
// made after staging lands in the next commit instead of being dropped. A never-staged file is left
// alone, and a failure is logged rather than blocking the commit.
//
// An unmerged path is skipped: `git add` is how git is told a conflict is resolved. The paths it left
// alone are returned, so the caller can refuse the commit.
func (wm *WorktreeManager) StageIndexedFiles(taskID string) []string {
	out, err := wm.GitRunInWorktreeOutput(taskID, "diff", "--staged", "--name-only", "-z", "HEAD")
	if err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("failed to list staged files: %v", err)
		return nil
	}
	unmerged, err := wm.GitRunInWorktreeOutput(taskID, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("failed to list unmerged files: %v", err)
		return nil
	}
	skip := map[string]bool{}
	var unmergedList []string
	for _, p := range strings.Split(unmerged, "\x00") {
		if p != "" {
			skip[p] = true
			unmergedList = append(unmergedList, p)
		}
	}
	// git separates the names with NUL, so the final token after the trailing NUL is empty.
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p == "" || skip[p] {
			continue
		}
		paths = append(paths, p)
	}
	if len(unmergedList) > 0 {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("left %d unmerged file(s) unstaged: %s", len(unmergedList), strings.Join(unmergedList, ", "))
	}
	if len(paths) == 0 {
		return unmergedList
	}
	args := append([]string{"add", "--"}, paths...)
	if err := wm.GitRunInWorktree(taskID, args...); err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("failed to re-stage %d file(s): %v", len(paths), err)
	}
	return unmergedList
}

// GitRunInProject runs a git command in the project's main directory.
func (wm *WorktreeManager) GitRunInProject(projectID string, args ...string) error {
	project, err := wm.store.GetProject(projectID)
	if err != nil {
		return fmt.Errorf("get project: %w", err)
	}
	return wm.gitRun(project.Path, args...)
}

// GitRunInProjectOutput runs a git command in the project's main directory and returns its output.
func (wm *WorktreeManager) GitRunInProjectOutput(projectID string, args ...string) (string, error) {
	project, err := wm.store.GetProject(projectID)
	if err != nil {
		return "", fmt.Errorf("get project: %w", err)
	}
	return Run(project.Path, args...)
}

// GitRunInDir runs a git command in the given directory.
func (wm *WorktreeManager) GitRunInDir(dir string, args ...string) error {
	return wm.gitRun(dir, args...)
}

// GitRunInDirOutput runs a git command in the given directory and returns its output.
func (wm *WorktreeManager) GitRunInDirOutput(dir string, args ...string) (string, error) {
	return Run(dir, args...)
}

// GetTaskCommits returns the commit log of a task's branch. With a baseRef it returns only the commits
// after the divergence from that ref (baseRef..HEAD), plus the commit at baseRef for display.
func (wm *WorktreeManager) GetTaskCommits(taskID, baseRef string) (*TaskCommitsResult, error) {
	worktreePath, err := wm.taskWorktree(taskID)
	if err != nil {
		return nil, err
	}

	return TaskCommitsIn(worktreePath, baseRef, "")
}

// IsHeadAncestor reports whether the worktree's HEAD is an ancestor of, or equal to, descendant.
func (wm *WorktreeManager) IsHeadAncestor(taskID, descendant string) bool {
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return false
	}
	cmd := Command("", "-C", worktreePath, "merge-base", "--is-ancestor", "HEAD", descendant)
	return cmd.Run() == nil
}

// ResetWorktreeTo restores the files a snapshot captured and never moves HEAD: they land as unstaged and
// untracked changes, which is what git status, the diff views and the commit flow read. The snapshot is
// read as a tree, not applied as a patch — a patch cannot carry a binary file, and `reset --hard` would
// move the branch onto the snapshot commit.
func (wm *WorktreeManager) ResetWorktreeTo(taskID, hash string) error {
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(hash) == "" {
		return fmt.Errorf("restore: no snapshot given for task %s", taskID)
	}
	// The snapshot is checked before the current work is thrown away.
	if _, err := Run(worktreePath, "rev-parse", "--verify", hash+"^{tree}"); err != nil {
		return fmt.Errorf("%w: snapshot %.12s is not in this repository: %w", ErrSnapshotMissing, hash, err)
	}

	_ = wm.gitRun(worktreePath, "checkout", "-f", "HEAD")
	_ = wm.gitRun(worktreePath, "clean", "-fd")

	// --reset overwrites local changes, so index and working tree match the snapshot exactly.
	if err := wm.gitRun(worktreePath, "read-tree", "--reset", "-u", hash); err != nil {
		return fmt.Errorf("restore task %s to snapshot %.12s: %w", taskID, hash, err)
	}
	// A `stash push -u` entry keeps its untracked files in a third parent, absent from the tree above.
	if untracked, ok := wm.stashUntrackedCommit(worktreePath, hash); ok {
		if err := wm.gitRun(worktreePath, "checkout", untracked, "--", "."); err != nil {
			return fmt.Errorf("restore untracked files of snapshot %.12s: %w", hash, err)
		}
	}
	// Unstaged again, so the restored files read as the task's own changes rather than a staged commit.
	if err := wm.gitRun(worktreePath, "reset", "-q"); err != nil {
		return fmt.Errorf("unstage restored files for task %s: %w", taskID, err)
	}
	return nil
}

// StashEntry is one entry of `git stash list`.
type StashEntry struct {
	Ref     string // stash@{N}
	Hash    string // commit hash
	Subject string // reflog subject
}

// stashHashSet snapshots the stash list as a set of commit hashes, so a later list can be diffed against
// it to find what a push added.
func (wm *WorktreeManager) stashHashSet(repoPath string) (map[string]bool, error) {
	entries, err := wm.listStashEntries(repoPath)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(entries))
	for _, e := range entries {
		set[e.Hash] = true
	}
	return set, nil
}

// shortHash renders a commit hash for a log line or an error message.
func shortHash(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[:8]
}

// RestoreStashForTask restores the stash entry pushed under label (a StashMessageFor* value), if one is
// on the stack; found reports whether anything of ours was there. It exists so no caller reaches for
// `git stash pop`, which ignores who pushed it. The caller holds the project's stash mutex — see
// PushStash().
func (wm *WorktreeManager) RestoreStashForTask(dir, label string) (bool, error) {
	hash, found, err := wm.NewestStashHashForMessage(dir, label)
	if err != nil || !found {
		return false, err
	}
	return wm.PopStashByHash(dir, hash)
}

// DropStashForTask discards the stash entry pushed under label (a StashMessageFor* value), if present:
// the conflict-resolution path discards stashed pre-sync work instead of re-applying it, because that
// work is committed by then. The caller holds the project's stash mutex — see PushStash().
func (wm *WorktreeManager) DropStashForTask(dir, label string) (bool, error) {
	hash, found, err := wm.NewestStashHashForMessage(dir, label)
	if err != nil || !found {
		return false, err
	}
	return true, wm.DropStashByHash(dir, hash)
}

// maxStashMessage is the length every stash message is cut to.
const maxStashMessage = 50

// stashMessageWithPrefix builds a stash message from a prefix and a task ID, cut to maxStashMessage.
func stashMessageWithPrefix(prefix, taskID string) string {
	msg := prefix + taskID
	if len(msg) > maxStashMessage {
		msg = msg[:maxStashMessage]
	}
	return msg
}

// StashMessageForSwitch returns the stash label for a thread switch.
func StashMessageForSwitch(taskID string) string {
	return stashMessageWithPrefix(stashLabelSwitch, taskID)
}

// StashMessageForFork returns the stash label for a thread fork.
func StashMessageForFork(taskID string) string {
	return stashMessageWithPrefix(stashLabelFork, taskID)
}

// IsGitRepo reports whether path is inside a git repository.
func IsGitRepo(path string) bool {
	cmd := Command(path, "-C", path, "rev-parse", "--git-dir")
	return cmd.Run() == nil
}

// HasGitDir reports whether path carries a .git entry of its own — a repository root, a linked worktree
// (where .git is a file), or a submodule. One stat instead of a `git rev-parse`, for callers that check
// many entries. Narrower than IsGitRepo(), whose rev-parse walks up the tree.
func HasGitDir(path string) bool {
	_, err := os.Lstat(filepath.Join(path, ".git"))
	return err == nil
}

// CommonGitDir is the directory a repository's shared git data lives in, which a linked worktree or a
// submodule names from its `.git` file. What is shared rather than per-checkout lives here: the local
// exclude file, and the `modules` tree of submodule stores.
func CommonGitDir(path string) (string, error) {
	return absGitDir(path, "--git-common-dir")
}

// checkoutGitDir is the gitdir of a checkout itself: the common directory for an ordinary checkout, and
// the admin directory for one `git worktree add` made, which keeps its own `modules` tree beside it.
// Ask this rather than CommonGitDir() wherever the per-checkout answer is what matters. An empty path is
// refused rather than asked, because git would answer for whichever repository this process sits in.
func checkoutGitDir(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("no checkout to find the git directory of")
	}
	return absGitDir(path, "--git-dir")
}

// absGitDir asks git one of its two directory questions and requires an absolute answer: a relative one
// is git quoting the path back the way the caller fed it, which a later join would resolve against the
// wrong directory.
func absGitDir(path, which string) (string, error) {
	out, err := Run(path, "rev-parse", "--path-format=absolute", which)
	dir := strings.TrimSpace(out)
	if err != nil || dir == "" {
		return "", fmt.Errorf("find the git directory of %s: %s", path, gitMessage(out, err))
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("find the git directory of %s: git answered %q", path, dir)
	}
	return dir, nil
}
