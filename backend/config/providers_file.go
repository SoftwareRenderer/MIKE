package config

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"mike/backend/crypto"
	"mike/backend/types"
)

// The operator's provider file is a second source for the provider list, read once at boot and never
// again: its rows answer every provider read path in place of the `providers` config row, which is neither
// read nor written while the file exists. Settings shows the list and writes nothing.
// docs/configuration.md → Operator-supplied provider file.

// EnvProvidersFile is the variable twin of --providers-file. backend/startup holds the copy the ladder
// reads; startup.TestEnvNamesMatchTheirOwners holds the two together, because this one is the sentence a
// refusal prints.
const EnvProvidersFile = "MIKE_PROVIDERS_FILE"

// EnvProviderKeyPrefix is the family a row's api_key_env must name. A provider key's only home is the
// operator's environment: never this file, never the database, never the wire. backend/startup captures the
// family once and passes the map to the loader, so nothing here reads a variable.
const EnvProviderKeyPrefix = "MIKE_PROVIDER_KEY_"

// maxProviderFileBytes bounds the file before a byte of it is parsed. The file is text an operator wrote
// by hand, so the bound costs nothing and stops a generated file deciding how much memory the boot spends.
const maxProviderFileBytes = 1 << 20

// ErrProvidersLocked is the refusal every surface the file freezes answers with. It names how the file is
// chosen rather than where it lives — a host path is the operator's to know — and says what stays writable.
var ErrProvidersLocked = fmt.Errorf(
	"the provider list is owned by the operator's providers file (--providers-file or %s): a provider cannot be "+
		"added, edited, removed, fetched from or tested from Settings, and a run dials only the endpoints that file "+
		"lists, while the default chat and utility model pair stays yours to choose", EnvProvidersFile)

// ProviderFile is the operator's provider list as this process read it: ids assigned, limits clamped, and
// every key sealed with the box so the read paths that open a stored key open a file key too. It is never
// re-read, which is what keeps write access to the file from flipping the lock or swapping the list on a
// live server.
type ProviderFile struct {
	providers []types.Provider
	// canonical is the list as the config row would hold it. A save is accepted only when it restates
	// these bytes, so the comparison has one source rather than a marshal per save.
	canonical string
	defaults  providerFileDefaults
}

// providerFileDefaults is the pair the file may seed. An empty half means the file said nothing about it,
// which leaves the stored row — and a person's own choice — to answer.
type providerFileDefaults struct {
	workerProvider  string
	workerModel     string
	utilityProvider string
	utilityModel    string
}

// Providers returns a copy, so a caller patching a model cannot reach the list behind it.
func (pf *ProviderFile) Providers() []types.Provider { return copyProviders(pf.providers) }

// DefaultPair is the pair the file seeds for one kind, "worker" or "utility", as the canonical references
// the config rows hold: the provider's id as a string and the model's name. Empty answers mean the file
// named nothing, so the stored row decides.
func (pf *ProviderFile) DefaultPair(kind string) (providerRef, model string) {
	switch kind {
	case "worker":
		return pf.defaults.workerProvider, pf.defaults.workerModel
	case "utility":
		return pf.defaults.utilityProvider, pf.defaults.utilityModel
	}
	return "", ""
}

// offers reports whether a stored pair still names something this file offers: the reference matches a row
// by id, URL or name, and that row carries the model.
func (pf *ProviderFile) offers(providerRef, model string) bool {
	p := findProviderFileRowByRef(providerRef, pf.providers)
	return p != nil && model != "" && slices.ContainsFunc(p.Models, func(m types.ModelConfig) bool { return m.Name == model })
}

// matches reports whether a normalized save restates the file's list. Only the mask placeholder and an
// omitted field normalize to the file's own seal, so a key the file does not carry, a cleared one, a renamed
// provider or an added model all read as a change the lock refuses. A list that will not marshal is a
// change too: the save is refused, never half-applied.
func (pf *ProviderFile) matches(saved []types.Provider) bool {
	mine, err := json.Marshal(saved)
	return err == nil && string(mine) == pf.canonical
}

// rowForURL finds the row listing serverURL. The trailing slash is not part of a provider's identity.
func (pf *ProviderFile) rowForURL(serverURL string) *types.Provider {
	want := strings.TrimRight(serverURL, "/")
	for i := range pf.providers {
		if strings.TrimRight(pf.providers[i].URL, "/") == want {
			return &pf.providers[i]
		}
	}
	return nil
}

// hasKeyFor reports whether the row listing serverURL carries a key. A listed endpoint with no key is a
// provider that needs none, which is a different answer from a key this process cannot open.
func (pf *ProviderFile) hasKeyFor(serverURL string) bool {
	p := pf.rowForURL(serverURL)
	return p != nil && p.APIKeyValue() != ""
}

// allows reports whether model traffic may dial serverURL: a row the file lists, or an agent URL — an
// agent provider is discovered from the extension registry, which this file says nothing about.
func (pf *ProviderFile) allows(serverURL string) bool {
	return types.IsAgentURL(serverURL) || pf.rowForURL(serverURL) != nil
}

// providerFileDoc is the file's object shape. The array shape is the same document with only the list in
// it, decoded as rows straight into []jsontext.Value.
type providerFileDoc struct {
	Providers       []jsontext.Value `json:"providers"`
	WorkerProvider  string           `json:"worker_provider"`
	WorkerModel     string           `json:"worker_model"`
	UtilityProvider string           `json:"utility_provider"`
	UtilityModel    string           `json:"utility_model"`
}

// providerFileKeys is the half of a row this package decides alone: the key field that is refused by name
// and the environment variable that replaces it. The row's other fields decode through types.Provider, so
// their shape is stated once, there.
type providerFileKeys struct {
	APIKey    jsontext.Value `json:"api_key"`
	APIKeyEnv string         `json:"api_key_env"`
}

// LoadProviderFile reads the operator's provider list. An absent file at the default location answers
// (nil, nil): the provider settings are open. A file the operator named by flag or variable that cannot be
// opened, or that is not a provider list, stops the boot naming the path — a deployment whose named file
// is a missing mount must not come up unlocked.
//
// providerKeys is the MIKE_PROVIDER_KEY_* family as startup captured it; the box seals each key, so a file
// key is indistinguishable from a stored one to everything downstream.
func LoadProviderFile(path string, named bool, box *crypto.Box, providerKeys map[string]string) (*ProviderFile, error) {
	raw, absent, err := readProviderFile(path, named)
	if err != nil || absent {
		return nil, err
	}
	doc, err := parseProviderFileDoc(raw, path)
	if err != nil {
		return nil, err
	}
	if len(doc.Providers) == 0 {
		return nil, fmt.Errorf("providers file %s lists no provider: with it present nothing would run, so delete it to leave the settings open or list the providers", path)
	}
	providers, err := loadProviderFileRows(doc.Providers, path, box, providerKeys)
	if err != nil {
		return nil, err
	}
	// The same screens a save passes, so a file that would be refused on write is refused at boot.
	for _, validate := range []func([]types.Provider) error{
		validateModelSampling, validateProviderPricing, validateProviderInterface,
	} {
		if err := validate(providers); err != nil {
			return nil, fmt.Errorf("providers file %s: %w", path, err)
		}
	}
	canonical, err := json.Marshal(providers)
	if err != nil {
		return nil, fmt.Errorf("providers file %s: %w", path, err)
	}
	defaults, err := resolveProviderFileDefaults(doc, providers, path)
	if err != nil {
		return nil, err
	}
	return &ProviderFile{providers: providers, canonical: string(canonical), defaults: defaults}, nil
}

// readProviderFile returns the file's bytes, or absent=true when the default location holds nothing. A
// named file that is not there is an error, never an absence: the operator asked for it by name.
func readProviderFile(path string, named bool) (raw []byte, absent bool, err error) {
	info, statErr := os.Stat(path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) && !named {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("providers file %s: %w", path, statErr)
	}
	// A regular file only: a FIFO where the operator meant a list would hold the boot open.
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("providers file %s is not a regular file", path)
	}
	if info.Size() > maxProviderFileBytes {
		return nil, false, fmt.Errorf("providers file %s is %d bytes, over the %d byte a hand-written list needs", path, info.Size(), maxProviderFileBytes)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("providers file %s: %w", path, err)
	}
	return body, false, nil
}

// parseProviderFileDoc accepts the object shape and the bare array, and refuses a top-level key it does not
// read: a misspelt key such as "provider" would otherwise mean an empty list, with nothing to say why.
func parseProviderFileDoc(raw []byte, path string) (*providerFileDoc, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("providers file %s is empty", path)
	}
	if strings.HasPrefix(trimmed, "[") {
		var rows []jsontext.Value
		if err := json.Unmarshal([]byte(trimmed), &rows); err != nil {
			return nil, fmt.Errorf("providers file %s: %w", path, err)
		}
		return &providerFileDoc{Providers: rows}, nil
	}
	var keys map[string]jsontext.Value
	if err := json.Unmarshal([]byte(trimmed), &keys); err != nil {
		return nil, fmt.Errorf("providers file %s: %w", path, err)
	}
	for _, k := range []string{"providers", "worker_provider", "worker_model", "utility_provider", "utility_model"} {
		delete(keys, k)
	}
	for k := range keys {
		return nil, fmt.Errorf("providers file %s has an unknown key %q: the keys are providers, worker_provider, worker_model, utility_provider and utility_model", path, k)
	}
	var doc providerFileDoc
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return nil, fmt.Errorf("providers file %s: %w", path, err)
	}
	return &doc, nil
}

// loadProviderFileRows turns the file's rows into providers the rest of the package already understands.
// The key half is kept aside until the ids are assigned, because a key is sealed under its provider's id.
func loadProviderFileRows(rows []jsontext.Value, path string, box *crypto.Box, providerKeys map[string]string) ([]types.Provider, error) {
	providers := make([]types.Provider, 0, len(rows))
	keyEnvs := make([]string, len(rows))
	seenURL := make(map[string]bool, len(rows))
	for i, row := range rows {
		var p types.Provider
		if err := json.Unmarshal(row, &p); err != nil {
			return nil, fmt.Errorf("providers file %s: provider %d: %w", path, i+1, err)
		}
		keys, err := decodeProviderFileKeys(row, path, i)
		if err != nil {
			return nil, err
		}
		if err := validateProviderFileRow(p, path, i); err != nil {
			return nil, err
		}
		key := strings.TrimRight(p.URL, "/")
		if seenURL[key] {
			return nil, fmt.Errorf("providers file %s: provider %d repeats the URL %s: two rows for one endpoint decide which key it gets", path, i+1, p.URL)
		}
		seenURL[key] = true
		p.DisplayName = ""
		clampProviderLimits(&p)
		providers = append(providers, p)
		keyEnvs[i] = keys.APIKeyEnv
	}
	assignProviderIDs(providers)
	for i := range providers {
		if keyEnvs[i] == "" {
			continue
		}
		plain, err := providerFileKeySecret(keyEnvs[i], providers[i], path, i, providerKeys)
		if err != nil {
			return nil, err
		}
		if box == nil {
			return nil, fmt.Errorf("providers file %s: provider %d has a key and this process has no encryption box to seal it with", path, i+1)
		}
		sealed, err := box.Encrypt(providerKeyPurpose, strconv.Itoa(providers[i].ID), plain)
		if err != nil {
			return nil, fmt.Errorf("providers file %s: provider %d: sealing its key: %w", path, i+1, err)
		}
		providers[i].APIKey = &sealed
	}
	return providers, nil
}

// decodeProviderFileKeys reads the key half of one row. It never returns a key value: the refused field's
// presence is enough to refuse it, and what an error says about it must not be its bytes.
func decodeProviderFileKeys(row jsontext.Value, path string, i int) (providerFileKeys, error) {
	var keys providerFileKeys
	if err := json.Unmarshal(row, &keys); err != nil {
		return keys, fmt.Errorf("providers file %s: provider %d: %w", path, i+1, err)
	}
	if len(keys.APIKey) > 0 && string(keys.APIKey) != "null" {
		return keys, fmt.Errorf("providers file %s: provider %d carries api_key, which is refused: a key lives in the environment and the row names it with api_key_env", path, i+1)
	}
	return keys, nil
}

// providerFileKeySecret resolves the variable a row names. An empty value is refused rather than read as
// unset: the operator named that variable, so an empty one is the mistake, not an absence.
func providerFileKeySecret(name string, p types.Provider, path string, i int, providerKeys map[string]string) (string, error) {
	if !strings.HasPrefix(name, EnvProviderKeyPrefix) || !isProviderKeyEnvName(strings.TrimPrefix(name, EnvProviderKeyPrefix)) {
		return "", fmt.Errorf("providers file %s: provider %d (%s) names api_key_env %q: it must be one of the %s family, spelled in full", path, i+1, p.URL, name, EnvProviderKeyPrefix+"NAME")
	}
	value, ok := providerKeys[name]
	if !ok {
		return "", fmt.Errorf("providers file %s: provider %d (%s) reads its key from %s, which is not set", path, i+1, p.URL, name)
	}
	if value == "" {
		return "", fmt.Errorf("providers file %s: provider %d (%s) reads its key from %s, which is set but empty", path, i+1, p.URL, name)
	}
	return value, nil
}

// isProviderKeyEnvName reports whether the family's own half is a variable name, so api_key_env cannot name
// the family's prefix alone.
func isProviderKeyEnvName(suffix string) bool {
	if suffix == "" {
		return false
	}
	for _, r := range suffix {
		if r != '_' && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// validateProviderFileRow refuses the rows that cannot answer anything, which is how a typo in a row's most
// important field is heard about at boot rather than in a failed task.
func validateProviderFileRow(p types.Provider, path string, i int) error {
	if p.IsAgent() || types.IsAgentURL(p.URL) {
		return fmt.Errorf("providers file %s: provider %d is an agent provider: those are discovered from the enabled agent extensions and this file cannot contribute one", path, i+1)
	}
	if err := validateProviderFileURL(p.URL); err != nil {
		return fmt.Errorf("providers file %s: provider %d: %w", path, i+1, err)
	}
	if len(p.Models) == 0 {
		return fmt.Errorf("providers file %s: provider %d lists no model: with the settings frozen a provider nobody can add a model to answers nothing", path, i+1)
	}
	return nil
}

// validateProviderFileURL requires the endpoint a run would actually dial: a scheme, a host, and one of the
// two transports an OpenAI-compatible server answers on.
func validateProviderFileURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("no url")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("url %q does not parse: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url %q must be http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("url %q names no host", raw)
	}
	return nil
}

// resolveProviderFileDefaults canonicalizes the pair the file seeds, so the rows it writes are the ones the
// browser and ResolveProvider already read: the provider's id as a string, and the model's name.
func resolveProviderFileDefaults(doc *providerFileDoc, providers []types.Provider, path string) (providerFileDefaults, error) {
	workerRef, workerModel, err := resolveProviderFilePair("worker", doc.WorkerProvider, doc.WorkerModel, providers, path)
	if err != nil {
		return providerFileDefaults{}, err
	}
	utilityRef, utilityModel, err := resolveProviderFilePair("utility", doc.UtilityProvider, doc.UtilityModel, providers, path)
	if err != nil {
		return providerFileDefaults{}, err
	}
	return providerFileDefaults{
		workerProvider: workerRef, workerModel: workerModel,
		utilityProvider: utilityRef, utilityModel: utilityModel,
	}, nil
}

// resolveProviderFilePair resolves one seeded pair against the file's own list. Nothing seeded may name
// something the file does not offer: the file states the whole set, so half a pair, an unknown provider or
// a model the named provider does not carry is a typo the operator can correct, not a board that runs on
// nothing.
func resolveProviderFilePair(kind, ref, model string, providers []types.Provider, path string) (string, string, error) {
	if ref == "" && model == "" {
		return "", "", nil
	}
	if ref == "" {
		return "", "", fmt.Errorf("providers file %s: %s_model is given without %s_provider", path, kind, kind)
	}
	if model == "" {
		return "", "", fmt.Errorf("providers file %s: %s_provider is given without %s_model", path, kind, kind)
	}
	p, err := findProviderFileRow(ref, providers, kind, path)
	if err != nil {
		return "", "", err
	}
	if !slices.ContainsFunc(p.Models, func(m types.ModelConfig) bool { return m.Name == model }) {
		return "", "", fmt.Errorf("providers file %s: %s_model %q is not a model of provider %q", path, kind, model, ref)
	}
	return strconv.Itoa(p.ID), model, nil
}

// findProviderFileRow matches the reference an operator typed against the list, and refuses one that names
// nothing.
func findProviderFileRow(ref string, providers []types.Provider, kind, path string) (*types.Provider, error) {
	if p := findProviderFileRowByRef(ref, providers); p != nil {
		return p, nil
	}
	return nil, fmt.Errorf("providers file %s: %s_provider %q names no provider in the file", path, kind, ref)
}

// findProviderFileRowByRef is the one matching rule a provider reference uses: the id as a string, the URL
// without its trailing slash, or the row's name.
func findProviderFileRowByRef(ref string, providers []types.Provider) *types.Provider {
	if ref == "" {
		return nil
	}
	for i := range providers {
		p := &providers[i]
		if strconv.Itoa(p.ID) == ref || strings.TrimRight(p.URL, "/") == strings.TrimRight(ref, "/") || p.Name == ref {
			return p
		}
	}
	return nil
}
