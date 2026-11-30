package builds

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

// Signed artifact distribution (batch "产物分发"). A deployment target is not an
// AegisFlow user and cannot present a Bearer token, so an operator-configured
// deployment-wide secret signs the (buildId, artifactId, expires) triple and a
// short-lived URL is appended to the deploy payload. The endpoint that serves it
// is public in the session sense; the token is the authorization. The existing
// Bearer-authenticated download route is untouched, and without the secret the
// whole feature is disabled (no URL in payloads, endpoint 503).

const (
	// artifactDownloadPath is the public signed-download endpoint. It is fixed so
	// the service and the OpenAPI contract cannot drift apart.
	artifactDownloadPath = "/api/v1/artifacts/download"
	// artifactSignatureVersion is the exact signed string separator layout:
	// buildId "\n" artifactId "\n" expires. Any future change must use a new
	// path or a version prefix instead of reinterpreting these tokens.
	artifactSignatureMessage = "%s\n%s\n%d"
)

// DefaultArtifactDownloadTTL is the fallback signed-URL lifetime used when a
// caller wires the feature without a TTL. The configuration layer always passes
// a validated value in production (default 15m, 1m-60m).
const DefaultArtifactDownloadTTL = 15 * time.Minute

// WithArtifactDistribution enables signed, session-less artifact download URLs.
// The secret is the master switch: a nil/empty secret disables the feature
// completely, and a non-positive TTL falls back to the documented default. The
// secret is copied so a caller cannot mutate it after wiring; it is never logged.
// Validation of the 16-256 byte secret and of the absolute origin happens in the
// configuration layer (config.Load) so a bad value fails startup.
func (s *Service) WithArtifactDistribution(secret []byte, publicBaseURL string, ttl time.Duration) *Service {
	s.artifactDownloadSecret = append([]byte(nil), secret...)
	s.artifactPublicBaseURL = strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
	if ttl <= 0 {
		ttl = DefaultArtifactDownloadTTL
	}
	s.artifactDownloadTTL = ttl
	return s
}

// ArtifactDistributionEnabled reports whether signed download URLs can be
// generated. It requires the secret, the absolute origin and a positive TTL, so
// a partially wired service keeps the feature off instead of signing URLs it
// could never hand out.
func (s *Service) ArtifactDistributionEnabled() bool {
	return len(s.artifactDownloadSecret) > 0 && s.artifactPublicBaseURL != "" && s.artifactDownloadTTL > 0
}

// artifactDownloadSigner is the exact HMAC input. It is a separate function so
// the signing and verification paths can never disagree on the separators.
func artifactDownloadSigner(secret []byte, buildID, artifactID string, expires int64) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = fmt.Fprintf(mac, artifactSignatureMessage, buildID, artifactID, expires)
	return mac.Sum(nil)
}

// SignedArtifactDownload builds the absolute signed download URL of one live
// artifact. ok is false when distribution is disabled or one of the ids is
// malformed, in which case the caller sends only artifact metadata. The URL is
// never logged: it is a bearer capability for the artifact bytes until expires.
func (s *Service) SignedArtifactDownload(buildID, artifactID string, now time.Time) (downloadURL string, expires int64, ok bool) {
	if !s.ArtifactDistributionEnabled() || !auth.ValidID(buildID) || !auth.ValidID(artifactID) {
		return "", 0, false
	}
	expires = now.Add(s.artifactDownloadTTL).Unix()
	signature := hex.EncodeToString(artifactDownloadSigner(s.artifactDownloadSecret, buildID, artifactID, expires))
	query := url.Values{}
	query.Set("buildId", buildID)
	query.Set("artifactId", artifactID)
	query.Set("expires", strconv.FormatInt(expires, 10))
	query.Set("signature", signature)
	return s.artifactPublicBaseURL + artifactDownloadPath + "?" + query.Encode(), expires, true
}

// VerifyArtifactDownload checks one signed download request: the ids shape, the
// expiry and the constant-time HMAC comparison. Every failure returns false so
// the HTTP layer can answer one uniform 401 (no detail about which part failed).
// A token is valid while now does not pass expires: the deploy payload's
// expiresAt therefore means the last usable second.
func (s *Service) VerifyArtifactDownload(buildID, artifactID, expiresRaw, signature string, now time.Time) bool {
	if !s.ArtifactDistributionEnabled() || !auth.ValidID(buildID) || !auth.ValidID(artifactID) {
		return false
	}
	expires, err := strconv.ParseInt(expiresRaw, 10, 64)
	if err != nil {
		return false
	}
	provided, err := hex.DecodeString(signature)
	if err != nil || len(provided) != sha256.Size {
		return false
	}
	expected := artifactDownloadSigner(s.artifactDownloadSecret, buildID, artifactID, expires)
	if !hmac.Equal(provided, expected) {
		return false
	}
	return now.Unix() <= expires
}

// OpenPublicArtifact resolves one artifact for the signed public endpoint
// without any user session: the verified token is the authorization and a
// storage key never leaves the server. A database row whose file is missing or
// no longer a regular file is ErrNotFound (404), never an internal error, so a
// concurrent artifact GC and a stale download token behave like the authenticated
// route. The caller owns the returned file handle.
func (s *Service) OpenPublicArtifact(ctx context.Context, buildID, artifactID string) (*Artifact, *os.File, error) {
	if !auth.ValidID(buildID) {
		return nil, nil, fmt.Errorf("%w: invalid build id", ErrValidation)
	}
	if !auth.ValidID(artifactID) {
		return nil, nil, fmt.Errorf("%w: invalid artifact id", ErrValidation)
	}
	artifact, err := scanArtifact(s.db.QueryRowContext(ctx, `SELECT `+buildArtifactColumns+` FROM build_artifacts
	 WHERE id=$1 AND build_id=$2`, artifactID, buildID), buildID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	file, err := s.openStoredArtifact(artifact)
	if err != nil {
		return nil, nil, err
	}
	return artifact, file, nil
}

// openStoredArtifact opens the stored bytes of one artifact after proving the
// storage key resolves inside the artifact root. It is shared by the
// authenticated and the signed download paths so both behave identically on a
// missing file (ErrNotFound) and on a key that escaped the root (internal error).
func (s *Service) openStoredArtifact(artifact *Artifact) (*os.File, error) {
	if !s.artifactsEnabled() {
		return nil, ErrNotFound
	}
	target := filepath.Join(s.artifactRoot, filepath.FromSlash(artifact.StorageKey))
	if err := ensureWithinRoot(s.artifactRoot, target); err != nil {
		return nil, fmt.Errorf("artifact storage key is invalid: %w", err)
	}
	file, err := os.Open(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, ErrNotFound
	}
	return file, nil
}
