package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// navState reads GET /api/preview-nav/{token} with a session.
func navState(t *testing.T, s *Server, cookie, token string) map[string]any {
	t.Helper()
	req := testRequest("GET", "/api/preview-nav/"+token, nil)
	withAuth(req, cookie)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/preview-nav: %d %s", rr.Code, rr.Body.String())
	}
	return mustJSON[map[string]any](t, rr.Body)
}

// --- nav record + the nav route -----------------------------------------------

func TestPreviewNavRecord_CommittedDocumentsBumpSequence(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	for name, content := range map[string]string{
		"page2.html": "<html></html>",
		"style.css":  "body{}",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>", "project": projectID, "path": "page.html",
	})
	docNav := map[string]string{"Sec-Fetch-Dest": "document"}
	frameNav := map[string]string{"Sec-Fetch-Dest": "iframe"}
	imgSub := map[string]string{"Sec-Fetch-Dest": "image"}

	st := navState(t, s, cookie, token)
	expectNav := func(label string, wantSeq int, wantPath string, wantOK, wantIsDoc bool) {
		t.Helper()
		st = navState(t, s, cookie, token)
		if st["seq"].(float64) != float64(wantSeq) || st["path"].(string) != wantPath ||
			st["ok"].(bool) != wantOK || st["isDoc"].(bool) != wantIsDoc {
			t.Fatalf("%s: %v (want seq %d path %q ok %v isDoc %v)", label, st, wantSeq, wantPath, wantOK, wantIsDoc)
		}
	}

	// No document request has happened, so seq is 0 and no record exists.
	expectNav("initial", 0, "", false, false)

	// A doc GET as a top-frame load (dest=document) gives seq 1 and the doc itself.
	rr := getPreviewWithHeaders(t, s, "/api/preview/"+token+"/", docNav)
	if rr.Code != http.StatusOK {
		t.Fatalf("doc GET: %d", rr.Code)
	}
	expectNav("after doc GET (document)", 1, "", true, true)

	// The preview frame is a subframe: a real frame load carries dest=iframe, verified in Chromium, and
	// it records too.
	rr = getPreviewWithHeaders(t, s, "/api/preview/"+token+"/", frameNav)
	if rr.Code != http.StatusOK {
		t.Fatalf("doc GET (iframe): %d", rr.Code)
	}
	expectNav("after doc GET (iframe)", 2, "", true, true)

	// A subresource GET, with no dest or with dest=image, never bumps.
	rr = getPreview(t, s, "/api/preview/"+token+"/page2.html")
	if rr.Code != http.StatusOK {
		t.Fatalf("subresource GET: %d", rr.Code)
	}
	expectNav("after subresource (no dest)", 2, "", true, true)
	rr = getPreviewWithHeaders(t, s, "/api/preview/"+token+"/style.css", imgSub)
	if rr.Code != http.StatusOK {
		t.Fatalf("img GET: %d", rr.Code)
	}
	expectNav("after subresource (image)", 2, "", true, true)

	// A sibling page frame navigation (dest=iframe) is in-tree, not the doc.
	rr = getPreviewWithHeaders(t, s, "/api/preview/"+token+"/page2.html", frameNav)
	if rr.Code != http.StatusOK {
		t.Fatalf("sibling doc GET: %d", rr.Code)
	}
	expectNav("after sibling nav", 3, "page2.html", true, false)

	// A non-HTML sibling asked as a document-dest request commits a document frame-wise, but the record
	// tracks HTML-family documents only: a CSS navigation is a degenerate case the watchdog may contain.
	rr = getPreviewWithHeaders(t, s, "/api/preview/"+token+"/style.css", frameNav)
	if rr.Code != http.StatusOK {
		t.Fatalf("css GET: %d", rr.Code)
	}
	expectNav("after css nav (non-HTML)", 3, "page2.html", true, false)

	// A missing in-tree file is a 404 and commits no document, so the record stays put; the watchdog sees
	// a stale record and contains the navigation.
	rr = getPreviewWithHeaders(t, s, "/api/preview/"+token+"/nope.html", frameNav)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing GET: %d", rr.Code)
	}
	expectNav("after 404 nav", 3, "page2.html", true, false)

	// A self-reference answers the stored content, so isDoc is true.
	rr = getPreviewWithHeaders(t, s, "/api/preview/"+token+"/page.html", frameNav)
	if rr.Code != http.StatusOK {
		t.Fatalf("self-ref GET: %d", rr.Code)
	}
	expectNav("after self-ref nav", 4, "page.html", true, true)
}

func TestPreviewNav_UnknownToken(t *testing.T) {
	s := testServer(t)
	cookie, _ := loginTestCSRF(t, s)
	req := testRequest("GET", "/api/preview-nav/nonexistent-token", nil)
	withAuth(req, cookie)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown token, got %d", rr.Code)
	}
}

// TestPreviewNavName_IsAnAssetNotTheRecord leaves no name inside a previewed tree reserved by the
// watchdog route, which sits beside /api/preview/{token}/: a file called nav there is answered by the asset
// rules, not by the record.
func TestPreviewNavName_IsAnAssetNotTheRecord(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.WriteFile(filepath.Join(dir, "nav"), []byte("NAV-ON-DISK"), 0o644); err != nil {
		t.Fatal(err)
	}
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>", "project": projectID, "path": "page.html",
	})

	rr := getPreview(t, s, "/api/preview/"+token+"/nav")
	if rr.Code == http.StatusUnauthorized {
		t.Fatalf("the asset route answers without a session; got the watchdog's 401")
	}
	if body := rr.Body.String(); strings.Contains(body, `"seq"`) {
		t.Fatalf("an asset request must not answer with the nav record: %s", body)
	}

	// The record stays readable, for the token, at its own path.
	rec := navState(t, s, cookie, token)
	if rec["seq"] == nil {
		t.Fatalf("nav record must carry a sequence: %v", rec)
	}
}
