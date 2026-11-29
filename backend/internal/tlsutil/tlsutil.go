// Package tlsutil builds the deployment-wide outbound TLS configuration. Every
// outbound TLS client (deployment probe/deploy, approval and review webhooks,
// OIDC discovery/JWKS/token and LDAP LDAPS/StartTLS) shares one *tls.Config
// built once at startup, so a private CA and a minimum protocol version are
// configured in one place instead of drifting per module.
//
// Certificate verification is on by default. A custom CA bundle is appended to
// the operating system root pool; the opt-in insecure mode exists only as a
// debugging fallback for a self-signed endpoint and is reported at startup by
// cmd/server.
package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
)

// Supported minimum protocol versions. AEGIS_TLS_MIN_VERSION accepts only these
// spellings; TLS 1.0/1.1 are deliberately unavailable.
const (
	Version12 = "1.2"
	Version13 = "1.3"
)

// MaxCAFileBytes bounds the PEM CA bundle read at startup. A CA bundle larger
// than this is a configuration mistake (or the wrong file), and an unbounded
// read would let a mistyped path consume memory before the listener opens.
const MaxCAFileBytes = 1 << 20

// Build returns the reusable outbound TLS configuration:
//
//   - caFile, when non-empty, is a PEM CA bundle appended to the system roots
//     (root plus intermediate certificates); a missing, empty, oversized,
//     non-PEM or invalid bundle returns an error instead of silently falling
//     back to system trust;
//   - insecureSkipVerify skips certificate verification when explicitly true
//     (dangerous; cmd/server logs a warning);
//   - minVersion is "1.2" (also the empty default) or "1.3".
//
// The returned *tls.Config is intended to be shared read-only by several HTTP
// clients and dialers; Build never returns nil on success, and no caller may
// mutate it after startup. Callers that need a per-connection server name (for
// example LDAP) clone it before setting ServerName.
func Build(caFile string, insecureSkipVerify bool, minVersion string) (*tls.Config, error) {
	version, err := ParseMinVersion(minVersion)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{MinVersion: version}
	if caFile != "" {
		roots, err := loadCAFile(caFile)
		if err != nil {
			return nil, err
		}
		config.RootCAs = roots
	}
	// Only an explicit opt-in disables verification; the zero value of the flag
	// keeps the secure default, so a caller that forgets to pass it stays safe.
	if insecureSkipVerify {
		config.InsecureSkipVerify = true
	}
	return config, nil
}

// ParseMinVersion maps the documented spellings to a tls.Version* constant. An
// empty value selects the default floor (TLS 1.2); anything else, including
// "1.0"/"1.1"/"TLS1.2", is rejected so a typo can never weaken the floor.
func ParseMinVersion(value string) (uint16, error) {
	switch value {
	case "", Version12:
		return tls.VersionTLS12, nil
	case Version13:
		return tls.VersionTLS13, nil
	default:
		return 0, fmt.Errorf("minimum TLS version must be %q or %q", Version12, Version13)
	}
}

// loadCAFile reads a bounded PEM bundle, validates every certificate block and
// appends the certificates to a copy of the system root pool. Error messages
// never include file contents: a CA bundle path may be misconfigured but its
// bytes must not leak into logs.
func loadCAFile(path string) (*x509.CertPool, error) {
	file, err := os.Open(path)
	if err != nil {
		// The path is configuration, not file content; the underlying error
		// keeps a missing/unreadable file diagnosable without echoing the bytes.
		return nil, fmt.Errorf("CA bundle cannot be opened: %w", err)
	}
	defer file.Close()
	// Read one byte past the limit so an oversized file is detected without
	// buffering unbounded data.
	data, err := io.ReadAll(io.LimitReader(file, MaxCAFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("CA bundle cannot be read: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("CA bundle is empty")
	}
	if len(data) > MaxCAFileBytes {
		return nil, fmt.Errorf("CA bundle exceeds %d bytes", MaxCAFileBytes)
	}
	certificates, err := parseCertificates(data)
	if err != nil {
		return nil, err
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		// Some minimal containers have no system root pool; the custom CA still
		// has to work there, so start from an empty pool instead of failing.
		roots = x509.NewCertPool()
	}
	for _, certificate := range certificates {
		roots.AddCert(certificate)
	}
	return roots, nil
}

// parseCertificates validates the PEM certificate blocks of a bundle and
// returns the parsed certificates. Non-certificate blocks (comments, a stray
// key) are ignored, but a malformed CERTIFICATE block fails closed: a bundle
// that is half wrong must not start a server that trusts only part of it.
func parseCertificates(data []byte) ([]*x509.Certificate, error) {
	certificates := make([]*x509.Certificate, 0, 4)
	rest := data
	for {
		block, remaining := pem.Decode(rest)
		if block == nil {
			break
		}
		rest = remaining
		if block.Type != "CERTIFICATE" {
			continue
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("CA bundle contains an invalid certificate")
		}
		certificates = append(certificates, certificate)
	}
	if len(certificates) == 0 {
		return nil, errors.New("CA bundle contains no PEM certificate")
	}
	return certificates, nil
}
