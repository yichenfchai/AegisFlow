package httpapi

import (
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/yichenfchai/AegisFlow/backend/internal/repoauth"
)

// Private repository credentials. A project may carry exactly one encrypted
// credential: an HTTPS token (optional username + token/password, batch H1) or
// an SSH deploy key (unencrypted private key + known_hosts, enhancement batch
// 4). Key material is write-only: no handler returns it, and the metadata read
// reports only configured/kind/username/updater/timestamp. The build worker
// resolves the plaintext through the service's internal ForBuild path, never
// through HTTP. Without AEGIS_SECRET_KEY, set/clear answer 503
// secrets_not_configured (the same vocabulary as the independent secret store)
// while the metadata read keeps working.

// repoCredentialError maps credential-store failures to the shared envelope.
// The more specific SSH validation failures get their own stable error code so
// the UI can explain them in Chinese without parsing backend messages; every
// code is a 400 validation failure and none echoes key material.
func (s *Server) repoCredentialError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, repoauth.ErrNotConfigured):
		s.fail(c, 503, "secrets_not_configured", "secrets are not configured")
	case errors.Is(err, repoauth.ErrEncryptedPrivateKey):
		s.fail(c, 400, "encrypted_private_key", "the SSH private key is passphrase-protected; deploy keys must be unencrypted")
	case errors.Is(err, repoauth.ErrInvalidPrivateKey):
		s.fail(c, 400, "invalid_private_key", "privateKey must be a valid unencrypted OpenSSH or PEM private key of at most 32768 bytes")
	case errors.Is(err, repoauth.ErrInvalidKnownHosts):
		s.fail(c, 400, "invalid_known_hosts", "knownHosts must be a known_hosts file with at least one host key line and no invalid lines")
	case errors.Is(err, repoauth.ErrRepoKindMismatch):
		s.fail(c, 400, "repo_kind_mismatch", "the project repoUrl transport does not match the credential kind")
	case errors.Is(err, repoauth.ErrValidation):
		s.fail(c, 400, "validation_failed", "kind must be https_token or ssh_key; https_token takes username (0-256 bytes) and token (1-4096 bytes) on an https:// (loopback http:// only) repoUrl; ssh_key takes privateKey and knownHosts (1-32768 bytes each) on an ssh:// or git@host:path repoUrl; no inline credentials; the credential kind must match the repoUrl transport")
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
// response has no token, private key, known_hosts or ciphertext field by
// construction.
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

// putRepoCredential upserts the project's encrypted repository credential and
// returns the stored metadata (never key material). The strict JSON decoder
// already rejects unknown and null fields; per-kind required/forbidden fields
// are enforced by the credential store.
func (s *Server) putRepoCredential(c *gin.Context) {
	if s.repoCredentials == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input struct {
		Kind       string `json:"kind"`
		Username   string `json:"username"`
		Token      string `json:"token"`
		PrivateKey string `json:"privateKey"`
		KnownHosts string `json:"knownHosts"`
	}
	if !s.decode(c, &input) {
		return
	}
	metadata, err := s.repoCredentials.Set(c.Request.Context(), actorFrom(c), c.Param("id"), repoauth.SetInput{
		Kind:       input.Kind,
		Username:   input.Username,
		Token:      input.Token,
		PrivateKey: input.PrivateKey,
		KnownHosts: input.KnownHosts,
	})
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
