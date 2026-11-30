package httpapi

import (
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"

	"github.com/yichenfchai/AegisFlow/backend/internal/saml"
)

// samlEnabled reports whether the SAML 2.0 service provider is wired. A nil
// service means the deployment does not configure SAML at all.
func (s *Server) samlEnabled() bool { return s.saml != nil }

// isSAMLACSRequest reports whether the request is the configured assertion
// consumer POST. It is the second documented exception to the global
// cross-site/Origin rejection (the OIDC callback navigation is the first): the
// browser posts the signed assertion from the IdP's origin, so neither
// Sec-Fetch-Site nor Origin can be a same-origin signal. The ACS itself has no
// ambient authority: the signature, audience, recipient, time conditions and
// InResponseTo are validated before a session is created, and it never reads a
// cookie-authorized resource.
func (s *Server) isSAMLACSRequest(request *http.Request) bool {
	return s.saml != nil && request.Method == http.MethodPost && request.URL.Path == s.saml.ACSPath()
}

// samlMetadata serves the SP metadata XML consumed by the IdP. It carries no
// secret: the IdP needs the SP certificate and ACS URL to configure the trust.
func (s *Server) samlMetadata(c *gin.Context) {
	if !s.samlEnabled() {
		s.fail(c, http.StatusNotFound, "not_found", "endpoint not found")
		return
	}
	c.Data(http.StatusOK, "application/samlmetadata+xml", s.saml.Metadata())
}

// samlLogin starts the SP-initiated flow. Only a site-relative redirect target
// is accepted; the value is stored in the request-tracking cookie and never
// trusted from RelayState. The route shares the password-login Redis quota
// (fail closed) so unauthenticated callers cannot grow one tracked request per
// request without bound.
func (s *Server) samlLogin(c *gin.Context) {
	if !s.samlEnabled() {
		s.fail(c, http.StatusNotFound, "not_found", "endpoint not found")
		return
	}
	if !s.loginAttempt(c) {
		return
	}
	redirectTo := saml.SafeRedirect(c.Query("redirect"))
	location, err := s.saml.BeginLogin(c.Writer, c.Request, redirectTo)
	if err != nil {
		s.logger.ErrorContext(c.Request.Context(), "SAML login start failed", "requestId", requestID(c), "error", err)
		s.redirectSAMLFailure(c, saml.CodeServerError)
		return
	}
	c.Redirect(http.StatusFound, location)
}

// samlACS completes the flow. Every failure is a 302 to /login?saml_error=<fixed
// code>; the assertion, its attributes and the library's validation error never
// reach the browser or the logs. Success sets the same refresh cookie as a
// password login and redirects to the validated site-relative target.
func (s *Server) samlACS(c *gin.Context) {
	if !s.samlEnabled() {
		s.fail(c, http.StatusNotFound, "not_found", "endpoint not found")
		return
	}
	if !s.loginAttempt(c) {
		return
	}
	// Bound the form before the library parses it: http.Request.ParseForm would
	// otherwise accept up to 10 MiB (SAML core requires the entire response to
	// be posted, so this is the only transport limit).
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, saml.MaxACSBodyBytes)
	if err := c.Request.ParseForm(); err != nil {
		s.logger.WarnContext(c.Request.Context(), "SAML assertion body rejected", "requestId", requestID(c), "error", err)
		s.redirectSAMLFailure(c, saml.CodeAssertionInvalid)
		return
	}
	tokens, redirectTo, err := s.saml.Complete(c.Request.Context(), c.Writer, c.Request, requestID(c))
	if err != nil {
		code := saml.CodeOf(err)
		s.logger.InfoContext(c.Request.Context(), "auth.saml", "requestId", requestID(c), "success", false, "code", string(code))
		s.redirectSAMLFailure(c, code)
		return
	}
	s.setRefreshCookie(c, tokens)
	s.logger.InfoContext(c.Request.Context(), "auth.saml", "requestId", requestID(c), "success", true)
	c.Redirect(http.StatusFound, redirectTo)
}

// redirectSAMLFailure sends the browser back to the login page with a fixed
// error code. Unknown codes are collapsed to server_error so an internal error
// can never name itself.
func (s *Server) redirectSAMLFailure(c *gin.Context, code saml.ErrorCode) {
	if !saml.ValidErrorCode(code) {
		code = saml.CodeServerError
	}
	c.Redirect(http.StatusFound, "/login?saml_error="+url.QueryEscape(string(code)))
}
