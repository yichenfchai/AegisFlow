// Package platform implements the deployment-wide tenant-management surface
// behind /api/v1/platform/tenants (batch G2). It is deliberately separate from
// the tenants package: tenants owns tenant identity primitives, while this
// package owns the platform-administrator workflows that create a tenant
// together with its first administrator and update tenant metadata, always
// writing the business audit row in the actor's tenant inside the same
// transaction.
//
// Authorization is not handled here: the HTTP layer requires an authenticated
// platform administrator (auth.User.IsPlatformAdmin) before calling this
// service. Every tenant-scoped read/write of the normal API stays untouched; a
// platform administrator has no wider access to tenant data than any other
// account.
package platform

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
)

// Audited actions of the platform tenant-management API. Both are written to
// auth_audit with objectType "tenant" in the actor's tenant, in the same
// transaction as the tenant change.
const (
	ActionTenantCreate = "platform.tenant.create"
	ActionTenantUpdate = "platform.tenant.update"
	ObjectTypeTenant   = "tenant"
	ResultSuccess      = "success"
)

var (
	// ErrValidation rejects an invalid slug/name/status/email/password or bad
	// pagination bounds (400 validation_failed).
	ErrValidation = errors.New("validation failed")
	// ErrNotFound means no tenant carries the requested id (404).
	ErrNotFound = errors.New("tenant not found")
	// ErrConflict means the slug is already taken (409).
	ErrConflict = errors.New("conflict")
	// ErrSelfSuspend refuses to suspend the tenant the calling platform
	// administrator belongs to (409): suspending it would invalidate the actor's
	// own sessions and could lock the deployment out of platform management.
	ErrSelfSuspend = errors.New("cannot suspend the caller's own tenant")
)

// Tenant is the platform-console projection of one tenant. It contains exactly
// the public tenant identity plus the per-tenant counts the console shows; no
// account identity or credential material is exposed.
type Tenant struct {
	ID           string `json:"id"`
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	UserCount    int    `json:"userCount"`
	ProjectCount int    `json:"projectCount"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
}

// Admin is the initial tenant administrator summary returned by the create
// operation. The password is never part of it or any other response.
type Admin struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email"`
}

// CreatedTenant is the create response: the new tenant and its first
// administrator identity (never the password).
type CreatedTenant struct {
	Tenant Tenant `json:"tenant"`
	Admin  Admin  `json:"admin"`
}

// CreateInput is the validated input of one tenant creation. The HTTP layer
// decodes it; this package enforces every business rule.
type CreateInput struct {
	Slug          string
	Name          string
	AdminEmail    string
	AdminPassword string
}

// UpdateInput carries the optional tenant patch: at least one field is required.
type UpdateInput struct {
	Name   *string
	Status *string
}

// Service exposes the platform tenant-management operations over PostgreSQL.
type Service struct {
	db *sql.DB
}

// New builds the platform tenant-management service. The database is the same
// shared PostgreSQL used by every other module.
func New(db *sql.DB) *Service { return &Service{db: db} }

// List returns one page of every tenant (across tenants; this is the only
// deployment-wide list in the product) ordered by createdAt then id. status is
// an optional exact filter ("" = all, otherwise active|suspended).
func (s *Service) List(ctx context.Context, status string, limit, offset int) ([]Tenant, int, error) {
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be 1-100 and offset non-negative", ErrValidation)
	}
	if status != "" && status != tenants.StatusActive && status != tenants.StatusSuspended {
		return nil, 0, fmt.Errorf("%w: status must be active or suspended", ErrValidation)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenants WHERE ($1='' OR status=$1)`, status).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.slug,t.name,t.status,
		(SELECT COUNT(*) FROM auth_users u WHERE u.tenant_id=t.id),
		(SELECT COUNT(*) FROM projects p WHERE p.tenant_id=t.id),
		t.created_at,t.updated_at
		FROM tenants t WHERE ($1='' OR t.status=$1)
		ORDER BY t.created_at,t.id LIMIT $2 OFFSET $3`, status, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	list := make([]Tenant, 0)
	for rows.Next() {
		var item Tenant
		if err = rows.Scan(&item.ID, &item.Slug, &item.Name, &item.Status, &item.UserCount, &item.ProjectCount, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, 0, err
		}
		list = append(list, item)
	}
	return list, total, rows.Err()
}

// Create atomically creates a tenant and its first administrator account. Both
// rows and the audit row commit together: a failure at any step rolls the whole
// operation back, so a partially provisioned tenant can never exist. The new
// administrator is a tenant admin and is not a platform administrator (the
// platform capability is an operator decision made through cmd/tenant).
func (s *Service) Create(ctx context.Context, actor auth.Actor, input CreateInput) (*CreatedTenant, error) {
	if actor.TenantID == "" {
		return nil, fmt.Errorf("%w: actor tenant is required", ErrValidation)
	}
	name, err := normalizeTenantName(input.Name)
	if err != nil {
		return nil, err
	}
	if !tenants.ValidSlug(input.Slug) {
		return nil, fmt.Errorf("%w: slug must be 1-32 lowercase letters, digits and inner hyphens", ErrValidation)
	}
	email, err := auth.NormalizeEmail(input.AdminEmail)
	if err != nil {
		return nil, fmt.Errorf("%w: adminEmail must be a valid email address", ErrValidation)
	}
	hash, err := auth.HashPassword(input.AdminPassword)
	if err != nil {
		return nil, fmt.Errorf("%w: adminPassword must be 12-72 bytes", ErrValidation)
	}
	username := auth.UsernameFromEmail(email)
	userID, err := randomID()
	if err != nil {
		return nil, err
	}
	auditID, err := randomID()
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Serialize against the startup default-tenant rename and any other tenant
	// creation, exactly like cmd/tenant.
	if err = dbmigrate.Lock(ctx, tx, "tenants"); err != nil {
		return nil, err
	}
	tenant, err := tenants.CreateInTx(ctx, tx, input.Slug, name)
	if err != nil {
		if errors.Is(err, tenants.ErrInvalidSlug) || errors.Is(err, tenants.ErrValidation) {
			return nil, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		if errors.Is(err, tenants.ErrConflict) {
			return nil, fmt.Errorf("%w: tenant slug %q already exists", ErrConflict, input.Slug)
		}
		return nil, err
	}
	now := time.Now().Unix()
	if _, err = tx.ExecContext(ctx, `INSERT INTO auth_users(id,tenant_id,username,password_hash,display_name,role,is_platform_admin,disabled,created_at,email)
		VALUES($1,$2,$3,$4,$5,'admin',false,0,$6,$7)`,
		userID, tenant.ID, username, hash, username, now, email); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, fmt.Errorf("%w: an account with this email already exists in the tenant", ErrConflict)
		}
		return nil, err
	}
	// The audit row belongs to the actor's tenant (the platform operator's
	// workspace), never to the newly created tenant; detail carries only the
	// public tenant identity and status, no password and no email.
	detail := fmt.Sprintf("tenant=%s slug=%s status=%s name=%s", tenant.ID, tenant.Slug, tenant.Status, tenant.Name)
	if err = writeAudit(ctx, tx, auditID, actor, ActionTenantCreate, tenant.ID, detail); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &CreatedTenant{
		Tenant: Tenant{
			ID: tenant.ID, Slug: tenant.Slug, Name: tenant.Name, Status: tenant.Status,
			UserCount: 1, ProjectCount: 0, CreatedAt: tenant.CreatedAt, UpdatedAt: tenant.UpdatedAt,
		},
		Admin: Admin{ID: userID, Username: username, Email: email},
	}, nil
}

// Update applies the optional name/status patch to one tenant. It refuses to
// suspend the actor's own tenant (ErrSelfSuspend) so a platform administrator
// cannot invalidate their own sessions through the console. The audit row is
// written in the actor's tenant in the same transaction.
func (s *Service) Update(ctx context.Context, actor auth.Actor, tenantID string, input UpdateInput) (*Tenant, error) {
	if actor.TenantID == "" {
		return nil, fmt.Errorf("%w: actor tenant is required", ErrValidation)
	}
	if tenantID == "" || len(tenantID) > 64 {
		return nil, fmt.Errorf("%w: invalid tenant id", ErrValidation)
	}
	if input.Name == nil && input.Status == nil {
		return nil, fmt.Errorf("%w: at least one of name or status is required", ErrValidation)
	}
	var name *string
	if input.Name != nil {
		normalized, err := normalizeTenantName(*input.Name)
		if err != nil {
			return nil, err
		}
		name = &normalized
	}
	if input.Status != nil && *input.Status != tenants.StatusActive && *input.Status != tenants.StatusSuspended {
		return nil, fmt.Errorf("%w: status must be active or suspended", ErrValidation)
	}
	// Self-suspend guard: the actor's tenant comes from the authenticated
	// session, never from the request path/body.
	if input.Status != nil && *input.Status == tenants.StatusSuspended && tenantID == actor.TenantID {
		return nil, ErrSelfSuspend
	}
	auditID, err := randomID()
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	current, err := tenants.ByID(ctx, tx, tenantID)
	if err != nil {
		if errors.Is(err, tenants.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	updated, err := tenants.UpdateInTx(ctx, tx, tenantID, name, input.Status)
	if err != nil {
		if errors.Is(err, tenants.ErrNotFound) {
			return nil, ErrNotFound
		}
		if errors.Is(err, tenants.ErrValidation) {
			return nil, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		return nil, err
	}
	detail := fmt.Sprintf("tenant=%s slug=%s status=%s name=%s", updated.ID, updated.Slug, updated.Status, updated.Name)
	if err = writeAudit(ctx, tx, auditID, actor, ActionTenantUpdate, tenantID, detail); err != nil {
		return nil, err
	}
	item := Tenant{
		ID: updated.ID, Slug: updated.Slug, Name: updated.Name, Status: updated.Status,
		CreatedAt: updated.CreatedAt, UpdatedAt: updated.UpdatedAt,
	}
	if err = tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM auth_users WHERE tenant_id=$1),(SELECT COUNT(*) FROM projects WHERE tenant_id=$1)`,
		current.ID).Scan(&item.UserCount, &item.ProjectCount); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &item, nil
}

// normalizeTenantName trims and validates the platform API display name:
// 1-64 UTF-8 bytes on one line. The CLI keeps its wider 1-128 byte limit; the
// HTTP console documents the stricter bound it renders.
func normalizeTenantName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || name == "" || len(name) > 64 {
		return "", fmt.Errorf("%w: name must be 1-64 UTF-8 bytes", ErrValidation)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", fmt.Errorf("%w: name must be a single line without control characters", ErrValidation)
	}
	return name, nil
}

// writeAudit inserts one platform audit row in the actor's tenant inside the
// caller's transaction, using the same envelope as every other module audit.
func writeAudit(ctx context.Context, tx *sql.Tx, id string, actor auth.Actor, action, objectID, detail string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO auth_audit(id,tenant_id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, actor.TenantID, time.Now().Unix(), actor.ID, actor.Username, action, ObjectTypeTenant, objectID, ResultSuccess, detail, actor.RequestID)
	return err
}

// randomID returns a 24-character base64url id with the shape every identity
// row uses.
func randomID() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
