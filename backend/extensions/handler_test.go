package extensions

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/pkg/sandboxruntime"
)

func testHandler(t *testing.T) *ExtensionHandler {
	t.Helper()
	h, _ := testHandlerWithStore(t)
	return h
}

// testHandlerWithStore is testHandler with the store handed back, for the tests
// that need to break it (a handler answers 500 when the store fails).
func testHandlerWithStore(t *testing.T) (*ExtensionHandler, *ExtensionStore) {
	t.Helper()
	extStore := testStore(t)
	// The handler's registry builds images on install and update, so it carries the committed bridge:
	// a build stages that binary into its context and has no other way to find it.
	reg := NewRegistryClientWithBoot(bridgeBoot(t))
	cfg := &ExtensionConfig{
		RegistryURL: "",
	}
	sandbox := NewExtensionSandboxManager(reg, extStore, sandboxruntime.Boot{})
	return NewExtensionHandler(extStore, sandbox, reg, cfg), extStore
}

// guardHolds reports whether the in-flight guard is held for name. The map is guarded by
// inFlight.mu, so an observation has to take the lock.
func guardHolds(g *inFlight, name string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.busy[name]
}

// readSSEEvents parses the SSE payloads written to a recorder body.
func readSSEEvents(t *testing.T, body []byte) []sseEvent {
	t.Helper()
	var events []sseEvent
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev sseEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatalf("parse SSE event %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

// mockRegistry serves an index as the registry's answer and returns its URL. The bytes are the index
// as the test declared it; a test that needs a route to answer differently builds its own server.
func mockRegistry(t *testing.T, index RegistryIndex) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.MarshalWrite(w, index)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// The board's list is what Settings → Extensions renders: an empty install set is an empty array
// with 200 (never an error the panel would render as "nothing installed"), and a row arrives with the
// fields the card reads — name, type and the enabled switch it toggles.
func TestHandleList(t *testing.T) {
	h := testHandler(t)
	list := func(t *testing.T) []ExtensionResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/extensions", nil)
		w := httptest.NewRecorder()
		h.HandleList(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		var result []ExtensionResponse
		if err := json.UnmarshalRead(w.Body, &result); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return result
	}

	t.Run("nothing installed", func(t *testing.T) {
		if got := list(t); len(got) != 0 {
			t.Errorf("result count = %d, want 0", len(got))
		}
	})

	t.Run("an installed extension is described", func(t *testing.T) {
		for _, name := range []string{"gopls", "typescript"} {
			ext := makeTestExt(name, name, ExtensionTypeLSP)
			if err := h.store.Create(ext); err != nil {
				t.Fatalf("Create(%s): %v", name, err)
			}
		}
		result := list(t)
		if len(result) != 2 {
			t.Fatalf("result count = %d, want 2", len(result))
		}
		if result[0].Name == "" {
			t.Error("result[0].Name is empty")
		}
		if result[0].Type != ExtensionTypeLSP {
			t.Errorf("result[0].Type = %q, want lsp", result[0].Type)
		}
		if !result[0].Enabled {
			t.Error("result[0].Enabled = false, want true")
		}
	})
}

func TestHandleList_SortedByPriority(t *testing.T) {
	h := testHandler(t)
	extA := makeTestExt("ext-a", "ext-a", ExtensionTypeUI)
	extA.Manifest.Priority = 10
	extA.Type = ExtensionTypeUI
	if err := h.store.Create(extA); err != nil {
		t.Fatalf("Create(ext-a): %v", err)
	}
	extB := makeTestExt("ext-b", "ext-b", ExtensionTypeUI)
	extB.Manifest.Priority = 0
	extB.Type = ExtensionTypeUI
	if err := h.store.Create(extB); err != nil {
		t.Fatalf("Create(ext-b): %v", err)
	}
	extC := makeTestExt("ext-c", "ext-c", ExtensionTypeUI)
	extC.Manifest.Priority = 5
	extC.Type = ExtensionTypeUI
	if err := h.store.Create(extC); err != nil {
		t.Fatalf("Create(ext-c): %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/extensions", nil)
	w := httptest.NewRecorder()

	h.HandleList(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	var result []ExtensionResponse
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result) != 3 {
		t.Fatalf("result count = %d, want 3", len(result))
	}
	if result[0].Name != "ext-b" {
		t.Errorf("First = %q (priority %d), want ext-b (priority 0)", result[0].Name, result[0].Manifest.Priority)
	}
	if result[1].Name != "ext-c" {
		t.Errorf("Second = %q (priority %d), want ext-c (priority 5)", result[1].Name, result[1].Manifest.Priority)
	}
	if result[2].Name != "ext-a" {
		t.Errorf("Third = %q (priority %d), want ext-a (priority 10)", result[2].Name, result[2].Manifest.Priority)
	}
}

func TestHandleList_SamePriority_SortedByName(t *testing.T) {
	h := testHandler(t)
	for _, name := range []string{"zebra", "alpha", "beta"} {
		ext := makeTestExt(name, name, ExtensionTypeUI)
		ext.Manifest.Priority = 0
		ext.Type = ExtensionTypeUI
		if err := h.store.Create(ext); err != nil {
			t.Fatalf("Create(%s): %v", name, err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/extensions", nil)
	w := httptest.NewRecorder()

	h.HandleList(w, req)

	var result []ExtensionResponse
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result) != 3 {
		t.Fatalf("result count = %d, want 3", len(result))
	}
	if result[0].Name != "alpha" {
		t.Errorf("First = %q, want alpha", result[0].Name)
	}
	if result[2].Name != "zebra" {
		t.Errorf("Last = %q, want zebra", result[2].Name)
	}
}

// The wrong-method case is gone from here on purpose: the route pattern declares GET, so the mux
// refuses anything else before HandleList runs, and no handler-level call can reach that decision.
// It is asserted at backend/server/routes_method_test.go instead.

func TestHandleGet_Found(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/extensions/test-ext", nil)
	w := httptest.NewRecorder()

	h.HandleGet(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	var result ExtensionResponse
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if result.Name != "test-extension" {
		t.Errorf("Name = %q, want test-extension", result.Name)
	}
}

func TestHandleSetEnabled(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := map[string]any{
		"enabled": false,
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPatch, "/api/extensions/test-ext/enabled", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleSetEnabled(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	got, _ := h.store.ExtensionByID("test-ext")
	if got.Enabled {
		t.Error("Enabled = true, want false")
	}
}

func TestHandleRegistryIndex_NoURL(t *testing.T) {
	h := testHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/api/extensions/registry", nil)
	w := httptest.NewRecorder()

	h.HandleRegistryIndex(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestHandleLocalExtensions(t *testing.T) {
	// Build a temp extensions dir with manifests for an LSP and a UI extension.
	extDir := t.TempDir()
	writeManifest := func(rel, content string) {
		t.Helper()
		p := filepath.Join(extDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", p, err)
		}
	}
	writeManifest("sveltejs/svelte-language-server/manifest.json", `{
		"display_name": "Svelte Language Server",
		"description": "Svelte language server",
		"author": "Svelte",
		"version": "1.0.0",
		"capabilities": {"lsp": {"command": "svelte-language-server", "args": ["--stdio"], "language": "svelte", "file_types": [{"extension": "svelte", "language_id": "svelte"}]}}
	}`)
	writeManifest("softwarerenderer/markdown-preview/manifest.json", `{
		"display_name": "Markdown Preview",
		"description": "Preview markdown",
		"author": "SoftwareRenderer",
		"version": "1.0.0",
		"capabilities": {"ui": {"injection_points": ["task-card"]}}
	}`)
	// A malformed manifest is skipped; the scan continues.
	writeManifest("bad/broken/manifest.json", `{not valid json`)

	h := testHandler(t)
	h.config.ExtensionsDir = extDir

	req := httptest.NewRequest(http.MethodGet, "/api/extensions/local", nil)
	w := httptest.NewRecorder()

	h.HandleLocalExtensions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	var result RegistryIndex
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("result count = %d, want 2", len(result))
	}

	// Sort is by author then name: softwarerenderer/markdown-preview comes
	// before sveltejs/svelte-language-server.
	if result[0].Name != "markdown-preview" || result[0].Type != ExtensionTypeUI {
		t.Errorf("result[0] = %+v, want markdown-preview/ui", result[0])
	}
	if result[0].Author != "softwarerenderer" {
		t.Errorf("result[0].Author = %q, want softwarerenderer (on-disk namespace)", result[0].Author)
	}
	if result[0].DisplayName != "Markdown Preview" {
		t.Errorf("result[0].DisplayName = %q, want Markdown Preview", result[0].DisplayName)
	}
	want0 := filepath.Join(extDir, "softwarerenderer", "markdown-preview")
	if result[0].LocalPath != want0 {
		t.Errorf("result[0].LocalPath = %q, want %q", result[0].LocalPath, want0)
	}
	// Local (unpublished) entries are never featured — the flag only exists on
	// published registry entries (hand-set in registry.json).
	if result[0].Featured {
		t.Errorf("result[0].Featured = true, want false (local entries are never featured)")
	}

	if result[1].Name != "svelte-language-server" || result[1].Type != ExtensionTypeLSP {
		t.Errorf("result[1] = %+v, want svelte-language-server/lsp", result[1])
	}
	if result[1].Author != "sveltejs" {
		t.Errorf("result[1].Author = %q, want sveltejs (on-disk namespace)", result[1].Author)
	}
	if result[1].DisplayName != "Svelte Language Server" {
		t.Errorf("result[1].DisplayName = %q, want Svelte Language Server", result[1].DisplayName)
	}
	if result[1].Capabilities == nil || result[1].Capabilities.GetLSP() == nil {
		t.Error("result[1].Capabilities.GetLSP() = nil, want LSP config")
	}
	if result[1].Featured {
		t.Errorf("result[1].Featured = true, want false (local entries are never featured)")
	}
}

func TestHandleLocalExtensions_EmptyDir(t *testing.T) {
	h := testHandler(t)
	h.config.ExtensionsDir = t.TempDir()

	req := httptest.NewRequest(http.MethodGet, "/api/extensions/local", nil)
	w := httptest.NewRecorder()

	h.HandleLocalExtensions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var result RegistryIndex
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result) != 0 {
		t.Errorf("result count = %d, want 0", len(result))
	}
}

func TestHandleRegistryIndex_WithMock(t *testing.T) {
	index := RegistryIndex{
		{
			Name:        "gopls",
			Version:     "1.0.0",
			Type:        ExtensionTypeLSP,
			DisplayName: "Go Language Server",
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)

	req := httptest.NewRequest(http.MethodGet, "/api/extensions/registry", nil)
	w := httptest.NewRecorder()

	h.HandleRegistryIndex(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	var result RegistryIndex
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result) != 1 {
		t.Errorf("result count = %d, want 1", len(result))
	}
	if result[0].Name != "gopls" {
		t.Errorf("Name = %q, want gopls", result[0].Name)
	}
}

func TestHandleInstallLocal(t *testing.T) {
	h := testHandler(t)
	extDir := t.TempDir()
	h.config.ExtensionsDir = extDir

	// A local language server: manifest plus the Dockerfile its image builds from. Podman is stood in
	// for; this test is about the record the install leaves behind.
	extPath := filepath.Join(extDir, "sveltejs", "svelte-language-server")
	if err := os.MkdirAll(extPath, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := `{
		"display_name": "Svelte Language Server",
		"description": "Svelte language server",
		"author": "Svelte",
		"version": "1.0.0",
		"capabilities": {"lsp": {"command": "svelte-language-server", "args": ["--stdio"], "language": "svelte", "file_types": [{"extension": "svelte", "language_id": "svelte"}]}}
	}`
	if err := os.WriteFile(filepath.Join(extPath, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("WriteFile manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extPath, "Dockerfile"),
		[]byte("FROM alpine:latest\nCOPY sandbox/sandbox-bridge /usr/local/bin/sandbox-bridge\n"), 0o644); err != nil {
		t.Fatalf("WriteFile Dockerfile: %v", err)
	}
	fake := fakePodmanOK(t)

	body := map[string]any{"author": "sveltejs", "name": "svelte-language-server"}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install-local", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleInstallLocal(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE stream)", w.Code)
	}

	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 {
		t.Fatal("expected at least a done SSE event")
	}
	last := events[len(events)-1]
	if !last.Done {
		t.Fatal("expected final done event")
	}
	if last.Error != "" {
		t.Fatalf("unexpected error on done event: %s", last.Error)
	}
	if last.Result == nil {
		t.Fatal("expected result on done event")
	}
	if last.Result.Name != "svelte-language-server" {
		t.Errorf("Name = %q, want svelte-language-server", last.Result.Name)
	}
	if last.Result.InstallSource != "local" {
		t.Errorf("InstallSource = %q, want local", last.Result.InstallSource)
	}
	wantPath := filepath.Join(extDir, "sveltejs", "svelte-language-server")
	if last.Result.LocalPath != wantPath {
		t.Errorf("LocalPath = %q, want %q", last.Result.LocalPath, wantPath)
	}
	if last.Result.Type != ExtensionTypeLSP {
		t.Errorf("Type = %q, want lsp", last.Result.Type)
	}

	stored, err := h.store.ExtensionByID(last.Result.ID)
	if err != nil {
		t.Fatalf("ExtensionByID(%s): %v", last.Result.ID, err)
	}
	if stored.InstallSource != "local" {
		t.Errorf("stored InstallSource = %q, want local", stored.InstallSource)
	}
	// The record carries the local build of that Dockerfile, not an empty image.
	wantImage := ExtensionImageRef("svelte-language-server", "1.0.0")
	if stored.ImageRef != wantImage {
		t.Errorf("stored ImageRef = %q, want %q", stored.ImageRef, wantImage)
	}
	if stored.ContainerConfig.Image != wantImage {
		t.Errorf("stored ContainerConfig.Image = %q, want %q", stored.ContainerConfig.Image, wantImage)
	}
	if calls := fake.calls(t); len(calls) != 1 || calls[0][0] != "build" {
		t.Errorf("podman calls = %v, want one build", calls)
	}
}

// A local install is materialized in place, so the folder the human chose *is* the install, while
// every later reader derives the path from the slugged author. A folder whose name is not that slug
// is refused, and the message names the folder to rename.
func TestHandleInstallLocal_RefusesAFolderNothingCanReadBack(t *testing.T) {
	h := testHandler(t)
	extDir := t.TempDir()
	h.config.ExtensionsDir = extDir

	// Author folder with a capital: the scan records it as-is, the record slugifies it.
	writeManifest(t, extDir, "TestVendor", "theme",
		`{"display_name":"Theme","description":"d","author":"Test Vendor","version":"1.0.0",`+
			`"capabilities":{"css":{"css_url":"theme.css"}}}`)

	bodyBytes, _ := json.Marshal(map[string]any{"author": "TestVendor", "name": "theme"})
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install-local", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleInstallLocal(w, req)

	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 {
		t.Fatal("expected a done SSE event")
	}
	last := events[len(events)-1]
	if last.Error == "" {
		t.Fatalf("install was accepted; want a refusal naming the folder to rename (result %+v)", last.Result)
	}
	if !strings.Contains(last.Error, "TestVendor") || !strings.Contains(last.Error, "testvendor") {
		t.Errorf("error does not name both the folder and the slug: %q", last.Error)
	}
	// And nothing was stored: a refused install leaves no row to repair or delete.
	if stored, _ := h.store.ExtensionByAuthorName("testvendor", "theme"); stored != nil {
		t.Errorf("refused install left a row behind: %s", stored.ID)
	}
}

// The other shape of "the folder is not the slug": no author folder at all. A
// manifest directly under the extensions root is scanned as author `local` and is
// legitimately served from `<extensions>/<name>` — the case a client-side guess
// from the manifest author cannot know, and so must still install.
func TestHandleInstallLocal_AcceptsAFlatPackAndReportsWhereItIsServed(t *testing.T) {
	h := testHandler(t)
	extDir := t.TempDir()
	h.config.ExtensionsDir = extDir

	packDir := writeManifest(t, extDir, "", "pack-flat",
		`{"display_name":"Flat Pack","description":"d","author":"Some Vendor","version":"1.0.0",`+
			`"capabilities":{"i18n":{"locale":"fr","messages_url":"messages.json"}}}`)
	if err := os.WriteFile(filepath.Join(packDir, "messages.json"), []byte(`{"a":"b"}`), 0o644); err != nil {
		t.Fatalf("WriteFile catalog: %v", err)
	}

	bodyBytes, _ := json.Marshal(map[string]any{"author": "local", "name": "pack-flat"})
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install-local", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleInstallLocal(w, req)

	events := readSSEEvents(t, w.Body.Bytes())
	last := events[len(events)-1]
	if last.Error != "" {
		t.Fatalf("flat install failed: %s", last.Error)
	}
	if last.Result == nil {
		t.Fatal("expected a result")
	}
	if last.Result.ServedURL != "/extensions/pack-flat" {
		t.Errorf("served_url = %q, want /extensions/pack-flat", last.Result.ServedURL)
	}
	// The manifest's own author says otherwise; the served path is the truth.
	if got := last.Result.Manifest.Author; got == "local" {
		t.Errorf("manifest author should stay the author's own string, got %q", got)
	}
}

func TestHandleInstallLocal_NotFound(t *testing.T) {
	// No local extension with this name => 404, regardless of registry.
	h := testHandler(t)
	h.config.ExtensionsDir = t.TempDir()

	body := map[string]any{"author": "sveltejs", "name": "does-not-exist"}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install-local", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleInstallLocal(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}
