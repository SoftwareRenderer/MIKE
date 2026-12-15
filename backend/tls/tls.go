// Package tls provisions the HTTPS material from a self-signed local CA: a server certificate covering
// localhost, the hostname and the host's addresses. The CA key never leaves the data directory, and the
// CA is replaced only when it cannot be used.
package tls

import (
	cryptotls "crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"mike/pkg/logging"
)

// Config names the certificate, key and CA files this server presents.
type Config struct {
	CertFile string
	KeyFile  string
	CAFile   string
}

// The pair of variables naming an operator's own certificate. Both or neither: a half pair stops the
// boot. docs/tls.md.
const (
	EnvTLSCert = "MIKE_TLS_CERT"
	EnvTLSKey  = "MIKE_TLS_KEY"
)

const (
	certOrganization = "MIKE"
	caCommonName     = "MIKE Local CA"
	leafCommonName   = "localhost"

	caValidFor   = 10 * 365 * 24 * time.Hour // the CA is imported once; make it last
	leafValidFor = 365 * 24 * time.Hour      // the leaf is cheap to replace

	// A leaf inside this window of its expiry is re-issued at restart, so a server does not boot with a
	// certificate about to expire.
	leafRenewalWindow = 30 * 24 * time.Hour

	caCertName   = "mike-ca.crt"
	caKeyName    = "mike-ca.key"
	leafCertName = "mike.crt"
	leafKeyName  = "mike.key"
)

// LoadWithCert loads provided certificates or generates a self-signed
// leaf from a local CA. Leaves are re-issued if names change or they near
// expiration. Returns a *Config (never nil).
func LoadWithCert(dataDir, certFile, keyFile string) (*Config, error) {
	if certFile != "" && keyFile != "" {
		if _, err := os.Stat(certFile); err != nil {
			return nil, fmt.Errorf("tls: cert file not found: %s: %w", certFile, err)
		}
		if _, err := os.Stat(keyFile); err != nil {
			return nil, fmt.Errorf("tls: key file not found: %s: %w", keyFile, err)
		}
		if _, err := cryptotls.LoadX509KeyPair(certFile, keyFile); err != nil {
			return nil, fmt.Errorf("tls: --tls-cert/--tls-key (or %s/%s) do not form a usable pair (%s, %s): %w", EnvTLSCert, EnvTLSKey, certFile, keyFile, err)
		}
		logging.For(logging.TLS).Infof("TLS enabled using provided certificates (%s, %s)", certFile, keyFile)
		return &Config{CertFile: certFile, KeyFile: keyFile}, nil
	}

	tlsDir := filepath.Join(dataDir, "tls")
	if err := os.MkdirAll(tlsDir, 0o700); err != nil {
		return nil, fmt.Errorf("tls: failed to create tls directory: %w", err)
	}

	ca, err := ensureCA(tlsDir)
	if err != nil {
		return nil, fmt.Errorf("tls: failed to prepare local CA: %w", err)
	}

	certPath := filepath.Join(tlsDir, leafCertName)
	keyPath := filepath.Join(tlsDir, leafKeyName)

	dnsNames, ips := collectLeafNames()

	if leafIsValid(certPath, keyPath, ca, dnsNames, ips) {
		logging.For(logging.TLS).Infof("TLS: using existing certificate (%s)", certPath)
	} else {
		if err := generateLeaf(certPath, keyPath, ca, dnsNames, ips); err != nil {
			return nil, fmt.Errorf("tls: failed to generate server certificate: %w", err)
		}
		logging.For(logging.TLS).Infof("TLS: generated certificate signed by %s (%s); import %s into a device's trust store to trust it", caCommonName, certPath, ca.certPath)
	}

	return &Config{CertFile: certPath, KeyFile: keyPath, CAFile: ca.certPath}, nil
}

// CertPEM returns the PEM form of a file's first CERTIFICATE block. Re-encoding drops every other block and
// rejects bytes that are not a certificate.
func CertPEM(path string) ([]byte, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("tls: failed to read certificate %s: %w", path, err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("tls: no CERTIFICATE PEM block in %s", path)
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return nil, fmt.Errorf("tls: invalid certificate in %s: %w", path, err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}), nil
}

// writePrivateFile writes with owner-only permissions whether or not the file exists. A target that is
// not a regular file is refused.
func writePrivateFile(path string, content []byte) error {
	if fi, err := os.Lstat(path); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("failed to write key %s: not a regular file (mode %s)", path, fi.Mode())
		} else if fi.Mode().Perm()&0o077 != 0 {
			logging.For(logging.TLS).Warnf("TLS: tightening permissions on %s from %o to 600", path, fi.Mode().Perm())
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to write key %s: %w", path, err)
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("failed to write key %s: %w", path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("failed to set permissions on key %s: %w", path, err)
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		return fmt.Errorf("failed to write key %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("failed to write key %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to write key %s: %w", path, err)
	}
	return nil
}
