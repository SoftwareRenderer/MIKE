package crypto

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// testBox derives one shared Box; the KDF is expensive, so a test that needs its own
// says why.
func testBox(t *testing.T) *Box {
	t.Helper()
	box, err := New("test-passphrase", []byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return box
}

const (
	purpose = "provider"
	record  = "7"
)

func TestRoundTrip(t *testing.T) {
	box := testBox(t)
	sealed, err := box.Encrypt(purpose, record, "sk-secret-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if _, err := base64.StdEncoding.DecodeString(sealed); err != nil {
		t.Errorf("stored form is not bare base64 — no marker, no prefix: %q (%v)", sealed, err)
	}
	if strings.Contains(sealed, "sk-secret") {
		t.Error("the plaintext appears in the stored form")
	}
	if !box.Opens(purpose, record, sealed) {
		t.Error("Opens disagrees with Decrypt")
	}
	got, err := box.Decrypt(purpose, record, sealed)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if got != "sk-secret-value" {
		t.Errorf("Decrypt = %q, want the original", got)
	}
}

func TestTwoSealsOfOneValueDiffer(t *testing.T) {
	// Encrypt draws a fresh nonce, so two identical secrets never share a row.
	box := testBox(t)
	a, err := box.Encrypt(purpose, record, "same")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	b, err := box.Encrypt(purpose, record, "same")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if a == b {
		t.Error("two seals of one value are byte-identical: no per-value nonce")
	}
}

func TestEmptyValueIsNoSecret(t *testing.T) {
	box := testBox(t)
	sealed, err := box.Encrypt(purpose, record, "")
	if err != nil || sealed != "" {
		t.Errorf("Encrypt(\"\") = %q, %v; want empty, no error", sealed, err)
	}
	got, err := box.Decrypt(purpose, record, "")
	if err != nil || got != "" {
		t.Errorf("Decrypt(\"\") = %q, %v; want empty, no error", got, err)
	}
}

func TestRecordIdentityIsBoundIn(t *testing.T) {
	box := testBox(t)
	sealed, err := box.Encrypt(purpose, record, "sk-secret-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	for _, tc := range []struct{ name, purpose, record string }{
		{"another provider", purpose, "8"},
		{"another kind of secret", "extension-config", record},
	} {
		if _, err := box.Decrypt(tc.purpose, tc.record, sealed); !errors.Is(err, ErrNotAuthentic) {
			t.Errorf("%s: Decrypt err = %v, want ErrNotAuthentic", tc.name, err)
		}
	}
}

// TestIdentityFieldsDoNotCollide: the separator is the only thing telling these two spellings of one identity apart
func TestIdentityFieldsDoNotCollide(t *testing.T) {
	box := testBox(t)
	sealed, err := box.Encrypt("ab", "c", "x")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if _, err := box.Decrypt("a", "bc", sealed); !errors.Is(err, ErrNotAuthentic) {
		t.Errorf(`("a","bc") opened a record sealed for ("ab","c"): err = %v`, err)
	}
}

// A value that claims the format and does not authenticate is refused whichever way
// it got there.
func TestDecryptRefusesBytesThatDoNotAuthenticate(t *testing.T) {
	box := testBox(t)
	sealed, err := box.Encrypt(purpose, record, "sk-secret-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"a tampered seal", sealed[:len(sealed)-2] + "AA"},
		{"a plain value long enough to look like a record", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 40)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := box.Decrypt(purpose, record, tc.value); !errors.Is(err, ErrNotAuthentic) {
				t.Errorf("Decrypt err = %v, want ErrNotAuthentic", err)
			}
		})
	}
}

func TestNotARecord(t *testing.T) {
	box := testBox(t)
	// Nothing names the format, so shape decides: outside base64, or shorter than a nonce
	// and a tag, a value was never a record.
	for _, v := range []string{
		"sk-plain-old-key", "not base64 at all!", "AAA=", base64.StdEncoding.EncodeToString([]byte("short")),
	} {
		if _, err := box.Decrypt(purpose, record, v); !errors.Is(err, ErrNotRecord) {
			t.Errorf("Decrypt(%q) err = %v, want ErrNotRecord", v, err)
		}
	}
	if box.Opens(purpose, record, "sk-plain-old-key") {
		t.Error("Opens answered true for plain text")
	}
	sealed, err := box.Encrypt(purpose, record, "sk-secret-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if box.Opens(purpose, "8", sealed) || box.Opens("extension-config", record, sealed) {
		t.Error("Opens answered true for a record sealed under another identity")
	}
}

func TestAnotherSaltIsAnotherKey(t *testing.T) {
	a, err := New("same-passphrase", []byte("salt-one-abcdefg"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	b, err := New("same-passphrase", []byte("salt-two-abcdefg"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sealed, err := a.Encrypt(purpose, record, "x")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if _, err := b.Decrypt(purpose, record, sealed); !errors.Is(err, ErrNotAuthentic) {
		t.Errorf("a different installation salt opened the record: err = %v", err)
	}
}

func TestDerivationHappensOncePerBox(t *testing.T) {
	before := Derivations()
	box := testBox(t)
	for range 200 {
		sealed, err := box.Encrypt(purpose, record, "sk-secret-value")
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		if _, err := box.Decrypt(purpose, record, sealed); err != nil {
			t.Fatalf("Decrypt: %v", err)
		}
	}
	if got := Derivations() - before; got != 1 {
		t.Errorf("%d derivations for one New and 200 seals, want exactly 1", got)
	}
}

func TestNewRefusesUselessInput(t *testing.T) {
	if _, err := New("", []byte("0123456789abcdef")); err == nil {
		t.Error("an empty passphrase derived a key")
	}
	if _, err := New("passphrase", []byte("short")); err == nil {
		t.Error("a short salt derived a key")
	}
}
