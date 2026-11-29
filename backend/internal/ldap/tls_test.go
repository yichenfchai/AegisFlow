package ldap

import (
	"context"
	"crypto/tls"
	"errors"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/ldaptest"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlstest"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlsutil"
)

// caDirectoryConfig builds the deployment-wide outbound TLS configuration that
// trusts exactly the throwaway test CA (the AEGIS_TLS_CA_FILE equivalent).
func caDirectoryConfig(t *testing.T, ca *tlstest.CA) *tls.Config {
	t.Helper()
	config, err := tlsutil.Build(ca.File(), false, tlsutil.Version12)
	if err != nil {
		t.Fatalf("build custom-CA TLS config: %v", err)
	}
	return config
}

// TestLDAPSWithConfiguredCA proves the LDAPS client accepts the directory server
// certificate when its chain leads to the configured private CA.
func TestLDAPSWithConfiguredCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := ldaptest.Start(t, ldaptest.WithTLS(ca.ServerTLSConfig(t, "127.0.0.1", "localhost")))
	server.AddUser("frank", "frank@example.com", "Frank", knownPassword)
	options := testOptions(t, server)
	options.TLSConfig = caDirectoryConfig(t, ca)
	if _, err := mustClient(t, options).Authenticate(context.Background(), "frank", knownPassword); err != nil {
		t.Fatalf("ldaps with the configured CA: %v", err)
	}
}

// TestLDAPSWithoutCAFails proves the secure default: the same server is refused
// when the private CA is not configured, instead of verification being skipped.
func TestLDAPSWithoutCAFails(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := ldaptest.Start(t, ldaptest.WithTLS(ca.ServerTLSConfig(t, "127.0.0.1", "localhost")))
	server.AddUser("grace", "grace@example.com", "Grace", knownPassword)
	systemRoots, err := tlsutil.Build("", false, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	options := testOptions(t, server)
	options.TLSConfig = systemRoots
	if _, err := mustClient(t, options).Authenticate(context.Background(), "grace", knownPassword); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("untrusted ldaps error = %v, want unavailable", err)
	}
}

// TestStartTLSWithConfiguredCA proves the StartTLS upgrade uses the same private
// CA configuration as LDAPS.
func TestStartTLSWithConfiguredCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := ldaptest.Start(t, ldaptest.WithStartTLS(ca.ServerTLSConfig(t, "127.0.0.1", "localhost")))
	server.AddUser("heidi", "heidi@example.com", "Heidi", knownPassword)
	options := testOptions(t, server)
	options.StartTLS = true
	options.TLSConfig = caDirectoryConfig(t, ca)
	if _, err := mustClient(t, options).Authenticate(context.Background(), "heidi", knownPassword); err != nil {
		t.Fatalf("starttls with the configured CA: %v", err)
	}
}

// TestStartTLSWithoutCAFails covers the StartTLS failure path without the CA.
func TestStartTLSWithoutCAFails(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := ldaptest.Start(t, ldaptest.WithStartTLS(ca.ServerTLSConfig(t, "127.0.0.1", "localhost")))
	server.AddUser("ivan", "ivan@example.com", "Ivan", knownPassword)
	systemRoots, err := tlsutil.Build("", false, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	options := testOptions(t, server)
	options.StartTLS = true
	options.TLSConfig = systemRoots
	if _, err := mustClient(t, options).Authenticate(context.Background(), "ivan", knownPassword); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("untrusted starttls error = %v, want unavailable", err)
	}
}

// TestLDAPSInsecureSkipVerify covers the explicit debug override for a
// self-signed directory certificate; production should configure the CA bundle.
func TestLDAPSInsecureSkipVerify(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := ldaptest.Start(t, ldaptest.WithTLS(ca.ServerTLSConfig(t, "127.0.0.1", "localhost")))
	server.AddUser("judy", "judy@example.com", "Judy", knownPassword)
	insecure, err := tlsutil.Build("", true, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	options := testOptions(t, server)
	options.TLSConfig = insecure
	if _, err := mustClient(t, options).Authenticate(context.Background(), "judy", knownPassword); err != nil {
		t.Fatalf("ldaps with insecure skip verify: %v", err)
	}
}
