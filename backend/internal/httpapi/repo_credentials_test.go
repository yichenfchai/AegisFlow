package httpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/repoauth"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// repoCredentialTestServer wires the real repository-credential store against a
// disposable PostgreSQL schema, exactly like cmd/server but without the worker
// services. key selects the encryption state: nil exercises the documented 503
// path.
func repoCredentialTestServer(t *testing.T, key []byte) (http.Handler, *sql.DB) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	s := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap(context.Background(), "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	credentials := repoauth.New(db, registry, repoauth.Options{SecretKey: key})
	return New(s, slog.New(slog.NewJSONHandler(io.Discard, nil)), db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:         newTestLimiter(),
		Projects:        registry,
		RepoCredentials: credentials,
	}), db
}

// credentialMetadataEnvelope is the public response view.
type credentialMetadataEnvelope struct {
	Data struct {
		Configured        bool   `json:"configured"`
		Kind              string `json:"kind"`
		Username          string `json:"username"`
		UpdatedByUsername string `json:"updatedByUsername"`
		UpdatedAt         int64  `json:"updatedAt"`
	} `json:"data"`
}

func TestRepoCredentialHTTP(t *testing.T) {
	const token = "http-layer-token-5d8c"
	key := []byte("0123456789abcdef0123456789abcdef")
	h, db := repoCredentialTestServer(t, key)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	memberID := createUserHTTP(t, h, adminToken, "repo-maint", "repo-maint-pass-1", "member")
	viewerID := createUserHTTP(t, h, adminToken, "repo-viewer", "repo-viewer-pass-1", "viewer")
	memberToken, _, _ := loginHTTP(t, h, "repo-maint", "repo-maint-pass-1")
	viewerToken, _, _ := loginHTTP(t, h, "repo-viewer", "repo-viewer-pass-1")

	projectID := createProjectHTTP(t, h, adminToken, "repo-credential-public", "public")
	// The helper creates a project without a repo URL; set an https one first.
	if w := request(h, "PATCH", "/api/v1/projects/"+projectID, `{"repoUrl":"https://git.example.com/team/private.git"}`, adminToken); w.Code != 200 {
		t.Fatalf("set repo url: %d %s", w.Code, w.Body.String())
	}
	credentialPath := "/api/v1/projects/" + projectID + "/repo-credential"

	// Unconfigured state is readable by every role that can see the project.
	w := request(h, "GET", credentialPath, "", memberToken)
	if w.Code != 200 {
		t.Fatalf("get unconfigured credential: %d %s", w.Code, w.Body.String())
	}
	var envelope credentialMetadataEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.Configured {
		t.Fatalf("unconfigured payload: %s", w.Body.String())
	}
	// The public project's ordinary member is visible but not a maintainer.
	if w = request(h, "PUT", credentialPath, `{"kind":"https_token","username":"deploy-bot","token":"`+token+`"}`, memberToken); w.Code != 403 || errorCode(t, w) != "forbidden" {
		t.Fatalf("plain member put: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "DELETE", credentialPath, "", memberToken); w.Code != 403 {
		t.Fatalf("plain member delete: %d", w.Code)
	}

	// Admin writes the credential; the response never contains the token.
	w = request(h, "PUT", credentialPath, `{"kind":"https_token","username":"deploy-bot","token":"`+token+`"}`, adminToken)
	if w.Code != 200 {
		t.Fatalf("admin put: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), "ciphertext") {
		t.Fatalf("put response leaked the credential: %s", w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.Data.Configured || envelope.Data.Kind != "https_token" || envelope.Data.Username != "deploy-bot" ||
		envelope.Data.UpdatedByUsername != "admin" || envelope.Data.UpdatedAt == 0 {
		t.Fatalf("stored metadata: %s", w.Body.String())
	}

	w = request(h, "GET", credentialPath, "", memberToken)
	if w.Code != 200 || strings.Contains(w.Body.String(), token) {
		t.Fatalf("member get: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || !envelope.Data.Configured {
		t.Fatalf("configured metadata: %s err=%v", w.Body.String(), err)
	}

	// The ciphertext is stored, not the token; the audit detail has no token.
	var sealed []byte
	var keyVersion int
	if err := db.QueryRow(`SELECT ciphertext,key_version FROM project_repo_credentials WHERE project_id=$1`, projectID).Scan(&sealed, &keyVersion); err != nil {
		t.Fatal(err)
	}
	if keyVersion != 1 || strings.Contains(string(sealed), token) || len(sealed) <= 12 {
		t.Fatalf("stored ciphertext length=%d version=%d", len(sealed), keyVersion)
	}
	var detail, objectType string
	if err := db.QueryRow(`SELECT detail,object_type FROM auth_audit WHERE action=$1 AND object_id=$2`, repoauth.ActionSet, projectID).Scan(&detail, &objectType); err != nil {
		t.Fatal(err)
	}
	if objectType != "project" || !strings.Contains(detail, "kind=https_token") || !strings.Contains(detail, "username=deploy-bot") {
		t.Fatalf("credential audit row = %q/%q", objectType, detail)
	}
	if strings.Contains(detail, token) {
		t.Fatalf("audit detail leaked the token: %q", detail)
	}

	// Strict JSON and validation rules.
	badBodies := []struct {
		body string
		code string
	}{
		{`{"kind":"https_token","username":"a","token":"` + token + `","extra":true}`, "invalid_request"},
		{`{"kind":null,"token":"` + token + `"}`, "invalid_request"},
		{`{"kind":"https_token","token":null}`, "invalid_request"},
		{`{"kind":"ssh_private_key","token":"` + token + `"}`, "validation_failed"},
		{`{"kind":"https_token"}`, "validation_failed"},
		{`{"kind":"https_token","token":""}`, "validation_failed"},
		{`{"kind":"https_token","username":"` + strings.Repeat("u", 257) + `","token":"` + token + `"}`, "validation_failed"},
		{`["not","an","object"]`, "invalid_request"},
	}
	for _, bad := range badBodies {
		if w = request(h, "PUT", credentialPath, bad.body, adminToken); w.Code != 400 || errorCode(t, w) != bad.code {
			t.Fatalf("invalid body %s: %d %s", bad.body, w.Code, w.Body.String())
		}
	}

	// A project whose repo URL is not http(s) cannot carry a credential.
	fileProject := createProjectHTTP(t, h, adminToken, "repo-credential-file", "public")
	if w = request(h, "PATCH", "/api/v1/projects/"+fileProject, `{"repoUrl":"file:///srv/repos/file-project"}`, adminToken); w.Code != 200 {
		t.Fatalf("set file repo: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "PUT", "/api/v1/projects/"+fileProject+"/repo-credential", `{"kind":"https_token","token":"`+token+`"}`, adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
		t.Fatalf("file project credential: %d %s", w.Code, w.Body.String())
	}

	// A public project's maintainer may manage the credential.
	if w = request(h, "POST", "/api/v1/projects/"+projectID+"/members", `{"userId":"`+memberID+`","role":"maintainer"}`, adminToken); w.Code != 201 {
		t.Fatalf("add maintainer: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "PUT", credentialPath, `{"kind":"https_token","token":"maintainer-token-1"}`, memberToken); w.Code != 200 {
		t.Fatalf("maintainer put: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.UpdatedByUsername != "repo-maint" {
		t.Fatalf("maintainer metadata: %s", w.Body.String())
	}

	// Private project: invisible to non-members (404), readable by a viewer
	// member, writable only by a maintainer or admin.
	privateProject := createProjectHTTP(t, h, adminToken, "repo-credential-private", "private")
	if w = request(h, "PATCH", "/api/v1/projects/"+privateProject, `{"repoUrl":"https://git.example.com/team/hidden.git"}`, adminToken); w.Code != 200 {
		t.Fatalf("set private repo: %d", w.Code)
	}
	privatePath := "/api/v1/projects/" + privateProject + "/repo-credential"
	if w = request(h, "GET", privatePath, "", memberToken); w.Code != 404 {
		t.Fatalf("non-member private get: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "PUT", privatePath, `{"kind":"https_token","token":"`+token+`"}`, memberToken); w.Code != 404 {
		t.Fatalf("non-member private put: %d", w.Code)
	}
	if w = request(h, "POST", "/api/v1/projects/"+privateProject+"/members", `{"userId":"`+viewerID+`","role":"viewer"}`, adminToken); w.Code != 201 {
		t.Fatalf("add viewer: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", privatePath, "", viewerToken); w.Code != 200 {
		t.Fatalf("viewer private get: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "PUT", privatePath, `{"kind":"https_token","token":"`+token+`"}`, viewerToken); w.Code != 403 {
		t.Fatalf("viewer private put: %d", w.Code)
	}

	// Clear is idempotent and audited only when a row is removed.
	w = request(h, "DELETE", credentialPath, "", adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cleared":true`) {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", credentialPath, "", adminToken); w.Code != 200 {
		t.Fatalf("get after clear: %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.Configured {
		t.Fatalf("metadata after clear: %s", w.Body.String())
	}
	if w = request(h, "DELETE", credentialPath, "", adminToken); w.Code != 200 {
		t.Fatalf("idempotent clear: %d", w.Code)
	}
	var clearAudits int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action=$1 AND object_id=$2`, repoauth.ActionClear, projectID).Scan(&clearAudits); err != nil {
		t.Fatal(err)
	}
	if clearAudits != 1 {
		t.Fatalf("clear audit rows = %d, want 1", clearAudits)
	}

	// Unknown/invalid project ids and unknown projects are rejected like every
	// other project route.
	if w = request(h, "GET", "/api/v1/projects/short/repo-credential", "", adminToken); w.Code != 400 {
		t.Fatalf("malformed project id: %d", w.Code)
	}
	if w = request(h, "GET", "/api/v1/projects/missing-0000000000000001/repo-credential", "", adminToken); w.Code != 404 {
		t.Fatalf("unknown project: %d", w.Code)
	}
}

// TestRepoCredentialAuditActionContract pins the audit action strings the
// OpenAPI AuditEntry enum and the frontend label map rely on. The values are
// literals on purpose: renaming the Go constant must fail this contract test.
func TestRepoCredentialAuditActionContract(t *testing.T) {
	if repoauth.ActionSet != "project.repo_credential.set" {
		t.Fatalf("ActionSet = %q", repoauth.ActionSet)
	}
	if repoauth.ActionClear != "project.repo_credential.clear" {
		t.Fatalf("ActionClear = %q", repoauth.ActionClear)
	}
	if repoauth.ObjectType != "project" {
		t.Fatalf("ObjectType = %q", repoauth.ObjectType)
	}
	h, db := repoCredentialTestServer(t, []byte("0123456789abcdef0123456789abcdef"))
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	projectID := createProjectHTTP(t, h, adminToken, "repo-credential-audit", "public")
	if w := request(h, "PATCH", "/api/v1/projects/"+projectID, `{"repoUrl":"https://git.example.com/team/audit.git"}`, adminToken); w.Code != 200 {
		t.Fatalf("set repo: %d %s", w.Code, w.Body.String())
	}
	path := "/api/v1/projects/" + projectID + "/repo-credential"
	if w := request(h, "PUT", path, `{"kind":"https_token","token":"audit-action-token"}`, adminToken); w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "DELETE", path, "", adminToken); w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	rows, err := db.Query(`SELECT action FROM auth_audit WHERE object_id=$1 AND action IN
		('project.repo_credential.set','project.repo_credential.clear') ORDER BY created_at,id`, projectID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action string
		if err = rows.Scan(&action); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, action)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	// The two audit rows may share one second-sized created_at (the ledger
	// stores Unix seconds), so their relative order is not defined; compare the
	// multiset instead of the row order.
	got := make(map[string]int, len(actions))
	for _, action := range actions {
		got[action]++
	}
	if len(actions) != 2 || got[repoauth.ActionSet] != 1 || got[repoauth.ActionClear] != 1 {
		t.Fatalf("audit actions = %v, want one %s and one %s", actions, repoauth.ActionSet, repoauth.ActionClear)
	}
}

// TestProjectRepoURLChangeClearsCredential covers the F1 HTTP-layer rule: a
// project repoUrl edit by a plain member of a public project (the documented
// project write model is unchanged) must invalidate the stored credential in the
// same audit vocabulary as an explicit clear, with reason=repo_url_changed. A
// no-op repoUrl PATCH does not clear anything, and re-saving after the change
// binds the credential to the new URL.
func TestProjectRepoURLChangeClearsCredential(t *testing.T) {
	const token = "url-change-token-7e4a"
	key := []byte("0123456789abcdef0123456789abcdef")
	h, db := repoCredentialTestServer(t, key)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	createUserHTTP(t, h, adminToken, "repo-url-member", "repo-url-member-pass-1", "member")
	memberToken, _, _ := loginHTTP(t, h, "repo-url-member", "repo-url-member-pass-1")
	projectID := createProjectHTTP(t, h, adminToken, "repo-credential-url-change", "public")
	projectPath := "/api/v1/projects/" + projectID
	credentialPath := projectPath + "/repo-credential"
	if w := request(h, "PATCH", projectPath, `{"repoUrl":"https://git.example.com/team/original.git"}`, adminToken); w.Code != 200 {
		t.Fatalf("set original repo url: %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "PUT", credentialPath, `{"kind":"https_token","username":"deploy-bot","token":"`+token+`"}`, adminToken); w.Code != 200 {
		t.Fatalf("admin put: %d %s", w.Code, w.Body.String())
	}
	// A plain member of the public project may change repoUrl (unchanged write
	// model); the change clears the credential and audits the reason.
	if w := request(h, "PATCH", projectPath, `{"repoUrl":"https://attacker.example/redirected.git"}`, memberToken); w.Code != 200 {
		t.Fatalf("member repoUrl change: %d %s", w.Code, w.Body.String())
	}
	var envelope credentialMetadataEnvelope
	w := request(h, "GET", credentialPath, "", memberToken)
	if w.Code != 200 {
		t.Fatalf("get after change: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.Configured {
		t.Fatalf("credential after repoUrl change: %s err=%v", w.Body.String(), err)
	}
	var rows int
	var detail string
	if err := db.QueryRow(`SELECT COUNT(*),COALESCE(MAX(detail),'') FROM auth_audit WHERE action='project.repo_credential.clear' AND object_id=$1`, projectID).Scan(&rows, &detail); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("clear audits after repoUrl change = %d, want 1", rows)
	}
	wantDetail := "project=" + projectID + " reason=repo_url_changed"
	if detail != wantDetail {
		t.Fatalf("clear detail = %q, want %q", detail, wantDetail)
	}
	if strings.Contains(detail, token) {
		t.Fatalf("clear audit leaked the token: %q", detail)
	}

	// PATCHing the same repoUrl again is a no-op: nothing was cleared because
	// nothing changed (no additional audit row).
	if w = request(h, "PATCH", projectPath, `{"repoUrl":"https://attacker.example/redirected.git"}`, memberToken); w.Code != 200 {
		t.Fatalf("no-op repoUrl patch: %d %s", w.Code, w.Body.String())
	}
	var clearAudits int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action='project.repo_credential.clear' AND object_id=$1`, projectID).Scan(&clearAudits); err != nil || clearAudits != 1 {
		t.Fatalf("clear audits after no-op patch = %d err=%v", clearAudits, err)
	}

	// Re-saving binds the credential to the current URL; a different URL clear
	// remains the only way to move it, and the binding is stored as the trimmed
	// project URL.
	if w = request(h, "PUT", credentialPath, `{"kind":"https_token","token":"`+token+`"}`, adminToken); w.Code != 200 {
		t.Fatalf("re-save after change: %d %s", w.Code, w.Body.String())
	}
	var boundURL string
	if err := db.QueryRow(`SELECT repo_url FROM project_repo_credentials WHERE project_id=$1`, projectID).Scan(&boundURL); err != nil {
		t.Fatal(err)
	}
	if boundURL != "https://attacker.example/redirected.git" {
		t.Fatalf("re-saved credential binding = %q", boundURL)
	}
	if w = request(h, "PATCH", projectPath, `{"description":"edited only"}`, memberToken); w.Code != 200 {
		t.Fatalf("non-repoUrl patch: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", credentialPath, "", memberToken); w.Code != 200 {
		t.Fatalf("get after non-repoUrl patch: %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || !envelope.Data.Configured {
		t.Fatalf("credential after non-repoUrl patch: %s err=%v", w.Body.String(), err)
	}
}

// TestRepoCredentialRejectsNonLoopbackHTTP pins the F4 HTTP contract: the
// credential write answers 400 for a non-loopback http project URL, while a
// loopback http project URL and https are accepted.
func TestRepoCredentialRejectsNonLoopbackHTTP(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	h, _ := repoCredentialTestServer(t, key)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	cases := []struct {
		repoURL string
		want    int
	}{
		{"http://git.internal.example/team/app.git", 400},
		{"http://localhost:8080/team/app.git", 200},
		{"http://127.0.0.1:9090/team/app.git", 200},
		{"http://[::1]:9090/team/app.git", 200},
		{"https://git.example.com/team/app.git", 200},
	}
	for index, tc := range cases {
		projectID := createProjectHTTP(t, h, adminToken, "repo-credential-transport-"+strconv.Itoa(index), "public")
		if w := request(h, "PATCH", "/api/v1/projects/"+projectID, `{"repoUrl":"`+tc.repoURL+`"}`, adminToken); w.Code != 200 {
			t.Fatalf("set repo %q: %d %s", tc.repoURL, w.Code, w.Body.String())
		}
		w := request(h, "PUT", "/api/v1/projects/"+projectID+"/repo-credential", `{"kind":"https_token","token":"transport-token"}`, adminToken)
		if w.Code != tc.want {
			t.Fatalf("credential for %q: %d %s, want %d", tc.repoURL, w.Code, w.Body.String(), tc.want)
		}
		if tc.want == 400 {
			if errorCode(t, w) != "validation_failed" {
				t.Fatalf("credential for %q error code = %q", tc.repoURL, errorCode(t, w))
			}
			if !strings.Contains(w.Body.String(), "loopback") {
				t.Fatalf("credential 400 for %q does not explain the loopback rule: %s", tc.repoURL, w.Body.String())
			}
		}
	}
}

// TestRepoCredentialNotConfiguredHTTP verifies that without AEGIS_SECRET_KEY the
// metadata read keeps working while writes answer the documented 503.
func TestRepoCredentialNotConfiguredHTTP(t *testing.T) {
	h, db := repoCredentialTestServer(t, nil)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	projectID := createProjectHTTP(t, h, adminToken, "repo-credential-unconfigured", "public")
	if w := request(h, "PATCH", "/api/v1/projects/"+projectID, `{"repoUrl":"https://git.example.com/team/app.git"}`, adminToken); w.Code != 200 {
		t.Fatalf("set repo: %d", w.Code)
	}
	path := "/api/v1/projects/" + projectID + "/repo-credential"
	// The metadata read works without the key; writes answer the documented 503.
	if w := request(h, "GET", path, "", adminToken); w.Code != 200 {
		t.Fatalf("unconfigured get: %d %s", w.Code, w.Body.String())
	}
	for _, call := range []struct {
		method string
		body   string
	}{
		{"PUT", `{"kind":"https_token","token":"some-token"}`},
		{"DELETE", ""},
	} {
		w := request(h, call.method, path, call.body, adminToken)
		if w.Code != 503 || errorCode(t, w) != "secrets_not_configured" {
			t.Fatalf("%s without key: %d %s", call.method, w.Code, w.Body.String())
		}
	}
	// Nothing was written by the rejected calls.
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM project_repo_credentials`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("credential rows after rejected unconfigured writes = %d err=%v", rows, err)
	}
}

// sshCredentialMaterial generates one unencrypted Ed25519 OpenSSH private key
// and a known_hosts line for the SSH credential HTTP tests.
func sshCredentialMaterial(t *testing.T) (privateKey, knownHosts string) {
	t.Helper()
	publicKey, privateKeyValue, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(privateKeyValue, "aegis-http-test")
	if err != nil {
		t.Fatal(err)
	}
	privateKey = string(pem.EncodeToMemory(block))
	sshPublic, err := ssh.NewPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	knownHosts = "git.example.com " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublic))) + "\n"
	return privateKey, knownHosts
}

// TestRepoCredentialSSHHTTP covers the batch-4 SSH deploy-key contract over HTTP:
// an ssh_key credential is stored write-only, the metadata/response/DOM-safe view
// never contains the key or known_hosts, the audit detail has no key material,
// and every SSH-specific validation failure answers its documented 400 code
// (instead of the generic validation_failed) so the UI can explain it.
func TestRepoCredentialSSHHTTP(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	h, db := repoCredentialTestServer(t, key)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	projectID := createProjectHTTP(t, h, adminToken, "repo-credential-ssh", "public")
	projectPath := "/api/v1/projects/" + projectID
	if w := request(h, "PATCH", projectPath, `{"repoUrl":"git@github.com:example/private.git"}`, adminToken); w.Code != 200 {
		t.Fatalf("set ssh repo url: %d %s", w.Code, w.Body.String())
	}
	path := projectPath + "/repo-credential"
	privateKey, knownHosts := sshCredentialMaterial(t)
	body := credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": privateKey, "knownHosts": knownHosts})
	w := request(h, "PUT", path, body, adminToken)
	if w.Code != 200 {
		t.Fatalf("ssh put: %d %s", w.Code, w.Body.String())
	}
	var envelope credentialMetadataEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.Data.Configured || envelope.Data.Kind != "ssh_key" || envelope.Data.Username != "" || envelope.Data.UpdatedAt == 0 {
		t.Fatalf("ssh metadata: %s", w.Body.String())
	}
	for _, forbidden := range []string{"PRIVATE KEY", privateKey, knownHosts, `"privateKey"`, `"knownHosts"`, "ciphertext"} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatalf("ssh put response leaked %q: %s", forbidden, w.Body.String())
		}
	}
	// The metadata read keeps working for any project viewer and stays key-free.
	get := request(h, "GET", path, "", adminToken)
	if get.Code != 200 || strings.Contains(get.Body.String(), "PRIVATE KEY") || strings.Contains(get.Body.String(), knownHosts) {
		t.Fatalf("ssh get: %d %s", get.Code, get.Body.String())
	}
	// The row stores ciphertext and the URL binding, never key material.
	var sealed []byte
	var kind, username, boundURL string
	if err := db.QueryRow(`SELECT ciphertext,kind,username,repo_url FROM project_repo_credentials WHERE project_id=$1`, projectID).
		Scan(&sealed, &kind, &username, &boundURL); err != nil {
		t.Fatal(err)
	}
	if kind != "ssh_key" || username != "" || boundURL != "git@github.com:example/private.git" || len(sealed) <= 12 {
		t.Fatalf("stored ssh row = kind=%q username=%q url=%q len=%d", kind, username, boundURL, len(sealed))
	}
	keyLines := strings.Split(strings.TrimSpace(privateKey), "\n")
	for _, forbidden := range []string{"PRIVATE KEY", keyLines[len(keyLines)/2]} {
		if strings.Contains(string(sealed), forbidden) {
			t.Fatalf("stored ciphertext leaked key material %q", forbidden)
		}
	}
	var detail string
	if err := db.QueryRow(`SELECT detail FROM auth_audit WHERE action=$1 AND object_id=$2`, repoauth.ActionSet, projectID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "kind=ssh_key") || strings.Contains(detail, "PRIVATE KEY") || strings.Contains(detail, keyLines[len(keyLines)/2]) || strings.Contains(detail, knownHosts) {
		t.Fatalf("ssh audit detail = %q", detail)
	}

	// The upsert transport bound must fit two 32 KiB SSH fields: the shared
	// 16 KiB bound would make the documented per-field 32768-byte caps
	// unreachable. A payload above 16 KiB, still within both field caps, is
	// accepted end to end.
	hostKeyFields := strings.Fields(knownHosts)
	hostKey := hostKeyFields[1] + " " + hostKeyFields[2]
	var largeKnownHosts strings.Builder
	for i := 0; i < 240; i++ {
		largeKnownHosts.WriteString("git" + strconv.Itoa(i) + ".example.com " + hostKey + "\n")
	}
	largeBody := credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": privateKey, "knownHosts": largeKnownHosts.String()})
	if len(largeBody) <= decodeBodyLimit || largeKnownHosts.Len() > 32768 {
		t.Fatalf("large SSH payload = body %d bytes / knownHosts %d bytes, want body > %d and knownHosts <= 32768", len(largeBody), largeKnownHosts.Len(), decodeBodyLimit)
	}
	if w := request(h, "PUT", path, largeBody, adminToken); w.Code != 200 {
		t.Fatalf("large SSH payload put: %d %s", w.Code, w.Body.String())
	}
	// Mixed content with one unparsable line is accepted: the parser skips it,
	// matching the documented "at least one parsable host-key line" contract.
	mixedKnownHosts := knownHosts + "this line is not a host-key entry\n"
	if w := request(h, "PUT", path, credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": privateKey, "knownHosts": mixedKnownHosts}), adminToken); w.Code != 200 {
		t.Fatalf("mixed known_hosts put: %d %s", w.Code, w.Body.String())
	}
	// Moving the transport bound must not move the per-field business caps: an
	// oversized single field still gets its dedicated 400 code, not the generic
	// invalid_request of the shared decoder.
	var oversizedKnownHosts strings.Builder
	for i := 0; i < 400; i++ {
		oversizedKnownHosts.WriteString("git" + strconv.Itoa(i) + ".example.com " + hostKey + "\n")
	}
	if oversizedKnownHosts.Len() <= 32768 {
		t.Fatalf("oversized known_hosts = %d bytes, want > 32768", oversizedKnownHosts.Len())
	}
	if w := request(h, "PUT", path, credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": privateKey, "knownHosts": oversizedKnownHosts.String()}), adminToken); w.Code != 400 || errorCode(t, w) != "invalid_known_hosts" {
		t.Fatalf("oversized known_hosts: %d %s", w.Code, w.Body.String())
	}
	oversizedKey := privateKey + strings.Repeat("#", 32<<10)
	if w := request(h, "PUT", path, credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": oversizedKey, "knownHosts": knownHosts}), adminToken); w.Code != 400 || errorCode(t, w) != "invalid_private_key" {
		t.Fatalf("oversized privateKey: %d %s", w.Code, w.Body.String())
	}
	// The raised transport bound is still finite and reports its own label.
	hugeBody := credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": strings.Repeat("x", repoCredentialBodyLimit+1024), "knownHosts": knownHosts})
	if len(hugeBody) <= repoCredentialBodyLimit {
		t.Fatalf("huge payload = %d bytes, want > %d", len(hugeBody), repoCredentialBodyLimit)
	}
	if w := request(h, "PUT", path, hugeBody, adminToken); w.Code != 400 || errorCode(t, w) != "invalid_request" {
		t.Fatalf("huge payload: %d %s", w.Code, w.Body.String())
	}

	// SSH-specific 400 codes and the strict JSON contract.
	encryptedKey := func() string {
		_, privateKeyValue, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKeyWithPassphrase(privateKeyValue, "aegis-http-test", []byte("passphrase"))
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(block))
	}()
	invalidBodies := []struct {
		name string
		body string
		code string
	}{
		{"encrypted key", credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": encryptedKey, "knownHosts": knownHosts}), "encrypted_private_key"},
		{"garbage key", credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": "not a key", "knownHosts": knownHosts}), "invalid_private_key"},
		{"missing known_hosts", credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": privateKey}), "invalid_known_hosts"},
		{"malformed known_hosts", credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": privateKey, "knownHosts": "git.example.com ssh-ed25519 not-base64"}), "invalid_known_hosts"},
		{"mixed username", credentialJSONBody(t, map[string]string{"kind": "ssh_key", "username": "bot", "privateKey": privateKey, "knownHosts": knownHosts}), "validation_failed"},
		{"unknown field", `{"kind":"ssh_key","privateKey":"x","knownHosts":"y","extra":1}`, "invalid_request"},
		{"null key", `{"kind":"ssh_key","privateKey":null,"knownHosts":"y"}`, "invalid_request"},
	}
	for _, invalid := range invalidBodies {
		t.Run(invalid.name, func(t *testing.T) {
			w := request(h, "PUT", path, invalid.body, adminToken)
			if w.Code != 400 || errorCode(t, w) != invalid.code {
				t.Fatalf("PUT %s: %d %s, want 400 %s", invalid.body, w.Code, w.Body.String(), invalid.code)
			}
		})
	}

	// The credential kind must match the project repoUrl transport in both
	// directions, and the dedicated code tells the UI to point at the right form.
	httpsProject := createProjectHTTP(t, h, adminToken, "repo-credential-ssh-https", "public")
	httpsPath := "/api/v1/projects/" + httpsProject + "/repo-credential"
	if w := request(h, "PATCH", "/api/v1/projects/"+httpsProject, `{"repoUrl":"https://git.example.com/team/app.git"}`, adminToken); w.Code != 200 {
		t.Fatalf("set https repo: %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "PUT", httpsPath, credentialJSONBody(t, map[string]string{"kind": "ssh_key", "privateKey": privateKey, "knownHosts": knownHosts}), adminToken); w.Code != 400 || errorCode(t, w) != "repo_kind_mismatch" {
		t.Fatalf("ssh kind on https project: %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "PUT", path, `{"kind":"https_token","token":"some-token"}`, adminToken); w.Code != 400 || errorCode(t, w) != "repo_kind_mismatch" {
		t.Fatalf("https token on ssh project: %d %s", w.Code, w.Body.String())
	}

	// Clear removes the SSH row and is audited with the project id only.
	if w := request(h, "DELETE", path, "", adminToken); w.Code != 200 {
		t.Fatalf("ssh clear: %d", w.Code)
	}
	if w := request(h, "GET", path, "", adminToken); w.Code != 200 {
		t.Fatalf("ssh get after clear: %d", w.Code)
	} else if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.Configured {
		t.Fatalf("ssh metadata after clear: %s err=%v", w.Body.String(), err)
	}
}

// jsonBody renders one request body from a Go value.
func credentialJSONBody(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// TestRepoCredentialRoutesFailClosedWithoutService covers the unwired dependency:
// the routes are registered (the OpenAPI contract test asserts the two-way
// match) but answer 503 instead of panicking when the store is missing.
func TestRepoCredentialRoutesFailClosedWithoutService(t *testing.T) {
	h, _ := testServer(t)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	projectID := createProjectHTTP(t, h, adminToken, "repo-credential-unwired", "public")
	path := "/api/v1/projects/" + projectID + "/repo-credential"
	for _, call := range []struct {
		method string
		body   string
	}{
		{"GET", ""},
		{"PUT", `{"kind":"https_token","token":"some-token"}`},
		{"DELETE", ""},
	} {
		if w := request(h, call.method, path, call.body, adminToken); w.Code != 503 {
			t.Fatalf("%s without service: %d %s", call.method, w.Code, w.Body.String())
		}
	}
}
