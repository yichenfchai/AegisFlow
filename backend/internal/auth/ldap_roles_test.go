package auth

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/ldap"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
)

const (
	testAdminGroup  = "CN=Aegis Admins, OU=Groups, DC=example, DC=com"
	testViewerGroup = "cn=aegis-viewers,ou=groups,dc=example,dc=com"
)

// fakeGroupIdentity builds a directory identity with multi-valued group DNs.
// The DNs are deliberately written with different case/spacing than the
// configured lists to prove both sides are normalized.
func fakeGroupIdentity(username, email string, groups ...string) *fakeDirectory {
	return &fakeDirectory{
		identity: &ldap.Identity{Username: username, Email: email, DisplayName: username, Groups: groups},
		label:    "LDAP 登录",
	}
}

// enableLDAPRoles configures directory login plus the group→role mapping.
func enableLDAPRoles(t *testing.T, s *Service, directory *fakeDirectory, autoProvision bool) *Service {
	t.Helper()
	s = s.WithLDAPDirectory(directory, autoProvision)
	if err := s.WithLDAPRoleMapping(LDAPRoleMapping{
		AdminGroups:  []string{testAdminGroup},
		ViewerGroups: []string{testViewerGroup},
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

// countAudit reports how many audit rows of one action exist for a user.
func countAudit(t *testing.T, db *sql.DB, action, userID string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action=$1 AND object_id=$2`, action, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// TestLDAPRoleSyncDisabled keeps the phase-G behavior: with the mapping off the
// directory groups are ignored and the local role is authoritative.
func TestLDAPRoleSyncDisabled(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	member, err := s.CreateUser(ctx, testActor, "role-off", testPassword, "", "member")
	if err != nil {
		t.Fatal(err)
	}
	directory := fakeGroupIdentity("role-off", "", testAdminGroup, testViewerGroup)
	s = s.WithLDAPDirectory(directory, false)
	tokens, err := s.LoginLDAP(ctx, "", "role-off", "directory-password", "req-role-off")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.User.Role != "member" {
		t.Fatalf("role changed without mapping: %q", tokens.User.Role)
	}
	var role string
	if err = db.QueryRow(`SELECT role FROM auth_users WHERE id=$1`, member.ID).Scan(&role); err != nil || role != "member" {
		t.Fatalf("stored role = %q err=%v", role, err)
	}
	var count int
	if err = db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action=$1 AND object_id=$2`, ActionRoleChange, member.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("role_change rows without mapping = %d", count)
	}
}

// TestLDAPRoleSyncMapping covers the admin/viewer/member priority, DN case and
// spacing normalization, the audit detail and the login response role.
func TestLDAPRoleSyncMapping(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	user, err := s.CreateUser(ctx, testActor, "role-sync", testPassword, "", "member")
	if err != nil {
		t.Fatal(err)
	}
	// Admin and viewer hit at once: admin wins.
	s = enableLDAPRoles(t, s, fakeGroupIdentity("role-sync", "", "cn=aegis-viewers,ou=groups,dc=example,dc=com", "cn=aegis admins, ou=groups, dc=example, dc=com"), false)
	tokens, err := s.LoginLDAP(ctx, "", "role-sync", "directory-password", "req-role-sync")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.User.Role != "admin" {
		t.Fatalf("admin priority role = %q", tokens.User.Role)
	}
	// The session is issued from the store, so /auth/me-equivalent reads agree.
	me, err := s.Authenticate(ctx, tokens.AccessToken)
	if err != nil || me.Role != "admin" {
		t.Fatalf("authenticated role = %+v, %v", me, err)
	}
	var role, detail, result string
	if err = db.QueryRow(`SELECT role FROM auth_users WHERE id=$1`, user.ID).Scan(&role); err != nil || role != "admin" {
		t.Fatalf("stored role = %q err=%v", role, err)
	}
	if err = db.QueryRow(`SELECT detail,result FROM auth_audit WHERE action=$1 AND object_id=$2 ORDER BY id DESC LIMIT 1`, ActionRoleChange, user.ID).Scan(&detail, &result); err != nil {
		t.Fatal(err)
	}
	if result != ResultSuccess || detail != "member -> admin method=ldap" {
		t.Fatalf("role_change audit = %q/%q", result, detail)
	}

	// Viewer group only: the role is demoted through the same audited path.
	s = enableLDAPRoles(t, s, fakeGroupIdentity("role-sync", "", testViewerGroup), false)
	tokens, err = s.LoginLDAP(ctx, "", "role-sync", "directory-password", "req-role-sync-2")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.User.Role != "viewer" {
		t.Fatalf("viewer mapping role = %q", tokens.User.Role)
	}
	// Audit row ids are random tokens, so scan every role_change detail for this
	// account instead of assuming the newest insertion has the highest id.
	details := auditDetails(t, db, ActionRoleChange, user.ID)
	if !containsDetail(details, "admin -> viewer method=ldap") {
		t.Fatalf("demote audit rows = %v", details)
	}

	// No matching group at all: member.
	s = enableLDAPRoles(t, s, fakeGroupIdentity("role-sync", "", "cn=unrelated,ou=groups,dc=example,dc=com"), false)
	tokens, err = s.LoginLDAP(ctx, "", "role-sync", "directory-password", "req-role-sync-3")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.User.Role != "member" {
		t.Fatalf("missing group mapping role = %q", tokens.User.Role)
	}

	// An unchanged role is idempotent: no duplicate audit row.
	before := countAudit(t, db, ActionRoleChange, user.ID)
	if _, err = s.LoginLDAP(ctx, "", "role-sync", "directory-password", "req-role-sync-4"); err != nil {
		t.Fatal(err)
	}
	if after := countAudit(t, db, ActionRoleChange, user.ID); after != before {
		t.Fatalf("unchanged role wrote %d extra audit rows", after-before)
	}
}

// TestLDAPRoleSyncMissingGroupAttribute proves an absent group attribute maps
// to member when synchronization is enabled, without failing the login.
func TestLDAPRoleSyncMissingGroupAttribute(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	user, err := s.CreateUser(ctx, testActor, "no-groups", testPassword, "", "viewer")
	if err != nil {
		t.Fatal(err)
	}
	s = enableLDAPRoles(t, s, fakeGroupIdentity("no-groups", ""), false)
	tokens, err := s.LoginLDAP(ctx, "", "no-groups", "directory-password", "req-no-groups")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.User.Role != "member" {
		t.Fatalf("missing attribute role = %q", tokens.User.Role)
	}
	var role string
	if err = db.QueryRow(`SELECT role FROM auth_users WHERE id=$1`, user.ID).Scan(&role); err != nil || role != "member" {
		t.Fatalf("stored role = %q err=%v", role, err)
	}
}

// TestLDAPRoleSyncLastAdminProtection proves the documented safeguard: the
// directory cannot demote the tenant's last enabled administrator. The login
// still succeeds, the role is kept and a failure-result security warning is
// audited without directory data.
func TestLDAPRoleSyncLastAdminProtection(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	// The bootstrapped "admin" is the only enabled administrator of the default
	// tenant; a member account exists so the login path is exercised on an
	// account that can be linked by username.
	if _, err := s.CreateUser(ctx, testActor, "extra-member", testPassword, "", "member"); err != nil {
		t.Fatal(err)
	}
	s = enableLDAPRoles(t, s, fakeGroupIdentity("admin", ""), false)
	tokens, err := s.LoginLDAP(ctx, "", "admin", "directory-password", "req-last-admin")
	if err != nil {
		t.Fatalf("login of the last admin must still succeed: %v", err)
	}
	if tokens.User.Role != "admin" {
		t.Fatalf("last admin role = %q", tokens.User.Role)
	}
	var role, result, detail string
	if err = db.QueryRow(`SELECT role FROM auth_users WHERE username='admin'`).Scan(&role); err != nil || role != "admin" {
		t.Fatalf("stored admin role = %q err=%v", role, err)
	}
	if err = db.QueryRow(`SELECT result,detail FROM auth_audit WHERE action=$1 AND result=$2 ORDER BY id DESC LIMIT 1`, ActionRoleChange, ResultFailure).Scan(&result, &detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "last admin protection") || !strings.Contains(detail, "method=ldap") || !strings.Contains(detail, "requested=member") {
		t.Fatalf("security warning = %q", detail)
	}
	var success int
	if err = db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action=$1 AND result=$2`, ActionRoleChange, ResultSuccess).Scan(&success); err != nil {
		t.Fatal(err)
	}
	if success != 0 {
		t.Fatalf("successful role_change rows = %d", success)
	}
	// The login audit stays the fixed phase-G detail.
	var loginDetail string
	if err = db.QueryRow(`SELECT detail FROM auth_audit WHERE action=$1 AND actor_username='admin' ORDER BY id DESC LIMIT 1`, ActionLogin).Scan(&loginDetail); err != nil {
		t.Fatal(err)
	}
	if loginDetail != "method=ldap tenant=default" {
		t.Fatalf("login audit detail = %q", loginDetail)
	}
}

// TestLDAPRoleSyncAutoProvisionStaysMember pins the member-only invariant: even
// when the directory maps the identity to admin, the provisioning login creates
// only a member and records the decision in the same audit transaction.
func TestLDAPRoleSyncAutoProvisionStaysMember(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	directory := fakeGroupIdentity("fresh-admin", "fresh-admin@example.com", testAdminGroup)
	s = enableLDAPRoles(t, s, directory, true)
	tokens, err := s.LoginLDAP(ctx, "", "fresh-admin", "directory-password", "req-fresh")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.User.Role != "member" {
		t.Fatalf("auto-provisioned role = %q", tokens.User.Role)
	}
	var role, createdDetail string
	if err = db.QueryRow(`SELECT role FROM auth_users WHERE id=$1`, tokens.User.ID).Scan(&role); err != nil || role != "member" {
		t.Fatalf("stored role = %q err=%v", role, err)
	}
	if err = db.QueryRow(`SELECT detail FROM auth_audit WHERE action=$1 AND object_id=$2`, ActionUserCreate, tokens.User.ID).Scan(&createdDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(createdDetail, "method=ldap ") ||
		!strings.Contains(createdDetail, "role=member") ||
		!strings.Contains(createdDetail, "mapped=admin") ||
		!strings.Contains(createdDetail, "reason=auto-provision-member-only") {
		t.Fatalf("user.create audit detail = %q", createdDetail)
	}
	// No role_change succeeded for the freshly created account.
	var changed int
	if err = db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action=$1 AND object_id=$2 AND result=$3`, ActionRoleChange, tokens.User.ID, ResultSuccess).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	if changed != 0 {
		t.Fatalf("auto-provisioned account got a role change: %d", changed)
	}
	// The directory group values themselves never appear in audit details.
	rows, err := db.Query(`SELECT detail FROM auth_audit WHERE object_id=$1`, tokens.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var detail string
		if err = rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"cn=", "dc=example", "fresh-admin@example.com"} {
			if strings.Contains(detail, forbidden) {
				t.Fatalf("audit detail %q leaks directory data %q", detail, forbidden)
			}
		}
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// TestLDAPRoleSyncPerTenant proves that synchronization only touches the
// account resolved in the requested tenant, even when the same username exists
// in another tenant.
func TestLDAPRoleSyncPerTenant(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	insertTenant(t, db, otherTenantID, "tenant-b", tenants.StatusActive)
	defaultUser, err := s.CreateUser(ctx, testActor, "shared-role", testPassword, "", "member")
	if err != nil {
		t.Fatal(err)
	}
	tenantBUser := insertTenantUser(t, db, otherTenantID, "shared-role", testPassword, "member", "")
	directory := fakeGroupIdentity("shared-role", "", testAdminGroup)
	s = enableLDAPRoles(t, s, directory, false)
	tokens, err := s.LoginLDAP(ctx, "tenant-b", "shared-role", "directory-password", "req-tenant")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.User.Tenant == nil || tokens.User.Tenant.Slug != "tenant-b" || tokens.User.Role != "admin" {
		t.Fatalf("tenant-scoped sync = %+v", tokens.User)
	}
	var tenantBRole, defaultRole string
	if err = db.QueryRow(`SELECT role FROM auth_users WHERE id=$1`, tenantBUser).Scan(&tenantBRole); err != nil || tenantBRole != "admin" {
		t.Fatalf("tenant-b role = %q err=%v", tenantBRole, err)
	}
	if err = db.QueryRow(`SELECT role FROM auth_users WHERE id=$1`, defaultUser.ID).Scan(&defaultRole); err != nil || defaultRole != "member" {
		t.Fatalf("default-tenant role changed = %q err=%v", defaultRole, err)
	}
}

// TestLDAPRoleMappingValidation pins the defense-in-depth validation of the
// programmatic mapping constructor.
func TestLDAPRoleMappingValidation(t *testing.T) {
	s, _ := testService(t)
	for _, tc := range []struct {
		name    string
		mapping LDAPRoleMapping
	}{
		{"invalid admin dn", LDAPRoleMapping{AdminGroups: []string{"not-a-dn"}}},
		{"invalid viewer dn", LDAPRoleMapping{ViewerGroups: []string{"cn=a,"}}},
		{"overlap", LDAPRoleMapping{AdminGroups: []string{testAdminGroup}, ViewerGroups: []string{"cn=aegis admins, ou=groups, dc=example, dc=com"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.WithLDAPRoleMapping(tc.mapping); !errors.Is(err, ErrValidation) {
				t.Fatalf("error = %v", err)
			}
		})
	}
	if err := s.WithLDAPRoleMapping(LDAPRoleMapping{}); err != nil {
		t.Fatal(err)
	}
	if s.LDAPRoleSyncEnabled() {
		t.Fatal("empty mapping enabled synchronization")
	}
	if err := s.WithLDAPRoleMapping(LDAPRoleMapping{AdminGroups: []string{testAdminGroup}}); err != nil || !s.LDAPRoleSyncEnabled() {
		t.Fatalf("valid mapping = %v enabled=%v", err, s.LDAPRoleSyncEnabled())
	}
}

// TestLDAPRoleMappingRoleFor covers the pure priority rule, including groups
// that are not valid DNs (ignored, never matched) and the disabled mapping.
func TestLDAPRoleMappingRoleFor(t *testing.T) {
	var disabled *ldapRoleMapping
	if role := disabled.roleFor([]string{testAdminGroup}); role != "" {
		t.Fatalf("disabled mapping role = %q", role)
	}
	mapping, err := normalizeLDAPRoleMapping(LDAPRoleMapping{
		AdminGroups:  []string{testAdminGroup},
		ViewerGroups: []string{testViewerGroup},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		groups []string
		want   string
	}{
		{"both hit", []string{testViewerGroup, testAdminGroup}, "admin"},
		{"viewer only", []string{testViewerGroup}, "viewer"},
		{"none", nil, "member"},
		{"unrelated group", []string{"cn=other,dc=example,dc=com"}, "member"},
		{"invalid group", []string{"not a dn"}, "member"},
		{"case and spacing", []string{"cn=aegis admins,  ou=groups,dc=EXAMPLE,dc=com"}, "admin"},
		{"substring does not match", []string{"cn=aegis,dc=example,dc=com"}, "member"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if role := mapping.roleFor(tc.groups); role != tc.want {
				t.Fatalf("role = %q, want %q", role, tc.want)
			}
		})
	}
}

// auditDetails returns the detail column of every audit row for one action and
// object, in physical insertion order (audit ids are random tokens, so ordering
// by id does not reflect chronology).
func auditDetails(t *testing.T, db *sql.DB, action, objectID string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT detail FROM auth_audit WHERE action=$1 AND object_id=$2 ORDER BY ctid`, action, objectID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	details := make([]string, 0, 2)
	for rows.Next() {
		var detail string
		if err = rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return details
}

// containsDetail reports whether one audit detail exactly matches want.
func containsDetail(details []string, want string) bool {
	for _, detail := range details {
		if detail == want {
			return true
		}
	}
	return false
}
