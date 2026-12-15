package config

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"mike/backend/crypto"
	"mike/backend/store"
	"mike/backend/types"
)

// sharedSecretBox is derived once for the whole package: a per-test derivation would dominate the suite.
// A test that needs its own key builds or passes one explicitly.
var sharedSecretBox = sync.OnceValue(func() *crypto.Box {
	box, err := crypto.New("test-passphrase", []byte("0123456789abcdef"))
	if err != nil {
		panic(err)
	}
	return box
})

func testConfigStore(t *testing.T) *ConfigStore {
	t.Helper()
	cs, _ := testConfigStoreWithStore(t)
	return cs
}

// testConfigStoreWithStore also hands back the store, for the few tests that seed rows
// directly — raw SQL belongs in a fixture, not in ConfigStore's surface.
func testConfigStoreWithStore(t *testing.T) (*ConfigStore, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.NewStore(dir + "/test.db")
	if err != nil {
		t.Fatalf("create test store: %v", err)
	}
	return NewConfigStore(db, dir+"/test.db", "test", sharedSecretBox(), false, false), db
}

// configServer serves the config handler over HTTP, for the tests that read a response body rather
// than only its status. The browser sends every config write as JSON, so the fixtures do too.
func configServer(t *testing.T, cs *ConfigStore) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(cs.HandleConfig))
	t.Cleanup(srv.Close)
	return srv
}

// configRoundTrip is the one request every config fixture makes: the handler behind the route, with the
// Content-Type the browser sends.
func configRoundTrip(t *testing.T, srv *httptest.Server, method, body string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.URL+"/api/config", r)
	if err != nil {
		t.Fatalf("build %s request: %v", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s /api/config: %v", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("%s /api/config %s: status = %d, want 200", method, body, resp.StatusCode)
	}
	return resp
}

// configBody answers one request with the body the handler sent.
func configBody(t *testing.T, srv *httptest.Server, method, body string) []byte {
	t.Helper()
	resp := configRoundTrip(t, srv, method, body)
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s response: %v", method, err)
	}
	return text
}

// saveProviders stores a provider list and reads the config back, so a test states the row it seeds
// rather than the pair of calls that persists it and returns it.
func saveProviders(t *testing.T, cs *ConfigStore, providers []types.Provider) *types.Config {
	t.Helper()
	if err := cs.UpdateConfig(&types.Config{Providers: providers}); err != nil {
		t.Fatalf("update config: %v", err)
	}
	read, err := cs.GetConfig()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	return read
}

// putConfig drives PUT /api/config with each body in order, failing if any is refused. The
// sequences matter: the second PUT is what shows whether a field was reset or preserved.
func putConfig(t *testing.T, cs *ConfigStore, bodies ...string) {
	t.Helper()
	srv := configServer(t, cs)
	for _, body := range bodies {
		configBody(t, srv, http.MethodPut, body)
	}
}
