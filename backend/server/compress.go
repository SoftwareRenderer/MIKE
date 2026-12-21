package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
)

// minCompressSize is the smallest response worth compressing.
const minCompressSize = 1024

// etagLen is the number of hex characters in the truncated SHA-256 ETag.
const etagLen = 32

// computeETag returns a strong ETag: the body's SHA-256 hash, quoted and truncated to etagLen hex
// characters.
func computeETag(body []byte) string {
	h := sha256.Sum256(body)
	return `"` + hex.EncodeToString(h[:])[:etagLen] + `"`
}

// etagMatches reports whether an ETag appears in an If-None-Match value, which holds a comma-separated
// list of ETags or the wildcard "*".
func etagMatches(etag, ifNoneMatch string) bool {
	if ifNoneMatch == "" {
		return false
	}
	if ifNoneMatch == "*" {
		return true
	}
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		if strings.TrimSpace(candidate) == etag {
			return true
		}
	}
	return false
}

// encodingPriority holds the encodings this server can write, in preference order. A client
// offering only something else is answered with identity bytes, because a client that cannot
// name a decoder usually has none.
var encodingPriority = map[string]int{
	"br":   1,
	"gzip": 2,
}

type compressEncoder interface {
	io.WriteCloser
	Flush() error
}

// brotli's own footprint is set by its window, not by the body: at any window above ~16 KiB the writer
// asks for ~2 MB, and at the 4 MiB default for ~18 MB, whether the response is 40 KB or 400 KB. So a
// response never gets a window longer than its own bytes — brotli cannot look back further than it has
// been given. Measured on real minified JS, Go outside this repo, package JSON, package-lock.json, a
// system log, base64 of real PNGs and man-page prose, narrowing a 900 KB body from the 22-bit default to
// a 20-bit one changed the compressed size by 0.0% on all seven.
//
// The ceiling stays at the library's own default: above 1 MiB the reach a wider window gives is used —
// prose at 4 MB came out 9.9% larger at 20 bits than at 22 — so cutting it there would trade real bytes
// for memory the body is paying for. What is left above 1 MiB is brotli's own cost, named in docs.
const (
	brotliMinWindowBits = 10
	brotliMaxWindowBits = 22
)

// brotliWindowBits is the lgwin for a body of n bytes: reach enough to cover it, and no more.
func brotliWindowBits(n int64) int {
	bits := brotliMinWindowBits
	for bits < brotliMaxWindowBits && (1<<bits) < n {
		bits++
	}
	return bits
}

// brotliQuality is the quality every writer is built with. A free list must not mix qualities,
// because Writer.Reset re-applies the options a writer was created with.
const brotliQuality = brotli.DefaultCompression

// brotliPooledWindowBits is the widest window kept on a free list.
//
// Brotli's buffers dwarf the bodies the board sends: the message window's alloc profile puts 43% of the
// route's allocations in brotli's hash table, a 200 KB response allocates about 5.5 MB of table and ring
// buffer, and reusing a writer costs about 18 KB. Only windows up to 1 MiB are pooled, because a pooled
// writer holds its window's memory until the collector empties the pool; sync.Pool is chosen for that
// property, so memory pressure discards the buffers instead of pinning them per core. Larger windows
// are rare enough to keep allocating.
const brotliPooledWindowBits = 20

// brotliFreeList holds one free list per window width, so a response does not reallocate the buffers its
// window size costs.
var brotliFreeList [brotliMaxWindowBits + 1]sync.Pool

// errEncoderClosed reports a write to an encoder that already finished its response.
var errEncoderClosed = errors.New("compress: encoder is already closed")

// brotliWriter is one response's brotli encoder. Close finishes the stream and returns the writer to
// the list it came from. Write, Flush and Close after that report a finished encoder rather than writing
// into the buffers another response has borrowed.
type brotliWriter struct {
	w      *brotli.Writer
	bits   int
	pooled bool
	done   bool
}

// acquireBrotliWriter borrows an encoder for a body of the given window width, creating one only when
// no free writer of that width is available.
func acquireBrotliWriter(dst io.Writer, bits int) *brotliWriter {
	poolable := bits <= brotliPooledWindowBits
	if poolable {
		if got := brotliFreeList[bits].Get(); got != nil {
			w := got.(*brotli.Writer)
			w.Reset(dst)
			return &brotliWriter{w: w, bits: bits, pooled: true}
		}
	}
	return &brotliWriter{
		w:      brotli.NewWriterOptions(dst, brotli.WriterOptions{Quality: brotliQuality, LGWin: bits}),
		bits:   bits,
		pooled: poolable,
	}
}

func (b *brotliWriter) Write(p []byte) (int, error) {
	if b.done {
		return 0, errEncoderClosed
	}
	return b.w.Write(p)
}

func (b *brotliWriter) Flush() error {
	if b.done {
		return errEncoderClosed
	}
	return b.w.Flush()
}

// Close finishes the stream; a second Close is a no-op. The buffers are returned only after a clean
// Close, because a stream that ended in an error is not a stream to hand to a second response.
func (b *brotliWriter) Close() error {
	if b.done {
		return nil
	}
	b.done = true
	err := b.w.Close()
	if err == nil && b.pooled {
		brotliFreeList[b.bits].Put(b.w)
	}
	b.w = nil
	return err
}

// encodingWriter makes the encoder for one response. sizeHint is how many bytes are about to go through
// it, which is what bounds the window; see `brotliWindowBits()`.
func encodingWriter(encoding string, w io.Writer, sizeHint int64) (compressEncoder, bool) {
	switch encoding {
	case "br":
		return acquireBrotliWriter(w, brotliWindowBits(sizeHint)), true
	case "gzip":
		return gzip.NewWriter(w), true
	}
	return nil, false
}

func acceptToken(entry string) (string, bool) {
	name, params, _ := strings.Cut(entry, ";")
	for param := range strings.SplitSeq(params, ";") {
		key, value, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		if q, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && q == 0 {
			return "", false
		}
	}
	return strings.TrimSpace(name), true
}

func selectEncoding(acceptEncoding string) string {
	best := ""
	bestRank := 0

	for entry := range strings.SplitSeq(acceptEncoding, ",") {
		encoding, ok := acceptToken(entry)
		if !ok {
			continue
		}
		encoding = strings.ToLower(encoding)
		rank, ok := encodingPriority[encoding]
		if !ok {
			continue
		}
		if best == "" || rank < bestRank {
			best, bestRank = encoding, rank
		}
	}

	return best
}

// CompressMiddleware compresses a response to brotli or gzip when the client offers one, and only a body
// of at least minCompressSize. A GET also gets a strong ETag and an If-None-Match answer of 304.
func CompressMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A WebSocket upgrade hijacks the connection, so nothing may be buffered.
		if strings.Contains(r.Header.Get("Upgrade"), "websocket") {
			next.ServeHTTP(w, r)
			return
		}

		// A GET goes through compressWriter even with no Accept-Encoding, so it still gets an ETag.
		if r.Method == http.MethodGet {
			encoding := selectEncoding(r.Header.Get("Accept-Encoding"))
			cw := newCompressWriter(w, r, encoding)
			next.ServeHTTP(cw, r)
			cw.finish()
			return
		}

		encoding := selectEncoding(r.Header.Get("Accept-Encoding"))
		if encoding == "" {
			w.Header().Set("Vary", "Accept-Encoding")
			next.ServeHTTP(w, r)
			return
		}

		cw := newCompressWriter(w, r, encoding)
		next.ServeHTTP(cw, r)
		cw.finish()
	})
}

type compressWriter struct {
	passThroughWriter
	headers       http.Header
	body          bytes.Buffer
	code          int
	wroteHeader   bool
	committed     bool
	encoding      string
	method        string
	req           *http.Request
	enc           compressEncoder
	contentLength int64 // parsed from Content-Length header, -1 if unknown
}

func newCompressWriter(w http.ResponseWriter, r *http.Request, encoding string) *compressWriter {
	return &compressWriter{
		passThroughWriter: passThroughWriter{w},
		headers:           make(http.Header),
		encoding:          encoding,
		method:            r.Method,
		req:               r,
		contentLength:     -1,
	}
}

func (c *compressWriter) Header() http.Header {
	return c.headers
}

func (c *compressWriter) WriteHeader(code int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	c.code = code
	if cl := c.headers.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil {
			c.contentLength = n
		}
	}
}

func (c *compressWriter) Write(p []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if c.committed {
		if c.enc != nil {
			return c.enc.Write(p)
		}
		return c.ResponseWriter.Write(p)
	}

	// Bodies that must leave as the handler wrote them. An SSE stream needs real-time
	// flushes; an image is bytes the browser already compressed, so the GET buffer below
	// would hold several times the file to hash an ETag, then brotli it for nothing. An
	// `attachment` disposition is the same case: it is how a handler says the response is a
	// file to save, not a document to render. Bare octet-stream says it too — the handler
	// names no type for bytes it already validated, and answers its own revalidation.
	if ct := c.headers.Get("Content-Type"); ct == "text/event-stream" || strings.HasPrefix(ct, "image/") ||
		ct == "application/octet-stream" ||
		strings.HasPrefix(c.headers.Get("Content-Disposition"), "attachment") {
		c.passThrough()
		return c.ResponseWriter.Write(p)
	}

	// A GET buffers the whole body, because the ETag is hashed over all of it.
	if c.method == http.MethodGet {
		return c.body.Write(p)
	}

	n, err := c.body.Write(p)
	if err != nil {
		return n, err
	}

	estimated := int64(c.body.Len())
	if c.contentLength >= 0 && c.contentLength > estimated {
		estimated = c.contentLength
	}
	if estimated >= minCompressSize {
		c.commit()
	}
	return n, err
}

// passThrough sends the response exactly as the handler wrote it — headers and Content-Length
// included — and sends every later write straight to the socket.
func (c *compressWriter) passThrough() {
	c.committed = true
	c.flushHeaders()
	if c.body.Len() > 0 {
		_, _ = c.ResponseWriter.Write(c.body.Bytes())
		c.body.Reset()
	}
}

// flushHeaders writes the buffered headers, the status, and the Vary a compressed response carries.
func (c *compressWriter) flushHeaders() {
	for k, vv := range c.headers {
		for _, v := range vv {
			c.ResponseWriter.Header().Add(k, v)
		}
	}
	c.ResponseWriter.Header().Set("Vary", "Accept-Encoding")
	c.ResponseWriter.WriteHeader(c.code)
}

func (c *compressWriter) commit() {
	c.committed = true
	c.headers.Del("Content-Length")

	// What is buffered plus what Content-Length promised is the best guess at the size still to come.
	hint := int64(c.body.Len())
	if c.contentLength > hint {
		hint = c.contentLength
	}
	enc, ok := encodingWriter(c.encoding, c.ResponseWriter, hint)
	if ok {
		c.enc = enc
		c.headers.Set("Content-Encoding", c.encoding)
	}

	c.flushHeaders()

	if ok {
		c.enc.Write(c.body.Bytes())
		return
	}
	c.ResponseWriter.Write(c.body.Bytes())
}

func (c *compressWriter) finish() {
	// A GET that never committed (an SSE stream, for example) still gets ETag handling.
	if c.method == http.MethodGet && !c.committed {
		c.finishGET()
		return
	}

	if !c.committed {
		c.flushHeaders()
		c.ResponseWriter.Write(c.body.Bytes())
		return
	}

	if c.enc != nil {
		c.enc.Close()
	}
}

// finishGET computes the ETag of a GET response and answers If-None-Match. c.body holds the complete
// uncompressed body.
func (c *compressWriter) finishGET() {
	body := c.body.Bytes()

	// A handler that set its own ETag, or answered 304, keeps its answer.
	if c.headers.Get("ETag") != "" || c.code == http.StatusNotModified {
		c.writeBody(body)
		return
	}

	etag := computeETag(body)

	ifNoneMatch := c.req.Header.Get("If-None-Match")
	if etagMatches(etag, ifNoneMatch) {
		c.ResponseWriter.Header().Set("ETag", etag)
		c.ResponseWriter.Header().Set("Vary", "Accept-Encoding")
		if cc := c.headers.Get("Cache-Control"); cc != "" {
			c.ResponseWriter.Header().Set("Cache-Control", cc)
		}
		c.ResponseWriter.WriteHeader(http.StatusNotModified)
		return
	}

	c.headers.Set("ETag", etag)
	c.writeBody(body)
}

// writeBody writes the response headers and body, compressing if applicable.
func (c *compressWriter) writeBody(body []byte) {
	c.headers.Del("Content-Length")

	// The size check comes first, so the middleware allocates no writer for a body
	// it will send uncompressed.
	var enc compressEncoder
	compress := false
	if len(body) >= minCompressSize {
		enc, compress = encodingWriter(c.encoding, c.ResponseWriter, int64(len(body)))
	}
	if compress {
		c.headers.Set("Content-Encoding", c.encoding)
	}

	c.flushHeaders()

	if !compress {
		c.ResponseWriter.Write(body)
		return
	}

	enc.Write(body)
	enc.Close()
}

func (c *compressWriter) Flush() {
	if c.enc != nil {
		c.enc.Flush()
	}
	c.passThroughWriter.Flush()
}

// noWriterToFile hides io.WriterTo from an http.File, so no sendfile path can skip Write() — the one
// place the compress middleware sees the bytes.
type noWriterToFile struct {
	http.File
}

// noWriterToFS returns files that carry no io.WriterTo.
type noWriterToFS struct {
	http.FileSystem
}

func (fs noWriterToFS) Open(name string) (http.File, error) {
	f, err := fs.FileSystem.Open(name)
	if err != nil {
		return nil, err
	}
	return noWriterToFile{File: f}, nil
}
