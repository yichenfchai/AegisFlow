package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// fakeS3ArtifactBucket is a GET-only S3-compatible endpoint for the HTTP-layer
// download tests: the artifact rows are seeded directly, so the fake only has to
// answer GetObject (with the S3 NoSuchKey 404 shape) and the HTTP handler then
// streams from the same storage abstraction the production s3 backend uses.
type fakeS3ArtifactBucket struct {
	bucket string

	mu      sync.Mutex
	objects map[string][]byte
	gets    int
}

// newFakeS3ArtifactBucket starts the fake endpoint and returns it with its store
// options.
func newFakeS3ArtifactBucket(t *testing.T, bucket string) (*fakeS3ArtifactBucket, *httptest.Server) {
	t.Helper()
	fake := &fakeS3ArtifactBucket{bucket: bucket, objects: make(map[string][]byte)}
	server := httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(server.Close)
	return fake, server
}

// put seeds one object directly (the HTTP tests do not exercise the upload path,
// which the builds package covers against the full fake).
func (f *fakeS3ArtifactBucket) put(key string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = append([]byte(nil), content...)
}

// remove simulates an operator/lifecycle cleanup of one object.
func (f *fakeS3ArtifactBucket) remove(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
}

// handle answers path-style GetObject requests.
func (f *fakeS3ArtifactBucket) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	raw := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, ok := strings.Cut(raw, "/")
	if !ok || bucket != f.bucket {
		http.NotFound(w, r)
		return
	}
	content, exists := f.objects[key]
	if !exists {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

// TestBuildArtifactsHTTPWithS3Store proves the authenticated list/download
// contract is unchanged when the bytes live in an S3-compatible bucket: the same
// headers/ETag/length are served from the storage abstraction, and a missing
// object answers 404 without leaking the storage key.
func TestBuildArtifactsHTTPWithS3Store(t *testing.T) {
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	authService := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	if err := authService.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := authService.Bootstrap(context.Background(), "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	fake, server := newFakeS3ArtifactBucket(t, "aegis-artifacts")
	store, err := builds.NewS3ArtifactStore(builds.S3ArtifactOptions{
		Endpoint:         server.URL,
		Bucket:           "aegis-artifacts",
		AccessKey:        "fake-access-key",
		SecretKey:        "fake-secret-key",
		Region:           "us-east-1",
		PathStyle:        true,
		RetryMaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline := builds.New(db, registry).
		WithArtifactStore(store, builds.DefaultArtifactMaxBytes, builds.DefaultArtifactMaxFiles).
		WithArtifactDistribution(signedArtifactTestSecret, "https://aegis.example.com", 15*time.Minute)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	handler := New(authService, logger, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:  newTestLimiter(),
		Projects: registry,
		Builds:   pipeline,
	})

	const tenantID = tenants.DefaultID
	const buildID = "build-s3-http-0000000001"
	const artifactID = "artifact-s3-http-000001"
	content := []byte("s3 artifact payload")
	storageKey := buildID + "/0001-report.txt"
	if _, err = db.Exec(`INSERT INTO projects(id,tenant_id,name,status,created_by,created_at,updated_at)
	 VALUES('project-s3-http-000001',$1,'s3-artifact-project','active','',$2,$2)`, tenantID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,branch,command,triggered_by,created_at)
	 VALUES($1,$2,'project-s3-http-000001',1,'succeeded','main','echo ok','',$3)`, buildID, tenantID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	if _, err = db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,'report.txt','out/report.txt',$3,$4,$5,$6)`,
		artifactID, buildID, int64(len(content)), hex.EncodeToString(sum[:]), storageKey, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	fake.put(storageKey, content)

	token, _, _ := loginHTTP(t, handler, "admin", "a-strong-password")

	// List: the response carries metadata and the download URL, never the key.
	w := request(handler, "GET", "/api/v1/builds/"+buildID+"/artifacts", "", token)
	if w.Code != 200 {
		t.Fatalf("list artifacts: %d %s", w.Code, w.Body.String())
	}
	var list artifactListEnvelope
	if err = json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data.Items) != 1 || list.Data.Items[0].Name != "report.txt" || list.Data.Items[0].StorageKey != "" {
		t.Fatalf("artifact list = %+v", list.Data.Items)
	}
	// Download through the real handler and the S3 store.
	downloadURL := "/api/v1/builds/" + buildID + "/artifacts/" + artifactID
	w = request(handler, "GET", downloadURL, "", token)
	if w.Code != 200 {
		t.Fatalf("download artifact: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(content)) {
		t.Fatalf("Content-Length = %q for %d bytes", got, len(content))
	}
	if got := w.Header().Get("ETag"); got != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("ETag = %q", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := w.Body.Bytes(); string(got) != string(content) {
		t.Fatalf("downloaded body = %q", got)
	}
	// The signed public endpoint reads through the same store abstraction.
	signedURL, _, ok := pipeline.SignedArtifactDownload(buildID, artifactID, time.Now())
	if !ok {
		t.Fatal("signed download URL unavailable")
	}
	w = request(handler, "GET", requestURI(t, signedURL), "", "")
	if w.Code != 200 || string(w.Body.Bytes()) != string(content) {
		t.Fatalf("signed download = %d %q", w.Code, w.Body.String())
	}
	// A missing object is a 404 (both routes), never a 500, and the list keeps
	// serving the (now dangling) row metadata.
	fake.remove(storageKey)
	if w = request(handler, "GET", downloadURL, "", token); w.Code != 404 {
		t.Fatalf("missing object download status = %d", w.Code)
	}
	if w = request(handler, "GET", requestURI(t, signedURL), "", ""); w.Code != 404 {
		t.Fatalf("missing object signed download status = %d", w.Code)
	}
	if w = request(handler, "GET", "/api/v1/builds/"+buildID+"/artifacts", "", token); w.Code != 200 {
		t.Fatalf("list after object removal = %d", w.Code)
	}
}
