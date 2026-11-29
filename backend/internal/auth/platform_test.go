package auth

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// TestBootstrapPlatformAdminOnlyOnFirstRun proves the bootstrap flag is an
// opt-in of the first-account insert only: an existing administrator is never
// promoted implicitly on a later start.
func TestBootstrapPlatformAdminOnlyOnFirstRun(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	service := New(db, testSecret, time.Minute, time.Hour)
	if err := service.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnsureDefaultTenant(ctx, tenants.DefaultSlug); err != nil {
		t.Fatal(err)
	}
	if err := service.BootstrapWithPlatformAdmin(ctx, "admin", testPassword, true); err != nil {
		t.Fatal(err)
	}
	tokens, err := service.Login(ctx, "admin", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if !tokens.User.IsPlatformAdmin {
		t.Fatal("first bootstrap administrator did not receive the platform flag")
	}
	if user, err := service.Authenticate(ctx, tokens.AccessToken); err != nil || !user.IsPlatformAdmin {
		t.Fatalf("authenticated user = %+v, %v", user, err)
	}

	// A later start with the flag off must not demote the existing account, and
	// a later start with it on must not promote anyone either (there is nothing
	// to insert): the stored value survives both.
	if err = service.BootstrapWithPlatformAdmin(ctx, "admin", testPassword, false); err != nil {
		t.Fatal(err)
	}
	again, err := service.Login(ctx, "admin", testPassword)
	if err != nil || !again.User.IsPlatformAdmin {
		t.Fatalf("existing platform administrator after re-bootstrap = %+v, %v", again.User, err)
	}

	// The JSON contract is exactly one additive boolean field.
	payload, err := json.Marshal(again.User)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if value, ok := decoded["isPlatformAdmin"].(bool); !ok || !value {
		t.Fatalf("isPlatformAdmin JSON = %v", decoded["isPlatformAdmin"])
	}
	for _, forbidden := range []string{"PlatformAdmin", "platform_admin", "email"} {
		if _, exists := decoded[forbidden]; exists {
			t.Fatalf("user JSON unexpectedly exposes %q: %s", forbidden, payload)
		}
	}
}

// TestBootstrapPlatformAdminOptOut proves a deployment that does not set the
// flag keeps the pre-G2 behavior for its first administrator.
func TestBootstrapPlatformAdminOptOut(t *testing.T) {
	s, _ := testService(t)
	tokens := loginTest(t, s)
	if tokens.User.IsPlatformAdmin {
		t.Fatal("default bootstrap created a platform administrator")
	}
}

// TestSetPlatformAdminByEmail covers the operator promote/demote path: tenant
// scoping, ambiguity resolution, idempotence and immediate effect on an
// existing session (the flag is read from the database, not the JWT).
func TestSetPlatformAdminByEmail(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	const otherTenantID = "tenant_other_0000000000000002"
	insertTenant(t, db, otherTenantID, "other", tenants.StatusActive)
	insertTenantUser(t, db, otherTenantID, "ops", testPassword, "admin", "ops@other.test")
	insertTenantUser(t, db, tenants.DefaultID, "dual", testPassword, "member", "dual@shared.test")
	insertTenantUser(t, db, otherTenantID, "dual-other", testPassword, "viewer", "dual@shared.test")

	// A token issued before the promotion reflects the new flag on the next
	// authenticated request.
	session, err := s.LoginWithTenant(ctx, "other", "ops", testPassword, false, "")
	if err != nil {
		t.Fatal(err)
	}
	promoted, err := s.SetPlatformAdminByEmail(ctx, "other", "ops@other.test", true)
	if err != nil {
		t.Fatal(err)
	}
	if !promoted.IsPlatformAdmin || promoted.Tenant == nil || promoted.Tenant.Slug != "other" {
		t.Fatalf("promoted user = %+v", promoted)
	}
	if user, err := s.Authenticate(ctx, session.AccessToken); err != nil || !user.IsPlatformAdmin {
		t.Fatalf("existing session did not see the promotion: %+v, %v", user, err)
	}
	// Idempotent: repeating the current value succeeds without error.
	again, err := s.SetPlatformAdminByEmail(ctx, "other", "ops@other.test", true)
	if err != nil || !again.IsPlatformAdmin {
		t.Fatalf("repeat promote = %+v, %v", again, err)
	}
	// The tenant role is untouched by the platform flag.
	if again.Role != "admin" {
		t.Fatalf("promote changed the tenant role to %q", again.Role)
	}
	// Demote applies on the next inspect again.
	if _, err = s.SetPlatformAdminByEmail(ctx, "other", "ops@other.test", false); err != nil {
		t.Fatal(err)
	}
	if user, err := s.Authenticate(ctx, session.AccessToken); err != nil || user.IsPlatformAdmin {
		t.Fatalf("existing session did not see the demotion: %+v, %v", user, err)
	}

	// Without a tenant, a unique email resolves across tenants; the same email in
	// two tenants is ambiguous and lists the matching slugs.
	if user, err := s.SetPlatformAdminByEmail(ctx, "", "ops@other.test", true); err != nil || !user.IsPlatformAdmin {
		t.Fatalf("tenant-less unique promote = %+v, %v", user, err)
	}
	_, err = s.SetPlatformAdminByEmail(ctx, "", "dual@shared.test", true)
	var ambiguous *AmbiguousTenantError
	if !errors.As(err, &ambiguous) || !errors.Is(err, ErrPlatformAdminAmbiguous) {
		t.Fatalf("ambiguous promote error = %v", err)
	}
	if len(ambiguous.Slugs) != 2 {
		t.Fatalf("ambiguous slugs = %v", ambiguous.Slugs)
	}
	slugs := map[string]bool{}
	for _, slug := range ambiguous.Slugs {
		slugs[slug] = true
	}
	if !slugs["default"] || !slugs["other"] {
		t.Fatalf("ambiguous slugs = %v, want default and other", ambiguous.Slugs)
	}
	// Supplying the tenant resolves the ambiguity.
	if user, err := s.SetPlatformAdminByEmail(ctx, "other", "dual@shared.test", true); err != nil || !user.IsPlatformAdmin || user.Tenant.Slug != "other" {
		t.Fatalf("tenant-scoped promote = %+v, %v", user, err)
	}
	// Emails are matched case-insensitively.
	if user, err := s.SetPlatformAdminByEmail(ctx, "other", "OPS@OTHER.TEST", false); err != nil || user.Username != "ops" {
		t.Fatalf("case-insensitive promote = %+v, %v", user, err)
	}

	// Unknown account / unknown tenant / invalid inputs are explicit errors.
	if _, err := s.SetPlatformAdminByEmail(ctx, "other", "missing@other.test", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown email error = %v", err)
	}
	if _, err := s.SetPlatformAdminByEmail(ctx, "nosuch", "ops@other.test", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown tenant error = %v", err)
	}
	if _, err := s.SetPlatformAdminByEmail(ctx, "other", "not-an-email", true); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid email error = %v", err)
	}
	if _, err := s.SetPlatformAdminByEmail(ctx, "Bad Slug", "ops@other.test", true); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid tenant error = %v", err)
	}
}
