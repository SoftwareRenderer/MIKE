package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreviewServe_PostureSelectsPolicy answers each posture with exactly one policy, and a posture the
// client invents gets the narrowest one: an absent field, a stale bundle's `allow_network` and a forged
// string all answer the no-script policy. The policy has to reach the browser as the tokens its own text
// promises, so each check compares the header with the constant; that is what proves
// `sandbox allow-scripts` survived the trip.
func TestPreviewServe_PostureSelectsPolicy(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	html := "<!DOCTYPE html><html><body><h1>hi</h1></body></html>"
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
		// wantSandbox is the sandbox directive the served header carries. It is written out instead
		// of read back from the policy: a policy that stopped sandboxing would otherwise look
		// compliant.
		wantSandbox string
	}{
		{"default", map[string]any{"content": html}, previewDocCSPNoScript, ""},
		{"no-script", map[string]any{"content": html, "posture": "no-script"}, previewDocCSPNoScript, ""},
		{"scripts", map[string]any{"content": html, "posture": "scripts"}, previewDocCSPStrict, "allow-scripts"},
		{"network", map[string]any{"content": html, "posture": "network"}, previewDocCSPNetwork, "allow-scripts"},
		{"unknown posture", map[string]any{"content": html, "posture": "everything"}, previewDocCSPNoScript, ""},
		{"legacy allow_network", map[string]any{"content": html, "allow_network": true}, previewDocCSPNoScript, ""},
	} {
		token, _ := servePreview(t, s, cookie, csrfToken, tc.body)
		rr := getPreview(t, s, "/api/preview/"+token+"/")
		if rr.Code != http.StatusOK {
			t.Fatalf("%s doc GET: expected 200, got %d %s", tc.name, rr.Code, rr.Body.String())
		}
		csp := rr.Header().Get("Content-Security-Policy")
		if csp != tc.want {
			t.Errorf("%s: CSP =\n%s\nwant\n%s", tc.name, csp, tc.want)
		}
		if strings.Contains(csp, "frame-ancestors") {
			t.Errorf("%s: preview doc must be frameable (no frame-ancestors), got:\n%s", tc.name, csp)
		}
		if !cspHasDirective(csp, "sandbox") {
			t.Errorf("%s: served document has no sandbox directive, so an unframed preview document would "+
				"keep the app's origin, its cookies and its API", tc.name)
			continue
		}
		if got := cspDirectiveValue(csp, "sandbox"); got != tc.wantSandbox {
			t.Errorf("%s: sandbox = %q, want %q", tc.name, got, tc.wantSandbox)
		}
	}
}

// TestPreviewDocCSP_NeverPairsScriptsWithEgress holds that no policy which can run a byte leaves that
// byte a way out. A `*` in a load directive is a way out, because the load itself carries the URL to a
// remote server, so every policy that runs scripts confines its load directives and shuts connect-src.
// previewDocCSPNetwork is the exception, and it sits behind the preview.serveNetwork grant.
func TestPreviewDocCSP_NeverPairsScriptsWithEgress(t *testing.T) {
	load := []string{"default-src", "script-src", "style-src", "img-src", "font-src", "media-src", "frame-src", "worker-src", "object-src"}
	for _, tc := range []struct {
		name        string
		csp         string
		runsScripts bool
	}{
		{"no-script", previewDocCSPNoScript, false},
		{"strict", previewDocCSPStrict, true},
	} {
		// runsScripts is written out rather than read from the policy: a policy that stopped running
		// scripts would otherwise skip the checks below and look compliant.
		if runs := cspDirectiveValue(tc.csp, "script-src") != "'none'"; runs != tc.runsScripts {
			t.Errorf("%s policy: script-src = %q against runsScripts = %v", tc.name,
				cspDirectiveValue(tc.csp, "script-src"), tc.runsScripts)
		}
		if !tc.runsScripts {
			continue
		}
		for _, name := range load {
			if got := cspDirectiveValue(tc.csp, name); strings.Contains(got, "*") {
				t.Errorf("%s policy runs scripts and would send data out through %s = %q", tc.name, name, got)
			}
		}
		if got := cspDirectiveValue(tc.csp, "connect-src"); got != "'none'" {
			t.Errorf("%s policy runs scripts: connect-src = %q, want 'none'", tc.name, got)
		}
	}
}

// TestPreviewDocCSPNoScript_RendersWithoutRunningAnything runs nothing, and every directive that could
// reach a URL the document invented is 'none'. Only the load directives a scriptless render needs stay
// open.
func TestPreviewDocCSPNoScript_RendersWithoutRunningAnything(t *testing.T) {
	for _, name := range []string{"default-src", "script-src", "worker-src", "connect-src", "object-src", "base-uri", "form-action"} {
		if got := cspDirectiveValue(previewDocCSPNoScript, name); got != "'none'" {
			t.Errorf("no-script CSP: %s = %q, want 'none'", name, got)
		}
	}
	for _, name := range []string{"style-src", "img-src", "font-src", "media-src", "frame-src"} {
		if got := cspDirectiveValue(previewDocCSPNoScript, name); !strings.Contains(got, "*") {
			t.Errorf("no-script CSP: %s = %q, want a wildcard (a no-JS browser loads these)", name, got)
		}
	}
}

// TestPreviewDocCSP_SandboxsWithoutSameOrigin makes the preview document opaque-origin because the server
// says so, not because the extension remembered to write `sandbox` on its frame. This URL is same-origin
// with the application and GET /api/auth/session answers any same-origin GET with the CSRF token, so a
// document that kept its origin is one fetch away from every mutating endpoint. `allow-same-origin` would
// hand that back, so it never appears; `allow-scripts` appears only in the two postures whose policy
// already permits scripts.
func TestPreviewDocCSP_SandboxsWithoutSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		name        string
		csp         string
		wantScripts bool
	}{
		{"no-script", previewDocCSPNoScript, false},
		{"strict", previewDocCSPStrict, true},
		{"network", previewDocCSPNetwork, true},
	} {
		if !cspHasDirective(tc.csp, "sandbox") {
			t.Errorf("%s CSP: no sandbox directive — an unframed preview document would keep the app's origin", tc.name)
			continue
		}
		sandbox := cspDirectiveValue(tc.csp, "sandbox")
		for _, token := range strings.Fields(sandbox) {
			if token == "allow-same-origin" {
				t.Errorf("%s CSP: sandbox carries allow-same-origin, which restores the app's origin, its cookies and its API", tc.name)
			}
		}
		if got := strings.Contains(" "+sandbox+" ", " allow-scripts "); got != tc.wantScripts {
			t.Errorf("%s CSP: sandbox = %q, allow-scripts present = %v, want %v", tc.name, sandbox, got, tc.wantScripts)
		}
	}
}

// cspHasDirective reports whether the policy names a directive at all, even with no value after it.
func cspHasDirective(csp, name string) bool {
	for _, part := range strings.Split(csp, ";") {
		fields := strings.Fields(part)
		if len(fields) > 0 && fields[0] == name {
			return true
		}
	}
	return false
}

// cspDirectiveValue extracts the value of one directive from a CSP string, and answers "" when the policy
// does not name it.
func cspDirectiveValue(csp, name string) string {
	for _, part := range strings.Split(csp, ";") {
		fields := strings.Fields(part)
		if len(fields) > 0 && fields[0] == name {
			return strings.Join(fields[1:], " ")
		}
	}
	return ""
}

// TestPreviewResponsesNeverGrantACrossOriginRead holds that no response under /api/preview/ grants a
// cross-origin read. A preview document has an opaque origin, and `Access-Control-Allow-Origin: null` is
// the only value that would let it read the bytes it is handed, and that value admits every sandboxed
// iframe on the internet. Nothing sets it; this pins the decision rather than the current handlers.
func TestPreviewResponsesNeverGrantACrossOriginRead(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)
	projectID, dir := previewTestProject(t, s)
	if err := os.WriteFile(filepath.Join(dir, "style.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	token, _ := servePreview(t, s, cookie, csrfToken, map[string]any{
		"content": "<html></html>", "project": projectID, "path": "page.html",
	})

	for _, target := range []string{
		"/api/preview/" + token + "/",                   // the document the frame shows
		"/api/preview/" + token + "/style.css",          // a sibling it loads
		"/api/preview/" + token + "/page.html",          // the self-reference
		"/api/preview/" + token + "/.env",               // refused by type
		"/api/preview/" + token + "/gone.css",           // refused because absent
		"/api/preview/" + strings.Repeat("f", 32) + "/", // refused because unknown
		"/api/preview-nav/" + token,                     // the session-authed record beside the tree
	} {
		req := secureRequest(httptest.NewRequest(http.MethodGet, "http://localhost"+target, nil))
		req.Host = "localhost"
		rr := httptest.NewRecorder()
		// Through the full middleware chain, so a header CORSMiddleware() would add shows up here.
		s.middlewareChain(s.mux).ServeHTTP(rr, req)
		if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q — the preview document is now allowed to read this response", target, got)
		}
	}
}
