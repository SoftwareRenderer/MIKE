package store

import (
	"bytes"
	"encoding/base64"
	"testing"
)

// The config table holds one value per key: a write replaces what was there rather than adding a second
// row, an absent key answers an error rather than the empty string a caller could mistake for a stored
// blank, and a stored blank reads back blank.
func TestConfigValuesAreOnePerKey(t *testing.T) {
	s := testStore(t)

	if err := s.SetConfigValue("only_key", "first"); err != nil {
		t.Fatalf("set config: %v", err)
	}
	if err := s.SetConfigValue("only_key", "second"); err != nil {
		t.Fatalf("re-set config: %v", err)
	}
	if err := s.SetConfigValue("blank_key", ""); err != nil {
		t.Fatalf("set the blank: %v", err)
	}

	for _, tc := range []struct {
		name string
		key  string
		want string
	}{
		{"a key written twice keeps the last value", "only_key", "second"},
		{"a value stored empty reads back empty, not absent", "blank_key", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.GetConfigValue(tc.key)
			if err != nil {
				t.Fatalf("get %s: %v", tc.key, err)
			}
			if got != tc.want {
				t.Errorf("%s = %q, want %q", tc.key, got, tc.want)
			}
		})
	}

	t.Run("a key with no row answers an error", func(t *testing.T) {
		if _, err := s.GetConfigValue("no_such_key"); err == nil {
			t.Fatal("an absent key read back as a value, which a caller cannot tell from a stored blank")
		}
	})
}

// The salt is the KDF input every stored secret was sealed under, so every read must answer the bytes the
// row holds: a second read that minted a fresh salt would leave what the first one encrypted unreadable.
func TestInstallationSaltIsStable(t *testing.T) {
	s := testStore(t)

	first, err := s.InstallationSalt()
	if err != nil {
		t.Fatalf("first salt read: %v", err)
	}
	if len(first) != installationSaltBytes {
		t.Fatalf("first salt is %d bytes, want %d", len(first), installationSaltBytes)
	}
	wantStored := base64.StdEncoding.EncodeToString(first)

	second, err := s.InstallationSalt()
	if err != nil {
		t.Fatalf("second salt read: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Errorf("the second read minted a fresh salt: got %x, want %x", second, first)
	}

	stored, err := s.GetConfigValue(installationSaltKey)
	if err != nil {
		t.Fatalf("read the stored salt: %v", err)
	}
	if stored != wantStored {
		t.Errorf("the row holds %q after a second read, want %q", stored, wantStored)
	}
}

// A seed is INSERT OR IGNORE, never INSERT OR REPLACE: a re-seed must leave a stored value in place. For
// a default that value is the operator's own setting; for the salt it is the only one that opens what the
// first boot encrypted.
func TestConfigSeedingNeverReplacesAStoredValue(t *testing.T) {
	s := testStore(t)

	if err := s.insertConfigIfAbsent("seed_key", "first"); err != nil {
		t.Fatalf("seed an absent key: %v", err)
	}
	if err := s.insertConfigIfAbsent("seed_key", "second"); err != nil {
		t.Fatalf("re-seed a present key: %v", err)
	}
	if got := mustGetConfig(t, s, "seed_key"); got != "first" {
		t.Errorf("seed_key = %q after a re-seed, want %q", got, "first")
	}

	defaults := []string{"providers", "worker_provider", "worker_model", "utility_provider", "utility_model"}
	stored, err := s.GetConfigValues(defaults...)
	if err != nil {
		t.Fatalf("read the defaults: %v", err)
	}
	for _, key := range defaults {
		if _, ok := stored[key]; !ok {
			t.Errorf("%s has no row on a fresh store, so defaults seeding did not land", key)
		}
	}

	if err := s.SetConfigValue("worker_model", "operator's pick"); err != nil {
		t.Fatalf("set the worker model: %v", err)
	}
	if err := s.initConfigDefaults(); err != nil {
		t.Fatalf("re-seed the defaults: %v", err)
	}
	if got := mustGetConfig(t, s, "worker_model"); got != "operator's pick" {
		t.Errorf("worker_model = %q after a second seeding, want the value the operator stored", got)
	}

	// A row holding nothing still counts as present, so the seed runs against it. REPLACE would put a
	// fresh random salt in a row that already exists; IGNORE must leave it as stored.
	if err := s.SetConfigValue(installationSaltKey, ""); err != nil {
		t.Fatalf("store a blank salt row: %v", err)
	}
	if _, err := s.InstallationSalt(); err != nil {
		t.Fatalf("seed the salt against a blank row: %v", err)
	}
	if got := mustGetConfig(t, s, installationSaltKey); got != "" {
		t.Errorf("the salt row = %q after a seed, want it left as stored", got)
	}
}

func mustGetConfig(t *testing.T, s *Store, key string) string {
	t.Helper()
	value, err := s.GetConfigValue(key)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return value
}
