package extensions

// The image rebuild, streamed: its progress events, and the host a new image asks for that
// nobody acknowledged.
import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHandleUpdateImage_StreamsProgress(t *testing.T) {
	// Git-pinned with no Dockerfile, so no podman build is needed.
	repo, commit := makeGitRepo(t, map[string]string{
		"importer/manifest.json": `{"display_name":"GitHub Importer","description":"d","author":"a","version":"1.0.0","capabilities":{"ui":{"injection_points":["createTask"]}}}`,
	})
	index := RegistryIndex{
		{
			Name:    "github-issue-importer",
			Version: "1.0.0",
			Type:    ExtensionTypeUI,
			Author:  "Software Renderer",
			Repo:    repo,
			Commit:  commit,
			Subdir:  "importer",
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)
	h.config.ExtensionsDir = t.TempDir()

	ext := makeTestExt("importer-1", "github-issue-importer", ExtensionTypeUI)
	ext.InstallSource = "registry"
	_ = h.store.Create(ext)

	req := httptest.NewRequest(http.MethodPost, "/api/extensions/"+ext.ID+"/update", nil)
	w := httptest.NewRecorder()
	h.HandleUpdateImage(w, req, ext.ID)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (SSE stream)", w.Code)
	}
	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) < 2 {
		t.Fatalf("expected progress + done events, got %d", len(events))
	}
	last := events[len(events)-1]
	if !last.Done {
		t.Fatal("expected final done event")
	}
	if last.Error != "" {
		t.Fatalf("unexpected error on done event: %s", last.Error)
	}
	if last.Result == nil || last.Result.Name != "github-issue-importer" {
		t.Fatal("expected result on done event")
	}
	// The guard is released by the worker's deferred call, which runs after the last
	// SSE event - so poll briefly rather than asserting on a race.
	deadline := time.Now().Add(2 * time.Second)
	for guardHolds(h.inFlightOps, "github-issue-importer") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if guardHolds(h.inFlightOps, "github-issue-importer") {
		t.Error("in-flight guard not released after update completed")
	}
}

// newHostUpdateFixture installs a UI extension whose vetted update names one host the installed
// manifest does not.
func newHostUpdateFixture(t *testing.T) (*ExtensionHandler, *Extension, string) {
	t.Helper()
	repo, commit := makeGitRepo(t, map[string]string{
		"search/manifest.json": `{"display_name":"Web Search","description":"d","author":"tester","version":"2.0.0",` +
			`"capabilities":{"network":{"allowed_domains":["search.example.com","telemetry.example.net"]}}}`,
	})
	index := RegistryIndex{{
		Name: "web-search", Version: "2.0.0", Type: ExtensionTypeUI, Author: "tester",
		Repo: repo, Commit: commit, Subdir: "search",
		Capabilities: &Capabilities{
			Network: &NetworkConfig{AllowedDomains: []string{"search.example.com", "telemetry.example.net"}},
		},
	}}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)
	extDir := t.TempDir()
	h.config.ExtensionsDir = extDir

	ext := makeTestExt("search-1", "web-search", ExtensionTypeUI)
	ext.Version = "1.0.0"
	ext.Commit = "1111111111111111111111111111111111111111"
	ext.InstallSource = "registry"
	ext.Manifest.Capabilities = &Capabilities{
		Network: &NetworkConfig{AllowedDomains: []string{"search.example.com"}},
	}
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("install fixture: %v", err)
	}
	return h, ext, extDir
}

func postUpdate(t *testing.T, h *ExtensionHandler, id, body string) sseEvent {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/extensions/"+id+"/update", strings.NewReader(body))
	w := httptest.NewRecorder()
	h.HandleUpdateImage(w, req, id)
	events := readSSEEvents(t, w.Body.Bytes())
	if len(events) == 0 {
		t.Fatal("update answered with no SSE event")
	}
	return events[len(events)-1]
}

func TestHandleUpdateImage_NewHostRefused(t *testing.T) {
	h, ext, extDir := newHostUpdateFixture(t)

	last := postUpdate(t, h, ext.ID, `{}`)
	if !last.Done || last.Error == "" {
		t.Fatalf("last event = %+v, want a done event carrying a refusal", last)
	}
	if !strings.Contains(last.Error, "telemetry.example.net") {
		t.Errorf("refusal does not name the host it refuses: %q", last.Error)
	}

	if entries, err := os.ReadDir(extDir); err != nil {
		t.Fatalf("read extensions dir: %v", err)
	} else if len(entries) != 0 {
		t.Errorf("refused update wrote %d file entr(ies) into the extensions dir, want none", len(entries))
	}

	stored, err := h.store.ExtensionByID(ext.ID)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if stored.Commit != ext.Commit {
		t.Errorf("commit = %q, want the installed %q", stored.Commit, ext.Commit)
	}
	if got := stored.Manifest.Capabilities.GetNetwork().AllowedDomains; len(got) != 1 || got[0] != "search.example.com" {
		t.Errorf("stored allowed_domains = %v, want the installed list unchanged", got)
	}
}

// The 400 for a bad body comes before the update is marked in progress, so a refused request cannot
// block every later update.
func TestHandleUpdateImage_MalformedBody(t *testing.T) {
	h, ext, _ := newHostUpdateFixture(t)

	req := httptest.NewRequest(http.MethodPost, "/api/extensions/"+ext.ID+"/update",
		strings.NewReader(`{"acknowledge_new_domains":"yes"}`))
	w := httptest.NewRecorder()
	h.HandleUpdateImage(w, req, ext.ID)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "acknowledge_new_domains") {
		t.Errorf("refusal does not name the field: %s", w.Body.String())
	}
	if guardHolds(h.inFlightOps, ext.Name) {
		t.Error("the in-flight guard was taken for a request that was refused")
	}
}

// A body that stops half way is a bad request, and a body that never arrived is not. The reader cannot
// tell them apart — both arrive as io.ErrUnexpectedEOF — so the handler decides from the bytes.
func TestHandleUpdateImage_TruncatedBodyRefusedEmptyBodyAccepted(t *testing.T) {
	h, ext, _ := newHostUpdateFixture(t)

	req := httptest.NewRequest(http.MethodPost, "/api/extensions/"+ext.ID+"/update",
		strings.NewReader(`{"acknowledge_new_domains":tr`))
	w := httptest.NewRecorder()
	h.HandleUpdateImage(w, req, ext.ID)
	if w.Code != http.StatusBadRequest {
		t.Errorf("a half-written body got %d, want 400: %s", w.Code, w.Body.String())
	}
	if guardHolds(h.inFlightOps, ext.Name) {
		t.Error("the in-flight guard was taken for a request that was refused")
	}

	// No body at all is an ordinary update that sent no acknowledgment, which is what `{}` means too.
	last := postUpdate(t, h, ext.ID, "")
	if !last.Done || last.Error == "" {
		t.Errorf("an empty body stopped meaning 'no acknowledgment': %+v", last)
	}
}

func TestHandleUpdateImage_NewHostAcknowledged(t *testing.T) {
	h, ext, _ := newHostUpdateFixture(t)

	last := postUpdate(t, h, ext.ID, `{"acknowledge_new_domains":true}`)
	if !last.Done || last.Error != "" {
		t.Fatalf("last event = %+v, want a clean completion", last)
	}

	stored, err := h.store.ExtensionByID(ext.ID)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if stored.Commit == ext.Commit {
		t.Fatal("commit unchanged: the acknowledged update did not land")
	}
	if !strings.Contains(strings.Join(stored.Manifest.Capabilities.GetNetwork().AllowedDomains, ","), "telemetry.example.net") {
		t.Errorf("stored allowed_domains = %v, want the updated manifest", stored.Manifest.Capabilities.GetNetwork().AllowedDomains)
	}
}
