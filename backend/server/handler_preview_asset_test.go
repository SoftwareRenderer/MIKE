package server

import (
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreviewDocContentType_FollowsFileExtension answers the content type the extension of the previewed
// file gives, and the host derives it.
func TestPreviewDocContentType_FollowsFileExtension(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"index.html", "text/html"},
		{"page.htm", "text/html"},
		{"logo.svg", "image/svg+xml"},
		{"page.xhtml", "application/xhtml+xml"},
		{"noext", "text/html; charset=utf-8"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			s := testServer(t)
			cookie, csrfToken := loginTestCSRF(t, s)
			projectID, _ := previewTestProject(t, s)
			token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
				"content": "x", "project": projectID, "path": tc.path,
			})
			rr := getPreview(t, s, "/api/preview/"+token+"/")
			if rr.Code != http.StatusOK {
				t.Fatalf("doc GET: %d %s", rr.Code, rr.Body.String())
			}
			ct := rr.Header().Get("Content-Type")
			if !strings.HasPrefix(ct, tc.want) {
				t.Errorf("Content-Type = %q, want prefix %q", ct, tc.want)
			}
			if strings.Contains(ct, "; charset=") && strings.Count(ct, "; charset=") > 1 {
				t.Errorf("Content-Type has duplicate charset: %q", ct)
			}
		})
	}

	// With no file context at all the answer is a plain HTML document.
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{"content": "x"})
	rr := getPreview(t, s, "/api/preview/"+token+"/")
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("no-context Content-Type = %q, want text/html…", ct)
	}
}

// --- sibling assets -----------------------------------------------------------

// TestPreviewServesSiblingAsset opens a token on a read of the tree under its document's root, so a
// sibling is served from the directory of the doc and from the worktree root beside it, at whatever depth.
func TestPreviewServesSiblingAsset(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "style.css"), []byte("body { color: red; }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}

	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>",
		"project": projectID,
		"path":    "page.html",
	})

	for _, sibling := range []struct{ path, body, ext string }{
		{"style.css", "body { color: red; }", ".css"},
		{"assets/app.js", "console.log(1)", ".js"},
	} {
		rr := getPreview(t, s, "/api/preview/"+token+"/"+sibling.path)
		if rr.Code != http.StatusOK {
			t.Fatalf("asset GET %s: expected 200, got %d %s", sibling.path, rr.Code, rr.Body.String())
		}
		wantMime := mime.TypeByExtension(sibling.ext)
		if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, wantMime) {
			t.Errorf("asset %s Content-Type = %q, want prefix %q", sibling.path, ct, wantMime)
		}
		if body := rr.Body.String(); body != sibling.body {
			t.Errorf("asset %s body = %q, want %q", sibling.path, body, sibling.body)
		}
	}
}

// TestPreviewAsset_TypeAllowList is the whole answer to what a leaked preview token can read. A name with
// no mapping would answer application/octet-stream, which makes every byte under the root readable —
// `.env`, keys, git config.
func TestPreviewAsset_TypeAllowList(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)

	want := map[string]int{
		// A page embeds these: styles, scripts, media, and the HTML a link walks to.
		"rel.css":        http.StatusOK,
		"app.js":         http.StatusOK,
		"logo.svg":       http.StatusOK,
		"sub/page2.html": http.StatusOK,
		"logo.png":       http.StatusOK,
		"font.woff2":     http.StatusOK,
		"clip.mp3":       http.StatusOK,
		// These interest only a thief holding the token.
		".env":                http.StatusNotFound,
		".env.production":     http.StatusNotFound,
		"id_rsa":              http.StatusNotFound,
		"server.pem":          http.StatusNotFound,
		"config.json":         http.StatusNotFound,
		"local.settings.json": http.StatusNotFound,
		"notes.txt":           http.StatusNotFound,
		"data.csv":            http.StatusNotFound,
		"app.js.map":          http.StatusNotFound,
		"doc.pdf":             http.StatusNotFound,
		"mod.wasm":            http.StatusNotFound,
		"LICENSE":             http.StatusNotFound,
		// The type rule would serve these names, so only the `.git` rule refuses them. `sub/.git/` keeps
		// the checkout of the fixture intact.
		"sub/.git/config.html": http.StatusNotFound,
		"sub/.git/hooks/x.js":  http.StatusNotFound,
		// The type rule alone refuses these: no extension, so no type.
		".git/config.json": http.StatusNotFound,
		"sub/.git/HEAD":    http.StatusNotFound,
	}

	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name := range want {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("content of "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>", "project": projectID, "path": "page.html",
	})

	for name, wantStatus := range want {
		rr := getPreview(t, s, "/api/preview/"+token+"/"+name)
		if rr.Code != wantStatus {
			t.Errorf("anon GET %s: got %d, want %d (%s)", name, rr.Code, wantStatus, rr.Body.String())
		}
	}
}

func TestPreviewAsset_TraversalRejected(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	secret := filepath.Join(dir, "..", "preview-secret.txt")
	if err := os.WriteFile(secret, []byte("top secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(secret)

	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>",
		"project": projectID,
		"path":    "page.html",
	})

	// An encoded traversal may be redirected or rejected by the mux; the final answer is 404 and
	// never the file content.
	rr := getPreviewFollowing(t, s, "/api/preview/"+token+"/%2e%2e/preview-secret.txt")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("traversal: expected 404, got %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "top secret") {
		t.Fatal("traversal leaked file content")
	}
}

func TestPreviewAsset_SymlinkEscapeRejected(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "outside.css")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "link.css")); err != nil {
		t.Fatalf("plant the link this refusal is about: %v", err)
	}

	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>",
		"project": projectID,
		"path":    "page.html",
	})

	rr := getPreview(t, s, "/api/preview/"+token+"/link.css")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("symlink escape: expected 404, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestPreviewAsset_DirectoryRejected(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}

	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>",
		"project": projectID,
		"path":    "page.html",
	})

	for _, target := range []string{"/api/preview/" + token + "/subdir", "/api/preview/" + token + "/subdir/"} {
		rr := getPreviewFollowing(t, s, target)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("directory %q: expected 404, got %d", target, rr.Code)
		}
	}
}

func TestPreviewAsset_SelfContainedDocHasNoAssets(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	// With no project and no path, a generically served doc has no base directory.
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{"content": "<html></html>"})
	rr := getPreview(t, s, "/api/preview/"+token+"/style.css")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 asset for self-contained doc, got %d", rr.Code)
	}
}

// TestPreviewSubdirDoc_SiblingsResolveFromWorktreeRoot widens the root of a subdir doc: it reaches the
// files of its own directory and the files at the worktree root.
func TestPreviewSubdirDoc_SiblingsResolveFromWorktreeRoot(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "root.css"), []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "local.css"), []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>", "project": projectID, "path": "docs/page.html",
	})

	rr := getPreview(t, s, "/api/preview/"+token+"/root.css")
	if rr.Code != http.StatusOK || rr.Body.String() != "root" {
		t.Fatalf("worktree-root asset: %d %q", rr.Code, rr.Body.String())
	}
	rr = getPreview(t, s, "/api/preview/"+token+"/docs/local.css")
	if rr.Code != http.StatusOK || rr.Body.String() != "local" {
		t.Fatalf("doc-dir asset: %d %q", rr.Code, rr.Body.String())
	}
}

// TestPreviewSiblingDoc_CarriesDocCSP gives a sibling document the CSP of the doc, whichever posture
// served it. A navigated page keeps the egress posture of the doc, or the posture could be skipped by
// linking to a sibling .html. A sibling that is not a document carries none.
func TestPreviewSiblingDoc_CarriesDocCSP(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.WriteFile(filepath.Join(dir, "page2.html"), []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "style.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		posture string
		want    string
	}{
		{"the default posture", "", previewDocCSPNoScript},
		{"the network posture", "network", previewDocCSPNetwork},
	} {
		token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
			"content": "<html></html>", "project": projectID, "path": "page.html",
			"posture": tc.posture,
		})
		rr := getPreview(t, s, "/api/preview/"+token+"/page2.html")
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: sibling doc GET: %d", tc.name, rr.Code)
		}
		if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("%s: sibling Content-Type = %q", tc.name, ct)
		}
		if csp := rr.Header().Get("Content-Security-Policy"); csp != tc.want {
			t.Errorf("%s: sibling doc CSP = %q, want the doc's posture policy", tc.name, csp)
		}

		// A sibling that is not a document carries no policy of its own.
		if rr := getPreview(t, s, "/api/preview/"+token+"/style.css"); rr.Code != http.StatusOK {
			t.Fatalf("%s: css GET: %d", tc.name, rr.Code)
		} else if csp := rr.Header().Get("Content-Security-Policy"); csp != "" {
			t.Errorf("%s: non-doc sibling must carry no CSP, got %q", tc.name, csp)
		}
	}
}
