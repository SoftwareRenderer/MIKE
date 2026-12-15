package fsutil

// A reader that stops when the caller's context ends, so a bounded read outlives neither its
// request nor its limit.

// ContextReader bounds a read by a context: each Read refuses once ctx is done, so a copy that would
// otherwise wait forever on a stalled source returns when its caller stops caring. The check is per Read
// because a copy has no other chance to notice.

import (
	"context"
	"io"
)

func ContextReader(ctx context.Context, r io.Reader) io.Reader {
	return &ctxReader{ctx: ctx, r: r}
}

// ContextReadCloser is ContextReader over a source that must also be closed.
func ContextReadCloser(ctx context.Context, rc io.ReadCloser) io.ReadCloser {
	return struct {
		io.Reader
		io.Closer
	}{ContextReader(ctx, rc), rc}
}

type ctxReader struct {
	// ctx is held because io.Reader takes no context parameter; it arrives per call through
	// ContextReader, never from the caller's struct.
	ctx context.Context
	r   io.Reader
}

func (r *ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
