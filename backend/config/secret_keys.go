package config

import (
	"encoding/json/v2"
	"strconv"
	"strings"

	"mike/backend/types"
	"mike/pkg/logging"
)

// A provider's API key is stored sealed, shown masked, and opened only on the way out to that
// provider. These are the three readings; mcp.go is the same shape for the MCP registry's headers.

// storedAPIKey is the stored key of the provider whose URL matches serverURL, plus the record identity
// it was sealed under, or "" for none. A trailing slash is ignored on both sides.
func storedAPIKey(providers []types.Provider, serverURL string) (sealed, record string) {
	serverURL = strings.TrimRight(serverURL, "/")
	for _, p := range providers {
		if strings.TrimRight(p.URL, "/") == serverURL {
			if v := p.APIKeyValue(); v != "" {
				return v, strconv.Itoa(p.ID)
			}
			return "", ""
		}
	}
	return "", ""
}

// maskedAPIKey stands in for a stored key in a response. The browser omits it from what it sends back,
// and one that comes back reads as "unchanged".
const maskedAPIKey = types.MaskedSecret

// providerKeyPurpose is the record kind a provider API key is sealed under, so a value from an
// extension or another provider cannot open here.
const providerKeyPurpose = "provider"

// maskAPIKeys masks the providers that hold a stored key. That list comes from the row, not from the
// list being masked, which may be the keyless config view.
func maskAPIKeys(providers []types.Provider, storedKeys map[int]string) {
	for i := range providers {
		if _, ok := storedKeys[providers[i].ID]; ok {
			masked := maskedAPIKey
			providers[i].APIKey = &masked
		}
	}
}

// storedKeysByProviderID maps provider id to its stored secret, so a response can say a key is set
// without carrying it and a write can keep a key the payload did not repeat.
func (cs *ConfigStore) storedKeysByProviderID() (map[int]string, error) {
	snap, err := cs.snapshot()
	if err != nil {
		return nil, err
	}
	out := make(map[int]string, len(snap.providers))
	for _, p := range snap.providers {
		if v := p.APIKeyValue(); v != "" {
			out[p.ID] = v
		}
	}
	return out, nil
}

// ProviderAPIKey is the key stored for a provider URL, or "" when no provider matches or none is
// set. It is one of the two places a stored key is opened.
func (cs *ConfigStore) ProviderAPIKey(serverURL string) string {
	sealed, record := cs.sealedKeyFor(serverURL)
	if sealed == "" || cs.box == nil {
		return ""
	}
	plain, err := cs.box.Decrypt(providerKeyPurpose, record, sealed)
	if err != nil {
		// An unreadable key is no key: the run continues as if none were set, and Settings is where a
		// person types it again.
		logging.For(logging.LLM).Warnf("provider API key for %s did not open: %s", serverURL, err)
		return ""
	}
	return plain
}

// sealedKeyFor is the stored key for a provider URL and the record it was sealed under.
func (cs *ConfigStore) sealedKeyFor(serverURL string) (sealed, record string) {
	snap, err := cs.snapshot()
	if err != nil {
		return "", ""
	}
	return storedAPIKey(snap.providers, serverURL)
}

// ProvidersWithUnreadableKeys names the providers whose stored secret this build cannot open. Startup
// says it once, so a run with no key is not silent.
func (cs *ConfigStore) ProvidersWithUnreadableKeys() []string {
	providers, err := cs.storedProviders()
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range providers {
		v := p.APIKeyValue()
		if v == "" {
			continue
		}
		if cs.box == nil || !cs.box.Opens(providerKeyPurpose, strconv.Itoa(p.ID), v) {
			out = append(out, p.Name)
		}
	}
	return out
}

// ProvidersWithKeysTheFileIgnores names the providers whose stored key the operator's file leaves unused:
// an endpoint the file does not list, or one it lists without a key of its own. While the file is in force
// a stored key is not read, so a run reaching that provider with no key would otherwise be silent about it.
// Startup says it once, beside ProvidersWithUnreadableKeys.
func (cs *ConfigStore) ProvidersWithKeysTheFileIgnores() []string {
	if cs.providerFile == nil {
		return nil
	}
	stored, err := cs.storedRowProviders()
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range stored {
		if p.APIKeyValue() == "" {
			continue
		}
		if cs.providerFile.allows(p.URL) && cs.providerFile.hasKeyFor(p.URL) {
			continue
		}
		out = append(out, p.Name)
	}
	return out
}

// storedRowProviders is the `providers` row itself, which storedProviders replaces with the file's list
// while a file is in force. Only a read that must see what the person stored before the lock goes here.
func (cs *ConfigStore) storedRowProviders() ([]types.Provider, error) {
	raw, err := cs.db.ConfigValue("providers")
	if err != nil {
		return nil, err
	}
	providers := make([]types.Provider, 0)
	if raw == "" {
		return providers, nil
	}
	if err := json.Unmarshal([]byte(raw), &providers); err != nil {
		return nil, err
	}
	return providers, nil
}

// ResolveAPIKey returns the API key an outbound call uses: the provided one, or the stored key when
// the client sends the masked placeholder or nothing. It is the second of the two places a stored key
// is opened; the other is `ProviderAPIKey()`.
func (cs *ConfigStore) ResolveAPIKey(serverURL string, providedKey string) string {
	if providedKey != "" && providedKey != maskedAPIKey {
		return providedKey
	}
	return cs.ProviderAPIKey(serverURL)
}
