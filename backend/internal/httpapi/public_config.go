package httpapi

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// publicConfig is the session-less deployment probe consumed by the browser
// before login. It returns exactly two fields: the optional DNS base domain
// used for tenant subdomain routing (null when AEGIS_TENANT_BASE_DOMAIN is
// unset) and whether SAML 2.0 single sign-on is configured. Tenant lists,
// origins, IdP URLs and every other deployment setting stay private; the
// response is never cached (the global middleware sets no-store, matching
// every other API response).
//
// The browser must not infer a workspace from an empty string, so the contract
// distinguishes "unconfigured" from "configured" with an explicit null. When
// SAML is disabled the probe still answers 200 with samlEnabled=false; the
// login page keeps its previous password-only behavior in that case.
func (s *Server) publicConfig(c *gin.Context) {
	var tenantBaseDomain any
	if s.tenantBaseDomain != "" {
		tenantBaseDomain = s.tenantBaseDomain
	}
	s.respond(c, http.StatusOK, gin.H{
		"tenantBaseDomain": tenantBaseDomain,
		"samlEnabled":      s.samlEnabled(),
	})
}
