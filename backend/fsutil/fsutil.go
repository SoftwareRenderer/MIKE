// Package fsutil answers one question: is this path inside that root, once symlinks are followed?
//
// A symlink resolves against the host, so a string comparison alone lets a link reach outside a project.
package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// InsideRoots reports whether a resolved path is within the given roots. The comparison is lexical: the
// path must come from `ResolveSymlinks()` and the roots from `NormalizeRoots()`.
func InsideRoots(resolved string, roots []string) bool { return inside(resolved, roots) }

// RootForms returns a directory in the two forms a candidate path is compared against: absolute and
// cleaned, and symlink-resolved — the same string when it does not resolve yet. ok is false for a
// blank entry, which jails nothing.
func RootForms(raw string) (absolute, resolved string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	absolute = raw
	if !filepath.IsAbs(absolute) {
		if a, err := filepath.Abs(absolute); err == nil {
			absolute = a
		}
	}
	absolute = filepath.Clean(absolute)
	resolved = absolute
	if r, err := filepath.EvalSymlinks(absolute); err == nil {
		resolved = filepath.Clean(r)
	}
	return absolute, resolved, true
}

// NormalizeRoots puts each root in the form a candidate path is compared in — the resolved one when
// it resolves — dropping blanks and duplicates.
func NormalizeRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	seen := map[string]bool{}
	for _, raw := range roots {
		_, resolved, ok := RootForms(raw)
		if !ok || seen[resolved] {
			continue
		}
		seen[resolved] = true
		out = append(out, resolved)
	}
	return out
}

// inside reports whether p is within roots; empty roots are ignored.
func inside(p string, roots []string) bool {
	for _, root := range roots {
		if root == "" {
			continue
		}
		if p == root || strings.HasPrefix(p, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// ErrOutside says a path is not under any of the roots it was jailed to.
var ErrOutside = errors.New("path is outside the allowed directory")

// Contained returns a form of the path that is safe to open. Both the lexical path and its
// symlink-resolved form must sit inside the roots, so a symlink cannot carry a path out of containment.
func Contained(path string, roots []string) (string, error) {
	clean := filepath.Clean(path)
	if !inside(clean, roots) {
		return "", fmt.Errorf("%w: %q", ErrOutside, clean)
	}
	resolved, err := ResolveSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %q: %w", clean, err)
	}
	check := make([]string, 0, 2*len(roots))
	check = append(check, roots...)
	for _, root := range roots {
		if rr, err := filepath.EvalSymlinks(root); err == nil {
			check = append(check, filepath.Clean(rr))
		}
	}
	if !inside(resolved, check) {
		return "", fmt.Errorf("%w: %q resolves to %q", ErrOutside, clean, resolved)
	}
	return resolved, nil
}

// ErrSwapped says the file changed after the containment check.
var ErrSwapped = errors.New("path changed after containment")

// ErrNotRegular says the name holds something other than a file. Opening a FIFO waits for its writer.
var ErrNotRegular = errors.New("path is not a regular file")

// OpenVerified opens the file `Contained()` checked. before is the stat that check made. The answer is
// refused when the name now holds other bytes, a symlink, or anything but a regular file: whoever owns
// the directory can move bytes under that name between the check and the open.
func OpenVerified(p string, before os.FileInfo) (*os.File, os.FileInfo, error) {
	if before == nil {
		return nil, nil, ErrNotRegular
	}
	// Contained() never resolves to a link, so a link here was planted after the check: that is a swap.
	if before.Mode()&os.ModeSymlink != 0 {
		return nil, nil, ErrSwapped
	}
	if !before.Mode().IsRegular() {
		return nil, nil, ErrNotRegular
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close() // a refused read-only descriptor has nothing left to report
		return nil, nil, err
	}
	if !os.SameFile(before, info) {
		_ = f.Close()
		return nil, nil, ErrSwapped
	}
	return f, info, nil
}

// OpenChecked is OpenVerified() for a caller that has no use for the name's stat of its own. A caller
// that answers with a size takes OpenVerified(), so the number is the one the check saw.
func OpenChecked(p string) (*os.File, os.FileInfo, error) {
	before, err := os.Lstat(p)
	if err != nil {
		return nil, nil, err
	}
	return OpenVerified(p, before)
}

// ReadSized reads a body whose length was learned before the read — from a stat, or from `cat-file -s` —
// into one buffer of that size plus the byte that catches a source longer than it promised. io.ReadAll
// grows a buffer from nothing, so it costs several times the bytes it returns.
//
// A body over size is read to one byte past limit and returned that long for the caller to refuse, never
// short as if it were whole: a truncated file an editor can save back is a corrupted file. A negative
// size means nothing measured the body, so the read grows and stops one byte past the ceiling.
func ReadSized(r io.Reader, size, limit int64) ([]byte, error) {
	if size < 0 || size > limit {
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
	// The promised bytes plus one arrived, so the source grew since its size was taken.
	rest, err := io.ReadAll(io.LimitReader(r, limit-int64(n)+1))
	if err != nil {
		return nil, err
	}
	return append(buf[:n], rest...), nil
}

// ResolveSymlinks resolves every symlink in p. A path that does not exist yet resolves through its
// nearest existing ancestor with the remaining tail appended. A final component that is a symlink is an
// error, so nothing is written through it.
func ResolveSymlinks(p string) (string, error) {
	var tail []string
	cur := filepath.Clean(p)
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			out := resolved
			for _, seg := range tail {
				out = filepath.Join(out, seg)
				if fi, lErr := os.Lstat(out); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
					return "", fmt.Errorf("path %q traverses a dangling symlink at %q", p, out)
				}
			}
			return out, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %q", p)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}
