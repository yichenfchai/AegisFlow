package repoauth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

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

// testSSHMaterial generates one unencrypted Ed25519 OpenSSH private key and a
// known_hosts line pinning its public part. Values are generated per test so no
// real key material is ever committed to the repository.
func testSSHMaterial(t *testing.T) (privateKey, knownHosts string) {
	t.Helper()
	publicKey, privateKeyValue, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(privateKeyValue, "aegis-test")
	if err != nil {
		t.Fatal(err)
	}
	privateKey = string(pem.EncodeToMemory(block))
	sshPublic, err := ssh.NewPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	knownHosts = "[git.example.com]:2222 " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublic))) + "\n"
	return privateKey, knownHosts
}

// encryptedTestPrivateKey generates a passphrase-protected OpenSSH key, the
// documented rejected shape.
func encryptedTestPrivateKey(t *testing.T) string {
	t.Helper()
	_, privateKeyValue, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(privateKeyValue, "aegis-test", []byte("correct horse"))
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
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

	metadata, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Username: "deploy-bot", Token: testToken})
	if err != nil {
		t.Fatal(err)
	}
	if !metadata.Configured || metadata.Kind != KindHTTPSToken || metadata.Username != "deploy-bot" ||
		metadata.UpdatedBy != testActor.ID || metadata.UpdatedByUsername != testActor.Username || metadata.UpdatedAt == 0 {
		t.Fatalf("metadata = %+v", metadata)
	}
	// The token and every write-only SSH field must not be part of any JSON view
	// of the metadata. ("https_token" legitimately contains the word token, so
	// only the value and a token field name are checked.)
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{testToken, `"ciphertext"`, `"token":`, `"privateKey"`, `"knownHosts"`, `"private_key"`} {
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
	if credential.Kind != KindHTTPSToken || credential.Username != "deploy-bot" || credential.Token != testToken ||
		credential.RepoURL != "https://git.example.com/team/app.git" || credential.PrivateKey != "" || credential.KnownHosts != "" {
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
	if _, err = service.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Token: replacement}); err != nil {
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

// TestSSHKeySetGetForBuildAndAudit is the batch-4 acceptance path for an SSH
// deploy-key credential: the key and known_hosts are sealed at rest, the
// metadata response has no key material, ForBuild returns the plaintext for the
// worker, and the audit detail contains only the project id and kind.
func TestSSHKeySetGetForBuildAndAudit(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	privateKey, knownHosts := testSSHMaterial(t)
	project := createProject(t, registry, testActor, "ssh-credential-project", "ssh://git@git.example.com:2222/team/app.git")

	metadata, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts})
	if err != nil {
		t.Fatal(err)
	}
	if !metadata.Configured || metadata.Kind != KindSSHKey || metadata.Username != "" || metadata.UpdatedAt == 0 {
		t.Fatalf("metadata = %+v", metadata)
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"PRIVATE KEY", "privateKey", "knownHosts", "known_hosts", "git.example.com "} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("metadata JSON leaked %q: %s", forbidden, encoded)
		}
	}

	// The ciphertext contains neither the key markers nor a key body line.
	var sealed []byte
	var keyVersionInt int
	var username, kind, boundURL string
	if err = db.QueryRow(`SELECT ciphertext,key_version,kind,username,repo_url FROM project_repo_credentials WHERE project_id=$1`, project.ID).
		Scan(&sealed, &keyVersionInt, &kind, &username, &boundURL); err != nil {
		t.Fatal(err)
	}
	keyBody := strings.Split(strings.TrimSpace(privateKey), "\n")
	for _, forbidden := range []string{"PRIVATE KEY", keyBody[len(keyBody)/2]} {
		if strings.Contains(string(sealed), forbidden) {
			t.Fatalf("stored ciphertext leaked key material %q", forbidden)
		}
	}
	if kind != KindSSHKey || username != "" || boundURL != "ssh://git@git.example.com:2222/team/app.git" || keyVersionInt != 1 || len(sealed) <= 12 {
		t.Fatalf("stored ssh row = kind=%q username=%q url=%q version=%d len=%d", kind, username, boundURL, keyVersionInt, len(sealed))
	}

	credential, err := service.ForBuild(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if credential.Kind != KindSSHKey || credential.PrivateKey != privateKey || credential.KnownHosts != knownHosts ||
		credential.RepoURL != "ssh://git@git.example.com:2222/team/app.git" || credential.Token != "" || credential.Username != "" {
		t.Fatalf("ForBuild returned %+v", credential)
	}

	details := auditRows(t, db, ActionSet)
	if len(details) != 1 {
		t.Fatalf("audit rows = %d, want 1: %v", len(details), details)
	}
	if !strings.Contains(details[0], project.ID) || !strings.Contains(details[0], "kind=ssh_key") {
		t.Fatalf("audit detail = %q", details[0])
	}
	for _, forbidden := range []string{"PRIVATE KEY", knownHosts, keyBody[len(keyBody)/2]} {
		if strings.Contains(details[0], forbidden) {
			t.Fatalf("audit detail leaked key material %q: %q", forbidden, details[0])
		}
	}

	// Re-saving rotates the sealed payload and bumps key_version; the scp-like
	// form is accepted on the same project only after the project URL changes, so
	// re-save in place and check the replace path.
	newPrivateKey, _ := testSSHMaterial(t)
	if _, err = service.Set(ctx, testActor, project.ID, SetInput{Kind: KindSSHKey, PrivateKey: newPrivateKey, KnownHosts: knownHosts}); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT key_version FROM project_repo_credentials WHERE project_id=$1`, project.ID).Scan(&keyVersionInt); err != nil {
		t.Fatal(err)
	}
	if keyVersionInt != 2 {
		t.Fatalf("key_version after replace = %d", keyVersionInt)
	}
	if credential, err = service.ForBuild(ctx, project.ID); err != nil || credential.PrivateKey != newPrivateKey {
		t.Fatalf("rotated credential err=%v keyMatch=%v", err, credential.PrivateKey == newPrivateKey)
	}
}

// TestSCPLikeSSHProjectBinding covers the git@host:path scp-like repository form
// and proves that a project repoUrl edit invalidates an SSH credential exactly
// like an HTTPS one.
func TestSCPLikeSSHProjectBinding(t *testing.T) {
	service, registry, _ := testService(t)
	ctx := context.Background()
	privateKey, knownHosts := testSSHMaterial(t)
	project := createProject(t, registry, testActor, "ssh-scp-project", "git@github.com:example/app.git")
	if _, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}); err != nil {
		t.Fatal(err)
	}
	credential, err := service.ForBuild(ctx, project.ID)
	if err != nil || credential.RepoURL != "git@github.com:example/app.git" {
		t.Fatalf("scp-like credential = %+v err=%v", credential, err)
	}
	if err = service.InvalidateForURLChange(ctx, testActor, project.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ForBuild(ctx, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ForBuild after URL change invalidation error = %v", err)
	}
}

// TestSSHKeyValidationMatrix pins the SSH write validation: a passphrase-
// protected or malformed key, a missing/empty/malformed known_hosts file,
// oversized payloads, mixed https/ssh fields and a repoUrl transport mismatch
// all fail with the documented sentinel and never write a row.
func TestSSHKeyValidationMatrix(t *testing.T) {
	service, registry, _ := testService(t)
	ctx := context.Background()
	privateKey, knownHosts := testSSHMaterial(t)
	knownHostsFields := strings.Fields(knownHosts)
	sshProject := createProject(t, registry, testActor, "ssh-validation-project", "git@github.com:example/validation.git")
	httpsProject := createProject(t, registry, testActor, "ssh-validation-https-project", "https://git.example.com/team/validation.git")
	fileProject := createProject(t, registry, testActor, "ssh-validation-file-project", "file:///srv/repos/validation")
	emptyProject := createProject(t, registry, testActor, "ssh-validation-empty-project", "")

	cases := []struct {
		name      string
		projectID string
		input     SetInput
		want      error
	}{
		{"encrypted key", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: encryptedTestPrivateKey(t), KnownHosts: knownHosts}, ErrEncryptedPrivateKey},
		{"garbage key", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: "not a private key", KnownHosts: knownHosts}, ErrInvalidPrivateKey},
		{"public key only", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: knownHostsFields[1] + " " + knownHostsFields[2], KnownHosts: knownHosts}, ErrInvalidPrivateKey},
		{"empty key", sshProject.ID, SetInput{Kind: KindSSHKey, KnownHosts: knownHosts}, ErrInvalidPrivateKey},
		{"oversized key", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey + strings.Repeat("A", maxPrivateKeyBytes), KnownHosts: knownHosts}, ErrInvalidPrivateKey},
		{"missing known_hosts", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey}, ErrInvalidKnownHosts},
		{"comments-only known_hosts", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: "# no host keys here\n"}, ErrInvalidKnownHosts},
		{"malformed known_hosts", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: "git.example.com ssh-ed25519 not-base64\n"}, ErrInvalidKnownHosts},
		{"oversized known_hosts", sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts + strings.Repeat("#", maxKnownHostsBytes)}, ErrInvalidKnownHosts},
		{"mixed ssh fields on https kind", httpsProject.ID, SetInput{Kind: KindHTTPSToken, Token: testToken, PrivateKey: privateKey, KnownHosts: knownHosts}, ErrValidation},
		{"mixed https fields on ssh kind", sshProject.ID, SetInput{Kind: KindSSHKey, Username: "bot", PrivateKey: privateKey, KnownHosts: knownHosts}, ErrValidation},
		{"unknown kind", sshProject.ID, SetInput{Kind: "ssh_private_key", PrivateKey: privateKey, KnownHosts: knownHosts}, ErrValidation},
		{"ssh kind on https project", httpsProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}, ErrRepoKindMismatch},
		{"https kind on scp project", sshProject.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}, ErrRepoKindMismatch},
		{"ssh kind on file project", fileProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}, ErrValidation},
		{"ssh kind on empty project", emptyProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}, ErrValidation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.Set(ctx, testActor, tc.projectID, tc.input)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Set error = %v, want %v", err, tc.want)
			}
			// No rejected write may echo key material in its error message.
			if strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), knownHosts) {
				t.Fatalf("validation error leaked key material: %v", err)
			}
		})
	}
	var rows int
	if err := service.db.QueryRow(`SELECT COUNT(*) FROM project_repo_credentials`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("credential rows after rejected writes = %d err=%v", rows, err)
	}
}

// TestSSHProjectURLAcceptsUserButRejectsPassword pins the ssh:// repoUrl rule:
// git@ is transport syntax, a password is an inline credential and must be
// rejected (the deploy key is the only SSH secret).
func TestSSHProjectURLAcceptsUserButRejectsPassword(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	privateKey, knownHosts := testSSHMaterial(t)
	// A password-bearing ssh URL cannot be saved through the project API (the
	// project validator rejects inline credentials), so seed a legacy row.
	project := createProject(t, registry, testActor, "ssh-password-project", "git@github.com:example/password.git")
	if _, err := db.ExecContext(ctx, `UPDATE projects SET repo_url=$2 WHERE id=$1`, project.ID, "ssh://git:secret@git.example.com/team/app.git"); err != nil {
		t.Fatal(err)
	}
	_, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts})
	if !errors.Is(err, ErrValidation) || !strings.Contains(err.Error(), "must not embed a password") {
		t.Fatalf("ssh password URL error = %v", err)
	}

	// The same row with an ssh:// user-only URL is accepted.
	if _, err := db.ExecContext(ctx, `UPDATE projects SET repo_url=$2 WHERE id=$1`, project.ID, "ssh://git@git.example.com:2222/team/app.git"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}); err != nil {
		t.Fatalf("ssh user-only URL rejected: %v", err)
	}
}

func TestClearIsAuditedAndIdempotent(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	project := createProject(t, registry, testActor, "clear-project", "https://git.example.com/team/clear.git")
	if _, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); err != nil {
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
		_, err := service.Set(ctx, actor, publicProject.ID, SetInput{Kind: KindHTTPSToken, Token: testToken})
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
	if _, err = service.Set(ctx, outsiderActor, privateProject.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); !errors.Is(err, ErrNotFound) {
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
	if _, err = service.Set(ctx, viewerActor, privateProject.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer member set error = %v", err)
	}
	if _, err = registry.AddMember(ctx, adminActor, privateProject.ID, outsiderActor.ID, projects.RoleMaintainer); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Set(ctx, outsiderActor, privateProject.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); err != nil {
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
		input     SetInput
		want      string
	}{
		{"invalid project id", "too-short", SetInput{Kind: KindHTTPSToken, Token: testToken}, "invalid project id"},
		{"unknown kind", https.ID, SetInput{Kind: "basic_auth", Token: testToken}, "kind must be https_token or ssh_key"},
		{"long username", https.ID, SetInput{Kind: KindHTTPSToken, Username: strings.Repeat("u", 257), Token: testToken}, "username"},
		{"control username", https.ID, SetInput{Kind: KindHTTPSToken, Username: "deploy\nbot", Token: testToken}, "username"},
		{"empty token", https.ID, SetInput{Kind: KindHTTPSToken}, "token"},
		{"control token", https.ID, SetInput{Kind: KindHTTPSToken, Token: "tok\x00en"}, "token"},
		{"long token", https.ID, SetInput{Kind: KindHTTPSToken, Token: strings.Repeat("t", 4097)}, "token"},
		{"ssh project", ssh.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}, "does not match the credential kind"},
		{"file project", file.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}, "https:// (or loopback http://)"},
		{"local project", local.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}, "https:// (or loopback http://)"},
		{"empty project", empty.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}, "no repository URL"},
		{"inline credential project", inline.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}, "must not embed credentials"},
		{"non-loopback http project", nonLoopbackHTTP.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}, "loopback host"},
		{"ssh mixed with token", ssh.ID, SetInput{Kind: KindSSHKey, Token: testToken}, "only accepted for kind https_token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.Set(ctx, testActor, tc.projectID, tc.input)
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
		if _, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); err != nil {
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
		_, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Token: testToken})
		if !errors.Is(err, ErrValidation) || !strings.Contains(err.Error(), "loopback host") {
			t.Fatalf("Set for %q error = %v, want the loopback validation error", repoURL, err)
		}
	}
}

// TestInvalidateForURLChange proves the URL-change cleanup: the row and the
// project.repo_credential.clear audit entry (reason=repo_url_changed) commit
// together, a repeat is a no-op, and the cleanup also works without
// AEGIS_SECRET_KEY (removing a credential never needs decryption).
func TestInvalidateForURLChange(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	project := createProject(t, registry, testActor, "invalidate-project", "https://git.example.com/team/app.git")
	if _, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); err != nil {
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
	privateKey, knownHosts := testSSHMaterial(t)
	project := createProject(t, registry, testActor, "unconfigured-project", "https://git.example.com/team/unconfigured.git")
	sshProject := createProject(t, registry, testActor, "unconfigured-ssh-project", "git@github.com:example/unconfigured.git")
	unconfigured := New(db, registry, Options{})

	if _, err := unconfigured.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("set without key error = %v", err)
	}
	if _, err := unconfigured.Set(ctx, testActor, sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ssh set without key error = %v", err)
	}
	if err := unconfigured.Clear(ctx, testActor, project.ID); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("clear without key error = %v", err)
	}
	// Metadata reads never need the key.
	if metadata, err := unconfigured.GetMetadata(ctx, testActor, project.ID); err != nil || metadata.Configured {
		t.Fatalf("unconfigured metadata = %+v err=%v", metadata, err)
	}
	// Seed rows with a keyed service, then observe the unconfigured worker path.
	keyed := New(db, registry, Options{SecretKey: testKey})
	if _, err := keyed.Set(ctx, testActor, project.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); err != nil {
		t.Fatal(err)
	}
	if _, err := keyed.Set(ctx, testActor, sshProject.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}); err != nil {
		t.Fatal(err)
	}
	if metadata, err := unconfigured.GetMetadata(ctx, testActor, project.ID); err != nil || !metadata.Configured {
		t.Fatalf("metadata with keyless store = %+v err=%v", metadata, err)
	}
	if _, err := unconfigured.ForBuild(ctx, project.ID); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ForBuild without key error = %v", err)
	}
	if _, err := unconfigured.ForBuild(ctx, sshProject.ID); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("ssh ForBuild without key error = %v", err)
	}
}

func TestForBuildBindsCiphertextToProjectAndKey(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	privateKey, knownHosts := testSSHMaterial(t)
	first := createProject(t, registry, testActor, "aad-first", "https://git.example.com/team/first.git")
	second := createProject(t, registry, testActor, "aad-second", "https://git.example.com/team/second.git")
	sshFirst := createProject(t, registry, testActor, "aad-ssh-first", "git@github.com:example/first.git")
	sshSecond := createProject(t, registry, testActor, "aad-ssh-second", "git@github.com:example/second.git")
	if _, err := service.Set(ctx, testActor, first.ID, SetInput{Kind: KindHTTPSToken, Token: testToken}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Set(ctx, testActor, second.ID, SetInput{Kind: KindHTTPSToken, Token: "second-token"}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Set(ctx, testActor, sshFirst.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}); err != nil {
		t.Fatal(err)
	}
	// The second SSH project gets its own credential row; the AAD test below
	// then moves the first row's ciphertext onto it.
	if _, err := service.Set(ctx, testActor, sshSecond.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}); err != nil {
		t.Fatal(err)
	}
	// Move the first project's ciphertext onto the second row: the AAD binds it
	// to its project, so the worker must refuse to open it there.
	for _, pair := range [][2]string{{first.ID, second.ID}, {sshFirst.ID, sshSecond.ID}} {
		var sealed []byte
		if err := db.QueryRow(`SELECT ciphertext FROM project_repo_credentials WHERE project_id=$1`, pair[0]).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE project_repo_credentials SET ciphertext=$2 WHERE project_id=$1`, pair[1], sealed); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ForBuild(ctx, pair[1]); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("swapped ciphertext open for %s error = %v", pair[1], err)
		}
	}
	if credential, err := service.ForBuild(ctx, first.ID); err != nil || credential.Token != testToken {
		t.Fatalf("original credential = %+v err=%v", credential, err)
	}
	if credential, err := service.ForBuild(ctx, sshFirst.ID); err != nil || credential.PrivateKey != privateKey {
		t.Fatalf("original ssh credential err=%v", err)
	}
	// A different key cannot open the stored ciphertext.
	wrongKey := New(db, registry, Options{SecretKey: []byte("ffffffffffffffffffffffffffffffff")})
	if _, err := wrongKey.ForBuild(ctx, first.ID); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong-key open error = %v", err)
	}
	if _, err := wrongKey.ForBuild(ctx, sshFirst.ID); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong-key ssh open error = %v", err)
	}
}

// TestForBuildRejectsCorruptedSSHPayload covers a row whose ciphertext decrypts
// (the key is right) but whose payload is not a valid versioned SSH document: the
// worker path must fail closed with the generic decrypt error and never panic or
// return partial key material.
func TestForBuildRejectsCorruptedSSHPayload(t *testing.T) {
	service, registry, db := testService(t)
	ctx := context.Background()
	project := createProject(t, registry, testActor, "corrupt-ssh-project", "git@github.com:example/corrupt.git")
	privateKey, knownHosts := testSSHMaterial(t)
	if _, err := service.Set(ctx, testActor, project.ID, SetInput{Kind: KindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}); err != nil {
		t.Fatal(err)
	}
	payloads := []string{
		"not-json",
		`{"version":1,"private_key":"","known_hosts":"x"}`,
		`{"version":2,"private_key":"` + strings.ReplaceAll(privateKey, "\n", `\n`) + `","known_hosts":"x"}`,
	}
	for _, payload := range payloads {
		sealed, err := service.box.Seal(aad(project.ID), payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`UPDATE project_repo_credentials SET ciphertext=$2 WHERE project_id=$1`, project.ID, sealed); err != nil {
			t.Fatal(err)
		}
		if _, err = service.ForBuild(ctx, project.ID); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("corrupted payload error = %v", err)
		}
	}
	// An empty sealed plaintext (never produced by Set) is also fail-closed.
	sealed, err := service.box.Seal(aad(project.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE project_repo_credentials SET kind='https_token', ciphertext=$2 WHERE project_id=$1`, project.ID, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err = service.ForBuild(ctx, project.ID); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("empty https payload error = %v", err)
	}
}

// TestSSHKnownHostsAcceptValidEntries pins the accepted known_hosts shapes:
// hashed host names, a port-qualified host and a host list must all pass the
// parser. The content never needs to be a real server. The x/crypto parser
// skips unparsable lines, so mixed content with one valid line is accepted;
// only content without any valid line is rejected.
func TestSSHKnownHostsAcceptValidEntries(t *testing.T) {
	privateKey, knownHostsLine := testSSHMaterial(t)
	fields := strings.Fields(knownHostsLine)
	publicKey := fields[1] + " " + fields[2]
	for name, knownHosts := range map[string]string{
		"plain":        "git.example.com " + publicKey + "\n",
		"port":         knownHostsLine,
		"host list":    "git.example.com,10.0.0.1 " + publicKey + "\n",
		"hashed":       knownhosts.HashHostname("git.example.com") + " " + publicKey + "\n",
		"comment line": "# deploy keys for the release repository\n\ngit.example.com " + publicKey + " # main\n",
		// The parser skips invalid lines and succeeds as long as one valid line
		// remains; the documented contract says exactly that.
		"valid then invalid": "git.example.com " + publicKey + "\nthis line is not a host-key entry\n",
		"invalid then valid": "this line is not a host-key entry\ngit.example.com " + publicKey + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateKnownHosts(knownHosts); err != nil {
				t.Fatalf("valid known_hosts rejected: %v", err)
			}
		})
	}
	if err := validatePrivateKey(privateKey); err != nil {
		t.Fatalf("valid private key rejected: %v", err)
	}
}
