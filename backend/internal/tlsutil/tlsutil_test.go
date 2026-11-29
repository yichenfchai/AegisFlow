package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/tlstest"
)

// TestBuildDefaultsUseSystemRoots pins the unconfigured behavior: system roots
// (nil RootCAs makes crypto/tls use the system pool), verification on and the
// TLS 1.2 floor, which is exactly what the previous per-client hard-coded
// configuration did.
func TestBuildDefaultsUseSystemRoots(t *testing.T) {
	config, err := Build("", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if config == nil {
		t.Fatal("Build returned a nil config")
	}
	if config.RootCAs != nil {
		t.Fatal("unconfigured build replaced the system root pool")
	}
	if config.InsecureSkipVerify {
		t.Fatal("unconfigured build disabled certificate verification")
	}
	if config.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS 1.2", config.MinVersion)
	}
	if config.ServerName != "" {
		t.Fatalf("shared config pinned ServerName = %q", config.ServerName)
	}
}

// TestBuildCustomCABundle proves the custom CA is appended to the system roots
// and that a certificate signed by it verifies (both with x509 directly and
// over a real TLS handshake).
func TestBuildCustomCABundle(t *testing.T) {
	ca := tlstest.NewCA(t)
	config, err := Build(ca.File(), false, Version12)
	if err != nil {
		t.Fatal(err)
	}
	if config.RootCAs == nil {
		t.Fatal("custom CA was not applied")
	}
	leaf := tlstest.Leaf(t, ca.ServerCertificate(t, "idp.internal", "127.0.0.1"))
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: config.RootCAs, DNSName: "idp.internal"}); err != nil {
		t.Fatalf("certificate signed by the configured CA does not verify: %v", err)
	}
	// The system pool must be preserved, not replaced: every system subject
	// stays reachable in addition to the custom CA.
	if system, systemErr := x509.SystemCertPool(); systemErr == nil && system != nil {
		systemSubjects := len(system.Subjects())
		combinedSubjects := len(config.RootCAs.Subjects())
		if systemSubjects > 0 && combinedSubjects < systemSubjects+1 {
			t.Fatalf("combined pool has %d subjects, want at least system pool (%d) + custom CA", combinedSubjects, systemSubjects)
		}
	}

	// A real handshake through the shared configuration succeeds.
	server := tlsPair(t, ca)
	defer server.Close()
	conn, err := tls.Dial("tcp", server.Addr().String(), config.Clone())
	if err != nil {
		t.Fatalf("handshake with the configured CA failed: %v", err)
	}
	_ = conn.Close()
}

// TestBuildRejectsUnusableCABundles fails closed for every way a CA file can be
// wrong. Error messages must never echo the file contents.
func TestBuildRejectsUnusableCABundles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const secretMarker = "sensitive-file-content-marker"
	cases := []struct {
		name string
		path string
	}{
		{"missing file", filepath.Join(dir, "missing.pem")},
		{"empty file", write("empty.pem", "")},
		{"not pem", write("garbage.pem", secretMarker+" not a pem bundle\n")},
		{"no certificate", write("key-only.pem", "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n")},
		{"invalid certificate", write("invalid.pem", "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")},
		{"oversized", write("oversized.pem", strings.Repeat(secretMarker, MaxCAFileBytes/len(secretMarker)+2))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, err := Build(tc.path, false, Version12)
			if err == nil || config != nil {
				t.Fatalf("Build(%s) = %v, %v; want error", tc.name, config, err)
			}
			if strings.Contains(err.Error(), secretMarker) {
				t.Fatalf("error leaked file contents: %v", err)
			}
		})
	}
}

func TestBuildMinVersion(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  uint16
	}{
		{"", tls.VersionTLS12},
		{Version12, tls.VersionTLS12},
		{Version13, tls.VersionTLS13},
	} {
		config, err := Build("", false, tc.value)
		if err != nil || config.MinVersion != tc.want {
			t.Fatalf("Build(minVersion=%q) = %v, %v", tc.value, config, err)
		}
	}
	for _, value := range []string{"1.1", "1.0", "2", "TLS1.2", "tls1.2", "1.2 "} {
		if config, err := Build("", false, value); err == nil || config != nil {
			t.Fatalf("Build(minVersion=%q) accepted", value)
		}
	}
}

// TestBuildInsecureSkipVerifyOnlyWhenExplicit proves the flag is honored and
// that it is the only way to skip verification: a server signed by an unknown
// CA is refused by default and accepted with the explicit override.
func TestBuildInsecureSkipVerifyOnlyWhenExplicit(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := tlsPair(t, ca)
	defer server.Close()

	secure, err := Build("", false, Version12)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.Dial("tcp", server.Addr().String(), secure.Clone()); err == nil {
		t.Fatal("handshake with an unknown CA succeeded without insecure mode")
	}

	insecureConfig, err := Build("", true, Version12)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.Dial("tcp", server.Addr().String(), insecureConfig.Clone())
	if err != nil {
		t.Fatalf("insecure handshake failed: %v", err)
	}
	_ = conn.Close()
}

// TestBuildConfigIsReusableUnderConcurrency shares one Build result between
// many handshakes; the race detector fails the test if a client mutates it.
func TestBuildConfigIsReusableUnderConcurrency(t *testing.T) {
	ca := tlstest.NewCA(t)
	config, err := Build(ca.File(), false, Version12)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for index := 0; index < 16; index++ {
		server := tlsPair(t, ca)
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			defer server.Close()
			conn, err := tls.Dial("tcp", addr, config.Clone())
			if err != nil {
				errs <- err
				return
			}
			_ = conn.Close()
		}(server.Addr().String())
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("shared config handshake failed: %v", err)
	}
}

// tlsPair starts a loopback TLS server whose certificate is signed by ca and
// returns it together with the served certificate.
func tlsPair(t testing.TB, ca *tlstest.CA) net.Listener {
	t.Helper()
	certificate := ca.ServerCertificate(t, "127.0.0.1", "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}})
	if err != nil {
		t.Fatalf("start test TLS listener: %v", err)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = conn.(*tls.Conn).Handshake()
				_ = conn.Close()
			}()
		}
	}()
	return listener
}
