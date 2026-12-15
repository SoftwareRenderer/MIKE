package git

// What MIKE hides from a status, a diff or the file tree: the directories and file shapes it
// ignores by name, and what the repository's own ignore files answer.

// ignoredDirs are build and dependency directories no diff view shows and the worktree watcher never
// reports, whatever the repository's own .gitignore says.

import (
	"maps"
	"path/filepath"
	"strings"
)

import (
	"mike/backend/fsutil"
	"mike/pkg/logging"
)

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
