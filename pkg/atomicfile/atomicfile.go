// Package atomicfile replaces a file in one visible step and names the temporary file the write
// leaves until the rename lands. The server and the sandbox bridge both write through it, so the
// ignore rule of the host meets one name however the write was asked for.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// TempPrefix is the name a mid-write file carries. The guest writes it and the filters of the host
// drop it by this constant, so both halves read it from here. A half-written file whose name does not
// carry this prefix is listed as untracked, and a `git add -A` commits it.
const TempPrefix = ".mike-tmp-"

// tempNameBaseMaxLen keeps a temporary name within NAME_MAX.
const tempNameBaseMaxLen = 180

// IsTemp reports whether path is a temporary file of this package.
func IsTemp(path string) bool {
	return strings.HasPrefix(filepath.Base(path), TempPrefix)
}

// Write replaces the contents of path in one visible step: a temporary file beside it, the bytes,
// the mode, a sync, then the rename over the target. It reports the bytes written, and removes the
// temporary file on every failure.
//
// An existing regular file keeps its own mode, so an edit does not strip the executable bit from a
// script the task then commits; anything else, a link included, gets mode.
func Write(path string, content []byte, mode os.FileMode) (int, error) {
	if existing, err := os.Lstat(path); err == nil && existing.Mode().IsRegular() {
		mode = existing.Mode().Perm()
	}

	pattern := TempPrefix
	if base := filepath.Base(path); len(base) <= tempNameBaseMaxLen {
		pattern += base + "-"
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return 0, fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()

	n, err := tmp.Write(content)
	if err != nil {
		discard(tmp, tmpName)
		return 0, fmt.Errorf("write content: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		discard(tmp, tmpName)
		return 0, fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		discard(tmp, tmpName)
		return 0, fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		discard(tmp, tmpName)
		return 0, fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		discard(tmp, tmpName)
		return 0, fmt.Errorf("rename to %s: %w", path, err)
	}
	return n, nil
}

// discard drops the temporary file of a step that failed. The step's own error is what the caller gets,
// because a cleanup error describes a file nobody is about to read. An unlink that itself fails leaves a
// name carrying TempPrefix, which is the name both the host's ignore rules and the guest's git status
// already drop.
func discard(tmp *os.File, tmpName string) {
	_ = tmp.Close()
	_ = os.Remove(tmpName)
}
