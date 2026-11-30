package builds

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testArtifactSignature recomputes the documented signature independently of the
// service implementation: hex(HMAC-SHA256(secret, buildId + "\n" + artifactId +
// "\n" + expires)).
func testArtifactSignature(secret []byte, buildID, artifactID string, expires int64) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = fmt.Fprintf(mac, "%s\n%s\n%d", buildID, artifactID, expires)
	return hex.EncodeToString(mac.Sum(nil))
}

// distributionService returns a service with artifact storage, one stored
// artifact and signed distribution enabled.
func distributionService(t *testing.T) (*Service, string, string, string, []byte) {
	t.Helper()
	s, root := artifactTestService(t, DefaultArtifactMaxBytes, DefaultArtifactMaxFiles)
	buildID, artifactID := seedStoredArtifact(t, s, root, "signed artifact bytes", time.Now().Unix())
	secret := []byte("0123456789abcdef0123456789abcdef")
	s.WithArtifactDistribution(secret, "https://aegis.example.com/", 15*time.Minute)
	return s, root, buildID, artifactID, secret
}

// TestArtifactDownloadSignatureRoundTrip proves the generated absolute URL shape,
// the exact signature, the TTL-derived expiry and the constant-time verification
// result for every single-field tamper.
func TestArtifactDownloadSignatureRoundTrip(t *testing.T) {
	s, _, buildID, artifactID, secret := distributionService(t)
	now := time.Unix(1_800_000_000, 0)
	downloadURL, expires, ok := s.SignedArtifactDownload(buildID, artifactID, now)
	if !ok {
		t.Fatal("signing disabled")
	}
	if want := now.Add(15 * time.Minute).Unix(); expires != want {
		t.Fatalf("expires = %d, want %d", expires, want)
	}
	parsed, err := url.Parse(downloadURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "https" || parsed.Host != "aegis.example.com" || parsed.Path != "/api/v1/artifacts/download" {
		t.Fatalf("download URL = %q", downloadURL)
	}
	query := parsed.Query()
	if query.Get("buildId") != buildID || query.Get("artifactId") != artifactID ||
		query.Get("expires") != strconv.FormatInt(expires, 10) {
		t.Fatalf("query = %v", query)
	}
	wantSignature := testArtifactSignature(secret, buildID, artifactID, expires)
	if query.Get("signature") != wantSignature {
		t.Fatalf("signature = %q, want %q", query.Get("signature"), wantSignature)
	}
	// A valid token verifies through its last second inclusive, then expires.
	if !s.VerifyArtifactDownload(buildID, artifactID, query.Get("expires"), query.Get("signature"), now) {
		t.Fatal("fresh token rejected")
	}
	if !s.VerifyArtifactDownload(buildID, artifactID, query.Get("expires"), query.Get("signature"), time.Unix(expires, 0)) {
		t.Fatal("token rejected at its last valid second")
	}
	for _, at := range []time.Time{time.Unix(expires+1, 0), time.Unix(expires+3600, 0)} {
		if s.VerifyArtifactDownload(buildID, artifactID, query.Get("expires"), query.Get("signature"), at) {
			t.Fatalf("expired token accepted at %s", at)
		}
	}
	// Every canonical field is covered by the signature.
	tampered := []struct{ buildID, artifactID, expires, signature string }{
		{"build-0000000000000002", artifactID, query.Get("expires"), query.Get("signature")},
		{buildID, "artifact-00000000000002", query.Get("expires"), query.Get("signature")},
		{buildID, artifactID, strconv.FormatInt(expires+1, 10), query.Get("signature")},
		{buildID, artifactID, query.Get("expires"), strings.Repeat("0", 64)},
		{buildID, artifactID, query.Get("expires"), ""},
		{buildID, artifactID, query.Get("expires"), "sha256=" + wantSignature},
		{buildID, artifactID, "not-a-number", query.Get("signature")},
	}
	for _, tc := range tampered {
		if s.VerifyArtifactDownload(tc.buildID, tc.artifactID, tc.expires, tc.signature, now) {
			t.Fatalf("tampered token accepted: %+v", tc)
		}
	}
}

// TestArtifactDistributionDisabledKeepsFeatureOff proves the default (no secret)
// generates no URL and verifies nothing, so an upgrade without the feature is
// unchanged.
func TestArtifactDistributionDisabledKeepsFeatureOff(t *testing.T) {
	s, root := gcTestEnv(t)
	buildID, artifactID := seedStoredArtifact(t, s, root, "bytes", time.Now().Unix())
	if s.ArtifactDistributionEnabled() {
		t.Fatal("distribution enabled without a secret")
	}
	if downloadURL, expires, ok := s.SignedArtifactDownload(buildID, artifactID, time.Now()); ok || downloadURL != "" || expires != 0 {
		t.Fatalf("disabled signing returned %q %d %v", downloadURL, expires, ok)
	}
	if s.VerifyArtifactDownload(buildID, artifactID, "1800000000", strings.Repeat("a", 64), time.Now()) {
		t.Fatal("disabled distribution verified a token")
	}
	// A partially wired service (secret but no origin) must sign nothing either.
	s.WithArtifactDistribution([]byte("0123456789abcdef"), "", 15*time.Minute)
	if s.ArtifactDistributionEnabled() {
		t.Fatal("distribution enabled without a public base URL")
	}
	// Without artifact storage the session-less open path is a 404, never a 500.
	if _, _, err := s.OpenPublicArtifact(context.Background(), buildID, artifactID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open without storage error = %v", err)
	}
}

// TestArtifactDistributionSecretRotation proves rotating the secret invalidates
// every outstanding URL, which is the documented way to revoke distribution.
func TestArtifactDistributionSecretRotation(t *testing.T) {
	s, _, buildID, artifactID, _ := distributionService(t)
	now := time.Unix(1_800_000_000, 0)
	downloadURL, expires, ok := s.SignedArtifactDownload(buildID, artifactID, now)
	if !ok {
		t.Fatal("signing disabled")
	}
	query, err := url.ParseQuery(strings.SplitN(downloadURL, "?", 2)[1])
	if err != nil {
		t.Fatal(err)
	}
	rotated := New(s.db, s.projects).WithArtifactDistribution([]byte("fedcba9876543210fedcba9876543210"), "https://aegis.example.com", 15*time.Minute)
	if rotated.VerifyArtifactDownload(buildID, artifactID, query.Get("expires"), query.Get("signature"), time.Unix(expires, 0)) {
		t.Fatal("token signed with the retired secret still verifies")
	}
}

// TestOpenPublicArtifactMissingAndInvalid proves the session-less file open maps
// storage failures to the same errors as the authenticated path.
func TestOpenPublicArtifactMissingAndInvalid(t *testing.T) {
	s, root, buildID, artifactID, _ := distributionService(t)
	artifact, reader, err := s.OpenPublicArtifact(context.Background(), buildID, artifactID)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Size != int64(len(content)) || artifact.Size != int64(len("signed artifact bytes")) {
		t.Fatalf("artifact size = %d content = %d", artifact.Size, len(content))
	}
	if _, _, err = s.OpenPublicArtifact(context.Background(), buildID, "missing-0000000000000001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown artifact error = %v", err)
	}
	if _, _, err = s.OpenPublicArtifact(context.Background(), "short", artifactID); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid build id error = %v", err)
	}
	var storageKey string
	if err = s.db.QueryRow(`SELECT storage_key FROM build_artifacts WHERE id=$1`, artifactID).Scan(&storageKey); err != nil {
		t.Fatal(err)
	}
	// Removing the stored file out from under the row is a 404, not a 500.
	if err = os.Remove(filepath.Join(root, filepath.FromSlash(storageKey))); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.OpenPublicArtifact(context.Background(), buildID, artifactID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing file error = %v", err)
	}
}
