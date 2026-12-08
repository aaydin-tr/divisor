// Package testcert writes throwaway TLS key pairs for tests.
package testcert

import (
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
	"time"
)

// Write writes a throwaway cert/key pair for 127.0.0.1 into
// dir and returns their paths.
func Write(dir string) (certPath, keyPath string, err error) {
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if _, err := WritePair(certPath, keyPath, time.Now().Add(time.Hour)); err != nil {
		return "", "", err
	}
	return certPath, keyPath, nil
}

// WritePair writes a new pair for 127.0.0.1, valid until notAfter, to
// certPath and keyPath and returns its certificate.
func WritePair(certPath, keyPath string, notAfter time.Time) (certPEM []byte, err error) {
	certPEM, keyPEM, err := Generate(notAfter)
	if err != nil {
		return nil, err
	}
	const ownerOnly = 0o600
	if err := os.WriteFile(certPath, certPEM, ownerOnly); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, keyPEM, ownerOnly); err != nil {
		return nil, err
	}
	return certPEM, nil
}

// lifetime is how long a generated pair is valid, ending at notAfter.
const lifetime = 24 * time.Hour

// Generate returns a new PEM cert/key pair for 127.0.0.1, valid until notAfter.
func Generate(notAfter time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "divisor-test"},
		NotBefore:    notAfter.Add(-lifetime),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}
