package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeProviderFile puts one body at a path in this test's own directory.
func writeProviderFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "providers.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write provider file: %v", err)
	}
	return path
}

func loadProviderFileJSON(t *testing.T, body string, keys map[string]string) *ProviderFile {
	t.Helper()
	pf, err := LoadProviderFile(writeProviderFile(t, body), true, sharedSecretBox(), keys)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return pf
}

func providerFileError(t *testing.T, body string, keys map[string]string) string {
	t.Helper()
	_, err := LoadProviderFile(writeProviderFile(t, body), true, sharedSecretBox(), keys)
	if err == nil {
		t.Fatalf("load of %q succeeded, want a refusal", body)
	}
	return err.Error()
}

const oneLLMProvider = `[{"url":"http://localhost:8080/v1","models":["llama-3.1-8b"]}]`

// The default location staying absent is the only absence that means "open"; a file the operator named is
// a requirement, so its absence must stop the boot rather than leave the settings writable.
func TestLoadProviderFileAbsenceDependsOnWhoNamedIt(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "providers.json")

	pf, err := LoadProviderFile(missing, false, sharedSecretBox(), nil)
	if err != nil || pf != nil {
		t.Errorf("an absent default file reads pf=%v err=%v, want no file and no error", pf, err)
	}

	_, err = LoadProviderFile(missing, true, sharedSecretBox(), nil)
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("an absent named file refused with %v, want an error naming %s", err, missing)
	}
}

// A FIFO where a list was meant would hold the boot open, and a directory is not a list either.
func TestLoadProviderFileRefusesWhatIsNotAFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadProviderFile(dir, true, sharedSecretBox(), nil); err == nil {
		t.Error("a directory was read as a provider list")
	}
	if _, err := LoadProviderFile(filepath.Join(dir, "missing.json"), true, sharedSecretBox(), nil); err == nil {
		t.Error("a missing named file was read as no providers")
	}
}

// The size bound is applied before the bytes are parsed: the file is operator text, so a megabyte is
// already beyond what one holds, and an unbounded read makes the boot's memory someone else's decision.
func TestLoadProviderFileBoundsTheRead(t *testing.T) {
	huge := `[{"url":"http://localhost:8080/v1","models":["` + strings.Repeat("m", maxProviderFileBytes) + `"]}]`
	msg := providerFileError(t, huge, nil)
	if !strings.Contains(msg, "bytes") {
		t.Errorf("an oversized file refused with %q, want the size named", msg)
	}
}

func TestLoadProviderFileRefusesADocumentThatIsNotAList(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"empty", "   ", "empty"},
		{"unparseable", `{"providers": [`, "providers file"},
		{"unknown key", `{"providerz": [], "providers": ` + oneLLMProvider + `}`, `unknown key "providerz"`},
		{"no provider", `{"providers": []}`, "lists no provider"},
		{"bare empty array", `[]`, "lists no provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if msg := providerFileError(t, tc.body, nil); !strings.Contains(msg, tc.want) {
				t.Errorf("refused with %q, want it to contain %q", msg, tc.want)
			}
		})
	}
}

// Both shapes an operator reaches for are read: the object with the pairs, and the bare list.
func TestLoadProviderFileReadsBothShapes(t *testing.T) {
	list := loadProviderFileJSON(t, oneLLMProvider, nil)
	if got := list.Providers(); len(got) != 1 || got[0].URL != "http://localhost:8080/v1" || got[0].ID != 1 {
		t.Errorf("the array shape read %v, want one provider with the id assigned", got)
	}

	doc := loadProviderFileJSON(t, `{"providers": `+oneLLMProvider+`, "worker_provider": "1", "worker_model": "llama-3.1-8b"}`, nil)
	if ref, model := doc.DefaultPair("worker"); ref != "1" || model != "llama-3.1-8b" {
		t.Errorf("worker pair read %q/%q, want 1/llama-3.1-8b", ref, model)
	}
}

// A row the settings cannot repair — no endpoint, no model, an agent the registry owns — answers nothing,
// so it is heard about at boot rather than in a failed task.
func TestLoadProviderFileRefusesARowThatAnswersNothing(t *testing.T) {
	cases := []struct {
		name, row, want string
	}{
		{"no url", `{"models":["m"]}`, "no url"},
		{"no host", `{"url":"http://","models":["m"]}`, "names no host"},
		{"wrong scheme", `{"url":"grpc://host/v1","models":["m"]}`, "must be http or https"},
		{"no model", `{"url":"http://host/v1"}`, "lists no model"},
		{"agent kind", `{"url":"http://host/v1","kind":"agent","models":["m"]}`, "agent provider"},
		{"agent url", `{"url":"agent://pi","models":["m"]}`, "agent provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `[` + tc.row + `]`
			if msg := providerFileError(t, body, nil); !strings.Contains(msg, tc.want) {
				t.Errorf("row %s refused with %q, want it to contain %q", tc.row, msg, tc.want)
			}
		})
	}
}

// Two rows for one endpoint leave the key's owner undecided: the lookup that opens a key for an outbound
// call matches on the URL.
func TestLoadProviderFileRefusesTheSameEndpointTwice(t *testing.T) {
	body := `[{"url":"http://host/v1","models":["a"]},{"url":"http://host/v1/","models":["b"]}]`
	if msg := providerFileError(t, body, nil); !strings.Contains(msg, "repeats the URL") {
		t.Errorf("duplicate endpoint refused with %q, want the URL named", msg)
	}
}

// A key's home is the environment, and the row names it. The refused spelling is refused by name so a
// secret cannot end up in a file that is committed, backed up or baked into an image.
func TestLoadProviderFileKeyComesOnlyFromTheEnvironment(t *testing.T) {
	const row = `{"url":"http://host/v1","models":["a"],"api_key_env":"MIKE_PROVIDER_KEY_OPENROUTER"}`
	keys := map[string]string{"MIKE_PROVIDER_KEY_OPENROUTER": "sk-or-secret"}

	pf := loadProviderFileJSON(t, "["+row+"]", keys)
	cs := testConfigStore(t)
	cs.SetProviderFile(pf)
	if got := cs.ProviderAPIKey("http://host/v1"); got != "sk-or-secret" {
		t.Errorf("ProviderAPIKey = %q, want the environment's value opened through the box", got)
	}

	if msg := providerFileError(t, `[{"url":"http://host/v1","models":["a"],"api_key":"sk-plaintext"}]`, keys); !strings.Contains(msg, "api_key_env") {
		t.Errorf("a plaintext key refused with %q, want it pointed at api_key_env", msg)
	}
	if msg := providerFileError(t, "["+row+"]", nil); !strings.Contains(msg, "MIKE_PROVIDER_KEY_OPENROUTER") {
		t.Errorf("an unset variable refused with %q, want the variable named", msg)
	}
	if msg := providerFileError(t, "["+row+"]", map[string]string{"MIKE_PROVIDER_KEY_OPENROUTER": ""}); !strings.Contains(msg, "set but empty") {
		t.Errorf("an empty variable refused with %q, want it named as empty", msg)
	}
}

// The variable name is validated before it is looked up, so a row cannot reach outside the family MIKE
// reads — including the family's own prefix, which names no variable.
func TestLoadProviderFileRefusesAKeyVariableOutsideTheFamily(t *testing.T) {
	cases := []struct{ name, env string }{
		{"another variable", "AWS_SECRET_ACCESS_KEY"},
		{"the family prefix alone", "MIKE_PROVIDER_KEY_"},
		{"a lowercase name", "MIKE_PROVIDER_KEY_openrouter"},
		{"a path", "MIKE_PROVIDER_KEY_../etc/passwd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `[{"url":"http://host/v1","models":["a"],"api_key_env":"` + tc.env + `"}]`
			if msg := providerFileError(t, body, map[string]string{tc.env: "x"}); !strings.Contains(msg, "MIKE_PROVIDER_KEY_") {
				t.Errorf("api_key_env %q refused with %q, want the family named", tc.env, msg)
			}
		})
	}
}

// The file's rows carry the same defaults a save would clamp, and an id, because the pair selectors and the
// token rows both key on the id.
func TestLoadProviderFileNormalizesItsRows(t *testing.T) {
	pf := loadProviderFileJSON(t, `[{"url":"http://a/v1","models":["a"],"concurrency":0,"max_requests_per_second":-1},
		{"id":7,"url":"http://b/v1","models":["b"]},{"url":"http://c/v1","models":["c"],"display_name":"ignored"}]`, nil)
	got := pf.Providers()
	if len(got) != 3 {
		t.Fatalf("read %d providers, want 3", len(got))
	}
	if got[0].Concurrency != 1 || got[0].MaxRequestsPerSecond != 0 {
		t.Errorf("limits read concurrency=%d rps=%d, want 1/0", got[0].Concurrency, got[0].MaxRequestsPerSecond)
	}
	if got[0].ID != 8 || got[1].ID != 7 || got[2].ID != 9 {
		t.Errorf("ids read %d,%d,%d, want the file's 7 and the two assigned above it", got[0].ID, got[1].ID, got[2].ID)
	}
	if got[2].DisplayName != "" {
		t.Errorf("display_name = %q, want it derived from the URL by the browser, not stored", got[2].DisplayName)
	}
}

// The pair the file seeds has to name something the file offers: with the list frozen, an unresolvable pair
// is a board that runs on nothing, and the operator is the only one who can correct it.
func TestLoadProviderFileValidatesThePairItSeeds(t *testing.T) {
	body := func(workerProvider, workerModel, utilityProvider, utilityModel string) string {
		return `{"providers": [{"id":3,"url":"http://host/v1","name":"","models":["a","b"]}],
			"worker_provider":"` + workerProvider + `","worker_model":"` + workerModel + `",
			"utility_provider":"` + utilityProvider + `","utility_model":"` + utilityModel + `"}`
	}

	t.Run("each way of naming a provider resolves to the canonical id", func(t *testing.T) {
		for _, ref := range []string{"3", "http://host/v1", "http://host/v1/"} {
			pf := loadProviderFileJSON(t, body(ref, "a", "", ""), nil)
			if got, model := pf.DefaultPair("worker"); got != "3" || model != "a" {
				t.Errorf("worker pair from %q read %q/%q, want 3/a", ref, got, model)
			}
		}
	})

	cases := []struct{ name, body, want string }{
		{"model without provider", body("", "a", "", ""), "worker_model is given without worker_provider"},
		{"provider without model", body("3", "", "", ""), "worker_provider is given without worker_model"},
		{"unknown provider", body("nope", "a", "", ""), "names no provider"},
		{"unknown model", body("3", "not-listed", "", ""), "is not a model"},
		{"utility unknown", body("3", "a", "3", "nope"), "utility_model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if msg := providerFileError(t, tc.body, nil); !strings.Contains(msg, tc.want) {
				t.Errorf("refused with %q, want it to contain %q", msg, tc.want)
			}
		})
	}

	t.Run("nothing seeded seeds nothing", func(t *testing.T) {
		pf := loadProviderFileJSON(t, body("", "", "", ""), nil)
		if ref, model := pf.DefaultPair("worker"); ref != "" || model != "" {
			t.Errorf("worker pair read %q/%q, want the stored row to answer", ref, model)
		}
	})
}

// The two probes and a run dial only what the file lists, and an agent URL stays open because the extension
// registry, not this file, decides those.
func TestProviderFileAllowsOnlyItsOwnEndpoints(t *testing.T) {
	pf := loadProviderFileJSON(t, oneLLMProvider, nil)
	if !pf.allows("http://localhost:8080/v1/") {
		t.Error("a listed provider was refused, so the trailing slash decided")
	}
	if !pf.allows("agent://pi") {
		t.Error("an agent URL was refused, which would break the chat model selector")
	}
	if pf.allows("http://elsewhere/v1") {
		t.Error("an endpoint the file never listed was allowed")
	}

	cs := testConfigStore(t)
	if err := cs.ProviderAllowed("http://elsewhere/v1"); err != nil {
		t.Errorf("unlocked ProviderAllowed = %v, want nil", err)
	}
	cs.SetProviderFile(pf)
	if err := cs.ProviderAllowed("http://elsewhere/v1"); err != ErrProvidersLocked {
		t.Errorf("locked ProviderAllowed = %v, want ErrProvidersLocked", err)
	}
}
