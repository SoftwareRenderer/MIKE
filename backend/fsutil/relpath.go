package fsutil

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Limits on a client-supplied relative path. Past them the write fails with ENAMETOOLONG, which is a
// poor place to find out.
const (
	MaxRelPathLen    = 4096
	MaxRelSegmentLen = 255 // NAME_MAX on every supported filesystem
)

// RelInsideRoot reports whether rel (as filepath.Rel produces it) names the root itself or something
// under it: it rejects ".." and any "../" prefix. Use `Contained()` for a symlink-resolved check.
func RelInsideRoot(rel string) bool {
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// RelBelowRoot reports whether rel is strictly below the root (not the root itself).
func RelBelowRoot(rel string) bool {
	return rel != "." && RelInsideRoot(rel)
}

// ValidateRelPath checks a client-supplied relative path: not absolute, no "." or "..", no empty
// segment, no backslash, no control character, within the length limits above, and not a name an atomic
// write reserves.
func ValidateRelPath(rel string) error {
	if rel == "" {
		return fmt.Errorf("path is empty")
	}
	if len(rel) > MaxRelPathLen {
		return fmt.Errorf("path is too long (max %d characters)", MaxRelPathLen)
	}
	if strings.HasPrefix(rel, "/") {
		return fmt.Errorf("path must be relative")
	}
	if strings.ContainsRune(rel, '\\') {
		return fmt.Errorf(`path must not contain "\"`)
	}
	for _, r := range rel {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("path contains a control character")
		}
	}
	for seg := range strings.SplitSeq(rel, "/") {
		switch seg {
		case "":
			return fmt.Errorf("path contains an empty segment")
		case ".", "..":
			return fmt.Errorf(`path must not contain "." or ".."`)
		}
		if len(seg) > MaxRelSegmentLen {
			return fmt.Errorf("path segment is too long (max %d characters)", MaxRelSegmentLen)
		}
	}
	if IsAtomicTemp(rel) {
		return fmt.Errorf("file name is reserved")
	}
	return nil
}
