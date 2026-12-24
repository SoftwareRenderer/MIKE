package fsutil

import (
	"os"

	"mike/pkg/atomicfile"
)

// IsAtomicTemp reports whether path is one of atomicfile's temporary files, the name a write carries
// while it is in flight.
func IsAtomicTemp(path string) bool {
	return atomicfile.IsTemp(path)
}

// WriteFileAtomic replaces a file's content through a temporary file in the same directory, so a reader
// sees the old file or the new one. An existing file keeps its mode; a new file is 0644. The bytes are
// synced before the rename. A symlink is refused here, before anything is opened, because a link would
// carry the write outside the path containment checked — the write itself is atomicfile's. It returns
// the number of bytes confirmed by the atomic write.
func WriteFileAtomic(path string, content []byte) (int, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return 0, &os.PathError{Op: "write", Path: path, Err: os.ErrInvalid}
	}
	return atomicfile.Write(path, content, 0o644)
}
