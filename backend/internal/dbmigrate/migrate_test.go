package dbmigrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

var createIndexPattern = regexp.MustCompile(`^CREATE (?:UNIQUE )?INDEX (?:IF NOT EXISTS )?([a-z0-9_]+)`)

// TestMigrationVersionsAreContiguousAndUnique keeps the ledger append-only: the
// implicit version of Migrations[i] is i+1, so every version must be present,
// non-empty, and must not redeclare an index name or repeat a statement.
func TestMigrationVersionsAreContiguousAndUnique(t *testing.T) {
	if len(Migrations) == 0 {
		t.Fatal("no schema migrations declared")
	}
	statements := map[string]int{}
	indexes := map[string]int{}
	for i, migration := range Migrations {
		version := i + 1
		if len(migration) == 0 {
			t.Fatalf("schema version %d has no statements", version)
		}
		for _, statement := range migration {
			if strings.TrimSpace(statement) == "" {
				t.Fatalf("schema version %d contains an empty statement", version)
			}
			if previous, ok := statements[statement]; ok {
				t.Fatalf("schema version %d repeats a statement from version %d", version, previous)
			}
			statements[statement] = version
			match := createIndexPattern.FindStringSubmatch(statement)
			if match == nil {
				continue
			}
			if previous, ok := indexes[match[1]]; ok {
				t.Fatalf("index %q declared in schema versions %d and %d", match[1], previous, version)
			}
			indexes[match[1]] = version
		}
	}
}

// TestApplyIsIdempotent applies every version twice and asserts the ledger stays
// contiguous, unique and complete.
func TestApplyIsIdempotent(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	for attempt := 0; attempt < 2; attempt++ {
		if err := Apply(ctx, db); err != nil {
			t.Fatalf("apply attempt %d: %v", attempt+1, err)
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var versions []int64
	for rows.Next() {
		var version int64
		if err = rows.Scan(&version); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, version)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(versions) != len(Migrations) {
		t.Fatalf("schema_migrations rows = %d, want %d (one per declared version)", len(versions), len(Migrations))
	}
	for i, version := range versions {
		if version != int64(i+1) {
			t.Fatalf("schema_migrations[%d] = %d, want %d (versions must stay contiguous)", i, version, i+1)
		}
	}
}

// TestAuthAndBuildIndexesApplied verifies the review P2-03 migration: the
// session, audit and build queries need these supporting indexes.
func TestAuthAndBuildIndexesApplied(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if err := Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"auth_sessions_user_idx":    "USING btree (user_id)",
		"auth_sessions_expires_idx": "USING btree (expires_at)",
		"auth_audit_actor_idx":      "USING btree (actor_id)",
		"builds_status_created_idx": "USING btree (status, created_at, id)",
	}
	rows, err := db.QueryContext(ctx, `SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := map[string]string{}
	for rows.Next() {
		var name, definition string
		if err = rows.Scan(&name, &definition); err != nil {
			t.Fatal(err)
		}
		found[name] = definition
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	for name, columns := range want {
		definition, ok := found[name]
		if !ok {
			t.Errorf("index %s missing after migration", name)
			continue
		}
		if !strings.Contains(definition, columns) {
			t.Errorf("index %s definition %q does not cover %q", name, definition, columns)
		}
	}
}

// seedTenantID is the fixed id of the tenant seeded by schema v18.
const seedTenantID = "tenant_default_0000000000000001"

type columnInfo struct {
	dataType   string
	isNullable string
}

// columnState reads one column's type/nullability from the current schema.
func columnState(t *testing.T, db *sql.DB, table, column string) (columnInfo, bool) {
	t.Helper()
	var info columnInfo
	err := db.QueryRow(`SELECT data_type,is_nullable FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name=$1 AND column_name=$2`, table, column).
		Scan(&info.dataType, &info.isNullable)
	if errors.Is(err, sql.ErrNoRows) {
		return columnInfo{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return info, true
}

func indexDefinition(t *testing.T, db *sql.DB, name string) (string, bool) {
	t.Helper()
	var definition string
	err := db.QueryRow(`SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1`, name).Scan(&definition)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return definition, true
}

// TestTenantMigrationUpgradesExistingDeployment replays the pre-F1 schema,
// seeds the rows an existing single-tenant deployment would have, applies v18
// and then asserts the designed upgrade behavior: every auth row is backfilled
// with the seeded tenant, the columns become NOT NULL with foreign keys, the
// global username/email uniqueness is replaced by per-tenant uniqueness, and
// the tenant-scoped audit index exists.
func TestTenantMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	// Replay versions 1-17 exactly as an existing deployment has them.
	for i := 0; i < 17; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	// Legacy rows: one user, one session, one audit entry and one OIDC state.
	const legacyUserID = "legacyuser0000000001"
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,username,password_hash,display_name,role,disabled,created_at,email)
		VALUES($1,'legacy','legacy-hash','Legacy','admin',0,100,'legacy@example.com')`, legacyUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_sessions(id,user_id,expires_at,revoked,remember,created_at)
		VALUES('legacysession0000001',$1,9999999999,0,0,100)`, legacyUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_audit(id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id)
		VALUES('legacyaudit00000001',100,$1,'legacy','auth.login','user',$1,'success','','req-legacy')`, legacyUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO oidc_login_states(state_hash,nonce,code_verifier,redirect_to,expires_at,created_at)
		VALUES('legacystatehash0001','nonce','verifier','/',9999999999,100)`); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply tenant migration over existing rows: %v", err)
	}

	// The seeded default tenant exists exactly once.
	var tenantSlug, tenantName, tenantStatus string
	if err := db.QueryRowContext(ctx, `SELECT slug,name,status FROM tenants WHERE id=$1`, seedTenantID).
		Scan(&tenantSlug, &tenantName, &tenantStatus); err != nil {
		t.Fatalf("seeded tenant missing: %v", err)
	}
	if tenantSlug != "default" || tenantName != "Default" || tenantStatus != "active" {
		t.Fatalf("seeded tenant = %q/%q/%q", tenantSlug, tenantName, tenantStatus)
	}

	// Existing rows are backfilled with the seeded tenant.
	for _, query := range []string{
		`SELECT tenant_id FROM auth_users WHERE id='` + legacyUserID + `'`,
		`SELECT tenant_id FROM auth_sessions WHERE id='legacysession0000001'`,
		`SELECT tenant_id FROM auth_audit WHERE id='legacyaudit00000001'`,
		`SELECT tenant_id FROM oidc_login_states WHERE state_hash='legacystatehash0001'`,
	} {
		var got string
		if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if got != seedTenantID {
			t.Fatalf("%s backfilled tenant = %q, want %q", query, got, seedTenantID)
		}
	}

	// NOT NULL on the auth-owned tables; the OIDC one-time state stays nullable.
	for _, table := range []string{"auth_users", "auth_sessions", "auth_audit"} {
		info, ok := columnState(t, db, table, "tenant_id")
		if !ok {
			t.Fatalf("%s.tenant_id missing", table)
		}
		if info.dataType != "text" || info.isNullable != "NO" {
			t.Fatalf("%s.tenant_id = %+v, want NOT NULL text", table, info)
		}
	}
	if info, ok := columnState(t, db, "oidc_login_states", "tenant_id"); !ok || info.isNullable != "YES" {
		t.Fatalf("oidc_login_states.tenant_id = %+v, want nullable", info)
	}

	// Every tenant column carries a foreign key to tenants(id) with RESTRICT.
	for table, name := range map[string]string{
		"auth_users":        "auth_users_tenant_fk",
		"auth_sessions":     "auth_sessions_tenant_fk",
		"auth_audit":        "auth_audit_tenant_fk",
		"oidc_login_states": "oidc_login_states_tenant_fk",
	} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_constraint
			WHERE conname=$1 AND contype='f' AND conrelid=$2::regclass AND confdeltype='r'`, name, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("foreign key %s on %s missing or not ON DELETE RESTRICT", name, table)
		}
	}

	// The global uniqueness indexes are gone and replaced by tenant-scoped ones.
	for _, name := range []string{"auth_users_username_lower_idx", "auth_users_email_lower_idx"} {
		if _, ok := indexDefinition(t, db, name); ok {
			t.Fatalf("legacy global index %s still exists", name)
		}
	}
	usernameIndex, ok := indexDefinition(t, db, "auth_users_tenant_username_lower_idx")
	if !ok || !strings.Contains(usernameIndex, "UNIQUE") || !strings.Contains(usernameIndex, "tenant_id, lower(username)") {
		t.Fatalf("tenant username index = %q (exists=%v)", usernameIndex, ok)
	}
	emailIndex, ok := indexDefinition(t, db, "auth_users_tenant_email_lower_idx")
	if !ok || !strings.Contains(emailIndex, "UNIQUE") || !strings.Contains(emailIndex, "tenant_id, lower(email)") {
		t.Fatalf("tenant email index = %q (exists=%v)", emailIndex, ok)
	}
	auditIndex, ok := indexDefinition(t, db, "auth_audit_tenant_time_idx")
	if !ok || !strings.Contains(auditIndex, "(tenant_id, created_at DESC, id)") {
		t.Fatalf("tenant audit index = %q (exists=%v)", auditIndex, ok)
	}
	// Existing filter indexes are kept so the pre-F18 audit queries stay fast.
	for _, name := range []string{"auth_audit_time_idx", "auth_audit_action_idx", "auth_audit_actor_idx"} {
		if _, ok := indexDefinition(t, db, name); !ok {
			t.Fatalf("existing audit index %s was dropped", name)
		}
	}

	// Tenant-scoped uniqueness: the same username/email may now exist in two
	// tenants, but never twice in one tenant.
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants(id,slug,name,status,created_at,updated_at)
		VALUES('tenant_other_0000000000000001','other','Other','active',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,tenant_id,username,password_hash,display_name,role,disabled,created_at,email)
		VALUES('otheruser00000000001','tenant_other_0000000000000001','legacy','other-hash','Other','member',0,100,'legacy@example.com')`); err != nil {
		t.Fatalf("same username/email in a second tenant rejected: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,tenant_id,username,password_hash,display_name,role,disabled,created_at,email)
		VALUES('dupuser000000000001',$1,'legacy','dup-hash','Dup','member',0,100,'dupe@example.com')`, seedTenantID); err == nil {
		t.Fatal("duplicate username inside one tenant accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,tenant_id,username,password_hash,display_name,role,disabled,created_at,email)
		VALUES('dupemail00000000001',$1,'legacy-two','dup-hash','Dup','member',0,100,'LEGACY@example.com')`, seedTenantID); err == nil {
		t.Fatal("duplicate case-insensitive email inside one tenant accepted")
	}
}

// businessTenantTables is the phase-F2 isolation surface: every business table
// that stores tenant-owned rows.
var businessTenantTables = []string{
	"projects", "builds", "deployment_targets", "deployments", "approvals",
	"approval_notifications", "reviews", "review_external_results",
	"review_notifications", "scans", "security_events", "knowledge_docs",
	"secrets", "project_policies",
}

// TestBusinessTenantMigrationUpgradesExistingDeployment replays the F1 schema
// (v18), seeds the business rows an existing single-tenant deployment would
// have, then applies v19 and asserts the designed data isolation: every
// business row is backfilled with the seeded tenant, the columns become NOT NULL
// with RESTRICT foreign keys, the deployment-global uniqueness rules become
// tenant-scoped, and the tenant-first list indexes exist.
func TestBusinessTenantMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 18; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	// One row per business table, exactly as a pre-F2 deployment would have it.
	for _, statement := range []string{
		`INSERT INTO projects(id,name,status,created_by,created_at,updated_at) VALUES('legacyproject00001','web','active','u1',100,100)`,
		`INSERT INTO builds(id,project_id,build_number,status,command,created_at) VALUES('legacybuild0000001','legacyproject00001',1,'succeeded','make',100)`,
		`INSERT INTO deployment_targets(id,name,kind,environment,endpoint,status,created_at,updated_at) VALUES('legacytarget000001','prod','http','production','https://example.test','active',100,100)`,
		`INSERT INTO deployments(id,project_id,target_id,deployment_number,status,version,created_at) VALUES('legacydeploy000001','legacyproject00001','legacytarget000001',1,'succeeded','v1',100)`,
		`INSERT INTO approvals(id,deployment_id,project_id,status,created_at,expires_at) VALUES('legacyapproval001','legacydeploy000001','legacyproject00001','pending',100,200)`,
		`INSERT INTO approval_notifications(id,approval_id,event,payload,next_attempt_at,created_at) VALUES('legacyappnotify001','legacyapproval001','approval.requested','{}',100,100)`,
		`INSERT INTO reviews(id,project_id,number,subject,status,created_at,updated_at) VALUES('legacyreview000001','legacyproject00001',1,'change','pending',100,100)`,
		`INSERT INTO review_external_results(id,review_id,delivery_id,source,verdict,received_at) VALUES('legacyextresult01','legacyreview000001','legacy-review-delivery-0001','ci','passed',100)`,
		`INSERT INTO review_notifications(id,review_id,event,payload,next_attempt_at,created_at) VALUES('legacyrevnotify01','legacyreview000001','review.requested','{}',100,100)`,
		`INSERT INTO scans(id,project_id,delivery_id,source,verdict,received_at) VALUES('legacyscan0000001','legacyproject00001','legacy-scan-delivery-0001','scanner','passed',100)`,
		`INSERT INTO security_events(id,delivery_id,source,severity,event_type,summary,occurred_at,received_at) VALUES('legacyevent000001','legacy-event-delivery-0001','ids','high','intrusion','blocked',100,100)`,
		`INSERT INTO knowledge_docs(id,title,body,created_by,updated_by,created_at,updated_at) VALUES('legacydoc00000001','runbook','body','u1','u1',100,100)`,
		`INSERT INTO secrets(id,name,ciphertext,key_version,created_by,created_at,updated_at) VALUES('legacysecret000001','deploy-key',E'\\x00'::bytea,1,'u1',100,100)`,
		`INSERT INTO project_policies(project_id,require_review,required_scan_verdict,updated_by,updated_at) VALUES('legacyproject00001',true,'passed','u1',100)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed legacy business row: %v", err)
		}
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply business tenant migration over existing rows: %v", err)
	}

	// Child tables intentionally stay tenant-free: their rows are reached only
	// through an already tenant-checked parent.
	for _, table := range []string{"build_log_events", "deployment_events", "project_members"} {
		if _, ok := columnState(t, db, table, "tenant_id"); ok {
			t.Fatalf("%s unexpectedly gained a tenant_id column", table)
		}
	}

	// Every business row is backfilled with the seeded default tenant.
	counts := map[string]int{
		"projects": 1, "builds": 1, "deployment_targets": 1, "deployments": 1,
		"approvals": 1, "approval_notifications": 1, "reviews": 1,
		"review_external_results": 1, "review_notifications": 1, "scans": 1,
		"security_events": 1, "knowledge_docs": 1, "secrets": 1, "project_policies": 1,
	}
	for _, table := range businessTenantTables {
		var total, defaultTenant int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(*) FILTER (WHERE tenant_id=$1) FROM `+table, seedTenantID).Scan(&total, &defaultTenant); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if total != counts[table] || defaultTenant != counts[table] {
			t.Fatalf("%s backfill = %d/%d, want %d/%d", table, defaultTenant, total, counts[table], counts[table])
		}
	}

	// Every business tenant column is NOT NULL and carries a RESTRICT foreign key.
	for _, table := range businessTenantTables {
		info, ok := columnState(t, db, table, "tenant_id")
		if !ok {
			t.Fatalf("%s.tenant_id missing", table)
		}
		if info.dataType != "text" || info.isNullable != "NO" {
			t.Fatalf("%s.tenant_id = %+v, want NOT NULL text", table, info)
		}
		var fk int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_constraint
			WHERE conname=$1 AND contype='f' AND conrelid=$2::regclass AND confdeltype='r'`, table+"_tenant_fk", table).Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if fk != 1 {
			t.Fatalf("foreign key %s_tenant_fk on %s missing or not ON DELETE RESTRICT", table, table)
		}
	}

	// The deployment-global uniqueness rules are replaced by tenant-scoped ones.
	for _, name := range []string{"projects_name_lower_idx", "deployment_targets_name_lower_idx"} {
		if _, ok := indexDefinition(t, db, name); ok {
			t.Fatalf("legacy global index %s still exists", name)
		}
	}
	for name, columns := range map[string]string{
		"projects_tenant_name_lower_idx":               "UNIQUE",
		"deployment_targets_tenant_name_lower_idx":     "UNIQUE",
		"projects_tenant_status_name_idx":              "tenant_id, status, lower(name)",
		"deployment_targets_tenant_status_name_idx":    "tenant_id, status, lower(name)",
		"builds_tenant_created_idx":                    "(tenant_id, created_at DESC, id)",
		"deployments_tenant_created_idx":               "(tenant_id, created_at DESC, id)",
		"approvals_tenant_created_idx":                 "(tenant_id, created_at DESC, id)",
		"reviews_tenant_created_idx":                   "(tenant_id, created_at DESC, id)",
		"scans_tenant_verdict_received_idx":            "(tenant_id, verdict, received_at DESC, id)",
		"security_events_tenant_status_occurred_idx":   "(tenant_id, status, occurred_at DESC, id)",
		"security_events_tenant_severity_occurred_idx": "(tenant_id, severity, occurred_at DESC)",
		"knowledge_docs_tenant_updated_idx":            "(tenant_id, updated_at DESC, id)",
		"secrets_tenant_created_idx":                   "(tenant_id, created_at DESC, id)",
	} {
		definition, ok := indexDefinition(t, db, name)
		if !ok {
			t.Fatalf("index %s missing after F2 migration", name)
		}
		if !strings.Contains(definition, columns) {
			t.Fatalf("index %s definition %q does not cover %q", name, definition, columns)
		}
	}
	if definition, ok := indexDefinition(t, db, "projects_tenant_name_lower_idx"); !ok || !strings.Contains(definition, "tenant_id, lower(name)") {
		t.Fatalf("projects tenant name index = %q (exists=%v)", definition, ok)
	}
	if definition, ok := indexDefinition(t, db, "deployment_targets_tenant_name_lower_idx"); !ok || !strings.Contains(definition, "tenant_id, lower(name)") {
		t.Fatalf("target tenant name index = %q (exists=%v)", definition, ok)
	}
	for _, constraint := range []struct{ table, name string }{
		{"secrets", "secrets_tenant_name_key"},
		{"scans", "scans_tenant_delivery_key"},
		{"security_events", "security_events_tenant_delivery_key"},
		{"review_external_results", "review_external_results_tenant_delivery_key"},
	} {
		var columns string
		err := db.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname=$1 AND conrelid=$2::regclass`,
			constraint.name, constraint.table).Scan(&columns)
		if err != nil {
			t.Fatalf("tenant unique constraint on %s missing: %v", constraint.table, err)
		}
		if !strings.Contains(columns, "UNIQUE (tenant_id,") {
			t.Fatalf("%s definition = %q, want tenant-scoped unique", constraint.name, columns)
		}
	}

	// A second tenant may reuse every globally-unique value; the same tenant may
	// never duplicate it. This is the isolation contract the application
	// predicates rely on.
	const otherTenantID = "tenant_other_0000000000000001"
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants(id,slug,name,status,created_at,updated_at)
		VALUES($1,'other','Other','active',1,1)`, otherTenantID); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at) VALUES('otherproject000001',$1,'web','active',1,1)`,
		`INSERT INTO deployment_targets(id,tenant_id,name,kind,environment,endpoint,status,created_at,updated_at) VALUES('othertarget0000001',$1,'prod','http','production','https://example.test','active',1,1)`,
		`INSERT INTO secrets(id,tenant_id,name,ciphertext,key_version,created_by,created_at,updated_at) VALUES('othersecret0000001',$1,'deploy-key',E'\\x00'::bytea,1,'u1',1,1)`,
		`INSERT INTO scans(id,tenant_id,project_id,delivery_id,source,verdict,received_at) VALUES('otherscan000000001',$1,'otherproject000001','legacy-scan-delivery-0001','scanner','passed',1)`,
		`INSERT INTO security_events(id,tenant_id,delivery_id,source,severity,event_type,summary,occurred_at,received_at) VALUES('otherevent0000001',$1,'legacy-event-delivery-0001','ids','high','intrusion','blocked',1,1)`,
		`INSERT INTO review_external_results(id,tenant_id,review_id,delivery_id,source,verdict,received_at) SELECT 'otherextresult001',$1,id,'legacy-review-delivery-0001','ci','passed',1 FROM reviews LIMIT 1`,
	} {
		if _, err := db.ExecContext(ctx, statement, otherTenantID); err != nil {
			t.Fatalf("cross-tenant uniqueness rejected: %v", err)
		}
	}
	for _, statement := range []string{
		`INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at) VALUES('dupproject0000001',$1,'web','active',1,1)`,
		`INSERT INTO secrets(id,tenant_id,name,ciphertext,key_version,created_by,created_at,updated_at) VALUES('dupsecret00000001',$1,'deploy-key',E'\\x01'::bytea,1,'u1',1,1)`,
		`INSERT INTO scans(id,tenant_id,project_id,delivery_id,source,verdict,received_at) VALUES('dupscan0000000001',$1,'legacyproject00001','legacy-scan-delivery-0001','scanner','passed',1)`,
	} {
		if _, err := db.ExecContext(ctx, statement, seedTenantID); err == nil {
			t.Fatalf("duplicate inside one tenant accepted: %s", statement)
		}
	}
}

// TestPlatformAdminMigrationUpgradesExistingDeployment replays the schema up to
// v19 (the state every deployment of this batch runs before the upgrade), adds
// the account rows an existing deployment would have, then applies v20 and
// asserts the additive platform-administration column: boolean NOT NULL with a
// false default, every existing account unchanged (no implicit promotion) and
// the partial tenant index present.
func TestPlatformAdminMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 19; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,tenant_id,username,password_hash,display_name,role,disabled,created_at,email)
		VALUES('legacyadmin0000001',$1,'legacy-admin','hash','Legacy Admin','admin',0,100,'legacy@example.com')`, seedTenantID); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply platform-admin migration over existing rows: %v", err)
	}

	info, ok := columnState(t, db, "auth_users", "is_platform_admin")
	if !ok || info.dataType != "boolean" || info.isNullable != "NO" {
		t.Fatalf("auth_users.is_platform_admin = %+v (exists=%v), want NOT NULL boolean", info, ok)
	}
	var defaultValue string
	if err := db.QueryRow(`SELECT column_default FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='auth_users' AND column_name='is_platform_admin'`).Scan(&defaultValue); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(defaultValue, "false") {
		t.Fatalf("is_platform_admin default = %q, want false", defaultValue)
	}
	// Existing administrators are never implicitly promoted by the upgrade.
	var flagged int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_users WHERE is_platform_admin`).Scan(&flagged); err != nil || flagged != 0 {
		t.Fatalf("existing accounts flagged = %d, %v", flagged, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE auth_users SET is_platform_admin=true WHERE id='legacyadmin0000001'`); err != nil {
		t.Fatalf("platform flag is not writable: %v", err)
	}
	if definition, ok := indexDefinition(t, db, "auth_users_platform_admin_idx"); !ok || !strings.Contains(definition, "WHERE is_platform_admin") {
		t.Fatalf("platform-admin partial index = %q (exists=%v)", definition, ok)
	}
}

// TestRepoCredentialMigrationUpgradesExistingDeployment replays the schema up to
// v20 (the state every deployment of this batch runs before the upgrade), seeds
// an existing project, then applies v21 and asserts the additive
// project_repo_credentials table: every documented column with its type and
// NOT NULL constraint, the project primary key, the ON DELETE CASCADE foreign
// key, the https_token CHECK and the documented defaults. It also proves the
// migration is purely additive: the pre-existing project row is untouched.
func TestRepoCredentialMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const projectID = "repo-credential-project-1"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,repo_url,status,created_at,updated_at)
		VALUES($1,$2,'existing-project','https://git.example.com/team/app.git','active',100,100)`, projectID, seedTenantID); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply repository-credential migration over existing rows: %v", err)
	}

	// Existing project data is untouched by the additive migration.
	var repoURL, status string
	if err := db.QueryRowContext(ctx, `SELECT repo_url,status FROM projects WHERE id=$1`, projectID).Scan(&repoURL, &status); err != nil {
		t.Fatalf("existing project disappeared: %v", err)
	}
	if repoURL != "https://git.example.com/team/app.git" || status != "active" {
		t.Fatalf("existing project = %q/%q", repoURL, status)
	}

	for column, want := range map[string]columnInfo{
		"project_id":  {dataType: "text", isNullable: "NO"},
		"kind":        {dataType: "text", isNullable: "NO"},
		"username":    {dataType: "text", isNullable: "NO"},
		"ciphertext":  {dataType: "bytea", isNullable: "NO"},
		"key_version": {dataType: "integer", isNullable: "NO"},
		"created_by":  {dataType: "text", isNullable: "NO"},
		"updated_by":  {dataType: "text", isNullable: "NO"},
		"created_at":  {dataType: "bigint", isNullable: "NO"},
		"updated_at":  {dataType: "bigint", isNullable: "NO"},
	} {
		info, ok := columnState(t, db, "project_repo_credentials", column)
		if !ok || info != want {
			t.Fatalf("project_repo_credentials.%s = %+v (exists=%v), want %+v", column, info, ok, want)
		}
	}
	// Defaults: username '' and key_version 1.
	var username string
	var keyVersion int
	if err := db.QueryRowContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,created_by,updated_by,created_at,updated_at)
		VALUES($1,'https_token',E'\\x00'::bytea,'u1','u1',100,100) RETURNING username,key_version`, projectID).Scan(&username, &keyVersion); err != nil {
		t.Fatalf("insert without optional columns: %v", err)
	}
	if username != "" || keyVersion != 1 {
		t.Fatalf("defaults username=%q key_version=%d", username, keyVersion)
	}

	// The project primary key prevents a second credential row.
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,created_by,updated_by,created_at,updated_at)
		VALUES($1,'https_token',E'\\x01'::bytea,'u1','u1',100,100)`, projectID); err == nil {
		t.Fatal("duplicate project credential accepted")
	}
	// CHECK(kind='https_token') rejects SSH and any other kind. A second, real
	// project keeps the rejection attributable to the CHECK rather than to a
	// missing foreign-key parent.
	const otherProjectID = "repo-credential-project-2"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at)
		VALUES($1,$2,'other-project','active',100,100)`, otherProjectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"ssh_private_key", "basic_auth"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,created_by,updated_by,created_at,updated_at)
			VALUES($1,$2,E'\\x02'::bytea,'u1','u1',100,100)`, otherProjectID, kind); err == nil {
			t.Fatalf("credential kind %q accepted", kind)
		}
	}

	// The foreign key cascades: deleting the project deletes its credential.
	if _, err := db.ExecContext(ctx, `DELETE FROM projects WHERE id=$1`, projectID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_repo_credentials`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("credential rows after project delete = %d err=%v (ON DELETE CASCADE missing)", remaining, err)
	}
}

// TestBuildStageMigrationUpgradesExistingDeployment replays the schema up to v21
// (the state every deployment of this batch runs before the upgrade), seeds an
// existing project and build, then applies v22 and asserts the additive
// multi-stage tables: documented columns with their types and nullability, the
// composite primary keys, the project/build foreign keys with ON DELETE CASCADE,
// the stage status CHECK, and that the pre-existing rows are untouched.
func TestBuildStageMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 21; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const projectID = "build-stage-project-1"
	const buildID = "build-stage-build-1"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at,build_command)
		VALUES($1,$2,'stage-project','active',100,100,'echo legacy')`, projectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO builds(id,tenant_id,project_id,build_number,status,command,created_at)
		VALUES($1,$2,$3,1,'succeeded','echo legacy',100)`, buildID, seedTenantID, projectID); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply build-stage migration over existing rows: %v", err)
	}

	// The additive migration leaves existing project and build rows untouched.
	var command, status string
	if err := db.QueryRowContext(ctx, `SELECT build_command FROM projects WHERE id=$1`, projectID).Scan(&command); err != nil || command != "echo legacy" {
		t.Fatalf("existing project build_command = %q err=%v", command, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT status FROM builds WHERE id=$1`, buildID).Scan(&status); err != nil || status != "succeeded" {
		t.Fatalf("existing build status = %q err=%v", status, err)
	}

	for column, want := range map[string]columnInfo{
		"project_id": {dataType: "text", isNullable: "NO"},
		"position":   {dataType: "integer", isNullable: "NO"},
		"name":       {dataType: "text", isNullable: "NO"},
		"command":    {dataType: "text", isNullable: "NO"},
	} {
		info, ok := columnState(t, db, "project_build_stages", column)
		if !ok || info != want {
			t.Fatalf("project_build_stages.%s = %+v (exists=%v), want %+v", column, info, ok, want)
		}
	}
	for column, want := range map[string]columnInfo{
		"build_id":    {dataType: "text", isNullable: "NO"},
		"position":    {dataType: "integer", isNullable: "NO"},
		"name":        {dataType: "text", isNullable: "NO"},
		"command":     {dataType: "text", isNullable: "NO"},
		"status":      {dataType: "text", isNullable: "NO"},
		"started_at":  {dataType: "bigint", isNullable: "YES"},
		"finished_at": {dataType: "bigint", isNullable: "YES"},
		"exit_code":   {dataType: "integer", isNullable: "YES"},
	} {
		info, ok := columnState(t, db, "build_stages", column)
		if !ok || info != want {
			t.Fatalf("build_stages.%s = %+v (exists=%v), want %+v", column, info, ok, want)
		}
	}

	// A stage row may be inserted queued with no timing/exit data, and the
	// composite primary key rejects a duplicate position.
	if _, err := db.ExecContext(ctx, `INSERT INTO project_build_stages(project_id,position,name,command) VALUES($1,0,'build','echo one')`, projectID); err != nil {
		t.Fatalf("insert project stage: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_build_stages(project_id,position,name,command) VALUES($1,0,'build','echo two')`, projectID); err == nil {
		t.Fatal("duplicate project stage position accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO build_stages(build_id,position,name,command,status) VALUES($1,0,'build','echo one','queued')`, buildID); err != nil {
		t.Fatalf("insert build stage: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO build_stages(build_id,position,name,command,status) VALUES($1,0,'build','echo two','queued')`, buildID); err == nil {
		t.Fatal("duplicate build stage position accepted")
	}
	// The status CHECK is the documented six-value enumeration; "interrupted"
	// and arbitrary values are rejected.
	for _, bad := range []string{"interrupted", "pending", ""} {
		if _, err := db.ExecContext(ctx, `INSERT INTO build_stages(build_id,position,name,command,status) VALUES($1,1,'build','echo x',$2)`, buildID, bad); err == nil {
			t.Fatalf("build stage status %q accepted", bad)
		}
	}

	// Deleting the build cascades to its stage snapshots; deleting the project
	// cascades to the configured project stages.
	var remaining int
	if _, err := db.ExecContext(ctx, `DELETE FROM builds WHERE id=$1`, buildID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_stages`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("build stages after build delete = %d err=%v (ON DELETE CASCADE missing)", remaining, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM projects WHERE id=$1`, projectID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_build_stages`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("project stages after project delete = %d err=%v (ON DELETE CASCADE missing)", remaining, err)
	}
}

// TestBuildArtifactMigrationUpgradesExistingDeployment replays the schema up to
// v22, seeds existing project/build rows, then applies v23 and asserts the
// additive build-artifact tables: documented columns and types, the composite
// primary key of the glob list, UNIQUE(build_id, path), both cascades and the
// (build_id, created_at, id) listing index. Existing rows must remain intact.
func TestBuildArtifactMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 22; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const projectID = "artifact-project-1"
	const buildID = "artifact-build-1"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at,build_command)
		VALUES($1,$2,'artifact-project','active',100,100,'echo ok')`, projectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO builds(id,tenant_id,project_id,build_number,status,command,created_at)
		VALUES($1,$2,$3,1,'succeeded','echo ok',100)`, buildID, seedTenantID, projectID); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply build-artifact migration over existing rows: %v", err)
	}
	// Existing rows are untouched by the additive migration.
	var command string
	if err := db.QueryRowContext(ctx, `SELECT build_command FROM projects WHERE id=$1`, projectID).Scan(&command); err != nil || command != "echo ok" {
		t.Fatalf("existing project build_command = %q err=%v", command, err)
	}

	for column, want := range map[string]columnInfo{
		"project_id": {dataType: "text", isNullable: "NO"},
		"position":   {dataType: "integer", isNullable: "NO"},
		"path":       {dataType: "text", isNullable: "NO"},
	} {
		info, ok := columnState(t, db, "project_artifact_paths", column)
		if !ok || info != want {
			t.Fatalf("project_artifact_paths.%s = %+v (exists=%v), want %+v", column, info, ok, want)
		}
	}
	for column, want := range map[string]columnInfo{
		"id":          {dataType: "text", isNullable: "NO"},
		"build_id":    {dataType: "text", isNullable: "NO"},
		"name":        {dataType: "text", isNullable: "NO"},
		"path":        {dataType: "text", isNullable: "NO"},
		"size":        {dataType: "bigint", isNullable: "NO"},
		"sha256":      {dataType: "text", isNullable: "NO"},
		"storage_key": {dataType: "text", isNullable: "NO"},
		"created_at":  {dataType: "bigint", isNullable: "NO"},
	} {
		info, ok := columnState(t, db, "build_artifacts", column)
		if !ok || info != want {
			t.Fatalf("build_artifacts.%s = %+v (exists=%v), want %+v", column, info, ok, want)
		}
	}
	// The listing index covers (build_id, created_at, id).
	definition, ok := indexDefinition(t, db, "build_artifacts_build_idx")
	if !ok || !strings.Contains(definition, "(build_id, created_at, id)") {
		t.Fatalf("build_artifacts_build_idx = %q (exists=%v)", definition, ok)
	}

	// The glob list keeps its position order and its composite primary key.
	if _, err := db.ExecContext(ctx, `INSERT INTO project_artifact_paths(project_id,position,path) VALUES($1,0,'out/**')`, projectID); err != nil {
		t.Fatalf("insert project artifact path: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_artifact_paths(project_id,position,path) VALUES($1,0,'dist/**')`, projectID); err == nil {
		t.Fatal("duplicate project artifact path position accepted")
	}

	// UNIQUE(build_id, path) rejects a duplicate artifact path; a different path
	// in the same build is accepted.
	sha := strings.Repeat("a", 64)
	if _, err := db.ExecContext(ctx, `INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
		VALUES('artifact-1',$1,'report.txt','out/report.txt',5,$2,'storage/a',$3)`, buildID, sha, time.Now().Unix()); err != nil {
		t.Fatalf("insert build artifact: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
		VALUES('artifact-2',$1,'report.txt','out/report.txt',5,$2,'storage/b',$3)`, buildID, sha, time.Now().Unix()); err == nil {
		t.Fatal("duplicate artifact path accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
		VALUES('artifact-3',$1,'other.txt','dist/other.txt',0,$2,'storage/c',$3)`, buildID, sha, time.Now().Unix()); err != nil {
		t.Fatalf("insert second artifact path: %v", err)
	}

	// Deleting the build cascades to its artifacts; deleting the project
	// cascades to its configured globs.
	var remaining int
	if _, err := db.ExecContext(ctx, `DELETE FROM builds WHERE id=$1`, buildID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_artifacts`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("build artifacts after build delete = %d err=%v (ON DELETE CASCADE missing)", remaining, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM projects WHERE id=$1`, projectID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_artifact_paths`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("project artifact paths after project delete = %d err=%v (ON DELETE CASCADE missing)", remaining, err)
	}
}

// TestDeploymentArtifactMigrationUpgradesExistingDeployment replays the schema up
// to v23 (the state every deployment of this batch runs before the upgrade),
// seeds an existing project/target/build/artifact/deployment, then applies v24
// and asserts the additive deployment artifact association: the five snapshot
// columns with their types and defaults, the nullable artifact foreign key with
// ON DELETE SET NULL, the partial index, and that a pre-existing deployment row
// keeps reading as "no artifact" (empty snapshot) while its other columns are
// untouched.
func TestDeploymentArtifactMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 23; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const projectID = "deploy-artifact-project-1"
	const buildID = "deploy-artifact-build-1"
	const artifactID = "deploy-artifact-artifact-1"
	const targetID = "deploy-artifact-target-1"
	const legacyDeploymentID = "deploy-artifact-legacy-1"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at,build_command)
		VALUES($1,$2,'deploy-artifact-project','active',100,100,'echo ok')`, projectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO deployment_targets(id,tenant_id,name,kind,environment,endpoint,status,created_by,created_at,updated_at)
		VALUES($1,$2,'legacy-target','http','staging','https://example.com','active','u1',100,100)`, targetID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO builds(id,tenant_id,project_id,build_number,status,command,created_at)
		VALUES($1,$2,$3,1,'succeeded','echo ok',100)`, buildID, seedTenantID, projectID); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 64)
	if _, err := db.ExecContext(ctx, `INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
		VALUES($1,$2,'report.txt','out/report.txt',15,$3,'storage/report',100)`, artifactID, buildID, sha); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO deployments(id,tenant_id,project_id,target_id,target_name,target_endpoint,target_environment,deployment_number,status,version,build_id,created_at)
		VALUES($1,$2,$3,$4,'legacy-target','https://example.com','staging',1,'succeeded','v1',$5,100)`, legacyDeploymentID, seedTenantID, projectID, targetID, buildID); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply deployment-artifact migration over existing rows: %v", err)
	}

	// Existing deployments are unchanged and render as no associated artifact.
	var version, status, artifactName, artifactPath, artifactSHA string
	var artifactSize int64
	var artifactIDNull sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT version,status,artifact_id,artifact_name,artifact_path,artifact_size,artifact_sha256
		FROM deployments WHERE id=$1`, legacyDeploymentID).Scan(&version, &status, &artifactIDNull, &artifactName, &artifactPath, &artifactSize, &artifactSHA); err != nil {
		t.Fatalf("existing deployment disappeared: %v", err)
	}
	if version != "v1" || status != "succeeded" || artifactIDNull.Valid || artifactName != "" || artifactPath != "" || artifactSize != 0 || artifactSHA != "" {
		t.Fatalf("existing deployment after v24 = version=%q status=%q artifact=%+v/%q/%q/%d/%q", version, status, artifactIDNull, artifactName, artifactPath, artifactSize, artifactSHA)
	}

	for column, want := range map[string]columnInfo{
		"artifact_id":     {dataType: "text", isNullable: "YES"},
		"artifact_name":   {dataType: "text", isNullable: "NO"},
		"artifact_path":   {dataType: "text", isNullable: "NO"},
		"artifact_size":   {dataType: "bigint", isNullable: "NO"},
		"artifact_sha256": {dataType: "text", isNullable: "NO"},
	} {
		info, ok := columnState(t, db, "deployments", column)
		if !ok || info != want {
			t.Fatalf("deployments.%s = %+v (exists=%v), want %+v", column, info, ok, want)
		}
	}
	// The partial index serves the ON DELETE SET NULL referential action and
	// artifact lookups without indexing the common NULL rows.
	definition, ok := indexDefinition(t, db, "deployments_artifact_idx")
	if !ok || !strings.Contains(definition, "(artifact_id)") || !strings.Contains(definition, "WHERE (artifact_id IS NOT NULL)") {
		t.Fatalf("deployments_artifact_idx = %q (exists=%v)", definition, ok)
	}

	// A deployment may link an artifact and snapshot its metadata.
	const linkedDeploymentID = "deploy-artifact-linked-1"
	if _, err := db.ExecContext(ctx, `INSERT INTO deployments(id,tenant_id,project_id,target_id,target_name,target_endpoint,target_environment,deployment_number,status,version,build_id,created_at,artifact_id,artifact_name,artifact_path,artifact_size,artifact_sha256)
		VALUES($1,$2,$3,$4,'legacy-target','https://example.com','staging',2,'queued','v2',$5,101,$6,'report.txt','out/report.txt',15,$7)`,
		linkedDeploymentID, seedTenantID, projectID, targetID, buildID, artifactID, sha); err != nil {
		t.Fatalf("insert linked deployment: %v", err)
	}
	// The foreign key rejects an artifact id that does not exist.
	const bogusDeploymentID = "deploy-artifact-bogus-1"
	if _, err := db.ExecContext(ctx, `INSERT INTO deployments(id,tenant_id,project_id,target_id,deployment_number,status,version,created_at,artifact_id)
		VALUES($1,$2,$3,$4,3,'queued','v3',102,'missing-0000000000000001')`, bogusDeploymentID, seedTenantID, projectID, targetID); err == nil {
		t.Fatal("deployment linked to a missing artifact was accepted (foreign key missing)")
	}

	// Deleting the artifact (or its build, which cascades) sets artifact_id to
	// NULL while the snapshot columns keep the historical record readable.
	if _, err := db.ExecContext(ctx, `DELETE FROM builds WHERE id=$1`, buildID); err != nil {
		t.Fatal(err)
	}
	var linkedName, linkedPath, linkedSHA string
	var linkedSize int64
	var linkedID sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT artifact_id,artifact_name,artifact_path,artifact_size,artifact_sha256
		FROM deployments WHERE id=$1`, linkedDeploymentID).Scan(&linkedID, &linkedName, &linkedPath, &linkedSize, &linkedSHA); err != nil {
		t.Fatalf("linked deployment disappeared: %v", err)
	}
	if linkedID.Valid || linkedName != "report.txt" || linkedPath != "out/report.txt" || linkedSize != 15 || linkedSHA != sha {
		t.Fatalf("linked deployment after artifact delete = id=%+v name=%q path=%q size=%d sha=%q", linkedID, linkedName, linkedPath, linkedSize, linkedSHA)
	}
	var artifacts int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_artifacts`).Scan(&artifacts); err != nil || artifacts != 0 {
		t.Fatalf("build artifacts after build delete = %d err=%v (ON DELETE CASCADE missing)", artifacts, err)
	}
}

// TestRepoCredentialURLBindingMigrationUpgradesExistingDeployment replays the
// schema up to v24 (the state every deployment of the previous release runs
// before the security upgrade), seeds existing projects and their credential
// rows, then applies v25 and asserts the security fix: the new
// project_repo_credentials.repo_url column is NOT NULL TEXT with an empty-string
// default, every existing row is backfilled from its project's repo_url, other
// credential columns are untouched, and a legacy row whose project repoUrl is
// empty upgrades too (the documented reason there is no CHECK constraint: the
// write path and the worker enforce a non-empty binding instead of aborting a
// production upgrade on historical data).
func TestRepoCredentialURLBindingMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 24; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const boundProjectID = "credential-url-project-1"
	const unboundProjectID = "credential-url-project-2"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,repo_url,status,created_at,updated_at)
		VALUES($1,$2,'credential-url-project','https://git.example.com/team/app.git','active',100,100)`, boundProjectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	// A v24 deployment could have a credential row whose project repoUrl was
	// cleared after the credential was saved; the backfill must not abort.
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,repo_url,status,created_at,updated_at)
		VALUES($1,$2,'credential-url-legacy-project','','active',100,100)`, unboundProjectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	sealed := []byte{1, 2, 3, 4}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,username,ciphertext,key_version,created_by,updated_by,created_at,updated_at)
		VALUES($1,'https_token','deploy-bot',$2,3,'u1','u2',100,200)`, boundProjectID, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,created_by,updated_by,created_at,updated_at)
		VALUES($1,'https_token',$2,'u1','u1',100,100)`, unboundProjectID, sealed); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply repository-credential URL binding migration over existing rows: %v", err)
	}

	info, ok := columnState(t, db, "project_repo_credentials", "repo_url")
	if !ok || info != (columnInfo{dataType: "text", isNullable: "NO"}) {
		t.Fatalf("project_repo_credentials.repo_url = %+v (exists=%v)", info, ok)
	}
	var columnDefault string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(column_default,'') FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='project_repo_credentials' AND column_name='repo_url'`).Scan(&columnDefault); err != nil {
		t.Fatal(err)
	}
	if columnDefault != "''::text" {
		t.Fatalf("repo_url default = %q, want an empty-string default", columnDefault)
	}

	// Existing rows are backfilled from their project and otherwise untouched.
	var boundURL, boundUsername string
	var boundCipher []byte
	var boundKeyVersion int
	if err := db.QueryRowContext(ctx, `SELECT repo_url,username,ciphertext,key_version FROM project_repo_credentials WHERE project_id=$1`, boundProjectID).
		Scan(&boundURL, &boundUsername, &boundCipher, &boundKeyVersion); err != nil {
		t.Fatalf("existing credential disappeared: %v", err)
	}
	if boundURL != "https://git.example.com/team/app.git" || boundUsername != "deploy-bot" || boundKeyVersion != 3 || string(boundCipher) != string(sealed) {
		t.Fatalf("existing credential after v25 = url=%q username=%q version=%d cipher=%v", boundURL, boundUsername, boundKeyVersion, boundCipher)
	}
	var legacyURL string
	if err := db.QueryRowContext(ctx, `SELECT repo_url FROM project_repo_credentials WHERE project_id=$1`, unboundProjectID).Scan(&legacyURL); err != nil {
		t.Fatalf("legacy credential disappeared: %v", err)
	}
	if legacyURL != "" {
		t.Fatalf("legacy credential repo_url = %q, want the honest empty backfill", legacyURL)
	}

	// New writes carry an explicit binding; the column default keeps an explicit
	// column list from the previous release working during a rolling upgrade.
	const newProjectID = "credential-url-project-3"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,repo_url,status,created_at,updated_at)
		VALUES($1,$2,'credential-url-project-3','https://git.example.com/team/new.git','active',100,100)`, newProjectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,repo_url,created_by,updated_by,created_at,updated_at)
		VALUES($1,'https_token',$2,'https://git.example.com/team/new.git','u1','u1',100,100)`, newProjectID, sealed); err != nil {
		t.Fatalf("insert with explicit repo_url: %v", err)
	}
	var newURL string
	if err := db.QueryRowContext(ctx, `SELECT repo_url FROM project_repo_credentials WHERE project_id=$1`, newProjectID).Scan(&newURL); err != nil || newURL != "https://git.example.com/team/new.git" {
		t.Fatalf("new credential repo_url = %q err=%v", newURL, err)
	}
}

// TestProjectCachePathMigrationUpgradesExistingDeployment replays the schema up
// to v25 (the state every deployment of the previous release runs before this
// batch), seeds existing projects and artifact glob configuration, then applies
// v26 and asserts the additive per-project build-cache configuration table: the
// column types and nullability, the composite primary key, the ON DELETE CASCADE
// project foreign key, position ordering, and that the pre-existing rows are
// untouched. The cache itself is not a database object, so no build table is
// expected.
func TestProjectCachePathMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const projectID = "cache-project-1"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at,build_command)
		VALUES($1,$2,'cache-project','active',100,100,'echo ok')`, projectID, seedTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_artifact_paths(project_id,position,path) VALUES($1,0,'out/**')`, projectID); err != nil {
		t.Fatal(err)
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply build-cache migration over existing rows: %v", err)
	}
	// The earlier configuration tables are untouched by the additive migration.
	var artifactPath string
	if err := db.QueryRowContext(ctx, `SELECT path FROM project_artifact_paths WHERE project_id=$1 AND position=0`, projectID).Scan(&artifactPath); err != nil || artifactPath != "out/**" {
		t.Fatalf("existing project artifact path = %q err=%v", artifactPath, err)
	}

	for column, want := range map[string]columnInfo{
		"project_id": {dataType: "text", isNullable: "NO"},
		"position":   {dataType: "integer", isNullable: "NO"},
		"path":       {dataType: "text", isNullable: "NO"},
	} {
		info, ok := columnState(t, db, "project_cache_paths", column)
		if !ok || info != want {
			t.Fatalf("project_cache_paths.%s = %+v (exists=%v), want %+v", column, info, ok, want)
		}
	}

	// The composite primary key makes one row per position possible and a
	// duplicate position impossible.
	if _, err := db.ExecContext(ctx, `INSERT INTO project_cache_paths(project_id,position,path) VALUES($1,0,'node_modules/**')`, projectID); err != nil {
		t.Fatalf("insert project cache path: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_cache_paths(project_id,position,path) VALUES($1,0,'dist/**')`, projectID); err == nil {
		t.Fatal("duplicate project cache path position accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_cache_paths(project_id,position,path) VALUES($1,1,'.cache/**')`, projectID); err != nil {
		t.Fatalf("insert second project cache path: %v", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT position,path FROM project_cache_paths WHERE project_id=$1 ORDER BY position`, projectID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ordered []string
	for rows.Next() {
		var position int
		var configuredPath string
		if err = rows.Scan(&position, &configuredPath); err != nil {
			t.Fatal(err)
		}
		ordered = append(ordered, fmt.Sprintf("%d:%s", position, configuredPath))
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ordered, ",") != "0:node_modules/**,1:.cache/**" {
		t.Fatalf("project cache paths in position order = %v", ordered)
	}

	// The project foreign key cascades on delete.
	if _, err := db.ExecContext(ctx, `DELETE FROM projects WHERE id=$1`, projectID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_cache_paths`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("project cache paths after project delete = %d err=%v (ON DELETE CASCADE missing)", remaining, err)
	}
}

// TestRepoCredentialKindMigrationUpgradesExistingDeployment replays the schema up
// to v26 (the state every deployment of the previous release runs before this
// batch), seeds an existing https_token credential row and verifies the v21 CHECK
// rejects an ssh_key row there, then applies v27 and asserts the widened
// constraint: exactly one named CHECK accepts both kinds, the pre-existing https
// row is untouched, a new ssh_key row is accepted, and any other kind is still
// rejected. This is the "existing rows unchanged" upgrade guarantee for the SQL
// change (the sealed payload format itself is covered by internal/repoauth).
func TestRepoCredentialKindMigrationUpgradesExistingDeployment(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 26; i++ {
		for _, statement := range Migrations[i] {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("seed migration %d: %v", i+1, err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const httpsProjectID = "credential-kind-project-1"
	const sshProjectID = "credential-kind-project-2"
	const invalidProjectID = "credential-kind-project-3"
	for id, seed := range map[string]struct{ name, repoURL string }{
		httpsProjectID:   {"credential-kind-https", "https://git.example.com/team/app.git"},
		sshProjectID:     {"credential-kind-ssh", "git@github.com:example/app.git"},
		invalidProjectID: {"credential-kind-invalid", "https://git.example.com/team/invalid.git"},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,repo_url,status,created_at,updated_at)
			VALUES($1,$2,$3,$4,'active',100,100)`, id, seedTenantID, seed.name, seed.repoURL); err != nil {
			t.Fatal(err)
		}
	}
	sealed := []byte{9, 8, 7, 6, 5}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,username,ciphertext,repo_url,key_version,created_by,updated_by,created_at,updated_at)
		VALUES($1,'https_token','deploy-bot',$2,'https://git.example.com/team/app.git',4,'u1','u2',100,200)`, httpsProjectID, sealed); err != nil {
		t.Fatal(err)
	}
	// The v21-v26 CHECK only allowed https_token, so the upgrade must be able to
	// relax it (this also proves the constraint name used by v27 drops the real
	// constraint instead of adding a second, stricter one).
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,created_by,updated_by,created_at,updated_at)
		VALUES($1,'ssh_key',$2,'u1','u1',100,100)`, sshProjectID, sealed); err == nil {
		t.Fatal("schema v26 accepted an ssh_key credential row")
	}

	if err := Apply(ctx, db); err != nil {
		t.Fatalf("apply SSH credential kind migration over existing rows: %v", err)
	}

	// Exactly one named CHECK constraint now guards kind, and it accepts both
	// documented kinds.
	var definition string
	if err := db.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid='project_repo_credentials'::regclass AND conname='project_repo_credentials_kind_check'`).Scan(&definition); err != nil {
		t.Fatalf("named kind CHECK constraint missing after v27: %v", err)
	}
	if !strings.Contains(definition, "'https_token'") || !strings.Contains(definition, "'ssh_key'") {
		t.Fatalf("kind CHECK definition %q does not accept both kinds", definition)
	}
	var checkCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_constraint
		WHERE conrelid='project_repo_credentials'::regclass AND contype='c' AND pg_get_constraintdef(oid) LIKE '%kind%'`).Scan(&checkCount); err != nil {
		t.Fatal(err)
	}
	if checkCount != 1 {
		t.Fatalf("check constraints mentioning kind = %d, want the single widened constraint", checkCount)
	}

	// The existing https row is byte-for-byte unchanged.
	var (
		boundURL, username, kind string
		keyVersion               int
		cipher                   []byte
	)
	if err := db.QueryRowContext(ctx, `SELECT repo_url,username,key_version,ciphertext,kind FROM project_repo_credentials WHERE project_id=$1`, httpsProjectID).
		Scan(&boundURL, &username, &keyVersion, &cipher, &kind); err != nil {
		t.Fatalf("existing credential disappeared: %v", err)
	}
	if kind != "https_token" || username != "deploy-bot" || keyVersion != 4 || boundURL != "https://git.example.com/team/app.git" || string(cipher) != string(sealed) {
		t.Fatalf("existing credential after v27 = kind=%q username=%q version=%d url=%q cipher=%v", kind, username, keyVersion, boundURL, cipher)
	}

	// New ssh_key rows are accepted, and any other kind is still rejected.
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,repo_url,created_by,updated_by,created_at,updated_at)
		VALUES($1,'ssh_key',$2,'git@github.com:example/app.git','u1','u1',100,100)`, sshProjectID, sealed); err != nil {
		t.Fatalf("insert ssh_key credential after v27: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,ciphertext,created_by,updated_by,created_at,updated_at)
		VALUES($1,'basic_auth',$2,'u1','u1',100,100)`, invalidProjectID, sealed); err == nil {
		t.Fatal("invalid credential kind accepted after v27")
	}
}
