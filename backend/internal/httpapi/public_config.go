package httpapi

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// publicConfig is the session-less deployment probe consumed by the browser
// before login. It returns exactly two fields: the optional DNS base domain used
// for tenant subdomain routing (always null in this batch; enhancement batch 7
// fills it in) and whether SAML 2.0 single sign-on is configured. Tenant lists,
// Origin allowlists, IdP URLs and every other deployment setting stay private;
// the response is never cached (the global middleware sets no-store, matching
// every other API response).
func (s *Server) publicConfig(c *gin.Context) {
	s.respond(c, http.StatusOK, gin.H{
		"tenantBaseDomain": nil,
		"samlEnabled":      s.samlEnabled(),
	})
}
