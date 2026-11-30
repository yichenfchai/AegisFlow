package httpapi

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// publicConfig is the session-less deployment probe consumed by the browser
// before login. It intentionally returns exactly one field: the optional DNS
// base domain used for tenant subdomain routing. Tenant lists, origins,
// authentication features and every other deployment setting stay private;
// the response is never cached (the global middleware sets no-store, matching
// every other API response).
//
// When AEGIS_TENANT_BASE_DOMAIN is unset the field is null and the login page
// keeps its previous behavior (no subdomain prefill); the browser must not
// infer a workspace from an empty string, so the contract distinguishes the two
// with an explicit null.
func (s *Server) publicConfig(c *gin.Context) {
	if s.tenantBaseDomain == "" {
		s.respond(c, http.StatusOK, gin.H{"tenantBaseDomain": nil})
		return
	}
	s.respond(c, http.StatusOK, gin.H{"tenantBaseDomain": s.tenantBaseDomain})
}
