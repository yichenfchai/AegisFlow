// LDAP directory-group → tenant-role synchronization (batch G1). The directory
// only supplies membership hints: the local role is still stored and enforced by
// AegisFlow. Every sync reuses the established account-mutation rules — the
// "users" advisory lock, the per-tenant last-administrator protection and the
// user.role_change audit action — and never writes a directory DN, group list or
// credential to the audit trail.
package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/yichenfchai/AegisFlow/backend/internal/ldap"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
)

// LDAPRoleMapping is the validated directory-group → local-role mapping from
// AEGIS_LDAP_ADMIN_GROUPS / AEGIS_LDAP_VIEWER_GROUPS. Values are the configured
// group DNs; matching is case-insensitive and structural through
// ldap.NormalizeDN (attribute types are folded, spacing around separators is
// ignored, and no CN substring matching happens). An admin hit wins over a
// viewer hit; a miss maps to member.
type LDAPRoleMapping struct {
	AdminGroups  []string
	ViewerGroups []string
}

// ldapRoleMapping is the normalized, immutable form built once at startup.
type ldapRoleMapping struct {
	adminGroups  map[string]struct{}
	viewerGroups map[string]struct{}
}

// WithLDAPRoleMapping enables directory-group role synchronization for linked
// accounts. It only has an effect together with WithLDAPDirectory; an empty
// mapping keeps the previous "the local role is authoritative" behavior. An
// invalid DN or a group present in both lists returns ErrValidation so a
// programmatic caller cannot install a mapping the configuration layer rejects.
func (s *Service) WithLDAPRoleMapping(mapping LDAPRoleMapping) error {
	normalized, err := normalizeLDAPRoleMapping(mapping)
	if err != nil {
		return err
	}
	s.ldapRoleSync = normalized
	return nil
}

// LDAPRoleSyncEnabled reports whether a directory login may change local roles.
// The HTTP layer/docs only need it for diagnostics; login paths use the mapping
// itself.
func (s *Service) LDAPRoleSyncEnabled() bool { return s.ldapRoleSync != nil }

func normalizeLDAPRoleMapping(mapping LDAPRoleMapping) (*ldapRoleMapping, error) {
	if len(mapping.AdminGroups) == 0 && len(mapping.ViewerGroups) == 0 {
		return nil, nil
	}
	admins, err := ldapGroupKeys(mapping.AdminGroups)
	if err != nil {
		return nil, err
	}
	viewers, err := ldapGroupKeys(mapping.ViewerGroups)
	if err != nil {
		return nil, err
	}
	for key := range admins {
		if _, ok := viewers[key]; ok {
			return nil, fmt.Errorf("%w: the same directory group cannot map to both admin and viewer", ErrValidation)
		}
	}
	return &ldapRoleMapping{adminGroups: admins, viewerGroups: viewers}, nil
}

// ldapGroupKeys canonicalizes a group DN list for comparison. The configured
// DNs were already validated at startup; the error path is defense in depth for
// programmatic callers and never echoes a DN.
func ldapGroupKeys(groups []string) (map[string]struct{}, error) {
	keys := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		key, err := ldap.NormalizeDN(group)
		if err != nil {
			return nil, fmt.Errorf("%w: configured LDAP group DN is invalid", ErrValidation)
		}
		keys[key] = struct{}{}
	}
	return keys, nil
}

// roleFor maps one directory membership list to the tenant role. The priority is
// admin > viewer > member. Unparseable values can never match a configured
// group and are ignored; the directory value itself is never persisted or
// logged.
func (m *ldapRoleMapping) roleFor(groups []string) string {
	if m == nil {
		return ""
	}
	admin, viewer := false, false
	for _, group := range groups {
		key, err := ldap.NormalizeDN(group)
		if err != nil {
			continue
		}
		if _, ok := m.adminGroups[key]; ok {
			admin = true
			continue
		}
		if _, ok := m.viewerGroups[key]; ok {
			viewer = true
		}
	}
	switch {
	case admin:
		return "admin"
	case viewer:
		return "viewer"
	default:
		return "member"
	}
}

// syncLDAPRole applies mappedRole to one existing local account after the
// directory proved the identity. It runs in its own transaction, before the
// session transaction: the "users" advisory lock must never be taken while the
// session path holds the user row's share lock, or an administrator edit and a
// login could deadlock.
//
// Outcomes:
//   - unchanged role, disabled account or inactive tenant: no write (the login
//     path answers the account state on its own re-read);
//   - demoting the tenant's last enabled administrator: the role is kept, the
//     login continues, and a failure-result user.role_change audit row records
//     the security warning (the only detail is role names and method=ldap);
//   - otherwise the role is updated with a user.role_change audit row whose
//     detail ends in "method=ldap". No directory DN appears in any audit row.
func (s *Service) syncLDAPRole(ctx context.Context, user *User, mappedRole, requestID string) error {
	if mappedRole == "" || user == nil {
		return nil
	}
	if user.Role == mappedRole {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = advisoryLock(ctx, tx, "users"); err != nil {
		return err
	}
	var currentRole, tenantStatus string
	var disabled int
	err = tx.QueryRowContext(ctx, `SELECT u.role,u.disabled,t.status FROM auth_users u
		JOIN tenants t ON t.id=u.tenant_id WHERE u.id=$1 AND u.tenant_id=$2`, user.ID, user.TenantID).
		Scan(&currentRole, &disabled, &tenantStatus)
	if errors.Is(err, sql.ErrNoRows) {
		// The account vanished between the directory login and this write; the
		// session path re-reads it and fails closed. Nothing to synchronize.
		return nil
	}
	if err != nil {
		return err
	}
	if currentRole == mappedRole || disabled != 0 || tenantStatus != tenants.StatusActive {
		return nil
	}
	actor := Actor{ID: user.ID, TenantID: user.TenantID, Username: user.Username, RequestID: requestID}
	if currentRole == "admin" && mappedRole != "admin" {
		if err = ensureRemainingAdmin(ctx, tx, user.TenantID, user.ID); err != nil {
			if !errors.Is(err, ErrValidation) {
				return err
			}
			// Last-administrator protection wins over the directory mapping: the
			// role stays, the login still succeeds, and the skipped change is
			// recorded as a security warning without any directory data.
			warning := "last admin protection: keep role=admin requested=" + mappedRole + " method=ldap"
			if auditErr := s.writeAudit(ctx, tx, actor, ActionRoleChange, "user", user.ID, ResultFailure, warning); auditErr != nil {
				return auditErr
			}
			return tx.Commit()
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE auth_users SET role=$2 WHERE id=$1 AND tenant_id=$3`, user.ID, mappedRole, user.TenantID); err != nil {
		return err
	}
	if err = s.writeAudit(ctx, tx, actor, ActionRoleChange, "user", user.ID, ResultSuccess, currentRole+" -> "+mappedRole+" method=ldap"); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	user.Role = mappedRole
	return nil
}
