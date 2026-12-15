package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	cryptotls "crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"os"
	"slices"
	"strings"
	"time"
)

// generateLeaf creates a server certificate for the given names, signed by ca.
func generateLeaf(certPath, keyPath string, ca *certificateAuthority, dnsNames []string, ips []net.IP) error {
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("failed to generate private key: %w", err)
	}

	serial, err := randomSerial()
	if err != nil {
		return err
	}

	template := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{certOrganization},
			CommonName:   leafCommonName,
		},
		NotBefore: time.Now(),
		NotAfter:  time.Now().Add(leafValidFor),

		// digitalSignature is the usage an ECDSA leaf key signs with; keyEncipherment belongs to RSA.
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,

		DNSNames:    dnsNames,
		IPAddresses: ips,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, ca.cert, &leafKey.PublicKey, ca.key)
	if err != nil {
		return fmt.Errorf("failed to create certificate: %w", err)
	}

	if err := writeCertPEM(certPath, certDER); err != nil {
		return err
	}
	return writeKeyPEM(keyPath, leafKey)
}

// leafIsValid reports whether the certificate is current, signed by ca, and not nearing expiry.
func leafIsValid(certPath, keyPath string, ca *certificateAuthority, dnsNames []string, ips []net.IP) bool {
	pair, err := cryptotls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return false
	}
	leaf := pair.Leaf
	if leaf == nil {
		return false
	}
	if err := leaf.CheckSignatureFrom(ca.cert); err != nil {
		return false
	}
	if now := time.Now(); now.Before(leaf.NotBefore) || now.Add(leafRenewalWindow).After(leaf.NotAfter) {
		return false
	}
	return sanNamesMatch(leaf, dnsNames, ips)
}

// sanNamesMatch reports whether the certificate's SANs exactly match the current host configuration.
func sanNamesMatch(leaf *x509.Certificate, dnsNames []string, ips []net.IP) bool {
	return sameNames(leaf.DNSNames, dnsNames) && sameIPs(leaf.IPAddresses, ips)
}

// collectLeafNames returns the names the server certificate carries: localhost, the hostname, and every
// non-loopback address. Both slices are de-duplicated and sorted, so the certificate does not change when
// nothing did.
func collectLeafNames() (dnsNames []string, ips []net.IP) {
	nameSet := map[string]bool{"localhost": true}
	ipSet := map[string]net.IP{}

	addIP := func(ip net.IP) {
		if ip == nil {
			return
		}
		ipSet[ip.String()] = ip
	}

	addIP(net.IPv4(127, 0, 0, 1))
	addIP(net.ParseIP("::1"))

	if hostname, err := os.Hostname(); err == nil {
		if h := strings.TrimSuffix(hostname, "."); h != "" {
			nameSet[h] = true
			if !strings.HasSuffix(h, ".local") {
				nameSet[h+".local"] = true
			}
		}
	}

	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok || ipnet.IP == nil {
				continue
			}
			ip := ipnet.IP
			if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			addIP(ip)
		}
	}

	for name := range nameSet {
		dnsNames = append(dnsNames, name)
	}
	slices.Sort(dnsNames)

	for _, ip := range ipSet {
		ips = append(ips, ip)
	}
	slices.SortFunc(ips, func(a, b net.IP) int { return strings.Compare(a.String(), b.String()) })

	return dnsNames, ips
}

// randomSerial returns a random 128-bit certificate serial number.
func randomSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("failed to generate serial number: %w", err)
	}
	return serial, nil
}

// sameSet returns true if two slices contain the same distinct elements,
// ignoring order and duplicates.
func sameSet[T any](a, b []T, key func(T) string) bool {
	setA := make(map[string]bool, len(a))
	for _, v := range a {
		setA[key(v)] = true
	}
	setB := make(map[string]bool, len(b))
	for _, v := range b {
		setB[key(v)] = true
	}
	if len(setA) != len(setB) {
		return false
	}
	for v := range setA {
		if !setB[v] {
			return false
		}
	}
	return true
}

// sameNames compares two DNS name sets, ignoring order and duplicates.
func sameNames(a, b []string) bool {
	return sameSet(a, b, func(s string) string { return s })
}

// sameIPs compares two IP sets, ignoring order, duplicates and the 4- vs
// 16-byte representation of IPv4 addresses.
func sameIPs(a, b []net.IP) bool {
	return sameSet(a, b, net.IP.String)
}
