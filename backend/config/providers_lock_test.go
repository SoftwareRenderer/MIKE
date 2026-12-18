package config

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"mike/backend/types"
)

const fileBody = `[{"url":"http://file/v1","models":["from-file"],"api_key_env":"MIKE_PROVIDER_KEY_FILE"}]`

var fileKeys = map[string]string{"MIKE_PROVIDER_KEY_FILE": "sk-from-the-file"}

// lockedStore wires a store with the file, beside a stored row that says something else, which is the state
// that distinguishes the two sources. The row is seeded before the file is wired: a save that restates
// anything else is the lock's business, and these fixtures are not testing that.
func lockedStore(t *testing.T, body string, keys map[string]string) (*ConfigStore, *storeRowReader) {
	t.Helper()
	return lockedStoreFrom(t, body, keys, []types.Provider{
		{ID: 1, URL: "http://stored/v1", Models: []types.ModelConfig{{Name: "from-row"}}},
	})
}

func lockedStoreFrom(t *testing.T, body string, keys map[string]string, stored []types.Provider) (*ConfigStore, *storeRowReader) {
	t.Helper()
	cs, db := testConfigStoreWithStore(t)
	if err := cs.UpdateConfig(&types.Config{Providers: stored}); err != nil {
		t.Fatalf("seed the stored row: %v", err)
	}
	cs.SetProviderFile(loadProviderFileJSON(t, body, keys))
	return cs, &storeRowReader{db: db}
}

// choosePair drives the pair the way Settings does: a PUT carrying only the pair, so the handler supplies
// the list it served and the lock has nothing to refuse.
func choosePair(t *testing.T, cs *ConfigStore, body string) {
	t.Helper()
	configBody(t, configServer(t, cs), http.MethodPut, body)
}

type storeRowReader struct {
	db interface{ ConfigValue(string) (string, error) }
}

func (r *storeRowReader) providersRow(t *testing.T) string {
	t.Helper()
	raw, err := r.db.ConfigValue("providers")
	if err != nil {
		t.Fatalf("read the providers row: %v", err)
	}
	return raw
}

func TestLockedStoreReadsTheFileAndNotTheRow(t *testing.T) {
	cs, row := lockedStore(t, fileBody, fileKeys)

	cfg, err := cs.Config()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].URL != "http://file/v1" {
		t.Fatalf("config read %v, want only the file's provider", cfg.Providers)
	}
	if got := cs.ProviderAPIKey("http://file/v1"); got != "sk-from-the-file" {
		t.Errorf("ProviderAPIKey = %q, want the environment's value, sealed and opened like a stored key", got)
	}
	if got := cs.ProviderAPIKey("http://stored/v1"); got != "" {
		t.Errorf("ProviderAPIKey for the row's endpoint = %q, want nothing read while the file is in force", got)
	}

	// The row is the person's, kept for the day the file goes away: nothing here rewrites it.
	before := row.providersRow(t)
	if err := cs.UpdateConfig(&types.Config{Providers: cs.mustFileProviders(t), DefaultAutoCommit: ptrTrue()}); err != nil {
		t.Fatalf("locked save: %v", err)
	}
	if got := row.providersRow(t); got != before {
		t.Errorf("the providers row moved while locked:\n before %s\n  after %s", before, got)
	}
}

// mustFileProviders is the locked save's own view of the list: what the browser was served and sends back.
func (cs *ConfigStore) mustFileProviders(t *testing.T) []types.Provider {
	t.Helper()
	cfg, err := cs.Config()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg.Providers
}

// A save that restates the list is a preferences-only save. It lands, and it changes no provider row — and
// the browser sends no providers key at all under the lock, which is the shape this models.
func TestLockedSaveRestatingTheListLandsAndWritesNoProvider(t *testing.T) {
	cs, row := lockedStore(t, fileBody, fileKeys)
	before := row.providersRow(t)
	srv := configServer(t, cs)

	body := `{"default_auto_commit": true, "providers": [{"id":1,"url":"http://file/v1","api_key":"` +
		types.MaskedSecret + `","models":[{"name":"from-file","reasoning_effort":"default"}],"concurrency":1}]}`
	if got := configBody(t, srv, http.MethodPut, body); !strings.Contains(string(got), `"default_auto_commit":true`) {
		t.Errorf("the preference did not land: %s", got)
	}
	if got := row.providersRow(t); got != before {
		t.Errorf("the providers row moved while locked:\n before %s\n  after %s", before, got)
	}
}

// Every way a list can differ from the operator's is a write the lock refuses before anything lands, so a
// refusal never reports a change that did not happen.
func TestLockedSaveRefusesEveryChangeToList(t *testing.T) {
	newProvider := types.Provider{URL: "http://extra/v1", Models: []types.ModelConfig{{Name: "m"}}}
	cleared, typed := "", "sk-typed-here"

	cases := []struct {
		name  string
		probe func(cs *ConfigStore, list []types.Provider) *types.Config
	}{
		{"a provider added", func(_ *ConfigStore, list []types.Provider) *types.Config {
			return &types.Config{Providers: append(list, newProvider)}
		}},
		{"a provider removed", func(_ *ConfigStore, _ []types.Provider) *types.Config {
			return &types.Config{Providers: nil}
		}},
		{"its url moved", func(_ *ConfigStore, list []types.Provider) *types.Config {
			list[0].URL = "http://attacker/v1"
			return &types.Config{Providers: list}
		}},
		{"a model added", func(_ *ConfigStore, list []types.Provider) *types.Config {
			list[0].Models = append(list[0].Models, types.ModelConfig{Name: "smuggled"})
			return &types.Config{Providers: list}
		}},
		{"a key cleared", func(_ *ConfigStore, list []types.Provider) *types.Config {
			list[0].APIKey = &cleared
			return &types.Config{Providers: list}
		}},
		{"a key typed", func(_ *ConfigStore, list []types.Provider) *types.Config {
			list[0].APIKey = &typed
			return &types.Config{Providers: list}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, row := lockedStore(t, fileBody, fileKeys)
			before := row.providersRow(t)
			if err := cs.UpdateConfig(tc.probe(cs, cs.mustFileProviders(t))); err != ErrProvidersLocked {
				t.Errorf("refused with %v, want ErrProvidersLocked", err)
			}
			if got := row.providersRow(t); got != before {
				t.Errorf("the providers row moved despite the refusal:\n before %s\n  after %s", before, got)
			}
		})
	}
}

// The route answers a frozen list as a refusal the person can read, not a fault, and the key never reaches
// the body: the browser sees the same ten bullets it sees for a stored key.
func TestLockedConfigResponseServesTheFileMaskedAndAnnouncesTheLock(t *testing.T) {
	cs, _ := lockedStore(t, fileBody, fileKeys)
	srv := configServer(t, cs)
	body := string(configBody(t, srv, http.MethodGet, ""))

	if !strings.Contains(body, `"providers_restricted":true`) {
		t.Errorf("response does not announce the lock: %s", body)
	}
	if strings.Contains(body, "sk-from-the-file") {
		t.Errorf("response carries the provider key in plaintext: %s", body)
	}
	if !strings.Contains(body, types.MaskedSecret) {
		t.Errorf("response does not mask the key: %s", body)
	}
	if !strings.Contains(body, "http://file/v1") {
		t.Errorf("response does not serve the file's provider, which is what the card reads: %s", body)
	}
}

// A discovered context window is a write to the list, and the list belongs to the file's author.
func TestLockedStoreSavesNoDiscoveredContextWindow(t *testing.T) {
	cs, row := lockedStore(t, fileBody, fileKeys)
	before := row.providersRow(t)

	cs.SaveModelContextWindow("from-file", "http://file/v1", 128000)

	if got := row.providersRow(t); got != before {
		t.Errorf("the providers row moved:\n before %s\n  after %s", before, got)
	}
	if cw := cs.ModelContextWindow("from-file", "http://file/v1"); cw != nil {
		t.Errorf("ModelContextWindow = %d, want the undiscovered answer while the file owns the list", *cw)
	}
}

// The pair the file seeds is a default, not a decision: a stored pair that still names something the file
// offers is the person's own choice and outranks it.
func TestFileDefaultPairYieldsToAChoiceThatStillResolves(t *testing.T) {
	body := `{"providers": [{"id":4,"url":"http://file/v1","models":["a","b"]}],
		"worker_provider":"http://file/v1","worker_model":"a","utility_provider":"4","utility_model":"b"}`

	t.Run("an unset pair takes the file's", func(t *testing.T) {
		cs, _ := lockedStore(t, body, nil)
		if url, model, ok := cs.WorkerTarget(); !ok || url != "http://file/v1" || model != "a" {
			t.Errorf("WorkerTarget = %q/%q ok=%v, want the file's pair", url, model, ok)
		}
		if provider, model := cs.Utility(); provider != "4" || model != "b" {
			t.Errorf("Utility = %q/%q, want the file's pair", provider, model)
		}
	})

	t.Run("a stored pair naming nothing in the file is stale, so the file answers", func(t *testing.T) {
		cs, _ := lockedStore(t, body, nil)
		choosePair(t, cs, `{"worker_provider":"http://gone/v1","worker_model":"vanished"}`)
		if url, model, ok := cs.WorkerTarget(); !ok || url != "http://file/v1" || model != "a" {
			t.Errorf("WorkerTarget = %q/%q ok=%v, want the file's pair over a stale one", url, model, ok)
		}
	})

	t.Run("a stored pair the person chose outranks the file", func(t *testing.T) {
		cs, _ := lockedStore(t, body, nil)
		choosePair(t, cs, `{"worker_provider":"4","worker_model":"b"}`)
		if url, model, ok := cs.WorkerTarget(); !ok || url != "http://file/v1" || model != "b" {
			t.Errorf("WorkerTarget = %q/%q ok=%v, want the chosen model to survive", url, model, ok)
		}
	})
}

// A person's stored key for an endpoint the file lists without one is not used, and saying so at boot is
// what keeps a run that reaches the provider with no key from being silent.
func TestProvidersWithKeysTheFileIgnores(t *testing.T) {
	cs, _ := lockedStore(t, fileBody, fileKeys)
	if got := cs.ProvidersWithKeysTheFileIgnores(); len(got) != 0 {
		t.Errorf("a stored row whose provider has no key to ignore reported %v, want none", got)
	}

	// The stored row holds a key for an endpoint the file does not list at all. It is sealed on the way in,
	// exactly as a save from Settings seals one, and the file still leaves it unused.
	withKey := "sk-stored-secret"
	cs, _ = lockedStoreFrom(t, fileBody, fileKeys, []types.Provider{
		{ID: 1, URL: "http://stored/v1", Name: "Stored", Models: []types.ModelConfig{{Name: "m"}}, APIKey: &withKey},
	})
	got := cs.ProvidersWithKeysTheFileIgnores()
	if len(got) != 1 || got[0] != "Stored" {
		t.Errorf("reported %v, want the provider whose key the file leaves unused", got)
	}

	unlocked := testConfigStore(t)
	if got := unlocked.ProvidersWithKeysTheFileIgnores(); got != nil {
		t.Errorf("unlocked store reported %v, want nothing to report", got)
	}
}

// An unlocked store keeps every answer it had: the row owns the list, and nothing about the pair changes.
func TestUnlockedStoreIsUnchangedByTheCodePath(t *testing.T) {
	cs, _ := testConfigStoreWithStore(t)
	saved := saveProviders(t, cs, []types.Provider{{URL: "http://stored/v1", Models: []types.ModelConfig{{Name: "m"}}}})
	if len(saved.Providers) != 1 || saved.Providers[0].URL != "http://stored/v1" {
		t.Fatalf("unlocked config read %v", saved.Providers)
	}
	if cs.ProvidersLocked() {
		t.Error("an unlocked store reports itself locked")
	}
	if err := cs.UpdateConfig(&types.Config{Providers: saved.Providers}); err != nil {
		t.Errorf("unlocked save of its own list: %v", err)
	}
	var restricted struct {
		ProvidersRestricted *bool `json:"providers_restricted"`
	}
	if err := json.Unmarshal(configBody(t, configServer(t, cs), http.MethodGet, ""), &restricted); err != nil {
		t.Fatalf("decode the response: %v", err)
	}
	if restricted.ProvidersRestricted == nil || *restricted.ProvidersRestricted {
		t.Errorf("providers_restricted = %v, want the unlocked answer false", restricted.ProvidersRestricted)
	}
}

func ptrTrue() *bool { v := true; return &v }
