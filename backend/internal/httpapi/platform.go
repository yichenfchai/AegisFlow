// Platform console HTTP surface (batch G2): tenant management routes that are
// available only to accounts whose database is_platform_admin flag is set. The
// flag is read from the authenticated session user on every request (it is not
// in the JWT), so a promote/demote applies immediately. These routes never
// widen tenant-scoped authorization: a platform administrator still sees only
// their own tenant's projects/builds/audit through the normal API.
package httpapi

import (
	"errors"

	"github.com/gin-gonic/gin"

	"github.com/yichenfchai/AegisFlow/backend/internal/platform"
)

// requirePlatformAdmin rejects authenticated accounts without the deployment-
// wide platform-administration capability. It must be mounted after
// authenticate(), which answers 401 for missing/invalid sessions.
func (s *Server) requirePlatformAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !currentUser(c).IsPlatformAdmin {
			s.fail(c, 403, "forbidden", "platform administrator capability required")
			return
		}
		c.Next()
	}
}

// platformError maps the platform service's errors to the shared error envelope.
func (s *Server) platformError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, platform.ErrValidation):
		s.fail(c, 400, "validation_failed", "slug must be 1-32 lowercase letters, digits and inner hyphens; name 1-64 bytes on one line; adminEmail a valid email; adminPassword 12-72 bytes; status active|suspended")
	case errors.Is(err, platform.ErrSelfSuspend):
		// A distinct 409 code and a clear message so the console can explain why
		// the action is disabled; suspension would invalidate the caller's own
		// session.
		s.fail(c, 409, "self_suspend_forbidden", "cannot suspend the tenant the calling platform administrator belongs to")
	case errors.Is(err, platform.ErrConflict):
		s.fail(c, 409, "conflict", "tenant slug already exists")
	case errors.Is(err, platform.ErrNotFound):
		s.fail(c, 404, "not_found", "tenant not found")
	default:
		s.logger.ErrorContext(c.Request.Context(), "platform tenant request failed", "requestId", requestID(c), "error", err)
		s.fail(c, 500, "internal_error", "internal server error")
	}
}

// listPlatformTenants pages all tenants of the deployment with per-tenant user
// and project counts, optionally filtered by status.
func (s *Server) listPlatformTenants(c *gin.Context) {
	if s.platform == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	limit, offset, ok := s.page(c)
	if !ok {
		return
	}
	items, total, err := s.platform.List(c.Request.Context(), c.Query("status"), limit, offset)
	if err != nil {
		s.platformError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items, "total": total, "limit": limit, "offset": offset})
}

// createPlatformTenant atomically creates a tenant and its first administrator.
// The response never contains the password or any credential.
func (s *Server) createPlatformTenant(c *gin.Context) {
	if s.platform == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input struct {
		Slug          string `json:"slug"`
		Name          string `json:"name"`
		AdminEmail    string `json:"adminEmail"`
		AdminPassword string `json:"adminPassword"`
	}
	if !s.decode(c, &input) {
		return
	}
	created, err := s.platform.Create(c.Request.Context(), actorFrom(c), platform.CreateInput{
		Slug: input.Slug, Name: input.Name, AdminEmail: input.AdminEmail, AdminPassword: input.AdminPassword,
	})
	s.logger.InfoContext(c.Request.Context(), "platform.tenant.create", "actorId", currentUser(c).ID, "requestId", c.Request.Context().Value(requestIDKey), "success", err == nil)
	if err != nil {
		s.platformError(c, err)
		return
	}
	s.respond(c, 201, created)
}

// updatePlatformTenant changes a tenant's display name and/or status. At least
// one field is required; suspending the caller's own tenant is refused so the
// platform administrator cannot lock themselves out.
func (s *Server) updatePlatformTenant(c *gin.Context) {
	if s.platform == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input struct {
		Name   *string `json:"name"`
		Status *string `json:"status"`
	}
	if !s.decode(c, &input) {
		return
	}
	if input.Name == nil && input.Status == nil {
		s.fail(c, 400, "invalid_request", "at least one of name or status is required")
		return
	}
	tenant, err := s.platform.Update(c.Request.Context(), actorFrom(c), c.Param("tenantId"), platform.UpdateInput{Name: input.Name, Status: input.Status})
	if err != nil {
		s.platformError(c, err)
		return
	}
	s.respond(c, 200, tenant)
}
