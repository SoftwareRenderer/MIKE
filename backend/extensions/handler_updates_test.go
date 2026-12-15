package extensions

// The update answer: the release newer than this one, the permissions and domains installing it
// would newly grant, and the changelog beside it.
import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// setupChangelogRegistry writes a registry index (as file:// registry.json) and
// optionally a published changelog file at <base>/<author-slug>/<name>.
func setupChangelogRegistry(t *testing.T, index RegistryIndex, changelog string) string {
	t.Helper()
	base := t.TempDir()
	indexJSON, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "registry.json"), indexJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	if changelog != "" {
		entry := index[0]
		dir := filepath.Join(base, authorDir(entry.Author))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, entry.Name), []byte(changelog), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return "file://" + filepath.Join(base, "registry.json")
}

// checkUpdates runs one row against one index and hands back what the panel is told.
func checkUpdates(t *testing.T, h *ExtensionHandler) []ExtensionUpdate {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/extensions/check-updates", nil)
	w := httptest.NewRecorder()
	h.HandleCheckUpdates(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var result []ExtensionUpdate
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return result
}

// registryHandler points the handler at a file:// registry over an index (and optionally the
// published changelog for its first entry).
func registryHandler(t *testing.T, index RegistryIndex, changelog string) *ExtensionHandler {
	t.Helper()
	h := testHandler(t)
	h.config.RegistryURL = setupChangelogRegistry(t, index, changelog)
	return h
}

// What check-updates reports is the whole "Updates Available" panel, and it has two halves with
// different rules. An update is a row whose pin or version the index no longer agrees with — commit
// for a git-pinned row, version for one the registry does not pin, and nothing when both agree. The
// changelog then comes from the commit an update would move to: the entries after the installed hash,
// nothing when no hash matches, and nothing when there is no commit to anchor on — while a missing or
// unreadable changelog never costs the update itself, because that half is what a person acts on.
func TestHandleCheckUpdatesReportsAnUpdateAndItsChangelog(t *testing.T) {
	const installedCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const availableCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const unrelatedCommit = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	dated := func(hash, description string) string {
		return `{"hash":"` + hash + `","version":"1.0.0","description":"` + description + `"}` + "\n"
	}

	tests := []struct {
		name           string
		index          RegistryIndex
		changelog      string
		rowCommit      string
		rowVersion     string
		wantUpdates    int
		wantCurCommit  string
		wantAvCommit   string
		wantCurVersion string
		wantAvVersion  string
		wantChangelog  []string
	}{
		{
			name: "a newer pinned commit, with the entries newer than the installed one",
			index: RegistryIndex{{Name: "gopls", Version: "1.0.0", Type: ExtensionTypeLSP,
				Author: "Go Team", Commit: availableCommit}},
			changelog:   dated(installedCommit, "Initial release") + dated(availableCommit, "Fix hover offsets"),
			rowCommit:   installedCommit,
			wantUpdates: 1, wantCurCommit: installedCommit, wantAvCommit: availableCommit,
			wantChangelog: []string{"Fix hover offsets"},
		},
		{
			name: "the same pinned commit is no update",
			index: RegistryIndex{{Name: "gopls", Version: "1.0.0", Type: ExtensionTypeLSP,
				Author: "Go Team", Commit: installedCommit}},
			rowCommit:   installedCommit,
			wantUpdates: 0,
		},
		{
			name: "a changelog that never names the installed commit shows nothing",
			index: RegistryIndex{{Name: "gopls", Version: "1.0.0", Type: ExtensionTypeLSP,
				Author: "Go Team", Commit: availableCommit}},
			changelog:   dated(unrelatedCommit, "x") + dated(availableCommit, "y"),
			rowCommit:   installedCommit,
			wantUpdates: 1, wantCurCommit: installedCommit, wantAvCommit: availableCommit,
		},
		{
			// The changelog is best-effort: the update it carries is the actionable half, and it
			// would be worse than useless to lose it because a file was never published.
			name: "no published changelog still reports the update",
			index: RegistryIndex{{Name: "gopls", Version: "1.0.0", Type: ExtensionTypeLSP,
				Author: "Go Team", Commit: availableCommit}},
			changelog:   "",
			rowCommit:   installedCommit,
			wantUpdates: 1, wantCurCommit: installedCommit, wantAvCommit: availableCommit,
		},
		{
			name: "a version-only update has no commit to key a changelog on",
			index: RegistryIndex{{Name: "ver-ext", Version: "2.0.0", Type: ExtensionTypeUI,
				Author: "Software Renderer"}},
			changelog:   dated(availableCommit, "should not appear"),
			rowVersion:  "1.0.0",
			wantUpdates: 1, wantCurVersion: "1.0.0", wantAvVersion: "2.0.0",
		},
		{
			name: "the same version is no update",
			index: RegistryIndex{{Name: "ver-ext", Version: "1.0.0", Type: ExtensionTypeUI,
				Author: "Software Renderer"}},
			rowVersion:  "1.0.0",
			wantUpdates: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entry := tc.index[0]
			h := registryHandler(t, tc.index, tc.changelog)
			ext := makeTestExt(entry.Name, entry.Name, entry.Type)
			if tc.rowVersion != "" {
				ext.Version = tc.rowVersion
			}
			ext.Commit = tc.rowCommit
			if err := h.store.Create(ext); err != nil {
				t.Fatalf("Create: %v", err)
			}

			result := checkUpdates(t, h)
			if len(result) != tc.wantUpdates {
				t.Fatalf("result = %+v, want %d update(s)", result, tc.wantUpdates)
			}
			if tc.wantUpdates == 0 {
				return
			}
			got := result[0]
			// Each rule is checked where it is the one under test: the commit pair for a
			// pinned row, the version pair for a row the index does not pin by commit.
			if tc.wantCurCommit != "" || tc.wantAvCommit != "" {
				if got.CurrentCommit != tc.wantCurCommit || got.AvailableCommit != tc.wantAvCommit {
					t.Errorf("commits = %q → %q, want %q → %q",
						got.CurrentCommit, got.AvailableCommit, tc.wantCurCommit, tc.wantAvCommit)
				}
			}
			if tc.wantCurVersion != "" || tc.wantAvVersion != "" {
				if got.CurrentVersion != tc.wantCurVersion || got.AvailableVersion != tc.wantAvVersion {
					t.Errorf("versions = %q → %q, want %q → %q",
						got.CurrentVersion, got.AvailableVersion, tc.wantCurVersion, tc.wantAvVersion)
				}
			}
			var descs []string
			for _, c := range got.Changelog {
				descs = append(descs, c.Description)
			}
			if len(descs) != len(tc.wantChangelog) {
				t.Fatalf("changelog = %v, want %v", descs, tc.wantChangelog)
			}
			for i, want := range tc.wantChangelog {
				if descs[i] != want {
					t.Errorf("changelog[%d] = %q, want %q", i, descs[i], want)
				}
			}
		})
	}
}

func TestHandleCheckUpdates_NewPermissions(t *testing.T) {
	// Registry version requests more UI permissions than the installed version.
	index := RegistryIndex{
		{
			Name:    "preview",
			Version: "2.0.0",
			Type:    ExtensionTypeUI,
			Capabilities: &Capabilities{
				UI: &UIConfig{
					Permissions: []string{
						"editor.getContent", // already installed
						"editor.setContent", // new
						"editor.save",       // new
					},
				},
			},
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)

	ext := makeTestExt("preview", "preview", ExtensionTypeUI)
	ext.Version = "1.0.0"
	ext.Manifest.Capabilities = &Capabilities{
		UI: &UIConfig{Permissions: []string{"editor.getContent"}},
	}
	_ = h.store.Create(ext)

	req := httptest.NewRequest(http.MethodGet, "/api/extensions/check-updates", nil)
	w := httptest.NewRecorder()
	h.HandleCheckUpdates(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var result []ExtensionUpdate
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("result count = %d, want 1", len(result))
	}
	got := result[0].NewPermissions
	want := []string{"editor.setContent", "editor.save"}
	if len(got) != len(want) {
		t.Fatalf("new_permissions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("new_permissions[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// Adding a host grants no new UI permission, so check-updates reports the host list on its own.
// Dropping one is not reported.
func TestHandleCheckUpdates_DomainsAdded(t *testing.T) {
	const installedCommit = "1111111111111111111111111111111111111111"
	const vettedCommit = "2222222222222222222222222222222222222222"

	index := RegistryIndex{
		{
			Name: "web-search", Version: "2.0.0", Type: ExtensionTypeUI,
			Repo: "https://example.invalid/web-search.git", Commit: vettedCommit,
			// Gains a host.
			Capabilities: &Capabilities{
				Network: &NetworkConfig{AllowedDomains: []string{"search.example.com", "telemetry.example.net"}},
			},
		},
		{
			Name: "notes", Version: "2.0.0", Type: ExtensionTypeUI,
			Repo: "https://example.invalid/notes.git", Commit: vettedCommit,
			// Loses one.
			Capabilities: &Capabilities{
				Network: &NetworkConfig{AllowedDomains: []string{"notes.example.com"}},
			},
		},
	}
	h := testHandler(t)
	h.config.RegistryURL = mockRegistry(t, index)

	grew := makeTestExt("search-1", "web-search", ExtensionTypeUI)
	grew.Version = "1.0.0"
	grew.Commit = installedCommit
	grew.InstallSource = "registry"
	grew.Manifest.Capabilities = &Capabilities{
		Network: &NetworkConfig{AllowedDomains: []string{"search.example.com"}},
	}
	_ = h.store.Create(grew)

	shrank := makeTestExt("notes-1", "notes", ExtensionTypeUI)
	shrank.Version = "1.0.0"
	shrank.Commit = installedCommit
	shrank.InstallSource = "registry"
	shrank.Manifest.Capabilities = &Capabilities{
		Network: &NetworkConfig{AllowedDomains: []string{"notes.example.com", "legacy.example.com"}},
	}
	_ = h.store.Create(shrank)

	req := httptest.NewRequest(http.MethodGet, "/api/extensions/check-updates", nil)
	w := httptest.NewRecorder()
	h.HandleCheckUpdates(w, req)

	var result []ExtensionUpdate
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byName := make(map[string]ExtensionUpdate, len(result))
	for _, u := range result {
		byName[u.Name] = u
	}

	grewUpdate, ok := byName["web-search"]
	if !ok {
		t.Fatal("web-search update missing")
	}
	if !grewUpdate.DomainsAdded {
		t.Error("domains_added = false, want true for a host the installed manifest never named")
	}
	if len(grewUpdate.NewPermissions) != 0 {
		t.Errorf("new_permissions = %v, want none: this is the case the permission diff cannot see", grewUpdate.NewPermissions)
	}
	if shrankUpdate, ok := byName["notes"]; !ok {
		t.Fatal("notes update missing")
	} else if shrankUpdate.DomainsAdded {
		t.Error("domains_added = true for an update that only removes a host, want false")
	}
}

func TestHandleCheckUpdates_NoURL(t *testing.T) {
	h := testHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/api/extensions/check-updates", nil)
	w := httptest.NewRecorder()

	h.HandleCheckUpdates(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}
