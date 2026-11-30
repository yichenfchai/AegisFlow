package httpapi

import (
	"time"

	"github.com/gin-gonic/gin"
)

// Signed artifact distribution endpoint (batch "产物分发"). The deployment target
// is not an AegisFlow user and cannot present a Bearer token, so the deploy
// payload carries a short-lived URL whose query string is signed with the
// deployment-wide AEGIS_ARTIFACT_DOWNLOAD_SECRET. This handler is outside every
// session group on purpose: the token is the authorization. Without the secret
// the endpoint answers 503 (a documented "feature not configured" answer, not a
// 404 path guess), so an upgrade that does not configure distribution keeps the
// existing authenticated download as the only way to fetch artifact bytes.
//
// Security boundaries of this endpoint:
//   - every malformed, expired or wrongly signed request is one uniform 401; the
//     response never says which part failed, so it cannot be used as an oracle;
//   - the signature covers buildId, artifactId and the expiry with HMAC-SHA256
//     and is compared in constant time;
//   - no session, tenant or role is consulted: possession of a valid token
//     authorizes exactly one artifact until it expires. Rotating the secret
//     invalidates every outstanding URL; the TTL bounds the exposure window;
//   - the URL appears in the deployment target's request/access logs by design,
//     so the TTL should stay short and the secret must not be reused elsewhere;
//   - the response headers match the authenticated download (safe ASCII file
//     name, Content-Length, ETag SHA-256, private/no-store), and the global
//     Origin/Sec-Fetch-Site middleware rules still apply (a deployment target
//     uses a plain HTTP client, not a cross-site browser navigation).
func (s *Server) downloadPublicArtifact(c *gin.Context) {
	if s.builds == nil || !s.builds.ArtifactDistributionEnabled() {
		s.fail(c, 503, "dependencies_unavailable", "artifact distribution is not configured")
		return
	}
	buildID := c.Query("buildId")
	artifactID := c.Query("artifactId")
	if !s.builds.VerifyArtifactDownload(buildID, artifactID, c.Query("expires"), c.Query("signature"), time.Now()) {
		s.fail(c, 401, "unauthorized", "missing, invalid or expired artifact download token")
		return
	}
	artifact, reader, err := s.builds.OpenPublicArtifact(c.Request.Context(), buildID, artifactID)
	if err != nil {
		s.buildError(c, err)
		return
	}
	defer reader.Close()
	s.streamArtifact(c, buildID, artifact, reader)
}
