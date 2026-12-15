package fsutil

// Opening a file the containment check already named, and reading it under a limit applied
// before the bytes are read.

// ErrSwapped says the file changed after the containment check.

import (
	"errors"
	"io"
	"os"
)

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
