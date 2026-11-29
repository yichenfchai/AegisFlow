package httpapi

import (
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/yichenfchai/AegisFlow/backend/internal/repoauth"
)

// Private repository credentials (batch H1). A project may carry exactly one
// encrypted HTTPS-token credential (optional username + token/password). The
// token is write-only: no handler returns it, and the metadata read reports only
// configured/kind/username/updater/timestamp. The build worker resolves the
// plaintext through the service's internal ForBuild path, never through HTTP.
// Without AEGIS_SECRET_KEY, set/clear answer 503 secrets_not_configured (the
// same vocabulary as the independent secret store) while the metadata read keeps
// working.

// repoCredentialError maps credential-store failures to the shared envelope.
func (s *Server) repoCredentialError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, repoauth.ErrNotConfigured):
		s.fail(c, 503, "secrets_not_configured", "secrets are not configured")
	case errors.Is(err, repoauth.ErrValidation):
		s.fail(c, 400, "validation_failed", "kind must be https_token; username 0-256 bytes without control characters; token 1-4096 bytes without control characters; the project repoUrl must be https:// (loopback http:// only: localhost, 127.0.0.0/8, ::1) without inline credentials; SSH private keys are not supported")
	case errors.Is(err, repoauth.ErrForbidden):
		s.fail(c, 403, "forbidden", "only a project maintainer or a global admin can manage repository credentials")
	case errors.Is(err, repoauth.ErrNotFound):
		s.fail(c, 404, "not_found", "resource not found")
	default:
		s.logger.ErrorContext(c.Request.Context(), "repository credential request failed", "requestId", requestID(c), "error", err)
		s.fail(c, 500, "internal_error", "internal server error")
	}
}

// getRepoCredential returns the credential metadata of a project the caller can
// see. A project without a stored credential reports configured=false; the
// response has no token or ciphertext field by construction.
func (s *Server) getRepoCredential(c *gin.Context) {
	if s.repoCredentials == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	metadata, err := s.repoCredentials.GetMetadata(c.Request.Context(), actorFrom(c), c.Param("id"))
	if err != nil {
		s.repoCredentialError(c, err)
		return
	}
	s.respond(c, 200, metadata)
}

// putRepoCredential upserts the project's encrypted HTTPS-token credential and
// returns the stored metadata (never the token). Both fields other than the
// optional username are mandatory; the strict JSON decoder already rejects
// unknown and null fields.
func (s *Server) putRepoCredential(c *gin.Context) {
	if s.repoCredentials == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input struct {
		Kind     string `json:"kind"`
		Username string `json:"username"`
		Token    string `json:"token"`
	}
	if !s.decode(c, &input) {
		return
	}
	metadata, err := s.repoCredentials.Set(c.Request.Context(), actorFrom(c), c.Param("id"), input.Kind, input.Username, input.Token)
	if err != nil {
		s.repoCredentialError(c, err)
		return
	}
	s.respond(c, 200, metadata)
}

// deleteRepoCredential clears the project's credential. The operation is
// idempotent: clearing an absent credential still returns 200 and writes no
// audit row (no state change).
func (s *Server) deleteRepoCredential(c *gin.Context) {
	if s.repoCredentials == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	if err := s.repoCredentials.Clear(c.Request.Context(), actorFrom(c), c.Param("id")); err != nil {
		s.repoCredentialError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"cleared": true})
}
