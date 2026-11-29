// Package tlstest generates throwaway certificate authorities and server
// certificates for outbound-TLS integration tests. It is test support only: it
// imports testing, writes the CA PEM bundle under t.TempDir() and must never be
// imported by production code.
//
// The point is to exercise the real TLS verification path: a test starts a
// server whose certificate is signed by a one-off CA, points the production
// configuration at the PEM file (AEGIS_TLS_CA_FILE equivalent) and proves that
// verification succeeds only when the CA is configured and the host name
// matches.
package tlstest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// CA is a one-off certificate authority. Its certificate is valid only for the
// duration of one test and its private key never leaves the process.
type CA struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	pemPath     string
	pemBytes    []byte
}

// NewCA creates a self-signed CA and writes its PEM certificate to a temporary
// file that is cleaned up when the test ends.
func NewCA(t testing.TB) *CA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate test CA key: %v", err)
	}
	serial, err := randomSerial()
	if err != nil {
		t.Fatalf("generate test CA serial: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "aegisflow-test-ca-" + serial.Text(16)},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create test CA certificate: %v", err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse test CA certificate: %v", err)
	}
	ca := &CA{
		certificate: certificate,
		key:         key,
		pemBytes:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
	ca.pemPath = filepath.Join(t.TempDir(), "aegisflow-test-ca.pem")
	if err := os.WriteFile(ca.pemPath, ca.pemBytes, 0o600); err != nil {
		t.Fatalf("write test CA bundle: %v", err)
	}
	return ca
}

// Certificate returns the CA certificate.
func (c *CA) Certificate() *x509.Certificate { return c.certificate }

// PEM returns the PEM-encoded CA certificate.
func (c *CA) PEM() []byte { return append([]byte(nil), c.pemBytes...) }

// File returns the path of the PEM CA bundle on disk.
func (c *CA) File() string { return c.pemPath }

// Pool returns a certificate pool containing only this CA.
func (c *CA) Pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(c.certificate)
	return pool
}

// ServerCertificate issues a server certificate for the given hosts. A host
// that parses as an IP literal becomes an IP SAN, everything else a DNS SAN; at
// least one host is required so a certificate can never be valid for every
// name. The leaf also carries the CA certificate in its chain so a peer that
// only trusts the CA can build the path.
func (c *CA) ServerCertificate(t testing.TB, hosts ...string) tls.Certificate {
	t.Helper()
	if len(hosts) == 0 {
		t.Fatalf("issue test server certificate: at least one host is required")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate test server key: %v", err)
	}
	serial, err := randomSerial()
	if err != nil {
		t.Fatalf("generate test server serial: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: hosts[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, c.certificate, &key.PublicKey, c.key)
	if err != nil {
		t.Fatalf("sign test server certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der, c.certificate.Raw}, PrivateKey: key}
}

// ServerTLSConfig returns a server TLS configuration with a certificate for the
// given hosts and TLS 1.2 as the floor.
func (c *CA) ServerTLSConfig(t testing.TB, hosts ...string) *tls.Config {
	t.Helper()
	return &tls.Config{
		Certificates: []tls.Certificate{c.ServerCertificate(t, hosts...)},
		MinVersion:   tls.VersionTLS12,
	}
}

// NewTLSServer starts an httptest TLS server whose certificate is signed by this
// CA for the given hosts (127.0.0.1 and localhost by default) and registers its
// cleanup. The returned server URL is https://127.0.0.1:<port>.
func (c *CA) NewTLSServer(t testing.TB, handler http.Handler, hosts ...string) *httptest.Server {
	t.Helper()
	if len(hosts) == 0 {
		hosts = []string{"127.0.0.1", "localhost"}
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = c.ServerTLSConfig(t, hosts...)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

// Leaf parses the leaf certificate of a server certificate so a test can verify
// it against a pool or inspect its names.
func Leaf(t testing.TB, certificate tls.Certificate) *x509.Certificate {
	t.Helper()
	if len(certificate.Certificate) == 0 {
		t.Fatal("test certificate has no leaf")
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatalf("parse test server certificate: %v", err)
	}
	return leaf
}

// randomSerial returns a random 128-bit positive serial number.
func randomSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
}
