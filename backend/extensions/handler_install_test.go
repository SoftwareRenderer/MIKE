package extensions

// The install routes: a registry checkout, the rollback a failed build leaves behind, and the
// guards a second click meets.
import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"io/fs"
)

func TestHandleInstall_NotFound(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	}))
	defer mockServer.Close()

	h := testHandler(t)
	h.config.RegistryURL = mockServer.URL

	body := map[string]any{
		"name": "nonexistent",
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleInstall(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestHandleInstall_Success(t *testing.T) {
	index := RegistryIndex{
		{
			Name:        "gopls",
			Version:     "1.0.0",
			Type:        ExtensionTypeLSP,
			DisplayName: "Go Language Server",
			Description: "Go language server",
			Author:      "Go Team",
			// An lsp entry with no image and no Dockerfile is refused (its own test); this one declares
			// a pre-built image so it can reach the SSE result.
			Image: "docker.io/library/gopls:1.5.0",
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)

	body := map[string]any{
		"name": "gopls",
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleInstall(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (SSE stream)", w.Code)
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
	result := last.Result
	if result == nil {
		t.Fatal("expected result on done event")
	}
	if result.Name != "gopls" {
		t.Errorf("Name = %q, want gopls", result.Name)
	}
	if result.InstallSource != "registry" {
		t.Errorf("InstallSource = %q, want registry", result.InstallSource)
	}
	if result.ImageRef != "docker.io/library/gopls:1.5.0" {
		t.Errorf("ImageRef = %q, want the image the entry declared", result.ImageRef)
	}
}

func TestHandleInstall_GitPinned(t *testing.T) {
	// A self-hosted extension: a git repo with a manifest (no Dockerfile, so no
	// image build is attempted).
	repo, commit := makeGitRepo(t, map[string]string{
		"github-importer/manifest.json": `{"display_name":"GitHub Importer","description":"d","author":"a","version":"1.0.0","capabilities":{"ui":{"injection_points":["createTask"]}}}`,
	})
	index := RegistryIndex{
		{
			Name:        "github-issue-importer",
			Version:     "1.0.0",
			Type:        ExtensionTypeUI,
			DisplayName: "GitHub Issue Importer",
			Author:      "Software Renderer",
			Repo:        repo,
			Commit:      commit,
			Subdir:      "github-importer",
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)
	extDir := t.TempDir()
	h.config.ExtensionsDir = extDir

	body, _ := json.Marshal(map[string]any{"name": "github-issue-importer"})
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleInstall(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE stream) (%s)", w.Code, w.Body.String())
	}

	// Files must be materialized from the verified checkout into
	// ./extensions/<author>/<name>.
	if _, err := os.Stat(filepath.Join(extDir, "software-renderer", "github-issue-importer", "manifest.json")); err != nil {
		t.Errorf("manifest not materialized from checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extDir, "ui", "github-issue-importer")); err == nil {
		t.Error("extension materialized under old <type>/<name> layout")
	}

	// Extension must record the pinned commit (in the final SSE result event).
	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 || !events[len(events)-1].Done {
		t.Fatalf("expected final done SSE event, got %d events", len(events))
	}
	result := events[len(events)-1].Result
	if result == nil {
		t.Fatal("expected result on done event")
	}
	if result.Repo != repo || result.Commit != commit {
		t.Errorf("git source not recorded: repo=%q commit=%q", result.Repo, result.Commit)
	}
	if result.Manifest.DisplayName != "GitHub Importer" {
		t.Errorf("DisplayName = %q, want manifest from checkout", result.Manifest.DisplayName)
	}
}

func TestHandleInstall_GitPinned_FailsOnBadCommit(t *testing.T) {
	repo, _ := makeGitRepo(t, map[string]string{
		"manifest.json": `{"display_name":"X"}`,
	})
	index := RegistryIndex{
		{
			Name:    "evil",
			Version: "1.0.0",
			Type:    ExtensionTypeUI,
			Repo:    repo,
			Author:  "softwarerenderer",
			// A valid-format SHA-256 that is not reachable — install must be refused.
			Commit: strings.Repeat("deadbeef", 8),
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)
	extDir := t.TempDir()
	h.config.ExtensionsDir = extDir

	body, _ := json.Marshal(map[string]any{"name": "evil"})
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleInstall(w, req)

	// The unverified commit surfaces as an SSE error event (status 200 stream).
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE stream with error event)", w.Code)
	}
	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 || !events[len(events)-1].Done {
		t.Fatalf("expected final done SSE event, got %d events", len(events))
	}
	if events[len(events)-1].Error == "" {
		t.Fatal("expected error event for unverified commit")
	}
	if _, err := os.Stat(filepath.Join(extDir, "softwarerenderer", "evil")); err == nil {
		t.Error("extension dir created despite unverified commit")
	}
	exts, _ := h.store.List()
	if len(exts) != 0 {
		t.Errorf("expected no installed extensions, got %d", len(exts))
	}
}

func TestHandleInstall_FallbackCopiesLicenseURL(t *testing.T) {
	// Registry entry with no git source (no repo/commit) — fallback path copies LicenseURL
	index := RegistryIndex{
		{
			Name:        "gopls",
			Version:     "1.0.0",
			Type:        ExtensionTypeLSP,
			DisplayName: "Go Language Server",
			Description: "Go language server",
			Author:      "Go Team",
			LicenseURL:  "https://github.com/golang/tools/blob/master/LICENSE",
			Image:       "docker.io/library/gopls:1.5.0",
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)

	body := map[string]any{
		"name": "gopls",
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleInstall(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE stream)", w.Code)
	}

	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 || !events[len(events)-1].Done {
		t.Fatalf("expected final done SSE event, got %d events", len(events))
	}
	result := events[len(events)-1].Result
	if result == nil {
		t.Fatal("expected result on done event")
	}
	if result.Manifest.LicenseURL != "https://github.com/golang/tools/blob/master/LICENSE" {
		t.Errorf("Manifest.LicenseURL = %q, want license URL from registry entry", result.Manifest.LicenseURL)
	}
}

// A name that is already installed is refused, whatever shape the stored id has: ids carry an
// install timestamp, so a guard that compared ids would let the same extension install twice and
// leave two rows pointing at one directory.
func TestHandleInstall_AlreadyInstalled(t *testing.T) {
	index := RegistryIndex{
		{Name: "gopls", Version: "1.0.0", Type: ExtensionTypeLSP, DisplayName: "Go Language Server"},
	}
	for _, id := range []string{"gopls", "gopls-9999999999"} {
		t.Run("stored id "+id, func(t *testing.T) {
			h := testHandler(t)
			h.config.RegistryURL = mockRegistry(t, index)
			if err := h.store.Create(makeTestExt(id, "gopls", ExtensionTypeLSP)); err != nil {
				t.Fatalf("Create: %v", err)
			}

			body, _ := json.Marshal(map[string]any{"name": "gopls"})
			req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleInstall(w, req)

			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409", w.Code)
			}
			exts, _ := h.store.List()
			if len(exts) != 1 {
				t.Errorf("installed rows = %d, want the one row untouched", len(exts))
			}
		})
	}
}

func TestHandleInstall_DuplicateInFlight(t *testing.T) {
	index := RegistryIndex{
		{Name: "gopls", Version: "1.0.0", Type: ExtensionTypeLSP, DisplayName: "Go Language Server"},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)

	// Simulate an in-flight install (e.g. from a closed page).
	if !h.inFlightOps.begin("gopls") {
		t.Fatal("failed to mark gopls in-flight for test")
	}
	defer h.inFlightOps.end("gopls")

	body, _ := json.Marshal(map[string]any{"name": "gopls"})
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleInstall(w, req)

	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409 (duplicate in-flight install)", w.Code)
	}
}

// A language server with no image and no Dockerfile has nothing to run in a sandbox. This installed
// successfully before, and the sandbox then started a default image with no server in it.
func TestHandleInstall_RefusesALanguageServerWithNoImage(t *testing.T) {
	index := RegistryIndex{
		{Name: "gopls", Version: "1.0.0", Type: ExtensionTypeLSP, DisplayName: "Go Language Server"},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)

	body, _ := json.Marshal(map[string]any{"name": "gopls"})
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleInstall(w, req)

	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 || !events[len(events)-1].Done {
		t.Fatalf("expected a final done SSE event, got %d", len(events))
	}
	last := events[len(events)-1]
	if last.Error == "" {
		t.Fatal("install of a language server with no image reported success")
	}
	for _, want := range []string{"language server", "image", "Dockerfile"} {
		if !strings.Contains(last.Error, want) {
			t.Errorf("install error %q does not name %q", last.Error, want)
		}
	}
	if last.Result != nil {
		t.Errorf("a refused install returned a result: %+v", last.Result)
	}
	exts, err := h.store.List()
	if err != nil {
		t.Fatalf("store list: %v", err)
	}
	if len(exts) != 0 {
		t.Errorf("%d extensions stored after a refused install, want 0", len(exts))
	}
}

// A failed build installs nothing: no row, and no checked-out directory left behind for
// GET /api/extensions/local to offer as installable under the manifest it shipped with.
func TestHandleInstall_BuildFailureLeavesNoRowAndNoFiles(t *testing.T) {
	repo, commit := makeGitRepo(t, map[string]string{
		"lsp/gopls/manifest.json": `{"display_name":"Go","description":"d","author":"Go Team","version":"0.7.0",` +
			`"capabilities":{"lsp":{"command":"gopls","args":["serve"],"language":"go","file_types":[{"extension":"go","language_id":"go"}]}}}`,
		"lsp/gopls/Dockerfile": "FROM golang:1-alpine\nCOPY sandbox/sandbox-bridge /usr/local/bin/sandbox-bridge\n",
	})
	index := RegistryIndex{{
		Name: "gopls", Version: "0.7.0", Type: ExtensionTypeLSP, DisplayName: "Go Language Server",
		Author: "Go Team", Repo: repo, Commit: commit, Subdir: "lsp/gopls",
	}}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)
	extDir := t.TempDir()
	h.config.ExtensionsDir = extDir

	fake := fakePodmanFails(t, 1, `Error: building at STEP "COPY": no items matching glob`)

	body, _ := json.Marshal(map[string]any{"name": "gopls"})
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/install", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleInstall(w, req)

	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 || !events[len(events)-1].Done {
		t.Fatalf("expected a final done SSE event, got %d", len(events))
	}
	if msg := events[len(events)-1].Error; !strings.Contains(msg, "failed to build") {
		t.Errorf("install error = %q, want it to report the failed build", msg)
	}
	if calls := fake.calls(t); len(calls) != 1 || calls[0][0] != "build" {
		t.Errorf("podman calls = %v, want one build", calls)
	}
	if exts, err := h.store.List(); err != nil || len(exts) != 0 {
		t.Errorf("stored extensions after a failed build = %v (%v), want none", exts, err)
	}
	if _, err := os.Stat(filepath.Join(extDir, "go-team", "gopls")); !os.IsNotExist(err) {
		t.Errorf("the checkout survived the failed install (stat err = %v) — %s", err, describeTree(t, extDir))
	}
	if _, err := os.Stat(filepath.Join(extDir, "go-team")); !os.IsNotExist(err) {
		t.Errorf("the emptied author folder was left behind (stat err = %v) — %s", err, describeTree(t, extDir))
	}
}

// describeTree renders the tree with mtimes. "A directory was left behind" has three different causes —
// never removed, half removed, or re-created after the removal — and the mtimes separate them: the original
// checkout's stamps mean nothing was deleted, stamps newer than the removal name a second writer.
func describeTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			fmt.Fprintf(&b, "%s (stat failed: %v) ", strings.TrimPrefix(path, root+string(filepath.Separator)), infoErr)
			return nil
		}
		fmt.Fprintf(&b, "%s mtime=%s ", strings.TrimPrefix(path, root+string(filepath.Separator)), info.ModTime().Format("15:04:05.000"))
		return nil
	})
	if b.Len() == 0 {
		return "the tree is empty"
	}
	return strings.TrimSpace(b.String())
}
