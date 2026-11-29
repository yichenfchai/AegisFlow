package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/platform"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// unlimitedLimiter keeps platform tests from sharing the ten-attempt memory
// quota while they drive several login attempts across tenants.
type unlimitedLimiter struct{}

func (unlimitedLimiter) Allow(context.Context, string) (bool, time.Duration, error) {
	return true, 0, nil
}

// platformHTTPServer builds the real engine over a migrated database whose
// bootstrap administrator is a platform administrator (the E2E configuration,
// exercised here without the process env). It wires the projects registry so
// the platform list's projectCount reflects real rows.
func platformHTTPServer(t *testing.T) (http.Handler, *auth.Service, *sql.DB) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	service := auth.New(db, httpTenantSecret, time.Minute, time.Hour)
	if err := service.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnsureDefaultTenant(ctx, tenants.DefaultSlug); err != nil {
		t.Fatal(err)
	}
	if err := service.BootstrapWithPlatformAdmin(ctx, "platform-admin", "a-strong-password", true); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	return New(service, logger, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:  unlimitedLimiter{},
		Projects: projects.New(db),
		Platform: platform.New(db),
	}), service, db
}

// loginPlatform logs in through the real HTTP login endpoint and returns the
// access token and refresh cookie. tenantSlug may be empty.
func loginPlatform(t *testing.T, h http.Handler, username, password, tenantSlug string) (string, *http.Cookie) {
	t.Helper()
	body := `{"username":"` + username + `","password":"` + password + `"}`
	if tenantSlug != "" {
		body = `{"username":"` + username + `","password":"` + password + `","tenantSlug":"` + tenantSlug + `"}`
	}
	w := request(h, "POST", "/api/v1/auth/login", body, "")
	if w.Code != 200 {
		t.Fatalf("login %q in %q = %d %s", username, tenantSlug, w.Code, w.Body.String())
	}
	var result struct {
		Data auth.Tokens `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login set no refresh cookie")
	}
	return result.Data.AccessToken, cookies[0]
}

// createTenantOverHTTP calls the platform create endpoint and returns the
// decoded response.
func createTenantOverHTTP(t *testing.T, h http.Handler, token string, input map[string]string) platform.CreatedTenant {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	w := request(h, "POST", "/api/v1/platform/tenants", string(body), token)
	if w.Code != 201 {
		t.Fatalf("create tenant %v = %d %s", input["slug"], w.Code, w.Body.String())
	}
	var result struct {
		Data platform.CreatedTenant `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result.Data
}

// TestPlatformRoutesRequirePlatformAdmin pins the authorization boundary: a
// normal tenant admin (even a very privileged one) cannot use the platform
// surface, and unauthenticated requests are 401 rather than 403.
func TestPlatformRoutesRequirePlatformAdmin(t *testing.T) {
	h, service, _ := platformHTTPServer(t)
	ctx := context.Background()
	if w := request(h, "GET", "/api/v1/platform/tenants", "", ""); w.Code != 401 {
		t.Fatalf("unauthenticated platform list = %d", w.Code)
	}
	platformToken, _ := loginPlatform(t, h, "platform-admin", "a-strong-password", "")
	// The bootstrap administrator is a platform administrator: the flag comes
	// from the database and appears in every user payload, never in the JWT.
	var loginResult struct {
		Data auth.Tokens `json:"data"`
	}
	login := request(h, "POST", "/api/v1/auth/login", `{"username":"platform-admin","password":"a-strong-password"}`, "")
	if err := json.Unmarshal(login.Body.Bytes(), &loginResult); err != nil {
		t.Fatal(err)
	}
	if !loginResult.Data.User.IsPlatformAdmin {
		t.Fatal("bootstrap platform administrator did not carry isPlatformAdmin on login")
	}
	me := request(h, "GET", "/api/v1/auth/me", "", platformToken)
	if me.Code != 200 || !strings.Contains(me.Body.String(), `"isPlatformAdmin":true`) {
		t.Fatalf("me payload = %d %s", me.Code, me.Body.String())
	}
	if w := request(h, "GET", "/api/v1/platform/tenants", "", platformToken); w.Code != 200 {
		t.Fatalf("platform list = %d %s", w.Code, w.Body.String())
	}

	// A tenant admin without the platform flag is 403 on every platform route.
	actor := auth.Actor{ID: "platform-actor-00000001", TenantID: tenants.DefaultID, Username: "platform-admin"}
	if _, err := service.CreateUser(ctx, actor, "tenant-admin", "another-strong-password", "", "admin"); err != nil {
		t.Fatal(err)
	}
	tenantAdminToken, _ := loginPlatform(t, h, "tenant-admin", "another-strong-password", "")
	for _, route := range []struct {
		method, path, body string
	}{
		{"GET", "/api/v1/platform/tenants", ""},
		{"POST", "/api/v1/platform/tenants", `{"slug":"x","name":"X","adminEmail":"x@example.test","adminPassword":"a-strong-password"}`},
		{"PATCH", "/api/v1/platform/tenants/" + tenants.DefaultID, `{"name":"Renamed"}`},
	} {
		if w := request(h, route.method, route.path, route.body, tenantAdminToken); w.Code != 403 {
			t.Fatalf("tenant admin %s %s = %d, want 403", route.method, route.path, w.Code)
		}
	}
	// The users list payload carries the flag too (additive field only).
	if w := request(h, "GET", "/api/v1/users?limit=100", "", platformToken); w.Code != 200 || !strings.Contains(w.Body.String(), `"isPlatformAdmin"`) {
		t.Fatalf("users payload = %d %s", w.Code, w.Body.String())
	}
}

// TestPlatformTenantListCountsFilterAndPagination proves the deployment-wide
// list (across tenants) with per-tenant user/project counts, the status filter
// and stable pagination.
func TestPlatformTenantListCountsFilterAndPagination(t *testing.T) {
	h, _, db := platformHTTPServer(t)
	platformToken, _ := loginPlatform(t, h, "platform-admin", "a-strong-password", "")
	created := createTenantOverHTTP(t, h, platformToken, map[string]string{
		"slug": "acme", "name": "Acme", "adminEmail": "ops@acme.test", "adminPassword": "acme-strong-password",
	})
	// Two more accounts and a project inside Acme, so the counts are non-trivial.
	ctx := context.Background()
	acmeActor := auth.Actor{ID: "acme-actor-000000001", TenantID: created.Tenant.ID, Username: "ops"}
	service := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	if _, err := service.CreateUser(ctx, acmeActor, "acme-viewer", "acme-viewer-password", "", "viewer"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,tenant_id,name,status,created_by,created_at,updated_at)
		VALUES('acme-project-0000001',$1,'web','active','acme-actor-000000001',1,1)`, created.Tenant.ID); err != nil {
		t.Fatal(err)
	}
	var listResult struct {
		Data struct {
			Items  []platform.Tenant `json:"items"`
			Total  int               `json:"total"`
			Limit  int               `json:"limit"`
			Offset int               `json:"offset"`
		} `json:"data"`
	}
	w := request(h, "GET", "/api/v1/platform/tenants?limit=100&offset=0", "", platformToken)
	if w.Code != 200 {
		t.Fatalf("list = %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResult); err != nil {
		t.Fatal(err)
	}
	if listResult.Data.Total != 2 || len(listResult.Data.Items) != 2 {
		t.Fatalf("tenant list = %d/%d, want 2/2", listResult.Data.Total, len(listResult.Data.Items))
	}
	bySlug := map[string]platform.Tenant{}
	for _, item := range listResult.Data.Items {
		bySlug[item.Slug] = item
	}
	if got := bySlug["default"]; got.UserCount != 1 || got.ProjectCount != 0 || got.Status != "active" {
		t.Fatalf("default tenant summary = %+v", got)
	}
	if got := bySlug["acme"]; got.ID != created.Tenant.ID || got.UserCount != 2 || got.ProjectCount != 1 || got.Name != "Acme" {
		t.Fatalf("acme tenant summary = %+v", got)
	}

	// Stable pagination: page size 1 walks both tenants in createdAt,id order.
	first := request(h, "GET", "/api/v1/platform/tenants?limit=1&offset=0", "", platformToken)
	second := request(h, "GET", "/api/v1/platform/tenants?limit=1&offset=1", "", platformToken)
	var pageOne, pageTwo struct {
		Data struct {
			Items []platform.Tenant `json:"items"`
			Total int               `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &pageOne); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &pageTwo); err != nil {
		t.Fatal(err)
	}
	if len(pageOne.Data.Items) != 1 || len(pageTwo.Data.Items) != 1 || pageOne.Data.Total != 2 ||
		pageOne.Data.Items[0].ID == pageTwo.Data.Items[0].ID {
		t.Fatalf("pagination = %+v / %+v", pageOne.Data, pageTwo.Data)
	}

	// Status filter: suspend Acme, then suspended-only returns just Acme.
	if w := request(h, "PATCH", "/api/v1/platform/tenants/"+created.Tenant.ID, `{"status":"suspended"}`, platformToken); w.Code != 200 {
		t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
	}
	filtered := request(h, "GET", "/api/v1/platform/tenants?status=suspended&limit=100", "", platformToken)
	var suspended struct {
		Data struct {
			Items []platform.Tenant `json:"items"`
			Total int               `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(filtered.Body.Bytes(), &suspended); err != nil {
		t.Fatal(err)
	}
	if suspended.Data.Total != 1 || len(suspended.Data.Items) != 1 || suspended.Data.Items[0].Slug != "acme" {
		t.Fatalf("suspended filter = %+v", suspended.Data)
	}
	if w := request(h, "GET", "/api/v1/platform/tenants?status=bogus", "", platformToken); w.Code != 400 {
		t.Fatalf("invalid status filter = %d", w.Code)
	}
	if w := request(h, "GET", "/api/v1/platform/tenants?limit=0", "", platformToken); w.Code != 400 {
		t.Fatalf("invalid limit = %d", w.Code)
	}
}

// TestPlatformCreateTenantValidationAndAtomicity covers the create endpoint's
// validation, the slug conflict, the response shape (never a password) and the
// all-or-nothing transaction.
func TestPlatformCreateTenantValidationAndAtomicity(t *testing.T) {
	h, _, db := platformHTTPServer(t)
	platformToken, _ := loginPlatform(t, h, "platform-admin", "a-strong-password", "")
	for _, route := range []struct {
		label string
		body  string
		want  int
	}{
		{"invalid slug", `{"slug":"Bad Slug","name":"Acme","adminEmail":"ops@acme.test","adminPassword":"acme-strong-password"}`, 400},
		{"empty name", `{"slug":"acme","name":"","adminEmail":"ops@acme.test","adminPassword":"acme-strong-password"}`, 400},
		{"long name", `{"slug":"acme","name":"` + strings.Repeat("n", 65) + `","adminEmail":"ops@acme.test","adminPassword":"acme-strong-password"}`, 400},
		{"invalid email", `{"slug":"acme","name":"Acme","adminEmail":"not-an-email","adminPassword":"acme-strong-password"}`, 400},
		{"short password", `{"slug":"acme","name":"Acme","adminEmail":"ops@acme.test","adminPassword":"short"}`, 400},
		{"unknown field", `{"slug":"acme","name":"Acme","adminEmail":"ops@acme.test","adminPassword":"acme-strong-password","platform":true}`, 400},
		{"missing field", `{"slug":"acme","name":"Acme","adminEmail":"ops@acme.test"}`, 400},
	} {
		if w := request(h, "POST", "/api/v1/platform/tenants", route.body, platformToken); w.Code != route.want {
			t.Fatalf("%s = %d, want %d (%s)", route.label, w.Code, route.want, w.Body.String())
		}
	}

	created := createTenantOverHTTP(t, h, platformToken, map[string]string{
		"slug": "acme", "name": "Acme Corp", "adminEmail": "ops@acme.test", "adminPassword": "acme-strong-password",
	})
	if created.Tenant.Slug != "acme" || created.Tenant.Status != "active" || created.Admin.Email != "ops@acme.test" || created.Admin.Username != "ops" {
		t.Fatalf("created = %+v", created)
	}
	if created.Tenant.UserCount != 1 || created.Tenant.ProjectCount != 0 {
		t.Fatalf("created counts = %+v", created.Tenant)
	}
	// The response must never echo the password or a password hash.
	if body, _ := json.Marshal(created); strings.Contains(string(body), "password") || strings.Contains(string(body), "acme-strong-password") {
		t.Fatalf("create response leaked credential material: %s", body)
	}
	// The initial administrator can log in through the normal tenant-scoped
	// login and is a tenant admin, not a platform administrator.
	tenantToken, _ := loginPlatform(t, h, "ops", "acme-strong-password", "acme")
	if w := request(h, "GET", "/api/v1/platform/tenants", "", tenantToken); w.Code != 403 {
		t.Fatalf("created admin unexpectedly reached platform API: %d", w.Code)
	}
	if w := request(h, "GET", "/api/v1/auth/me", "", tenantToken); w.Code != 200 || !strings.Contains(w.Body.String(), `"role":"admin"`) || !strings.Contains(w.Body.String(), `"isPlatformAdmin":false`) {
		t.Fatalf("created admin me = %d %s", w.Code, w.Body.String())
	}

	// Duplicate slug is a 409 and leaves the existing tenant untouched.
	if w := request(h, "POST", "/api/v1/platform/tenants",
		`{"slug":"acme","name":"Other","adminEmail":"other@acme.test","adminPassword":"other-strong-password"}`, platformToken); w.Code != 409 {
		t.Fatalf("duplicate slug = %d %s", w.Code, w.Body.String())
	}
	var acmeCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tenants WHERE slug='acme'`).Scan(&acmeCount); err != nil || acmeCount != 1 {
		t.Fatalf("acme tenant rows = %d, %v", acmeCount, err)
	}

	// Atomicity: force the account insert to fail and prove the tenant insert was
	// rolled back together with it (no partially provisioned tenant exists).
	if _, err := db.Exec(`CREATE OR REPLACE FUNCTION reject_auth_user_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER reject_auth_user_insert BEFORE INSERT ON auth_users FOR EACH ROW EXECUTE FUNCTION reject_auth_user_insert()`); err != nil {
		t.Fatal(err)
	}
	failed := request(h, "POST", "/api/v1/platform/tenants",
		`{"slug":"atomic","name":"Atomic","adminEmail":"atomic@example.test","adminPassword":"atomic-strong-password"}`, platformToken)
	if failed.Code != 500 {
		t.Fatalf("forced create failure = %d %s", failed.Code, failed.Body.String())
	}
	var atomicCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tenants WHERE slug='atomic'`).Scan(&atomicCount); err != nil || atomicCount != 0 {
		t.Fatalf("failed create left %d tenant rows, %v", atomicCount, err)
	}
	if _, err := db.Exec(`DROP TRIGGER reject_auth_user_insert ON auth_users`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP FUNCTION reject_auth_user_insert()`); err != nil {
		t.Fatal(err)
	}
	// After the failure is removed the same request succeeds (proving the rollback
	// left no residue such as an orphan slug).
	atomic := createTenantOverHTTP(t, h, platformToken, map[string]string{
		"slug": "atomic", "name": "Atomic", "adminEmail": "atomic@example.test", "adminPassword": "atomic-strong-password",
	})
	if atomic.Tenant.Slug != "atomic" {
		t.Fatalf("retry after forced failure = %+v", atomic)
	}
}

// TestPlatformUpdateTenantStatusAndSelfSuspend covers PATCH semantics: name and
// status updates, the suspended-tenant authentication cut-off (including
// refresh), the self-suspend guard and the audit trail.
func TestPlatformUpdateTenantStatusAndSelfSuspend(t *testing.T) {
	h, _, db := platformHTTPServer(t)
	platformToken, _ := loginPlatform(t, h, "platform-admin", "a-strong-password", "")
	created := createTenantOverHTTP(t, h, platformToken, map[string]string{
		"slug": "acme", "name": "Acme", "adminEmail": "ops@acme.test", "adminPassword": "acme-strong-password",
	})
	acmeAdminToken, acmeAdminCookie := loginPlatform(t, h, "ops", "acme-strong-password", "acme")

	// Rename only.
	renamed := request(h, "PATCH", "/api/v1/platform/tenants/"+created.Tenant.ID, `{"name":"Acme Renamed"}`, platformToken)
	if renamed.Code != 200 || !strings.Contains(renamed.Body.String(), `"name":"Acme Renamed"`) {
		t.Fatalf("rename = %d %s", renamed.Code, renamed.Body.String())
	}
	// Empty patch / invalid status / unknown tenant.
	if w := request(h, "PATCH", "/api/v1/platform/tenants/"+created.Tenant.ID, `{}`, platformToken); w.Code != 400 {
		t.Fatalf("empty patch = %d", w.Code)
	}
	if w := request(h, "PATCH", "/api/v1/platform/tenants/"+created.Tenant.ID, `{"status":"disabled"}`, platformToken); w.Code != 400 {
		t.Fatalf("invalid status = %d", w.Code)
	}
	if w := request(h, "PATCH", "/api/v1/platform/tenants/does-not-exist-0000001", `{"name":"X"}`, platformToken); w.Code != 404 {
		t.Fatalf("unknown tenant = %d", w.Code)
	}

	// Suspending the platform administrator's OWN tenant is refused with 409 and
	// the tenant stays active: this prevents self-lockout.
	self := request(h, "PATCH", "/api/v1/platform/tenants/"+tenants.DefaultID, `{"status":"suspended"}`, platformToken)
	if self.Code != 409 || !strings.Contains(self.Body.String(), "self_suspend_forbidden") {
		t.Fatalf("self suspend = %d %s", self.Code, self.Body.String())
	}
	var defaultStatus string
	if err := db.QueryRow(`SELECT status FROM tenants WHERE id=$1`, tenants.DefaultID).Scan(&defaultStatus); err != nil || defaultStatus != tenants.StatusActive {
		t.Fatalf("default tenant status = %q, %v", defaultStatus, err)
	}

	// Suspend Acme: existing access token stops authenticating (the tenant status
	// is re-checked per request), refresh is rejected and revokes the session,
	// and a fresh login is refused without disclosing the tenant state.
	suspended := request(h, "PATCH", "/api/v1/platform/tenants/"+created.Tenant.ID, `{"status":"suspended"}`, platformToken)
	if suspended.Code != 200 || !strings.Contains(suspended.Body.String(), `"status":"suspended"`) {
		t.Fatalf("suspend = %d %s", suspended.Code, suspended.Body.String())
	}
	if w := request(h, "GET", "/api/v1/auth/me", "", acmeAdminToken); w.Code != 401 {
		t.Fatalf("suspended tenant access token = %d", w.Code)
	}
	if w := cookieRequest(h, "POST", "/api/v1/auth/refresh", `{}`, acmeAdminCookie); w.Code != 401 {
		t.Fatalf("suspended tenant refresh = %d", w.Code)
	}
	if w := request(h, "POST", "/api/v1/auth/login", `{"username":"ops","password":"acme-strong-password","tenantSlug":"acme"}`, ""); w.Code != 401 {
		t.Fatalf("suspended tenant login = %d %s", w.Code, w.Body.String())
	}

	// Activating the tenant restores login; the revoked session does not come back.
	if w := request(h, "PATCH", "/api/v1/platform/tenants/"+created.Tenant.ID, `{"status":"active"}`, platformToken); w.Code != 200 {
		t.Fatalf("activate = %d %s", w.Code, w.Body.String())
	}
	loginPlatform(t, h, "ops", "acme-strong-password", "acme")
	if w := request(h, "GET", "/api/v1/auth/me", "", acmeAdminToken); w.Code != 401 {
		t.Fatalf("revoked session revived after reactivation: %d", w.Code)
	}

	// Audit: both actions were recorded in the ACTOR's tenant (default), carry
	// only the public tenant identity/status/name, and never credentials/email.
	rows, err := db.Query(`SELECT tenant_id,action,object_type,object_id,result,detail FROM auth_audit
		WHERE action IN ('platform.tenant.create','platform.tenant.update') ORDER BY created_at,action`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := map[string]int{}
	for rows.Next() {
		var tenantID, action, objectType, objectID, result, detail string
		if err := rows.Scan(&tenantID, &action, &objectType, &objectID, &result, &detail); err != nil {
			t.Fatal(err)
		}
		found[action]++
		if tenantID != tenants.DefaultID {
			t.Fatalf("%s audit tenant = %q, want actor tenant %q", action, tenantID, tenants.DefaultID)
		}
		if objectType != platform.ObjectTypeTenant || result != platform.ResultSuccess || objectID != created.Tenant.ID {
			t.Fatalf("%s audit row = type=%q result=%q object=%q", action, objectType, result, objectID)
		}
		if strings.Contains(detail, "acme-strong-password") || strings.Contains(detail, "ops@acme.test") {
			t.Fatalf("%s audit detail leaked credential/email: %q", action, detail)
		}
		if !strings.Contains(detail, "slug=acme") {
			t.Fatalf("%s audit detail lacks the target slug: %q", action, detail)
		}
	}
	if found[platform.ActionTenantCreate] != 1 || found[platform.ActionTenantUpdate] < 2 {
		t.Fatalf("platform audit counts = %v", found)
	}
}
