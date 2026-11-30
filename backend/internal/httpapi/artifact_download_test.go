package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/deployments"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// signedArtifactTestSecret is the deployment-wide distribution secret of the
// signed-download HTTP tests.
var signedArtifactTestSecret = []byte("0123456789abcdef0123456789abcdef")

// signedArtifactFixture is one isolated API engine wired with the real build
// service (artifact storage optionally plus signed distribution) and one stored
// artifact row/file, all against a disposable PostgreSQL schema.
type signedArtifactFixture struct {
	handler    http.Handler
	pipeline   *builds.Service
	db         *sql.DB
	root       string
	content    []byte
	buildID    string
	artifactID string
}

// newSignedArtifactFixture seeds the artifact row directly so the download
// contract is tested without running a build. A nil secret leaves signed
// distribution disabled.
func newSignedArtifactFixture(t *testing.T, secret []byte, ttl time.Duration) *signedArtifactFixture {
	t.Helper()
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	root := t.TempDir()
	content := []byte("signed artifact payload")
	pipeline := builds.New(db, registry).
		WithArtifacts(root, builds.DefaultArtifactMaxBytes, builds.DefaultArtifactMaxFiles)
	if secret != nil {
		pipeline.WithArtifactDistribution(secret, "https://aegis.example.com", ttl)
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	handler := New(nil, logger, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:  newTestLimiter(),
		Projects: registry,
		Builds:   pipeline,
	})
	const tenantID = tenants.DefaultID
	if _, err := db.Exec(`INSERT INTO projects(id,tenant_id,name,status,created_by,created_at,updated_at)
	 VALUES('project-signed-00000000001',$1,'signed-artifact-project','active','',$2,$2)`, tenantID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	buildID := "build-signed-00000000000001"
	if _, err := db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,branch,command,triggered_by,created_at)
	 VALUES($1,$2,'project-signed-00000000001',1,'succeeded','main','echo ok','',$3)`, buildID, tenantID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	artifactID := "artifact-signed-00000000001"
	writeFixtureArtifact(t, db, root, buildID, artifactID, "report.txt", "out/report.txt", content)
	return &signedArtifactFixture{handler: handler, pipeline: pipeline, db: db, root: root, content: content, buildID: buildID, artifactID: artifactID}
}

// writeFixtureArtifact stores one file under the root and inserts its row.
func writeFixtureArtifact(t *testing.T, db *sql.DB, root, buildID, artifactID, name, path string, content []byte) {
	t.Helper()
	storageKey := buildID + "/" + artifactID + ".bin"
	target := filepath.Join(root, filepath.FromSlash(storageKey))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	if _, err := db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		artifactID, buildID, name, path, int64(len(content)), hex.EncodeToString(sum[:]), storageKey, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
}

// requestURI turns a signed absolute URL into the request path+query the test
// handler sees.
func requestURI(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.RequestURI()
}

// errorEnvelope decodes the shared error envelope of a response.
func errorEnvelope(t *testing.T, w *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (%s)", err, w.Body.String())
	}
	return envelope.Error.Code, envelope.Error.Message
}

// TestSignedArtifactDownloadHTTP proves a valid target-signed URL streams the
// stored bytes with the same headers as the authenticated download, and that
// every tamper/expiry/missing-parameter case is one uniform 401.
func TestSignedArtifactDownloadHTTP(t *testing.T) {
	fixture := newSignedArtifactFixture(t, signedArtifactTestSecret, 15*time.Minute)
	downloadURL, expires, ok := fixture.pipeline.SignedArtifactDownload(fixture.buildID, fixture.artifactID, time.Now())
	if !ok {
		t.Fatal("signing disabled")
	}
	w := request(fixture.handler, "GET", requestURI(t, downloadURL), "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("signed download = %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := w.Header().Get("Content-Disposition"); got != `attachment; filename="report.txt"` {
		t.Fatalf("Content-Disposition = %q", got)
	}
	sum := sha256.Sum256(fixture.content)
	if got, want := w.Header().Get("ETag"), `"`+hex.EncodeToString(sum[:])+`"`; got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
	if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := w.Header().Get("Content-Length"); got != fmt.Sprint(len(fixture.content)) {
		t.Fatalf("Content-Length = %q for %d bytes", got, len(fixture.content))
	}
	if w.Body.String() != string(fixture.content) {
		t.Fatalf("downloaded body = %q", w.Body.String())
	}

	// A token past its expiry, a tampered signature, missing parameters and a
	// non-numeric expiry all answer the same 401 message.
	expiredURL, _, ok := fixture.pipeline.SignedArtifactDownload(fixture.buildID, fixture.artifactID, time.Now().Add(-time.Hour))
	if !ok {
		t.Fatal("signing disabled")
	}
	parsed, err := url.Parse(downloadURL)
	if err != nil {
		t.Fatal(err)
	}
	tampered := *parsed
	tamperedQuery := tampered.Query()
	tamperedQuery.Set("signature", strings.Repeat("0", 64))
	tampered.RawQuery = tamperedQuery.Encode()
	for name, target := range map[string]string{
		"expired":         requestURI(t, expiredURL),
		"tampered":        tampered.RequestURI(),
		"missing query":   "/api/v1/artifacts/download",
		"missing expires": "/api/v1/artifacts/download?buildId=" + fixture.buildID + "&artifactId=" + fixture.artifactID + "&signature=" + strings.Repeat("a", 64),
		"not a number":    "/api/v1/artifacts/download?buildId=" + fixture.buildID + "&artifactId=" + fixture.artifactID + "&expires=soon&signature=" + strings.Repeat("a", 64),
	} {
		w = request(fixture.handler, "GET", target, "", "")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s = %d %s", name, w.Code, w.Body.String())
		}
		if code, message := errorEnvelope(t, w); code != "unauthorized" || !strings.Contains(message, "artifact download token") {
			t.Fatalf("%s envelope = %q %q", name, code, message)
		}
	}
	// The expiry is part of the signature: extending it without re-signing fails.
	extended := *parsed
	extendedQuery := extended.Query()
	extendedQuery.Set("expires", fmt.Sprint(expires+3600))
	extended.RawQuery = extendedQuery.Encode()
	if w = request(fixture.handler, "GET", extended.RequestURI(), "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("extended expiry = %d %s", w.Code, w.Body.String())
	}

	// A correctly signed token for an unknown artifact is 404, not 401.
	unknownURL, _, ok := fixture.pipeline.SignedArtifactDownload(fixture.buildID, "artifact-unknown-00000001", time.Now())
	if !ok {
		t.Fatal("signing disabled")
	}
	if w = request(fixture.handler, "GET", requestURI(t, unknownURL), "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown artifact = %d %s", w.Code, w.Body.String())
	}
	// A token for the wrong build is 404 too: the pair is part of the signature.
	otherBuildURL, _, ok := fixture.pipeline.SignedArtifactDownload("build-signed-00000000000002", fixture.artifactID, time.Now())
	if !ok {
		t.Fatal("signing disabled")
	}
	if w = request(fixture.handler, "GET", requestURI(t, otherBuildURL), "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("mismatched build = %d %s", w.Code, w.Body.String())
	}
}

// TestSignedArtifactDownloadHTTPUnconfigured proves the endpoint stays closed
// (503) without AEGIS_ARTIFACT_DOWNLOAD_SECRET, so an upgrade without the feature
// changes nothing. The error wording is documented in the README/OpenAPI.
func TestSignedArtifactDownloadHTTPUnconfigured(t *testing.T) {
	fixture := newSignedArtifactFixture(t, nil, 0)
	w := request(fixture.handler, "GET",
		"/api/v1/artifacts/download?buildId="+fixture.buildID+"&artifactId="+fixture.artifactID+"&expires=1&signature="+strings.Repeat("a", 64), "", "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured endpoint = %d %s", w.Code, w.Body.String())
	}
	if code, message := errorEnvelope(t, w); code != "dependencies_unavailable" || message != "artifact distribution is not configured" {
		t.Fatalf("unconfigured envelope = %q %q", code, message)
	}
}

// TestSignedArtifactDownloadSafeFileName proves the public endpoint reuses the
// authenticated Content-Disposition sanitizer for hostile artifact names.
func TestSignedArtifactDownloadSafeFileName(t *testing.T) {
	fixture := newSignedArtifactFixture(t, signedArtifactTestSecret, 15*time.Minute)
	hostileID := "artifact-hostile-00000001"
	writeFixtureArtifact(t, fixture.db, fixture.root, fixture.buildID, hostileID, "a\"b\nc.txt", "out/hostile.txt", []byte("hi"))
	downloadURL, _, ok := fixture.pipeline.SignedArtifactDownload(fixture.buildID, hostileID, time.Now())
	if !ok {
		t.Fatal("signing disabled")
	}
	w := request(fixture.handler, "GET", requestURI(t, downloadURL), "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("hostile-name download = %d %s", w.Code, w.Body.String())
	}
	if got, want := w.Header().Get("Content-Disposition"), `attachment; filename="a_b_c.txt"`; got != want {
		t.Fatalf("Content-Disposition = %q, want %q", got, want)
	}
}

// TestDeployPayloadSignedURLDownloadsFromApp is the end-to-end proof of the
// distribution contract: a real deployment worker sends the signed URL to a
// target, and that URL downloads the exact artifact bytes from the application
// handler (written to a file) while the target itself never receives a session.
func TestDeployPayloadSignedURLDownloadsFromApp(t *testing.T) {
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	root := t.TempDir()
	// The public base URL must be known before the pipeline is configured, so the
	// application listens on a pre-bound port and is served afterwards.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + listener.Addr().String()
	pipeline := builds.New(db, registry).
		WithArtifacts(root, builds.DefaultArtifactMaxBytes, builds.DefaultArtifactMaxFiles).
		WithArtifactDistribution(signedArtifactTestSecret, baseURL, 10*time.Minute)
	deployService := deployments.New(db, deployments.Options{
		SecretKey:            []byte("0123456789abcdef0123456789abcdef"),
		Projects:             registry,
		ArtifactLinks:        pipeline,
		ApprovalEnvironments: []string{},
		DeployTimeout:        10 * time.Second,
	})
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	handler := New(nil, logger, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:     newTestLimiter(),
		Projects:    registry,
		Builds:      pipeline,
		Deployments: deployService,
	})
	appServer := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = appServer.Serve(listener) }()
	t.Cleanup(func() { _ = appServer.Close() })

	// Capture the deploy POST body and answer 200 so the deployment succeeds.
	payloads := make(chan []byte, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		select {
		case payloads <- body:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	workerCtx, stopWorker := context.WithCancel(context.Background())
	go deployService.RunWorker(workerCtx, logger)
	t.Cleanup(stopWorker)

	ctx := context.Background()
	actor := auth.Actor{TenantID: tenants.DefaultID, ID: "admin-0000000000000001", Username: "root", Role: "admin"}
	project, err := registry.Create(ctx, actor, projects.Input{Name: "signed-e2e-project", BuildCommand: "echo ok"})
	if err != nil {
		t.Fatal(err)
	}
	var tenantID string
	if err = db.QueryRow(`SELECT tenant_id FROM projects WHERE id=$1`, project.ID).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	buildID := "build-e2e-000000000000000001"
	if _, err = db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,branch,command,triggered_by,created_at)
	 VALUES($1,$2,$3,1,'succeeded','main','echo ok',$4,$5)`, buildID, tenantID, project.ID, actor.ID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	artifactID := "artifact-e2e-00000000000001"
	content := []byte("distributed artifact bytes")
	writeFixtureArtifact(t, db, root, buildID, artifactID, "release.bin", "dist/release.bin", content)
	sum := sha256.Sum256(content)
	deployTarget, err := deployService.Create(ctx, actor, deployments.Input{
		Name: "signed-dist-target", Endpoint: target.URL, Environment: deployments.EnvironmentStaging,
	})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := deployService.CreateDeployment(ctx, actor, project.ID, deployments.DeployInput{
		TargetID: deployTarget.ID, Version: "v1", ArtifactID: artifactID,
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		current, getErr := deployService.GetDeployment(ctx, actor, deployment.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if current.Status == deployments.DeploySucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deployment settled in %s", current.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var body []byte
	select {
	case body = <-payloads:
	case <-time.After(10 * time.Second):
		t.Fatal("target did not receive a deploy payload")
	}
	var envelope struct {
		Artifact *struct {
			Name        string `json:"name"`
			Size        int64  `json:"size"`
			SHA256      string `json:"sha256"`
			DownloadURL string `json:"downloadUrl"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"artifact"`
	}
	if err = json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode payload: %v (%s)", err, body)
	}
	if envelope.Artifact == nil {
		t.Fatalf("deploy payload has no artifact: %s", body)
	}
	if envelope.Artifact.Name != "release.bin" || envelope.Artifact.Size != int64(len(content)) ||
		envelope.Artifact.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("artifact metadata = %+v", envelope.Artifact)
	}
	if envelope.Artifact.DownloadURL == "" || envelope.Artifact.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("signed download fields = %+v", envelope.Artifact)
	}
	if !strings.HasPrefix(envelope.Artifact.DownloadURL, baseURL+"/api/v1/artifacts/download?") {
		t.Fatalf("download URL does not use the configured public base URL: %q", envelope.Artifact.DownloadURL)
	}
	// The target (no session, no Bearer token) fetches the URL and the exact bytes
	// arrive; the response is saved to a file and the digest is verified.
	resp, err := http.Get(envelope.Artifact.DownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("target download = %d", resp.StatusCode)
	}
	downloaded := filepath.Join(t.TempDir(), "downloaded.bin")
	file, err := os.Create(downloaded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(file, resp.Body); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(downloaded)
	if err != nil {
		t.Fatal(err)
	}
	if string(saved) != string(content) {
		t.Fatalf("downloaded file = %q", saved)
	}
	savedSum := sha256.Sum256(saved)
	if hex.EncodeToString(savedSum[:]) != envelope.Artifact.SHA256 {
		t.Fatalf("downloaded sha256 = %x, payload = %s", savedSum, envelope.Artifact.SHA256)
	}
}
