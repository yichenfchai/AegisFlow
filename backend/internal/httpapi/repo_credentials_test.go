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
