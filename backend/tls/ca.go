package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"mike/pkg/logging"
)

// certificateAuthority is the local CA used to sign the server certificate.
type certificateAuthority struct {
	cert     *x509.Certificate
	key      *ecdsa.PrivateKey
	certPath string
}

// ensureCA loads the local CA from tlsDir and stores it there on first use. A usable CA is never replaced:
// a device that imported it must keep trusting it. An unusable one is.
func ensureCA(tlsDir string) (*certificateAuthority, error) {
	certPath := filepath.Join(tlsDir, caCertName)
	keyPath := filepath.Join(tlsDir, caKeyName)

	if ca, err := loadCA(certPath, keyPath); err == nil {
		return ca, nil
	} else if leftBehind(certPath, keyPath) {
		logging.For(logging.TLS).Errorf("TLS: replacing the local CA (%s, %s): %v — devices that imported %s must import the new one",
			certPath, keyPath, err, certPath)
	}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate CA key: %w", err)
	}

	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}

	template := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{certOrganization},
			CommonName:   caCommonName,
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(caValidFor),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		// MaxPathLenZero is what encodes the limit: MaxPathLen alone leaves the field out of the
		// certificate, and a missing pathLenConstraint means unlimited.
		MaxPathLen:     0,
		MaxPathLenZero: true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create CA certificate: %w", err)
	}

	// Key first: the certificate is the file someone could import, so it is written last.
	if err := writeKeyPEM(keyPath, caKey); err != nil {
		return nil, err
	}
	if err := writeCertPEM(certPath, certDER); err != nil {
		return nil, err
	}

	caCert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("failed to parse generated CA certificate: %w", err)
	}

	return &certificateAuthority{cert: caCert, key: caKey, certPath: certPath}, nil
}

// leftBehind reports whether either path already exists, which tells a first install it is replacing an
// existing root.
func leftBehind(paths ...string) bool {
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// loadCA reads and validates a persisted CA certificate/key pair.
func loadCA(certPath, keyPath string) (*certificateAuthority, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}

	caCert, err := parseCertificatePEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CA certificate: %w", err)
	}
	if !caCert.IsCA || caCert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, errors.New("not a certificate-issuing CA")
	}
	if now := time.Now(); now.Before(caCert.NotBefore) || now.After(caCert.NotAfter) {
		return nil, fmt.Errorf("CA certificate is outside its validity %s..%s at %s",
			caCert.NotBefore.UTC().Format(time.RFC3339), caCert.NotAfter.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	caKey, err := parseKeyPEM(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CA key: %w", err)
	}
	pub, ok := caCert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&caKey.PublicKey) {
		return nil, errors.New("CA key does not match CA certificate")
	}

	return &certificateAuthority{cert: caCert, key: caKey, certPath: certPath}, nil
}
