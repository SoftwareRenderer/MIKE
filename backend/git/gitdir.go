package git

// Locating a repository's git directories — whether a path is a repo, and where its own and
// its common git dir live.

// IsGitRepo reports whether path is inside a git repository.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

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
