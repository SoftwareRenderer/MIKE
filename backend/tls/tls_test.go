package tls

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"mike/pkg/logging"
)

// --- helpers ---------------------------------------------------------------

func mustParseCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read %s: %v", path, err)
	}
	cert, err := parseCertificatePEM(pemBytes)
	if err != nil {
		t.Fatalf("failed to parse %s: %v", path, err)
	}
	return cert
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read %s: %v", path, err)
	}
	return content
}

// leafSANsMatch is the file-based entry point to sanNamesMatch for tests that
// drive the re-issue decision from a certificate on disk. Production only ever
// compares a leaf it has already loaded, so this wrapper — which reports false
// for a missing or unparseable certificate instead of failing the test — lives
// here rather than in tls.go.
func leafSANsMatch(certPath string, dnsNames []string, ips []net.IP) bool {
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	leaf, err := parseCertificatePEM(pemBytes)
	if err != nil {
		return false
	}
	return sanNamesMatch(leaf, dnsNames, ips)
}

func hasString(xs []string, want string) bool {
	return slices.Contains(xs, want)
}

func hasIP(xs []net.IP, want string) bool {
	for _, x := range xs {
		if x.String() == want {
			return true
		}
	}
	return false
}

// --- LoadWithCert ----------------------------------------------------------

func TestLoadWithCert_DefaultAutoGenerate(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := LoadWithCert(dataDir, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}

	expectedCert := filepath.Join(dataDir, "tls", "mike.crt")
	if cfg.CertFile != expectedCert {
		t.Errorf("expected cert file %s, got %s", expectedCert, cfg.CertFile)
	}
	expectedKey := filepath.Join(dataDir, "tls", "mike.key")
	if cfg.KeyFile != expectedKey {
		t.Errorf("expected key file %s, got %s", expectedKey, cfg.KeyFile)
	}
	expectedCA := filepath.Join(dataDir, "tls", "mike-ca.crt")
	if cfg.CAFile != expectedCA {
		t.Errorf("expected CA file %s, got %s", expectedCA, cfg.CAFile)
	}

	for _, path := range []string{cfg.CertFile, cfg.KeyFile, cfg.CAFile, filepath.Join(dataDir, "tls", "mike-ca.key")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to exist: %v", path, err)
		}
	}
}

func TestLoadWithCert_UserProvided(t *testing.T) {
	dir := t.TempDir()
	// A real pair: LoadWithCert has to be able to serve what it accepts.
	auto, err := LoadWithCert(t.TempDir(), "", "")
	if err != nil {
		t.Fatalf("generate a pair to serve: %v", err)
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	for _, pair := range [][2]string{{auto.CertFile, certPath}, {auto.KeyFile, keyPath}} {
		content, err := os.ReadFile(pair[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pair[1], content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := LoadWithCert(t.TempDir(), certPath, keyPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	if cfg.CertFile != certPath {
		t.Errorf("expected cert file %s, got %s", certPath, cfg.CertFile)
	}
	if cfg.KeyFile != keyPath {
		t.Errorf("expected key file %s, got %s", keyPath, cfg.KeyFile)
	}
	// A user-supplied certificate has no CA of ours attached.
	if cfg.CAFile != "" {
		t.Errorf("expected empty CAFile for user-provided cert, got %s", cfg.CAFile)
	}
}

// An operator's pair is served only if it can be served: a path that names nothing, or a certificate and
// key that were never issued together, stops the boot. The two halves that do not belong together pass
// os.Stat and would only fail mid-handshake, so the refusal names every spelling that could have set them.
func TestLoadWithCert_RefusesAnOperatorPairItCannotServe(t *testing.T) {
	one, err := LoadWithCert(t.TempDir(), "", "")
	if err != nil {
		t.Fatalf("first pair: %v", err)
	}
	two, err := LoadWithCert(t.TempDir(), "", "")
	if err != nil {
		t.Fatalf("second pair: %v", err)
	}

	for _, tc := range []struct {
		name  string
		cert  string
		key   string
		wants []string
	}{
		{
			name:  "a certificate and key that do not belong together",
			cert:  one.CertFile,
			key:   two.KeyFile,
			wants: []string{"--tls-cert", "--tls-key", EnvTLSCert, EnvTLSKey},
		},
		{
			name:  "no certificate at the path given",
			cert:  "/nonexistent/cert.pem",
			key:   one.KeyFile,
			wants: []string{"cert file not found", "/nonexistent/cert.pem"},
		},
		{
			name:  "no key at the path given",
			cert:  one.CertFile,
			key:   "/nonexistent/key.pem",
			wants: []string{"key file not found", "/nonexistent/key.pem"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadWithCert(t.TempDir(), tc.cert, tc.key)
			if err == nil {
				t.Fatalf("LoadWithCert served (%q, %q)", tc.cert, tc.key)
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal %q does not say %q", err, want)
				}
			}
		})
	}
}

func TestLoadWithCert_ReusesCAAndLeafAcrossCalls(t *testing.T) {
	dataDir := t.TempDir()

	if _, err := LoadWithCert(dataDir, "", ""); err != nil {
		t.Fatalf("first load: %v", err)
	}
	caBefore := mustParseCert(t, filepath.Join(dataDir, "tls", caCertName))
	leafBefore := mustParseCert(t, filepath.Join(dataDir, "tls", leafCertName))
	caKeyBefore := mustReadFile(t, filepath.Join(dataDir, "tls", caKeyName))

	if _, err := LoadWithCert(dataDir, "", ""); err != nil {
		t.Fatalf("second load: %v", err)
	}
	caAfter := mustParseCert(t, filepath.Join(dataDir, "tls", caCertName))
	leafAfter := mustParseCert(t, filepath.Join(dataDir, "tls", leafCertName))

	if caBefore.SerialNumber.Cmp(caAfter.SerialNumber) != 0 {
		t.Error("CA was replaced on second load — devices that imported it would stop trusting the server")
	}
	// The root comes back as a key as well as a certificate: a regenerated key behind the certificate
	// that is still on disk would fail to load on the boot after it.
	if !bytes.Equal(caKeyBefore, mustReadFile(t, filepath.Join(dataDir, "tls", caKeyName))) {
		t.Error("the CA key was rewritten although the root was kept")
	}
	if leafBefore.SerialNumber.Cmp(leafAfter.SerialNumber) != 0 {
		t.Error("leaf was re-issued on second load although the host names did not change")
	}
}

func TestLoadWithCert_RegeneratesLeafWhenNamesChange(t *testing.T) {
	dataDir := t.TempDir()

	if _, err := LoadWithCert(dataDir, "", ""); err != nil {
		t.Fatalf("first load: %v", err)
	}

	tlsDir := filepath.Join(dataDir, "tls")
	ca, err := ensureCA(tlsDir)
	if err != nil {
		t.Fatalf("ensureCA: %v", err)
	}
	caSerial := ca.cert.SerialNumber

	// A leaf issued for an outdated name set, as when the host loses its LAN IP.
	certPath := filepath.Join(tlsDir, leafCertName)
	keyPath := filepath.Join(tlsDir, leafKeyName)
	if err := generateLeaf(certPath, keyPath, ca, []string{"stale-host"}, nil); err != nil {
		t.Fatalf("generateLeaf: %v", err)
	}
	leafBefore := mustParseCert(t, certPath)

	cfg, err := LoadWithCert(dataDir, "", "")
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if cfg.CertFile != certPath {
		t.Errorf("unexpected cert path %s", cfg.CertFile)
	}

	leafAfter := mustParseCert(t, certPath)
	if leafAfter.SerialNumber.Cmp(leafBefore.SerialNumber) == 0 {
		t.Fatal("leaf was not re-issued after its names changed")
	}
	if hasString(leafAfter.DNSNames, "stale-host") {
		t.Error("re-issued leaf still carries the stale name")
	}
	if !hasString(leafAfter.DNSNames, "localhost") {
		t.Errorf("re-issued leaf is missing localhost; got %v", leafAfter.DNSNames)
	}

	// The CA must survive the re-issue untouched.
	caAfter := mustParseCert(t, filepath.Join(tlsDir, caCertName))
	if caAfter.SerialNumber.Cmp(caSerial) != 0 {
		t.Error("CA was replaced while re-issuing the leaf")
	}
	if err := leafAfter.CheckSignatureFrom(caAfter); err != nil {
		t.Errorf("re-issued leaf is not signed by the CA: %v", err)
	}
}

// signTestCA writes a self-signed CA pair with the given dates, which is how an expired root reaches
// the loader.
func signTestCA(t *testing.T, tlsDir string, notBefore, notAfter time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(0x1111),
		Subject:               pkix.Name{Organization: []string{certOrganization}, CommonName: caCommonName},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tlsDir, caCertName), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeKeyPEM(filepath.Join(tlsDir, caKeyName), key); err != nil {
		t.Fatal(err)
	}
}

// writeTestLeaf replaces the served leaf with one signed by the same CA, carrying today's names and
// the given dates, so only its dates can make the server replace it.
func writeTestLeaf(t *testing.T, dataDir string, notBefore, notAfter time.Time) {
	t.Helper()
	tlsDir := filepath.Join(dataDir, "tls")
	ca, err := loadCA(filepath.Join(tlsDir, caCertName), filepath.Join(tlsDir, caKeyName))
	if err != nil {
		t.Fatalf("load the CA to sign with: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dnsNames, ips := collectLeafNames()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(testLeafSerial),
		Subject:               pkix.Name{Organization: []string{certOrganization}, CommonName: leafCommonName},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tlsDir, leafCertName), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeKeyPEM(filepath.Join(tlsDir, leafKeyName), key); err != nil {
		t.Fatal(err)
	}
}

// testLeafSerial marks a leaf a test wrote, so "was it replaced?" is a serial comparison.
const testLeafSerial = 4242

// A leaf costs nothing to replace and no device remembers it, so expiry is settled quietly: the CA
// behind it comes through untouched and nothing is logged.
func TestLoadWithCert_ReplacesAnExpiringLeaf(t *testing.T) {
	cases := []struct {
		name     string
		notAfter time.Time
		replaced bool
	}{
		{"expired", time.Now().Add(-time.Hour), true},
		{"inside_the_renewal_window", time.Now().Add(leafRenewalWindow / 3), true},
		{"beyond_the_renewal_window", time.Now().Add(leafRenewalWindow * 2), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			if _, err := LoadWithCert(dataDir, "", ""); err != nil {
				t.Fatal(err)
			}
			caBefore := mustParseCert(t, filepath.Join(dataDir, "tls", caCertName))

			writeTestLeaf(t, dataDir, time.Now().Add(-2*time.Hour), tc.notAfter)

			buf, restore := logging.TestSink()
			defer restore()
			cfg, err := LoadWithCert(dataDir, "", "")
			if err != nil {
				t.Fatalf("reload: %v", err)
			}

			leaf := mustParseCert(t, cfg.CertFile)
			replaced := leaf.SerialNumber.Int64() != testLeafSerial
			if replaced != tc.replaced {
				t.Errorf("a leaf ending %s: replaced=%v, want %v", tc.notAfter.Format(time.RFC3339), replaced, tc.replaced)
			}
			if err := leaf.VerifyHostname("localhost"); err != nil {
				t.Errorf("the served leaf no longer covers localhost: %v", err)
			}
			if caAfter := mustParseCert(t, filepath.Join(dataDir, "tls", caCertName)); caAfter.SerialNumber.Cmp(caBefore.SerialNumber) != 0 {
				t.Error("the CA was replaced while re-issuing its leaf")
			}
			if _, logged := rotationLine(buf.String()); logged {
				t.Errorf("replacing a leaf announced a root rotation: %s", buf.String())
			}
		})
	}
}

// rotationLine finds the line that reports a replaced root and reports whether it is there.
func rotationLine(logged string) (string, bool) {
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, "replacing the local CA") {
			return line, true
		}
	}
	return "", false
}

// --- leaf ------------------------------------------------------------------

func TestLoadWithCert_LeafVerifiesAgainstCA(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := LoadWithCert(dataDir, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ca := mustParseCert(t, cfg.CAFile)
	leaf := mustParseCert(t, cfg.CertFile)

	if leaf.IsCA {
		t.Error("leaf certificate must not be a CA")
	}
	if leaf.Issuer.String() != ca.Subject.String() {
		t.Errorf("leaf issuer %q does not match CA subject %q", leaf.Issuer, ca.Subject)
	}
	if got := leaf.Subject.Organization; len(got) != 1 || got[0] != "MIKE" {
		t.Errorf("expected leaf organization [MIKE], got %v", got)
	}

	serverAuth := false
	for _, eku := range leaf.ExtKeyUsage {
		if eku == x509.ExtKeyUsageServerAuth {
			serverAuth = true
		}
	}
	if !serverAuth {
		t.Error("leaf is missing the ServerAuth extended key usage")
	}

	// The whole point of the CA: a device that imported mike-ca.crt trusts the leaf.
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:     roots,
		DNSName:   "localhost",
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Errorf("leaf does not verify against the CA for localhost: %v", err)
	}
}
