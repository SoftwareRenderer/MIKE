package server

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func pwaManifestServer(t *testing.T, manifest string) *Server {
	t.Helper()
	assets := fstest.MapFS{
		"index.html":           &fstest.MapFile{Data: []byte(`<!doctype html><html><body>board</body></html>`)},
		"manifest.webmanifest": &fstest.MapFile{Data: []byte(manifest)},
	}
	return testServerWithAssets(t, assets, nil)
}

func setPWAName(t *testing.T, s *Server, name string) {
	t.Helper()
	cfg, err := s.configStore.Config()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	cfg.PWAName = name
	if err := s.configStore.UpdateConfig(cfg); err != nil {
		t.Fatalf("set PWA name: %v", err)
	}
}

func TestPWAManifestUsesDefaultNameWhenUnset(t *testing.T) {
	s := pwaManifestServer(t, `{"name":"","short_name":"MIKE","description":"AI-powered project management"}`)
	rr := staticGet(t, s, "/manifest.webmanifest")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET manifest: got %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Type"); got != "application/manifest+json" {
		t.Errorf("Content-Type = %q, want application/manifest+json", got)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var got struct {
		Name        string `json:"name"`
		ShortName   string `json:"short_name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if got.Name != "" || got.ShortName != "MIKE" || got.Description == "" {
		t.Errorf("default manifest = %+v, want blank name, MIKE short name and preserved description", got)
	}
}

func TestPWAManifestAppliesServerName(t *testing.T) {
	s := pwaManifestServer(t, `{"name":"","short_name":"MIKE","description":"AI-powered project management"}`)
	setPWAName(t, s, "Acme Board")

	rr := staticGet(t, s, "/manifest.webmanifest")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET manifest: got %d, want 200 (body %s)", rr.Code, rr.Body.String())
	}
	var got struct {
		Name        string `json:"name"`
		ShortName   string `json:"short_name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if got.Name != "Acme Board" || got.ShortName != "Acme Board" {
		t.Errorf("manifest names = %q/%q, want Acme Board/Acme Board", got.Name, got.ShortName)
	}
	if got.Description != "AI-powered project management" {
		t.Errorf("description = %q, want the built value preserved", got.Description)
	}
}

func TestPWAManifestReadFailureIsAServerFault(t *testing.T) {
	s := testServerWithAssets(t, fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(`<!doctype html><html><body>board</body></html>`)},
	}, nil)
	rr := staticGet(t, s, "/manifest.webmanifest")
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("GET missing manifest: got %d, want 500 (body %s)", rr.Code, rr.Body.String())
	}
}

func TestPWAManifestRejectsMalformedCustomManifest(t *testing.T) {
	s := pwaManifestServer(t, `{not json`)
	setPWAName(t, s, "Acme Board")
	rr := staticGet(t, s, "/manifest.webmanifest")
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("GET malformed manifest with a custom name: got %d, want 500", rr.Code)
	}
}

func TestPWAManifestRouteRefusesWrongMethod(t *testing.T) {
	s := pwaManifestServer(t, `{"name":"","short_name":"MIKE"}`)
	req := httptest.NewRequest(http.MethodPost, "/manifest.webmanifest", nil)
	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST manifest: got %d, want 405", rr.Code)
	}
	if allow := rr.Header().Get("Allow"); allow == "" {
		t.Error("POST manifest: 405 has no Allow header")
	}
}
