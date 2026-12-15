package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// TestRewriteRootRelative is the whole difference between a previewed site and a link into the
// application: a root-relative ref lands inside the tree of the token, and anything the author of the
// document addressed somewhere else — absolute, protocol-relative, or merely relative — stays exactly
// as written.
func TestRewriteRootRelative(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"double-quoted", `<a href="/x.html">`, `<a href="` + rewriteTestRoot + `x.html">`},
		{"single-quoted", `<a href='/x.html'>`, `<a href='` + rewriteTestRoot + `x.html'>`},
		{"spaced-equals", `<a href = "/x.html">`, `<a href = "` + rewriteTestRoot + `x.html">`},
		{"src", `<img src="/img/p.png">`, `<img src="` + rewriteTestRoot + `img/p.png">`},
		{"action", `<form action="/submit">`, `<form action="` + rewriteTestRoot + `submit">`},
		{"poster", `<video poster="/p.jpg">`, `<video poster="` + rewriteTestRoot + `p.jpg">`},
		{"content-attr", `<meta content="/x">`, `<meta content="` + rewriteTestRoot + `x">`},
		{"bare-root", `<a href="/">`, `<a href="` + rewriteTestRoot + `">`},
		{"protocol-relative", `<a href="//cdn.example/x">`, `<a href="//cdn.example/x">`},
		{"absolute", `<a href="https://example.com/x">`, `<a href="https://example.com/x">`},
		{"relative", `<a href="sub/x.html">`, `<a href="sub/x.html">`},
		{"dot-relative", `<a href="./x.html">`, `<a href="./x.html">`},
		{"meta-refresh-delayed", `<meta http-equiv="refresh" content="2;url=/x">`, `<meta http-equiv="refresh" content="2;url=/x">`},
		{"two-refs", `<a href="/a"><b src="/b.png">`, `<a href="` + rewriteTestRoot + `a"><b src="` + rewriteTestRoot + `b.png">`},
		{"css-url-unquoted", `background: url(/img/bg.png)`, `background: url(` + rewriteTestRoot + `img/bg.png)`},
		{"css-url-double-quoted", `background: url("/img/bg.png")`, `background: url("` + rewriteTestRoot + `img/bg.png")`},
		{"css-url-single-quoted", `background: url('/img/bg.png')`, `background: url('` + rewriteTestRoot + `img/bg.png')`},
		{"css-url-spaced", `background: url( /img/bg.png )`, `background: url( ` + rewriteTestRoot + `img/bg.png )`},
		{"css-url-protocol-relative-quoted", `url("//cdn.example/b.png")`, `url("//cdn.example/b.png")`},
		{"css-url-protocol-relative-unquoted", `url(//cdn.example/b.png)`, `url(//cdn.example/b.png)`},
		{"css-url-absolute", `url(https://x/b.png)`, `url(https://x/b.png)`},
		{"css-url-relative", `url(relative/b.png)`, `url(relative/b.png)`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rewriteRootRelative(tc.in, rewriteTestRoot); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPreviewServe_RewriteAppliesToHTMLFamilyOnly rewrites HTML-family files only; the content type comes
// from the file name on the host.
func TestPreviewServe_RewriteAppliesToHTMLFamilyOnly(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, _ := previewTestProject(t, s)

	// The HTML doc answers with a root-rewritten ref.
	tokenHTML, urlHTML := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": `<a href="/x.html"></a>`, "project": projectID, "path": "index.html",
	})
	root := urlHTML // the doc url ends in / and is the token root (root-level file)
	rr := getPreview(t, s, urlHTML)
	if rr.Code != http.StatusOK {
		t.Fatalf("doc GET: %d", rr.Code)
	}
	want := `<a href="` + root + `x.html"></a>`
	if body := rr.Body.String(); body != want {
		t.Fatalf("html body = %q, want %q", body, want)
	}
	_ = tokenHTML

	// The Markdown doc answers untouched.
	_, urlMD := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": `<a href="/x.md"></a>`, "project": projectID, "path": "README.md",
	})
	rr = getPreview(t, s, urlMD)
	if rr.Code != http.StatusOK {
		t.Fatalf("md doc GET: %d", rr.Code)
	}
	if body := rr.Body.String(); body != `<a href="/x.md"></a>` {
		t.Fatalf("md body = %q (want untouched)", body)
	}
}

// TestPreviewStorePut_RewriteGrowthExceedsCap enforces the size cap on the stored content, after the
// rewrite: dense root-refs can push content over the cap during substitution.
func TestPreviewStorePut_RewriteGrowthExceedsCap(t *testing.T) {
	ps := newPreviewStore()
	unit := `a href="/x">` // 10 chars → ~55 after rewrite
	n := previewMaxContent / len(unit)
	content := strings.Repeat(unit, n) // ≤ cap pre-rewrite
	if _, err := ps.put(content, "index.html", "", "", previewNoScript); err == nil {
		t.Fatal("expected errPreviewTooLarge for content that exceeds the cap post-rewrite")
	} else if !errors.Is(err, errPreviewTooLarge) {
		t.Fatalf("unexpected error: %v", err)
	}
	// The control has the same size and no refs, so it stores.
	if _, err := ps.put(strings.Repeat("x", n*len(unit)), "index.html", "", "", previewNoScript); err != nil {
		t.Fatalf("no-ref content at the cap must store: %v", err)
	}
}
