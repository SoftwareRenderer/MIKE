package tls

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/pkg/logging"
)

// Every road to a replaced root is announced, because no device can see it coming.
func TestEnsureCA_AnnouncesAReplacedRoot(t *testing.T) {
	newRoot := func(t *testing.T, dataDir string) *x509.Certificate {
		t.Helper()
		cfg, err := LoadWithCert(dataDir, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return mustParseCert(t, cfg.CAFile)
	}

	t.Run("unparseable_certificate", func(t *testing.T) {
		dataDir := t.TempDir()
		before := newRoot(t, dataDir)
		if err := os.WriteFile(filepath.Join(dataDir, "tls", caCertName), []byte("not a certificate"), 0o644); err != nil {
			t.Fatal(err)
		}
		checkReplacement(t, dataDir, before)
	})

	t.Run("certificate_without_its_key", func(t *testing.T) {
		dataDir := t.TempDir()
		before := newRoot(t, dataDir)
		if err := os.Remove(filepath.Join(dataDir, "tls", caKeyName)); err != nil {
			t.Fatal(err)
		}
		checkReplacement(t, dataDir, before)
	})

	t.Run("expired_root", func(t *testing.T) {
		dataDir := t.TempDir()
		tlsDir := filepath.Join(dataDir, "tls")
		if err := os.MkdirAll(tlsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		signTestCA(t, tlsDir, time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour))
		before := mustParseCert(t, filepath.Join(tlsDir, caCertName))
		checkReplacement(t, dataDir, before)
	})

	t.Run("certificate_that_is_not_a_CA", func(t *testing.T) {
		dataDir := t.TempDir()
		tlsDir := filepath.Join(dataDir, "tls")
		if err := os.MkdirAll(tlsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// A server leaf and its own key: a matching pair that may not sign anything.
		other, err := LoadWithCert(t.TempDir(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		for src, dst := range map[string]string{
			other.CertFile: filepath.Join(tlsDir, caCertName),
			other.KeyFile:  filepath.Join(tlsDir, caKeyName),
		} {
			content, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		before := mustParseCert(t, filepath.Join(tlsDir, caCertName))
		checkReplacement(t, dataDir, before)
	})

	t.Run("a_first_install_says_nothing_about_a_root", func(t *testing.T) {
		buf, restore := logging.TestSink()
		defer restore()
		if _, err := LoadWithCert(t.TempDir(), "", ""); err != nil {
			t.Fatal(err)
		}
		if _, logged := rotationLine(buf.String()); logged {
			t.Errorf("a fresh install announced replacing a root it never had: %s", buf.String())
		}
	})
}

// checkReplacement reloads dataDir expecting a new root, reported once at Error and naming the
// certificate to re-import.
func checkReplacement(t *testing.T, dataDir string, before *x509.Certificate) {
	t.Helper()
	buf, restore := logging.TestSink()
	defer restore()

	cfg, err := LoadWithCert(dataDir, "", "")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	after := mustParseCert(t, cfg.CAFile)
	if after.SerialNumber.Cmp(before.SerialNumber) == 0 {
		t.Fatal("the unusable root was kept")
	}
	if !after.IsCA {
		t.Error("the replacement is not a CA certificate")
	}
	if leaf := mustParseCert(t, cfg.CertFile); leaf.CheckSignatureFrom(after) != nil {
		t.Error("the served leaf is not signed by the replacement root")
	}
	line, logged := rotationLine(buf.String())
	if !logged {
		t.Fatalf("no line announced the replaced root; logged: %s", buf.String())
	}
	if !strings.Contains(line, "level=ERROR") {
		t.Errorf("a root replacement must reach the operator, logged at: %s", line)
	}
	if !strings.Contains(line, caCertName) || !strings.Contains(line, "import") {
		t.Errorf("the line must name the certificate to re-import: %s", line)
	}
}

// --- CA --------------------------------------------------------------------

func TestEnsureCA_CreatesUsableCA(t *testing.T) {
	tlsDir := filepath.Join(t.TempDir(), "tls")
	if err := os.MkdirAll(tlsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	ca, err := ensureCA(tlsDir)
	if err != nil {
		t.Fatalf("ensureCA: %v", err)
	}

	cert := mustParseCert(t, ca.certPath)
	if !cert.IsCA {
		t.Error("CA certificate is missing IsCA")
	}
	if !cert.BasicConstraintsValid {
		t.Error("CA certificate has BasicConstraintsValid=false")
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Error("CA certificate is missing the CertSign key usage")
	}
	if cert.KeyUsage&x509.KeyUsageCRLSign == 0 {
		t.Error("CA certificate is missing the CRLSign key usage")
	}
	if cert.KeyUsage&x509.KeyUsageDigitalSignature != 0 {
		t.Error("CA certificate may sign things other than certificates")
	}
	// MaxPathLen 0 encodes nothing unless MaxPathLenZero is set too.
	if cert.MaxPathLen != 0 || !cert.MaxPathLenZero {
		t.Errorf("CA certificate is not pinned to pathlen:0 (MaxPathLen=%d, MaxPathLenZero=%v)", cert.MaxPathLen, cert.MaxPathLenZero)
	}
	if got := cert.Subject.Organization; len(got) != 1 || got[0] != "MIKE" {
		t.Errorf("expected subject organization [MIKE], got %v", got)
	}
	if cert.Subject.CommonName != "MIKE Local CA" {
		t.Errorf("expected CA common name %q, got %q", "MIKE Local CA", cert.Subject.CommonName)
	}

	// Self-signed root: issuer == subject.
	if cert.Issuer.String() != cert.Subject.String() {
		t.Errorf("expected self-signed CA, issuer %q != subject %q", cert.Issuer, cert.Subject)
	}

	if _, err := os.ReadFile(filepath.Join(tlsDir, caKeyName)); err != nil {
		t.Errorf("CA key not written: %v", err)
	}
}
