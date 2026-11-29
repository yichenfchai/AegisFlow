// Platform administration identity operations (batch G2): the deployment-wide
// is_platform_admin flag on one local account, and the operator entry points
// that set it (cmd/tenant promote-platform/demote-platform). The flag never
// widens tenant-scoped authorization; it only unlocks /api/v1/platform/*.
package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
)

// ErrPlatformAdminAmbiguous reports that no tenant slug was given and the email
// resolves to accounts in more than one tenant. The caller must retry with an
// explicit tenant; the concrete AmbiguousTenantError carries the matching slugs
// so the CLI can list them (slugs are public workspace identifiers, not secret).
var ErrPlatformAdminAmbiguous = errors.New("email exists in multiple tenants")

// AmbiguousTenantError is returned (wrapping ErrPlatformAdminAmbiguous) when a
// tenant-less email lookup matches multiple tenants.
type AmbiguousTenantError struct {
	// Slugs are the public tenant slugs whose accounts match, sorted.
	Slugs []string
}

func (e *AmbiguousTenantError) Error() string {
	return fmt.Sprintf("%v: %s", ErrPlatformAdminAmbiguous, strings.Join(e.Slugs, ", "))
}

// Is makes errors.Is(err, ErrPlatformAdminAmbiguous) work for the CLI.
func (e *AmbiguousTenantError) Is(target error) bool { return target == ErrPlatformAdminAmbiguous }

// SetPlatformAdminByEmail sets the deployment-wide platform-administration flag
// of the account identified by email. It is the operator path behind
// `cmd/tenant promote-platform|demote-platform`:
//
//   - with tenantSlug only that tenant is searched (an unknown email is ErrNotFound);
//   - without it the email is searched across tenants; more than one match is
//     ErrPlatformAdminAmbiguous with the matching slugs.
//
// The operation is idempotent (setting the current value succeeds without a
// write) and changes only the flag: the tenant role, password and sessions are
// untouched. Because the flag is read from the database on every authenticated
// request, the change applies immediately on the next request. The CLI is an
// operator command and is deliberately not recorded in the business audit table,
// consistent with every other cmd/tenant operation.
func (s *Service) SetPlatformAdminByEmail(ctx context.Context, tenantSlug, email string, platformAdmin bool) (*User, error) {
	if err := s.valid(); err != nil {
		return nil, err
	}
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return nil, err
	}
	if tenantSlug != "" && !tenants.ValidSlug(tenantSlug) {
		return nil, fmt.Errorf("%w: tenant must be 1-32 lowercase letters, digits and inner hyphens", ErrValidation)
	}
	user, err := s.findUserByEmailForPlatformAdmin(ctx, tenantSlug, normalized)
	if err != nil {
		return nil, err
	}
	if user.IsPlatformAdmin == platformAdmin {
		return user, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = advisoryLock(ctx, tx, "users"); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE auth_users SET is_platform_admin=$2 WHERE id=$1 AND tenant_id=$3`,
		user.ID, platformAdmin, user.TenantID); err != nil {
		return nil, err
	}
	updated, err := scanUser(tx.QueryRowContext(ctx, `SELECT `+userColumns+` FROM auth_users WHERE id=$1 AND tenant_id=$2`, user.ID, user.TenantID))
	if err != nil {
		return nil, err
	}
	tenant, err := loadTenantInfo(ctx, tx, updated.TenantID)
	if err != nil {
		return nil, err
	}
	updated.Tenant = tenant
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// findUserByEmailForPlatformAdmin resolves one account by email, either inside a
// named tenant or across tenants. A tenant-less lookup is only accepted when it
// matches exactly one tenant; the matching slugs are ordered for stable output.
func (s *Service) findUserByEmailForPlatformAdmin(ctx context.Context, tenantSlug, email string) (*User, error) {
	const columns = `u.tenant_id,u.id,u.username,u.display_name,u.role,u.is_platform_admin,u.disabled,u.created_at,t.slug,t.name`
	scan := func(row interface{ Scan(dest ...any) error }) (*User, error) {
		var user User
		var slug, name string
		var disabled int
		if err := row.Scan(&user.TenantID, &user.ID, &user.Username, &user.DisplayName, &user.Role, &user.IsPlatformAdmin, &disabled, &user.CreatedAt, &slug, &name); err != nil {
			return nil, err
		}
		user.Disabled = disabled != 0
		user.Tenant = tenantInfoOf(user.TenantID, slug, name)
		return &user, nil
	}
	if tenantSlug != "" {
		user, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM auth_users u
			JOIN tenants t ON t.id=u.tenant_id
			WHERE t.slug=$1 AND u.email <> '' AND lower(u.email)=lower($2)`, tenantSlug, email))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return user, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM auth_users u
		JOIN tenants t ON t.id=u.tenant_id
		WHERE u.email <> '' AND lower(u.email)=lower($1)
		ORDER BY t.slug,u.id LIMIT 2`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []*User
	for rows.Next() {
		user, scanErr := scan(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		matches = append(matches, user)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	switch len(matches) {
	case 0:
		return nil, ErrNotFound
	case 1:
		return matches[0], nil
	default:
		slugs := make([]string, 0, len(matches))
		for _, match := range matches {
			slugs = append(slugs, match.Tenant.Slug)
		}
		return nil, &AmbiguousTenantError{Slugs: slugs}
	}
}

// ValidatePassword exposes the shared password policy (12-72 bytes) to the
// platform tenant-management API, so a tenant created over HTTP uses exactly the
// same rule as the CLI and the account endpoints.
func ValidatePassword(password string) error { return validatePassword(password) }

// HashPassword validates and bcrypt-hashes a password with the shared policy.
// The platform API creates its initial tenant administrator inside its own
// transaction, so it needs the hash rather than a full account-creation call.
func HashPassword(password string) (string, error) {
	if err := validatePassword(password); err != nil {
		return "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// usernameFromEmailPattern mirrors the account username rule in one place.
var usernameFromEmailPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{2,63}$`)

// UsernameFromEmail derives a valid username from an email local part, shared by
// the tenant CLI and the platform tenant-management API so both create accounts
// the account API would also accept. Invalid characters become separators, a
// leading separator is dropped and the result is lowercased; an empty or
// too-short result falls back to "admin".
func UsernameFromEmail(email string) string {
	local := email
	if at := strings.Index(email, "@"); at > 0 {
		local = email[:at]
	}
	var builder strings.Builder
	for _, r := range strings.ToLower(local) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			builder.WriteRune(r)
		default:
			builder.WriteByte('-')
		}
	}
	candidate := strings.TrimLeft(builder.String(), ".-_")
	if len(candidate) > 64 {
		candidate = candidate[:64]
	}
	if !usernameFromEmailPattern.MatchString(candidate) {
		return "admin"
	}
	return candidate
}
