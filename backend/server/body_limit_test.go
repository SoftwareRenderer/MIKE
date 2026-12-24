package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/httputil"
	"mike/backend/startup"
)

// TestMaxBodyMiddlewareBoundsEveryReader covers the handlers that decode straight from r.Body instead of
// through httputil.DecodeJSON() — git checkout, fs write/mkdir/init-git, worktree reset. Unbounded, each reads
// a body of any size into memory for anyone holding a session.
func TestMaxBodyMiddlewareBoundsEveryReader(t *testing.T) {
	const limit = 1024
	readAll := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			httputil.JSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		httputil.JSONResponse(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	h := MaxBodyMiddleware(limit)(readAll)

	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/anything", strings.NewReader(body))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	if rr := post(`{"small":true}`); rr.Code != http.StatusOK {
		t.Errorf("a small body was refused: %d %s", rr.Code, rr.Body.String())
	}
	// Reading past the cap fails the read instead of handing over a truncated body: a handler decoding a
	// cut-off document acts on half a request.
	if rr := post(strings.Repeat("x", limit*8)); rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: got %d, want %d (%s)", rr.Code, http.StatusRequestEntityTooLarge, rr.Body.String())
	}
	// A GET has no body to bound, and the WebSocket endpoints are GET upgrades, so bounding them breaks the
	// stream.
	getReq := httptest.NewRequest(http.MethodGet, "/api/anything", nil)
	getRR := httptest.NewRecorder()
	h.ServeHTTP(getRR, getReq)
	if getRR.Code != http.StatusOK {
		t.Errorf("a GET was refused: %d %s", getRR.Code, getRR.Body.String())
	}
}

// messageCeiling is the body bound this server's chain was built with, read from its own resolved config.
func messageCeiling(s *Server) int64 {
	return httputil.MessageBodyBytes(s.settings.FileSizeLimitBytes())
}

// TestBootedServerEnforcesTheConfiguredMessageCeiling checks the wiring between the two halves: the
// middleware's bound and the message decoders' come from one resolution of the file limit. Unwired, a booted
// server falls back to httputil's package floor and quietly refuses the largest message the product sends.
func TestBootedServerEnforcesTheConfiguredMessageCeiling(t *testing.T) {
	s := testServer(t)
	if got, want := httputil.MessageBodyLimit(), messageCeiling(s); got != want {
		t.Errorf("the message decoders enforce %d bytes while the middleware was built with %d", got, want)
	}
}

func TestProcessWideMessageCeilingIsInstalledAtBoot(t *testing.T) {
	previous := httputil.MessageBodyLimit()
	t.Cleanup(func() { httputil.SetMessageBodyBytes(previous) })
	s := testServerWith(t, func(cfg *startup.Config) { cfg.FileSizeLimitMB = 60 })
	if got, want := httputil.MessageBodyLimit(), messageCeiling(s); got != want {
		t.Errorf("process-wide message ceiling = %d, want the resolved boot value %d", got, want)
	}
}

// TestServerRefusesOversizedBody applies the same rule through the middleware chain the server runs, at the
// message bound, and on the GET that must stay unbounded because the WebSocket upgrades are GETs. Both bodies
// are ones the handler acts on, so only the bound stops it: a garbage body would be refused with the cap
// wired up or not.
func TestServerRefusesOversizedBody(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)

	// A real mkdir, aimed at a directory the handler creates once it sees the document; its absence
	// afterwards is the second half of the assertion. This half of the rule reads the declared length, so it
	// is set past the cap over that body.
	made := filepath.Join(t.TempDir(), "made")
	body := `{"path":"` + made + `"}`
	oversized := postRequest("/api/fs/mkdir", strings.NewReader(body), cookie, csrf)
	oversized.ContentLength = messageCeiling(s) + 1

	rr := serveThroughChain(t, s, oversized)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("declared length over the cap: got %d, want %d: %s", rr.Code, http.StatusRequestEntityTooLarge, rr.Body.String())
	}
	if _, err := os.Stat(made); err == nil {
		t.Errorf("the handler acted on an oversized body: %s exists", made)
	}

	// The other sender: no declared length at all (chunked), so nothing is refused up front and the bound
	// comes from the reader. The body is still one the handler acts on.
	chunked := postRequest("/api/fs/mkdir", io.MultiReader(
		strings.NewReader(`{"path":"`+made+`","pad":"`),
		&fillerReader{remaining: messageCeiling(s)},
		strings.NewReader(`"}`),
	), cookie, csrf)
	w := serveThroughChain(t, s, chunked)
	if w.Code == http.StatusOK {
		t.Error("a chunked body with no bound was accepted")
	}
	if _, err := os.Stat(made); err == nil {
		t.Errorf("the handler acted on an oversized chunked body: %s exists", made)
	}

	// A GET has no body to bound, and the WebSocket endpoints are GET upgrades, so bounding them breaks the
	// stream. This is the other half of why the middleware switches on the method.
	get := secureRequest(httptest.NewRequest(http.MethodGet, "/api/fs", nil))
	get.Host = "localhost"
	get.Header.Set("Cookie", cookie)
	gr := httptest.NewRecorder()
	s.middlewareChain(s.mux).ServeHTTP(gr, get)
	if gr.Code == http.StatusRequestEntityTooLarge {
		t.Errorf("a GET was bounded: %d %s", gr.Code, gr.Body.String())
	}
}

// postRequest builds the POST every route in front of the mux would receive. Its Content-Length is
// whatever the body's reader reports; a test staging the declared-length case overrides it.
func postRequest(target string, body io.Reader, cookie, csrf string) *http.Request {
	req := secureRequest(httptest.NewRequest(http.MethodPost, target, body))
	// The chain pins the Host before anything else, and httptest's default Host is not one this server
	// accepts.
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	return req
}

// serveThroughChain runs a request through the middleware chain Serve() installs, not against the bare mux:
// that is a different composition and lets an unwired middleware pass.
func serveThroughChain(t *testing.T, s *Server, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	s.middlewareChain(s.mux).ServeHTTP(rr, req)
	return rr
}

// fillerReader yields exactly remaining bytes and then EOF, so a test asks for a body of an exact size
// without materialising it.
type fillerReader struct{ remaining int64 }

func (f *fillerReader) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > f.remaining {
		n = int(f.remaining)
	}
	for i := range p[:n] {
		p[i] = 'y'
	}
	f.remaining -= int64(n)
	return n, nil
}
