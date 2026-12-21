package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

func TestSelectEncoding(t *testing.T) {
	tests := []struct {
		name     string
		header   string
		expected string
	}{
		{"empty", "", ""},
		{"br only", "br", "br"},
		{"gzip only", "gzip", "gzip"},
		{"br preferred over gzip", "gzip, br", "br"},
		{"br preferred over all", "deflate, gzip, br", "br"},
		{"typical browser header", "gzip, deflate, br, zstd", "br"},
		{"case insensitive", "BR, GZIP", "br"},
		{"deflate alone is identity", "deflate", ""},
		{"wildcard is identity", "*", ""},
		{"zstd is identity", "zstd", ""},
		{"identity alone is identity", "identity", ""},
		{"unknown encoding ignored", "unknown, br", "br"},
		{"all unknown", "unknown1, unknown2", ""},
		{"q=0 refuses brotli", "br;q=0, gzip", "gzip"},
		{"q=0.0 refuses brotli", "br;q=0.0, gzip", "gzip"},
		{"q parameter is case insensitive", "br;Q=0, gzip", "gzip"},
		{"q=0 on the only encoding offered", "br;q=0", ""},
		{"unparseable q is not a refusal", "br;q=abc, gzip", "br"},
		{"a q above zero does not reorder br and gzip", "gzip; q=1.0, br; q=0.5", "br"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := selectEncoding(tc.header)
			if got != tc.expected {
				t.Errorf("selectEncoding(%q) = %q, want %q", tc.header, got, tc.expected)
			}
		})
	}
}

func TestEverySelectableEncodingHasAWriter(t *testing.T) {
	for encoding := range encodingPriority {
		if _, ok := encodingWriter(encoding, io.Discard, 1); !ok {
			t.Errorf("selectEncoding can answer %q, which encodingWriter cannot produce", encoding)
		}
	}
}

// TestCompressMiddleware_EncodingNegotiation is the negotiation matrix: what the client
// offers × how big the body is → which encoding the response ends up carrying, plus the
// invariants that hold on every response (Vary is always set, the bytes survive the
// round trip, and a response claiming an encoding is encoded). SSE, websocket
// upgrades and the stacked middleware are separate mechanisms and keep their own tests.
func TestCompressMiddleware_EncodingNegotiation(t *testing.T) {
	cases := []struct {
		name string
		// acceptEncoding is sent verbatim; "" omits the header entirely.
		acceptEncoding string
		body           string
		contentType    string
		wantEncoding   string // "" means the response must pass through untouched
	}{
		{
			name:           "brotli wins when the client offers both",
			acceptEncoding: "gzip, deflate, br",
			body:           strings.Repeat("preference test ", 100),
			wantEncoding:   "br",
		},
		{
			name:           "gzip when brotli is not offered",
			acceptEncoding: "gzip, deflate",
			body:           strings.Repeat("gzip fallback ", 100),
			wantEncoding:   "gzip",
		},
		{
			name:           "large body over brotli",
			acceptEncoding: "br",
			body:           strings.Repeat("x", 2048),
			contentType:    "application/json",
			wantEncoding:   "br",
		},
		{
			name:           "large body over gzip",
			acceptEncoding: "gzip",
			body:           strings.Repeat("y", 2048),
			contentType:    "application/json",
			wantEncoding:   "gzip",
		},
		{
			// minCompressSize is 1024; 15 bytes is nowhere near it.
			name:           "body under minCompressSize is left alone",
			acceptEncoding: "br",
			body:           `{"status":"ok"}`,
			wantEncoding:   "",
		},
		{
			name:           "no Accept-Encoding header",
			acceptEncoding: "",
			body:           "hello",
			wantEncoding:   "",
		},
		{
			name:           "deflate-only client gets the full body uncompressed",
			acceptEncoding: "deflate",
			body:           strings.Repeat("z", 2048),
			contentType:    "application/json",
			wantEncoding:   "",
		},
		{
			name:           "wildcard-only client gets the full body uncompressed",
			acceptEncoding: "*",
			body:           strings.Repeat("z", 2048),
			contentType:    "application/json",
			wantEncoding:   "",
		},
		{
			name:           "identity-only client is left alone",
			acceptEncoding: "identity",
			body:           strings.Repeat("z", 2048),
			contentType:    "application/json",
			wantEncoding:   "",
		},
		{
			name:           "brotli refused with q=0 falls back to gzip",
			acceptEncoding: "br;q=0, gzip",
			body:           strings.Repeat("w", 2048),
			contentType:    "application/json",
			wantEncoding:   "gzip",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const path = "/test/compress"
			s := testServer(t)
			s.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(tc.body))
			})

			req := httptest.NewRequest(http.MethodGet, path, nil)
			if tc.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			}
			w := httptest.NewRecorder()
			CompressMiddleware(s.mux).ServeHTTP(w, req)

			resp := w.Result()
			if got := resp.Header.Get("Content-Encoding"); got != tc.wantEncoding {
				t.Errorf("Content-Encoding = %q, want %q", got, tc.wantEncoding)
			}
			if got := resp.Header.Get("Vary"); got != "Accept-Encoding" {
				t.Errorf("Vary = %q, want Accept-Encoding", got)
			}

			if tc.wantEncoding == "" {
				if got := w.Body.String(); got != tc.body {
					t.Errorf("body should pass through byte-identical, got %q", got)
				}
				return
			}
			if bytes.Equal(w.Body.Bytes(), []byte(tc.body)) {
				t.Fatalf("response claims Content-Encoding %s but the body is uncompressed", tc.wantEncoding)
			}
			mustRoundTrip(t, tc.wantEncoding, w.Body.Bytes(), tc.body)
		})
	}
}

// mustRoundTrip expands a response body with the decoder for the negotiated encoding and
// requires the original bytes back.
func mustRoundTrip(t *testing.T, encoding string, raw []byte, want string) {
	t.Helper()

	var src io.Reader
	switch encoding {
	case "br":
		src = brotli.NewReader(bytes.NewReader(raw))
	case "gzip":
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("gzip reader: %v", err)
		}
		defer gr.Close()
		src = gr
	default:
		t.Fatalf("no decoder wired up for %q", encoding)
	}

	got, err := io.ReadAll(src)
	if err != nil {
		t.Fatalf("decompress %s: %v", encoding, err)
	}
	if string(got) != want {
		t.Errorf("round trip returned %d bytes, want %d", len(got), len(want))
	}
}

func TestCompressMiddleware_WebSocketSkip(t *testing.T) {
	s := testServer(t)
	s.mux.HandleFunc("/test/ws", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not a ws"))
	})

	handler := CompressMiddleware(s.mux)

	req := httptest.NewRequest("GET", "/test/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Accept-Encoding", "br")
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("expected no Content-Encoding for WebSocket upgrade, got: %q", resp.Header.Get("Content-Encoding"))
	}
}

// TestGetImageResponseIsPassedThrough keeps an image out of the GET buffer. The buffer exists to hash an ETag,
// and an image is already-compressed bytes, so holding one costs several times the file in memory for a body
// that cannot shrink. This is what keeps a large binary response's own size cap the real bound.
func TestGetImageResponseIsPassedThrough(t *testing.T) {
	s := testServer(t)
	chunk := bytes.Repeat([]byte{0x89}, 256<<10)
	chunks := 8
	s.mux.HandleFunc("GET /test/img", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)*chunks))
		w.Header().Set("Cache-Control", "no-store")
		for range chunks {
			w.Write(chunk)
		}
	})

	rec := &chunkRecordingWriter{header: http.Header{}}
	req := httptest.NewRequest(http.MethodGet, "/test/img", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	CompressMiddleware(s.mux).ServeHTTP(rec, req)

	if got := rec.header.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none", got)
	}
	if got := rec.header.Get("Content-Length"); got != strconv.Itoa(len(chunk)*chunks) {
		t.Errorf("Content-Length = %q, want the handler's own %d", got, len(chunk)*chunks)
	}
	if got := rec.header.Get("ETag"); got != "" {
		t.Errorf("ETag = %q, want none — a no-store body is never revalidated", got)
	}
	if rec.writes < chunks {
		t.Errorf("body left in %d write(s) of a max %d bytes: the whole response was buffered", rec.writes, rec.largest)
	}
	if rec.bytes != len(chunk)*chunks {
		t.Errorf("%d bytes reached the client, want %d", rec.bytes, len(chunk)*chunks)
	}
}

// TestGetAttachmentResponseIsPassedThrough lets an `attachment` response leave as the handler wrote it: in
// pieces, with the headers of the handler. Buffering it would hold the whole download to hash it and
// compress it a second time.
func TestGetAttachmentResponseIsPassedThrough(t *testing.T) {
	s := testServer(t)
	chunk := bytes.Repeat([]byte{0x1f, 0x8b}, 128<<10) // gzip's own bytes: nothing left to gain from brotli
	chunks := 8
	s.mux.HandleFunc("GET /test/download", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename=src.tar.gz`)
		w.Header().Set("Cache-Control", "no-store")
		for range chunks {
			w.Write(chunk)
		}
	})

	rec := &chunkRecordingWriter{header: http.Header{}}
	req := httptest.NewRequest(http.MethodGet, "/test/download", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	CompressMiddleware(s.mux).ServeHTTP(rec, req)

	if got := rec.header.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none — the archive is already compressed", got)
	}
	if got := rec.header.Get("Content-Disposition"); got != `attachment; filename=src.tar.gz` {
		t.Errorf("Content-Disposition = %q; without it the browser shows the bytes instead of saving them", got)
	}
	if got := rec.header.Get("ETag"); got != "" {
		t.Errorf("ETag = %q, want none — an ETag is what a buffered GET leaves behind", got)
	}
	if rec.writes < chunks {
		t.Errorf("body left in %d write(s) of a max %d bytes: the whole download was buffered", rec.writes, rec.largest)
	}
	if rec.bytes != len(chunk)*chunks {
		t.Errorf("%d bytes reached the client, want %d", rec.bytes, len(chunk)*chunks)
	}
}

// chunkRecordingWriter counts writes instead of keeping a body, so a buffering writer is visible.
type chunkRecordingWriter struct {
	header  http.Header
	writes  int
	largest int
	bytes   int
}

func (w *chunkRecordingWriter) Header() http.Header { return w.header }

func (w *chunkRecordingWriter) WriteHeader(int) {}

func (w *chunkRecordingWriter) Write(p []byte) (int, error) {
	w.writes++
	w.bytes += len(p)
	if len(p) > w.largest {
		w.largest = len(p)
	}
	return len(p), nil
}

func (w *chunkRecordingWriter) Flush() {}

// --- ETag tests ---

func TestETagGenerated(t *testing.T) {
	s := testServer(t)
	s.mux.HandleFunc("/test/etag", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("hello etag"))
	})

	handler := CompressMiddleware(s.mux)

	req := httptest.NewRequest("GET", "/test/etag", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	resp := rr.Result()
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag header, got none")
	}
	// Quoted, 32 hex chars inside quotes
	if len(etag) != 34 { // 32 hex + 2 quotes
		t.Fatalf("ETag length = %d; want 34 (32 hex + quotes)", len(etag))
	}
	if etag[0] != '"' || etag[len(etag)-1] != '"' {
		t.Fatalf("ETag not quoted: %q", etag)
	}
}

func TestETagIfNoneMatch304(t *testing.T) {
	s := testServer(t)
	body := []byte("conditional test")
	s.mux.HandleFunc("/test/cond", func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	})

	handler := CompressMiddleware(s.mux)

	// First request: get the ETag
	req1 := httptest.NewRequest("GET", "/test/cond", nil)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)

	etag := rr1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("first request: expected ETag header")
	}

	// Second request: send If-None-Match with the ETag
	req2 := httptest.NewRequest("GET", "/test/cond", nil)
	req2.Header.Set("If-None-Match", etag)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d; body: %s", rr2.Code, rr2.Body.String())
	}
	if rr2.Header().Get("ETag") != etag {
		t.Errorf("304 ETag = %q; want %q", rr2.Header().Get("ETag"), etag)
	}
	if rr2.Body.Len() != 0 {
		t.Errorf("304 body should be empty, got %d bytes", rr2.Body.Len())
	}
}

func TestETagIfNoneMatchNoMatch(t *testing.T) {
	s := testServer(t)
	body := []byte("no match test")
	s.mux.HandleFunc("/test/nomatch", func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	})

	handler := CompressMiddleware(s.mux)

	req := httptest.NewRequest("GET", "/test/nomatch", nil)
	req.Header.Set("If-None-Match", `"wrong-etag-value-here"`)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if rr.Header().Get("ETag") == `"wrong-etag-value-here"` {
		t.Error("ETag should not match the wrong value")
	}
	if rr.Body.String() != "no match test" {
		t.Errorf("body mismatch: %q", rr.Body.String())
	}
}

func TestETagConsistentWithCompression(t *testing.T) {
	s := testServer(t)
	body := strings.Repeat("consistent etag test data ", 100)
	s.mux.HandleFunc("/test/consistent", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	})

	handler := CompressMiddleware(s.mux)

	// Request without compression
	req1 := httptest.NewRequest("GET", "/test/consistent", nil)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)

	// Request with brotli compression
	req2 := httptest.NewRequest("GET", "/test/consistent", nil)
	req2.Header.Set("Accept-Encoding", "br")
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)

	etag1 := rr1.Header().Get("ETag")
	etag2 := rr2.Header().Get("ETag")

	if etag1 != etag2 {
		t.Errorf("ETag differs with/without compression: %q vs %q", etag1, etag2)
	}
}

func TestETagSkippedForNonGET(t *testing.T) {
	s := testServer(t)
	s.mux.HandleFunc("/test/post", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("post response"))
	})

	handler := CompressMiddleware(s.mux)

	req := httptest.NewRequest("POST", "/test/post", strings.NewReader("{}"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Header().Get("ETag") != "" {
		t.Errorf("POST should not have ETag, got: %q", rr.Header().Get("ETag"))
	}
}

// TestETagStandsAsideWhenTheHandlerAlreadyDecided steps back from the digest, which is this middleware's answer
// for a body it buffered itself. A handler that named its own ETag, or answered 304 on its own, has decided
// already: a second opinion here would replace a correct cache with no revalidation, or dress a bodiless 304 in
// the headers of a body nobody wrote.
func TestETagStandsAsideWhenTheHandlerAlreadyDecided(t *testing.T) {
	s := testServer(t)
	s.mux.HandleFunc("/test/existing", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"already-set"`)
		w.Write([]byte("has etag"))
	})
	s.mux.HandleFunc("/test/304", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	})

	handler := CompressMiddleware(s.mux)

	t.Run("the handler's own ETag is kept", func(t *testing.T) {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", "/test/existing", nil))

		if rr.Header().Get("ETag") != `"already-set"` {
			t.Errorf("should preserve handler's ETag, got: %q", rr.Header().Get("ETag"))
		}
	})

	t.Run("a handler's 304 gains neither an ETag nor an encoding", func(t *testing.T) {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/test/304", nil)
		req.Header.Set("Accept-Encoding", "br")
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusNotModified {
			t.Fatalf("expected 304, got %d", rr.Code)
		}
		if got := rr.Header().Get("ETag"); got != "" {
			t.Errorf("ETag = %q, want none — the middleware did not compute this response", got)
		}
		if got := rr.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("Content-Encoding = %q, want none — a 304 has no body to encode", got)
		}
	})
}

func TestETagEmptyBody(t *testing.T) {
	s := testServer(t)
	s.mux.HandleFunc("/test/empty", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// No body
	})

	handler := CompressMiddleware(s.mux)

	req := httptest.NewRequest("GET", "/test/empty", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	etag := rr.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag even for empty body")
	}
	// Verify it is the ETag of empty content
	expected := computeETag([]byte{})
	if etag != expected {
		t.Errorf("ETag = %q; want %q", etag, expected)
	}
}

func TestETagWithCompression304(t *testing.T) {
	// Verify that a 304 response is not compressed (no body to compress)
	s := testServer(t)
	body := strings.Repeat("compressed 304 test ", 100)
	s.mux.HandleFunc("/test/comp304", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	})

	handler := CompressMiddleware(s.mux)

	// First request with compression: get the ETag
	req1 := httptest.NewRequest("GET", "/test/comp304", nil)
	req1.Header.Set("Accept-Encoding", "br")
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)

	etag := rr1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag on first request")
	}

	// The second request with compression and If-None-Match answers 304.
	req2 := httptest.NewRequest("GET", "/test/comp304", nil)
	req2.Header.Set("Accept-Encoding", "br")
	req2.Header.Set("If-None-Match", etag)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rr2.Code)
	}
	if rr2.Header().Get("Content-Encoding") != "" {
		t.Errorf("304 should not have Content-Encoding, got: %q", rr2.Header().Get("Content-Encoding"))
	}
}

func TestEtagMatches(t *testing.T) {
	tests := []struct {
		name        string
		etag        string
		ifNoneMatch string
		want        bool
	}{
		{"empty header", `"abc"`, "", false},
		{"exact match", `"abc"`, `"abc"`, true},
		{"no match", `"abc"`, `"def"`, false},
		{"wildcard", `"abc"`, "*", true},
		{"first in list", `"abc"`, `"abc", "def"`, true},
		{"middle in list", `"abc"`, `"def", "abc", "ghi"`, true},
		{"last in list", `"abc"`, `"def", "ghi", "abc"`, true},
		{"not in list", `"abc"`, `"def", "ghi"`, false},
		{"whitespace trimmed", `"abc"`, `"def" , "abc" , "ghi"`, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := etagMatches(tc.etag, tc.ifNoneMatch)
			if got != tc.want {
				t.Errorf("etagMatches(%q, %q) = %v; want %v", tc.etag, tc.ifNoneMatch, got, tc.want)
			}
		})
	}
}

// TestBrotliWindowCoversTheBodyAndNoMore pins the two claims about the window of the compressor, which is
// what its memory costs: the window never outreaches the body, and narrowing it costs no bytes on the
// bodies this server serves.
func TestBrotliWindowCoversTheBodyAndNoMore(t *testing.T) {
	for _, tc := range []struct {
		body int64
		want int
	}{
		{0, brotliMinWindowBits},
		{1 << 10, 10},
		{1<<10 + 1, 11},
		{900_000, 20},
		{1 << 20, 20},
		{1<<20 + 1, 21},
		{1 << 22, 22},
		{64 << 20, brotliMaxWindowBits},
	} {
		if got := brotliWindowBits(tc.body); got != tc.want {
			t.Errorf("brotliWindowBits(%d) = %d, want %d", tc.body, got, tc.want)
		}
	}

	body := compressibleBody(200_000)
	for _, size := range []int{4_000, 200_000} {
		windowed := brotliCompress(t, body[:size], brotliWindowBits(int64(size)))
		full := brotliCompress(t, body[:size], brotliMaxWindowBits)
		// The window is worth its memory only if it buys bytes back. Measured on the repository's own
		// files, narrowing it to the body costs under 1%; a larger gap here means the ceiling is wrong.
		if drift := math.Abs(float64(windowed-full)) / float64(full); drift > 0.05 {
			t.Errorf("body %d B: window %d compressed %d B against %d B at a wider window, %.1f%% apart",
				size, brotliWindowBits(int64(size)), windowed, full, drift*100)
		}
	}
}

func brotliCompress(t *testing.T, body []byte, lgwin int) int {
	t.Helper()
	var out bytes.Buffer
	e := brotli.NewWriterOptions(&out, brotli.WriterOptions{Quality: brotli.DefaultCompression, LGWin: lgwin})
	if _, err := e.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Len()
}

// ---------------------------------------------------------------------------
// The pooled brotli writer
// ---------------------------------------------------------------------------

// reuseBody makes a body whose every byte depends on `seed`, so a writer that came back from the free
// list still holding the previous response's tables, ring buffer or block state cannot pass.
func reuseBody(n int, seed byte) []byte {
	body := make([]byte, n)
	for i := range body {
		body[i] = byte(i>>3) + seed
	}
	return body
}

// drainBrotliFreeList empties one window's list, so a test observes what it put there rather than what
// the rest of the package left behind.
func drainBrotliFreeList(bits int) {
	for brotliFreeList[bits].Get() != nil {
	}
}

func TestPooledBrotliWriterForgetsThePreviousResponse(t *testing.T) {
	const size = 300 << 10 // above minCompressSize, below the pooled ceiling
	seeds := []byte{1, 200, 87, 44}
	for round, seed := range seeds {
		body := reuseBody(size, seed)
		var out bytes.Buffer
		enc, ok := encodingWriter("br", &out, int64(len(body)))
		if !ok {
			t.Fatal("no writer for br")
		}
		if _, err := enc.Write(body); err != nil {
			t.Fatalf("round %d: write: %v", round, err)
		}
		if err := enc.Close(); err != nil {
			t.Fatalf("round %d: close: %v", round, err)
		}
		if brotliFreeList[brotliWindowBits(int64(size))].Get() == nil && round > 0 {
			t.Fatalf("round %d: nothing was pooled, so this test measured no reuse", round)
		}
		mustRoundTrip(t, "br", out.Bytes(), string(body))
	}
}

func TestBrotliWriterReturnsToItsOwnWindowList(t *testing.T) {
	const size = 40 << 10
	bits := brotliWindowBits(int64(size))
	other := brotliWindowBits(int64(size) * 64)
	if other == bits {
		t.Fatalf("the two hints picked the same window (%d), so this test compared nothing", bits)
	}
	drainBrotliFreeList(bits)
	drainBrotliFreeList(other)

	var out bytes.Buffer
	enc, ok := encodingWriter("br", &out, int64(size))
	if !ok {
		t.Fatal("no writer for br")
	}
	enc.Write(reuseBody(size, 3))
	if err := enc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if brotliFreeList[bits].Get() == nil {
		t.Errorf("a %d-bit writer was not pooled", bits)
	}
	if brotliFreeList[other].Get() != nil {
		t.Errorf("a %d-bit writer landed in the %d-bit list", bits, other)
	}
}

// TestBrotliWriterIsReturnedOnce covers a writer returned twice, which would serve two responses at
// once: a correctness failure rather than a slow one.
func TestBrotliWriterIsReturnedOnce(t *testing.T) {
	const size = 40 << 10
	bits := brotliWindowBits(int64(size))
	drainBrotliFreeList(bits)

	var out bytes.Buffer
	enc, ok := encodingWriter("br", &out, int64(size))
	if !ok {
		t.Fatal("no writer for br")
	}
	enc.Write(reuseBody(size, 9))
	if err := enc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	if brotliFreeList[bits].Get() == nil {
		t.Fatal("the writer was never pooled")
	}
	if got := brotliFreeList[bits].Get(); got != nil {
		t.Errorf("Close returned the same writer twice: %v is in the list after both closes", got)
	}
}

func TestBrotliWriterRefusesUseAfterClose(t *testing.T) {
	var out bytes.Buffer
	enc, ok := encodingWriter("br", &out, 4<<10)
	if !ok {
		t.Fatal("no writer for br")
	}
	enc.Write(reuseBody(4<<10, 5))
	if err := enc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := enc.Write([]byte("more")); err == nil {
		t.Error("write after Close reported no error")
	}
	if err := enc.Flush(); err == nil {
		t.Error("flush after Close reported no error")
	}
}

// TestWideBrotliWindowIsNotPooled covers a window above the pooled ceiling: it compresses identically and
// keeps nothing in the pool.
func TestWideBrotliWindowIsNotPooled(t *testing.T) {
	if brotliPooledWindowBits >= brotliMaxWindowBits {
		t.Fatalf("every window is pooled, so the ceiling is not one")
	}
	bits := brotliMaxWindowBits
	drainBrotliFreeList(bits)

	var out bytes.Buffer
	enc, ok := encodingWriter("br", &out, int64(1<<bits))
	if !ok {
		t.Fatal("no writer for br")
	}
	body := reuseBody(1<<18, 11)
	if _, err := enc.Write(body); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := brotliFreeList[bits].Get(); got != nil {
		t.Errorf("a %d-bit window parked its buffers: %v", bits, got)
	}
	mustRoundTrip(t, "br", out.Bytes(), string(body))
}

// TestConsecutiveCompressedResponsesDecodeToTheirOwnBodies covers the path that matters: the middleware
// borrows and returns a writer per response, on one goroutine.
func TestConsecutiveCompressedResponsesDecodeToTheirOwnBodies(t *testing.T) {
	s := testServer(t)
	s.mux.HandleFunc("/test/sequence", func(w http.ResponseWriter, r *http.Request) {
		seed := byte(1)
		if r.URL.Query().Get("n") == "2" {
			seed = 150
		}
		w.Write(reuseBody(120<<10, seed))
	})
	handler := CompressMiddleware(s.mux)

	for _, n := range []string{"1", "2", "1"} {
		req := httptest.NewRequest("GET", "/test/sequence?n="+n, nil)
		req.Header.Set("Accept-Encoding", "br")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		resp := rr.Result()
		if got := resp.Header.Get("Content-Encoding"); got != "br" {
			t.Fatalf("n=%s: Content-Encoding = %q, want br", n, got)
		}
		want := reuseBody(120<<10, 1)
		if n == "2" {
			want = reuseBody(120<<10, 150)
		}
		body, err := io.ReadAll(brotli.NewReader(resp.Body))
		if err != nil {
			t.Fatalf("n=%s: decode: %v", n, err)
		}
		if !bytes.Equal(body, want) {
			t.Errorf("n=%s: decoded %d bytes, which is not the body that handler wrote", n, len(body))
		}
	}
}
