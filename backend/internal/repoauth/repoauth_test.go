package repoauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// testKey is a fixed 32-byte AES key used only by this test binary.
var testKey = []byte("0123456789abcdef0123456789abcdef")

const testToken = "correct-horse-battery-staple-token"

var (
	testActor     = auth.Actor{TenantID: tenants.DefaultID, ID: "actor-000000000000001", Username: "tester", Role: "member", RequestID: "req-repoauth"}
	adminActor    = auth.Actor{TenantID: tenants.DefaultID, ID: "admin-0000000000000001", Username: "root", Role: "admin", RequestID: "req-admin"}
	outsiderActor = auth.Actor{TenantID: tenants.DefaultID, ID: "outsider-0000000000001", Username: "otto", Role: "member", RequestID: "req-outside"}
	viewerActor   = auth.Actor{TenantID: tenants.DefaultID, ID: "viewer-00000000000001", Username: "vera", Role: "viewer", RequestID: "req-viewer"}
)

func testService(t *testing.T) (*Service, *projects.Service, *sql.DB) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	return New(db, registry, Options{SecretKey: testKey}), registry, db
}

func createProject(t *testing.T, registry *projects.Service, actor auth.Actor, name, repoURL string) *projects.Project {
	t.Helper()
	project, err := registry.Create(context.Background(), actor, projects.Input{Name: name, RepoURL: repoURL})
	if err != nil {
		t.Fatal(err)
	}
	return project
}

// createAccount inserts the auth account a project membership refers to.
func createAccount(t *testing.T, db *sql.DB, actor auth.Actor) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO auth_users(id,tenant_id,username,password_hash,display_name,role,created_at)
	 VALUES($1,$2,$3,'unused',$3,$4,100) ON CONFLICT DO NOTHING`, actor.ID, actor.TenantID, actor.Username, actor.Role)
	if err != nil {
		t.Fatal(err)
	}
}

func auditRows(t *testing.T, db *sql.DB, action string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT detail FROM auth_audit WHERE action=$1 ORDER BY created_at,id`, action)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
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

func TestSetGetForBuildAndAudit(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	project := createProject(t, registry, testActor, "credential-project", "https://git.example.com/team/app.git")

	metadata, err := service.Set(ctx, testActor, project.ID, KindHTTPSToken, "deploy-bot", testToken)
	if err != nil {
		t.Fatal(err)
	}
	if !metadata.Configured || metadata.Kind != KindHTTPSToken || metadata.Username != "deploy-bot" ||
		metadata.UpdatedBy != testActor.ID || metadata.UpdatedByUsername != testActor.Username || metadata.UpdatedAt == 0 {
		t.Fatalf("metadata = %+v", metadata)
	}
	// The token must not be part of any JSON view of the metadata. ("https_token"
	// legitimately contains the word token, so only the value and a token field
	// name are checked.)
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{testToken, `"ciphertext"`, `"token":`} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("metadata JSON leaked %q: %s", forbidden, encoded)
		}
	}

	read, err := service.GetMetadata(ctx, testActor, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Configured || read.Kind != KindHTTPSToken || read.Username != "deploy-bot" || read.UpdatedAt != metadata.UpdatedAt {
		t.Fatalf("read metadata = %+v", read)
	}

	credential, err := service.ForBuild(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if credential.Kind != KindHTTPSToken || credential.Username != "deploy-bot" || credential.Token != testToken || credential.RepoURL != "https://git.example.com/team/app.git" {
		t.Fatalf("credential = %+v", credential)
	}

	// The stored ciphertext is AES-256-GCM output, not the token; the row also
	// carries the repository URL the credential is bound to (schema v25).
	var sealed []byte
	var keyVersion int
	var boundRepoURL string
	if err = db.QueryRow(`SELECT ciphertext,key_version,repo_url FROM project_repo_credentials WHERE project_id=$1`, project.ID).Scan(&sealed, &keyVersion, &boundRepoURL); err != nil {
		t.Fatal(err)
	}
	if keyVersion != 1 || len(sealed) <= 12 || strings.Contains(string(sealed), testToken) {
		t.Fatalf("stored ciphertext length=%d version=%d", len(sealed), keyVersion)
	}
	if boundRepoURL != "https://git.example.com/team/app.git" {
		t.Fatalf("stored repo_url binding = %q", boundRepoURL)
	}

	// The audit detail carries only the project id, kind and username.
	details := auditRows(t, db, ActionSet)
	if len(details) != 1 {
		t.Fatalf("audit rows = %d, want 1: %v", len(details), details)
	}
	for _, want := range []string{project.ID, "kind=https_token", "username=deploy-bot"} {
		if !strings.Contains(details[0], want) {
			t.Fatalf("audit detail %q missing %q", details[0], want)
		}
	}
	if strings.Contains(details[0], testToken) {
		t.Fatalf("audit detail leaked the token: %q", details[0])
	}
	var objectType, objectID string
	if err = db.QueryRow(`SELECT object_type,object_id FROM auth_audit WHERE action=$1`, ActionSet).Scan(&objectType, &objectID); err != nil {
		t.Fatal(err)
	}
	if objectType != ObjectType || objectID != project.ID {
		t.Fatalf("audit object = %s/%s", objectType, objectID)
	}

	// A replace rewrites the ciphertext and bumps key_version; both audits exist.
	const replacement = "replacement-token-value"
	if _, err = service.Set(ctx, testActor, project.ID, KindHTTPSToken, "", replacement); err != nil {
		t.Fatal(err)
	}
	var replaced []byte
	if err = db.QueryRow(`SELECT ciphertext,key_version FROM project_repo_credentials WHERE project_id=$1`, project.ID).Scan(&replaced, &keyVersion); err != nil {
		t.Fatal(err)
	}
	if keyVersion != 2 || string(replaced) == string(sealed) {
		t.Fatalf("replace did not rotate: version=%d sameCipher=%v", keyVersion, string(replaced) == string(sealed))
	}
	if credential, err = service.ForBuild(ctx, project.ID); err != nil || credential.Token != replacement {
		t.Fatalf("replaced credential = %+v err=%v", credential, err)
	}
	if auditRowsCount := len(auditRows(t, db, ActionSet)); auditRowsCount != 2 {
		t.Fatalf("set audit rows after replace = %d, want 2", auditRowsCount)
	}

	// Metadata reads keep working for a project without a row.
	empty := createProject(t, registry, testActor, "no-credential-project", "https://git.example.com/team/empty.git")
	if metadata, err = service.GetMetadata(ctx, testActor, empty.ID); err != nil || metadata.Configured {
		t.Fatalf("empty metadata = %+v err=%v", metadata, err)
	}
	if _, err = service.ForBuild(ctx, empty.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ForBuild on a project without credential error = %v", err)
	}
}

func TestClearIsAuditedAndIdempotent(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	project := createProject(t, registry, testActor, "clear-project", "https://git.example.com/team/clear.git")
	if _, err := service.Set(ctx, testActor, project.ID, KindHTTPSToken, "", testToken); err != nil {
		t.Fatal(err)
	}
	if err := service.Clear(ctx, testActor, project.ID); err != nil {
		t.Fatal(err)
	}
	metadata, err := service.GetMetadata(ctx, testActor, project.ID)
	if err != nil || metadata.Configured {
		t.Fatalf("metadata after clear = %+v err=%v", metadata, err)
	}
	if _, err = service.ForBuild(ctx, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ForBuild after clear error = %v", err)
	}
	details := auditRows(t, db, ActionClear)
	if len(details) != 1 {
		t.Fatalf("clear audit rows = %d, want 1: %v", len(details), details)
	}
	if details[0] != "project="+project.ID {
		t.Fatalf("clear detail = %q, want only the project id", details[0])
	}
	// Repeating the clear is a no-op: no error and no second audit row.
	if err = service.Clear(ctx, testActor, project.ID); err != nil {
		t.Fatalf("idempotent clear error = %v", err)
	}
	if got := len(auditRows(t, db, ActionClear)); got != 1 {
		t.Fatalf("idempotent clear wrote a second audit row: %d", got)
	}
}

func TestPermissions(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	createAccount(t, db, outsiderActor)
	createAccount(t, db, viewerActor)
	publicProject := createProject(t, registry, testActor, "public-credential", "https://git.example.com/team/public.git")

	set := func(actor auth.Actor) error {
		_, err := service.Set(ctx, actor, publicProject.ID, KindHTTPSToken, "", testToken)
		return err
	}
	if err := set(outsiderActor); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outsider set error = %v", err)
	}
	if err := set(viewerActor); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer set error = %v", err)
	}
	if err := service.Clear(ctx, outsiderActor, publicProject.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outsider clear error = %v", err)
	}
	// A global admin may always write, even without membership.
	if err := set(adminActor); err != nil {
		t.Fatalf("admin set error = %v", err)
	}
	// A member promoted to maintainer may write the public project.
	if _, err := registry.AddMember(ctx, testActor, publicProject.ID, outsiderActor.ID, projects.RoleMaintainer); err != nil {
		t.Fatal(err)
	}
	if err := set(outsiderActor); err != nil {
		t.Fatalf("maintainer set error = %v", err)
	}

	// Private project: invisible to non-members (404), readers see metadata,
	// and only a maintainer may write.
	privateProject, err := registry.Create(ctx, adminActor, projects.Input{Name: "private-credential", RepoURL: "https://git.example.com/team/private.git", Visibility: projects.VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.GetMetadata(ctx, outsiderActor, privateProject.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider metadata error = %v", err)
	}
	if _, err = service.Set(ctx, outsiderActor, privateProject.ID, KindHTTPSToken, "", testToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider private set error = %v", err)
	}
	if err = service.Clear(ctx, outsiderActor, privateProject.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider private clear error = %v", err)
	}
	if _, err = registry.AddMember(ctx, adminActor, privateProject.ID, viewerActor.ID, projects.RoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, err = service.GetMetadata(ctx, viewerActor, privateProject.ID); err != nil {
		t.Fatalf("viewer member metadata error = %v", err)
	}
	if _, err = service.Set(ctx, viewerActor, privateProject.ID, KindHTTPSToken, "", testToken); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer member set error = %v", err)
	}
	if _, err = registry.AddMember(ctx, adminActor, privateProject.ID, outsiderActor.ID, projects.RoleMaintainer); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Set(ctx, outsiderActor, privateProject.ID, KindHTTPSToken, "", testToken); err != nil {
		t.Fatalf("maintainer member private set error = %v", err)
	}
}

func TestValidation(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	https := createProject(t, registry, testActor, "validation-https", "https://git.example.com/team/validation.git")
	ssh := createProject(t, registry, testActor, "validation-ssh", "git@github.com:example/validation.git")
	file := createProject(t, registry, testActor, "validation-file", "file:///srv/repos/validation")
	local := createProject(t, registry, testActor, "validation-local", "/srv/repos/validation")
	empty := createProject(t, registry, testActor, "validation-empty", "")
	// Project create/PATCH now rejects inline userinfo (batch C), so the
	// credential-store guard is exercised on a legacy row written directly.
	inline := createProject(t, registry, testActor, "validation-inline", "https://git.example.com/team/validation-inline.git")
	if _, err := db.ExecContext(ctx, `UPDATE projects SET repo_url=$2 WHERE id=$1`, inline.ID, "https://user:secret@git.example.com/team/validation.git"); err != nil {
		t.Fatal(err)
	}
	nonLoopbackHTTP := createProject(t, registry, testActor, "validation-http", "http://git.example.com/team/validation.git")

	cases := []struct {
		name      string
		projectID string
		kind      string
		username  string
		token     string
		want      string
	}{
		{"invalid project id", "too-short", KindHTTPSToken, "", testToken, "invalid project id"},
		{"ssh kind", https.ID, "ssh_private_key", "", testToken, "SSH"},
		{"unknown kind", https.ID, "basic_auth", "", testToken, "kind must be https_token"},
		{"long username", https.ID, KindHTTPSToken, strings.Repeat("u", 257), testToken, "username"},
		{"control username", https.ID, KindHTTPSToken, "deploy\nbot", testToken, "username"},
		{"empty token", https.ID, KindHTTPSToken, "", "", "token"},
		{"control token", https.ID, KindHTTPSToken, "", "tok\x00en", "token"},
		{"long token", https.ID, KindHTTPSToken, "", strings.Repeat("t", 4097), "token"},
		{"ssh project", ssh.ID, KindHTTPSToken, "", testToken, "https:// (or loopback http://)"},
		{"file project", file.ID, KindHTTPSToken, "", testToken, "https:// (or loopback http://)"},
		{"local project", local.ID, KindHTTPSToken, "", testToken, "https:// (or loopback http://)"},
		{"empty project", empty.ID, KindHTTPSToken, "", testToken, "no repository URL"},
		{"inline credential project", inline.ID, KindHTTPSToken, "", testToken, "must not embed credentials"},
		{"non-loopback http project", nonLoopbackHTTP.ID, KindHTTPSToken, "", testToken, "loopback host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.Set(ctx, testActor, tc.projectID, tc.kind, tc.username, tc.token)
			if !errors.Is(err, ErrValidation) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Set error = %v, want validation containing %q", err, tc.want)
			}
		})
	}
	// None of the rejected writes reached the table.
	var rows int
	if err := service.db.QueryRow(`SELECT COUNT(*) FROM project_repo_credentials`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("credential rows after rejected writes = %d err=%v", rows, err)
	}
}

// TestCredentialTransportRequiresHTTPSOrLoopbackHTTP pins the F4 rule: a token
// travels as a cleartext Basic header, so Set accepts https everywhere and plain
// http only on a host that cannot leave the machine (localhost, 127.0.0.0/8,
// ::1). Non-loopback http is a validation error; a lookalike hostname is not
// loopback.
func TestCredentialTransportRequiresHTTPSOrLoopbackHTTP(t *testing.T) {
	service, registry, _ := testService(t)
	ctx := context.Background()
	loopback := []string{
		"https://git.example.com/team/app.git",
		"http://localhost:8080/team/app.git",
		"http://LOCALHOST/app.git",
		"http://127.0.0.1:3000/team/app.git",
		"http://127.9.8.7/app.git",
		"http://[::1]:8080/team/app.git",
	}
	for index, repoURL := range loopback {
		name := "loopback-" + strconv.Itoa(index)
		project := createProject(t, registry, testActor, name, repoURL)
		if _, err := service.Set(ctx, testActor, project.ID, KindHTTPSToken, "", testToken); err != nil {
			t.Fatalf("Set for %q: %v", repoURL, err)
		}
		credential, err := service.ForBuild(ctx, project.ID)
		if err != nil || credential.RepoURL != repoURL {
			t.Fatalf("ForBuild for %q = %+v err=%v", repoURL, credential, err)
		}
	}
	for index, repoURL := range []string{
		"http://git.example.com/team/app.git",
		"http://localhost.evil.example/team/app.git",
		"http://127.0.0.1.example.com/team/app.git",
		"http://10.0.0.1/team/app.git",
	} {
		project := createProject(t, registry, testActor, "rejected-"+strconv.Itoa(index), repoURL)
		_, err := service.Set(ctx, testActor, project.ID, KindHTTPSToken, "", testToken)
		if !errors.Is(err, ErrValidation) || !strings.Contains(err.Error(), "loopback host") {
			t.Fatalf("Set for %q error = %v, want the loopback validation error", repoURL, err)
		}
	}
}

// TestInvalidateForURLChange proves the URL-change cleanup: the row and the
// project.repo_credential.clear audit entry (reason=repo_url_changed) commit
// together, a repeat is a no-op, and the cleanup also works without
// AEGIS_SECRET_KEY (removing a token never needs decryption).
func TestInvalidateForURLChange(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	project := createProject(t, registry, testActor, "invalidate-project", "https://git.example.com/team/app.git")
	if _, err := service.Set(ctx, testActor, project.ID, KindHTTPSToken, "", testToken); err != nil {
		t.Fatal(err)
	}
	// A keyless instance still removes the credential row.
	keyless := New(db, registry, Options{})
	if err := keyless.InvalidateForURLChange(ctx, testActor, project.ID); err != nil {
		t.Fatalf("keyless invalidate: %v", err)
	}
	if _, err := service.ForBuild(ctx, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ForBuild after invalidate error = %v", err)
	}
	details := auditRows(t, db, ActionClear)
	if len(details) != 1 {
		t.Fatalf("clear audit rows = %d, want 1: %v", len(details), details)
	}
	want := "project=" + project.ID + " reason=repo_url_changed"
	if details[0] != want {
		t.Fatalf("invalidate audit detail = %q, want %q", details[0], want)
	}
	if strings.Contains(details[0], testToken) {
		t.Fatalf("invalidate audit leaked the token: %q", details[0])
	}
	// Idempotent: no row, no second audit row.
	if err := keyless.InvalidateForURLChange(ctx, testActor, project.ID); err != nil {
		t.Fatalf("idempotent invalidate: %v", err)
	}
	if got := len(auditRows(t, db, ActionClear)); got != 1 {
		t.Fatalf("idempotent invalidate wrote a second audit row: %d", got)
	}
	// The internal path validates the id shape like the public methods.
	if err := keyless.InvalidateForURLChange(ctx, testActor, "too-short"); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid project id error = %v", err)
	}
}

func TestNotConfiguredSemantics(t *testing.T) {
	db := testutil.OpenPostgres(t)
	ctx := context.Background()
	if err := dbmigrate.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	project := createProject(t, registry, testActor, "unconfigured-project", "https://git.example.com/team/unconfigured.git")
	unconfigured := New(db, registry, Options{})

	if _, err := unconfigured.Set(ctx, testActor, project.ID, KindHTTPSToken, "", testToken); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("set without key error = %v", err)
	}
	if err := unconfigured.Clear(ctx, testActor, project.ID); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("clear without key error = %v", err)
	}
	// Metadata reads never need the key.
	if metadata, err := unconfigured.GetMetadata(ctx, testActor, project.ID); err != nil || metadata.Configured {
		t.Fatalf("unconfigured metadata = %+v err=%v", metadata, err)
	}
	// Seed a row with a keyed service, then observe the unconfigured worker path.
	keyed := New(db, registry, Options{SecretKey: testKey})
	if _, err := keyed.Set(ctx, testActor, project.ID, KindHTTPSToken, "", testToken); err != nil {
		t.Fatal(err)
	}
	if metadata, err := unconfigured.GetMetadata(ctx, testActor, project.ID); err != nil || !metadata.Configured {
		t.Fatalf("metadata with keyless store = %+v err=%v", metadata, err)
	}
	if _, err := unconfigured.ForBuild(ctx, project.ID); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ForBuild without key error = %v", err)
	}
}

func TestForBuildBindsCiphertextToProjectAndKey(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	first := createProject(t, registry, testActor, "aad-first", "https://git.example.com/team/first.git")
	second := createProject(t, registry, testActor, "aad-second", "https://git.example.com/team/second.git")
	if _, err := service.Set(ctx, testActor, first.ID, KindHTTPSToken, "", testToken); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Set(ctx, testActor, second.ID, KindHTTPSToken, "", "second-token"); err != nil {
		t.Fatal(err)
	}
	// Move the first project's ciphertext onto the second row: the AAD binds it
	// to its project, so the worker must refuse to open it there.
	var sealed []byte
	if err := db.QueryRow(`SELECT ciphertext FROM project_repo_credentials WHERE project_id=$1`, first.ID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE project_repo_credentials SET ciphertext=$2 WHERE project_id=$1`, second.ID, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ForBuild(ctx, second.ID); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("swapped ciphertext open error = %v", err)
	}
	if credential, err := service.ForBuild(ctx, first.ID); err != nil || credential.Token != testToken {
		t.Fatalf("original credential = %+v err=%v", credential, err)
	}
	// A different key cannot open the stored ciphertext.
	wrongKey := New(db, registry, Options{SecretKey: []byte("ffffffffffffffffffffffffffffffff")})
	if _, err := wrongKey.ForBuild(ctx, first.ID); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong-key open error = %v", err)
	}
}
