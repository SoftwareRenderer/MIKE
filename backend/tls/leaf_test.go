package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestGenerateLeaf(t *testing.T) {
	dir := t.TempDir()
	ca, err := ensureCA(dir)
	if err != nil {
		t.Fatalf("ensureCA: %v", err)
	}

	certPath := filepath.Join(dir, "mike.crt")
	keyPath := filepath.Join(dir, "mike.key")
	dnsNames := []string{"localhost", "myhost", "myhost.local"}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("192.168.1.20")}

	if err := generateLeaf(certPath, keyPath, ca, dnsNames, ips); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	certData, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("failed to read cert: %v", err)
	}
	if len(certData) == 0 {
		t.Error("cert file is empty")
	}
	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("failed to read key: %v", err)
	}
	if len(keyData) == 0 {
		t.Error("key file is empty")
	}

	if info, err := os.Stat(keyPath); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf("expected key file permissions 0600, got %o", info.Mode().Perm())
	}

	leaf := mustParseCert(t, certPath)
	if !sameNames(leaf.DNSNames, dnsNames) {
		t.Errorf("expected DNS names %v, got %v", dnsNames, leaf.DNSNames)
	}
	if !sameIPs(leaf.IPAddresses, ips) {
		t.Errorf("expected IPs %v, got %v", ips, leaf.IPAddresses)
	}
	if err := leaf.CheckSignatureFrom(ca.cert); err != nil {
		t.Errorf("leaf is not signed by the CA: %v", err)
	}
	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		t.Error("leaf is missing the digitalSignature key usage, which TLS needs from an ECDSA server certificate")
	}
	if leaf.KeyUsage&x509.KeyUsageKeyEncipherment != 0 {
		t.Error("leaf carries keyEncipherment, which only an RSA key transport uses")
	}
}

// The root ends up in device trust stores, so it must not be able to authorise anything but a leaf.
// Signing an intermediate is never refused; the constraint holds where the chain is checked.
func TestLocalCARejectsAChain(t *testing.T) {
	ca, err := ensureCA(t.TempDir())
	if err != nil {
		t.Fatalf("ensureCA: %v", err)
	}

	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	interDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:          big.NewInt(0x1234),
		Subject:               pkix.Name{CommonName: "an intermediate"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}, ca.cert, &interKey.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("the root refused to sign an intermediate at all: %v", err)
	}
	intermediate, err := x509.ParseCertificate(interDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	forgedDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:          big.NewInt(0x9999),
		Subject:               pkix.Name{CommonName: "a forged server"},
		DNSNames:              []string{"localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}, intermediate, &leafKey.PublicKey, interKey)
	if err != nil {
		t.Fatal(err)
	}
	forged, err := x509.ParseCertificate(forgedDER)
	if err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	intermediates := x509.NewCertPool()
	intermediates.AddCert(intermediate)

	if _, err := forged.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: "localhost"}); err == nil {
		t.Fatal("a certificate two links under the local CA chains to it: the root carries no pathLenConstraint")
	}

	// The control: one link under the same root still chains, so the rejection above is the constraint.
	dir := t.TempDir()
	if err := generateLeaf(filepath.Join(dir, "mike.crt"), filepath.Join(dir, "mike.key"), ca, []string{"localhost"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mustParseCert(t, filepath.Join(dir, "mike.crt")).Verify(x509.VerifyOptions{Roots: roots, DNSName: "localhost"}); err != nil {
		t.Errorf("the leaf this package issues does not chain to its own root: %v", err)
	}
}

func TestLeafSANsMatch(t *testing.T) {
	dir := t.TempDir()
	ca, err := ensureCA(dir)
	if err != nil {
		t.Fatalf("ensureCA: %v", err)
	}

	certPath := filepath.Join(dir, "mike.crt")
	keyPath := filepath.Join(dir, "mike.key")
	dnsNames := []string{"localhost", "myhost", "myhost.local"}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("192.168.1.20")}
	if err := generateLeaf(certPath, keyPath, ca, dnsNames, ips); err != nil {
		t.Fatalf("generateLeaf: %v", err)
	}

	tests := []struct {
		name     string
		dnsNames []string
		ips      []net.IP
		want     bool
	}{
		{"identical", dnsNames, ips, true},
		{"same set other order", []string{"myhost.local", "localhost", "myhost"}, []net.IP{net.ParseIP("192.168.1.20"), net.IPv4(127, 0, 0, 1)}, true},
		// A persisted leaf carries an IPv4 SAN in its 4-byte form, so comparing the bytes would
		// re-issue the certificate on every boot.
		{"an IPv4 address written in its 4-byte form", dnsNames, []net.IP{net.ParseIP("127.0.0.1").To4(), net.ParseIP("192.168.1.20")}, true},
		{"missing name", []string{"localhost", "myhost"}, ips, false},
		{"extra name", append(append([]string{}, dnsNames...), "extra"), ips, false},
		{"lost IP", dnsNames, []net.IP{net.ParseIP("127.0.0.1")}, false},
		{"gained IP", dnsNames, append(append([]net.IP{}, ips...), net.ParseIP("10.0.0.5")), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := leafSANsMatch(certPath, tc.dnsNames, tc.ips); got != tc.want {
				t.Errorf("leafSANsMatch() = %v, want %v", got, tc.want)
			}
		})
	}

	// A missing or unparseable certificate never matches.
	if leafSANsMatch(filepath.Join(dir, "nope.crt"), dnsNames, ips) {
		t.Error("missing cert file should never match")
	}
	garbage := filepath.Join(dir, "garbage.crt")
	if err := os.WriteFile(garbage, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if leafSANsMatch(garbage, dnsNames, ips) {
		t.Error("unparseable cert should never match")
	}
}

func TestLeafIsValid(t *testing.T) {
	dir := t.TempDir()
	ca, err := ensureCA(dir)
	if err != nil {
		t.Fatalf("ensureCA: %v", err)
	}

	certPath := filepath.Join(dir, "mike.crt")
	keyPath := filepath.Join(dir, "mike.key")
	dnsNames := []string{"localhost", "myhost"}
	ips := []net.IP{net.ParseIP("127.0.0.1")}
	if err := generateLeaf(certPath, keyPath, ca, dnsNames, ips); err != nil {
		t.Fatalf("generateLeaf: %v", err)
	}

	if !leafIsValid(certPath, keyPath, ca, dnsNames, ips) {
		t.Fatal("a leaf issued by this CA with matching names must be valid")
	}
	if leafIsValid(certPath, keyPath, ca, []string{"localhost"}, ips) {
		t.Error("leaf with different names must not be considered valid")
	}

	// A leaf signed by some other CA is not valid, even with matching names.
	otherCA, err := ensureCA(t.TempDir())
	if err != nil {
		t.Fatalf("ensureCA(other): %v", err)
	}
	if leafIsValid(certPath, keyPath, otherCA, dnsNames, ips) {
		t.Error("leaf signed by another CA must not be considered valid")
	}

	// A key that does not belong to the certificate is not valid either.
	otherKeyPath := filepath.Join(dir, "other.key")
	if err := generateLeaf(filepath.Join(dir, "other.crt"), otherKeyPath, ca, dnsNames, ips); err != nil {
		t.Fatalf("generateLeaf(other): %v", err)
	}
	if leafIsValid(certPath, otherKeyPath, ca, dnsNames, ips) {
		t.Error("mismatched cert/key pair must not be considered valid")
	}

	if leafIsValid(filepath.Join(dir, "missing.crt"), keyPath, ca, dnsNames, ips) {
		t.Error("missing files must not be considered valid")
	}
}

// --- names -----------------------------------------------------------------

// The name set the leaf is issued for: every address the operator may reach this install by, in the one
// order, with nothing in it that is not a host identity.
func TestCollectLeafNames(t *testing.T) {
	dnsNames, ips := collectLeafNames()

	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("read the host name the leaf is expected to carry: %v", err)
	}

	for _, want := range []string{"localhost", hostname, hostname + ".local"} {
		if !hasString(dnsNames, want) {
			t.Errorf("expected DNS name %q in %v", want, dnsNames)
		}
	}
	for _, want := range []string{"127.0.0.1", "::1"} {
		if !hasIP(ips, want) {
			t.Errorf("expected IP %q in %v", want, ips)
		}
	}

	if !slices.IsSorted(dnsNames) {
		t.Errorf("DNS names are not sorted: %v", dnsNames)
	}
	seen := map[string]bool{}
	for _, n := range dnsNames {
		if seen[n] {
			t.Errorf("duplicate DNS name %q in %v", n, dnsNames)
		}
		seen[n] = true
	}
	// Only real host identities belong in the certificate: never the unspecified or multicast
	// addresses InterfaceAddrs can report, and never the same address twice.
	seenIPs := map[string]bool{}
	for _, ip := range ips {
		if ip.IsUnspecified() {
			t.Errorf("unspecified address %q must not be a certificate SAN", ip)
		}
		if ip.IsMulticast() {
			t.Errorf("multicast address %q must not be a certificate SAN", ip)
		}
		if seenIPs[ip.String()] {
			t.Errorf("duplicate IP %q in %v", ip, ips)
		}
		seenIPs[ip.String()] = true
	}
}
