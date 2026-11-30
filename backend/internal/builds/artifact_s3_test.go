package builds

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlstest"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlsutil"
)

// fakeS3 is an in-process S3-compatible endpoint for the artifact-backend tests.
// It implements enough of the path-style S3 wire protocol for the AWS SDK client
// used by s3ArtifactStore: PUT/GET/DELETE (plus HEAD) under /<bucket>/<key>, the
// NoSuchKey 404 XML body for a missing object, SigV4 Authorization headers, and
// deterministic failure injection. It is deliberately not a general S3 mock: it
// only exists to prove the backend's request shape, error mapping and object
// lifecycle without a real object store.
type fakeS3 struct {
	server *httptest.Server
	bucket string

	mu           sync.Mutex
	objects      map[string][]byte
	putCalls     int
	getCalls     int
	deleteCalls  int
	headCalls    int
	requestPaths []string
	authHeaders  []string
	// failPut/failGet/failDelete return that HTTP status instead of the normal
	// answer when non-zero; failPutAfter allows the first N puts to succeed;
	// missingBucket makes GET answer a 404 NoSuchBucket (a configuration error
	// that must not be mistaken for a missing object).
	failPut       int
	failGet       int
	failDelete    int
	failPutAfter  int
	missingBucket bool
	putSucceeded  int
	lastPutStatus int
}

// newFakeS3 starts the plain-HTTP fake endpoint. The bucket is fixed, so a store
// configured for another bucket fails loudly instead of silently matching.
func newFakeS3(t *testing.T, bucket string) *fakeS3 {
	t.Helper()
	f := &fakeS3{bucket: bucket, objects: make(map[string][]byte)}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

// newFakeS3TLS starts the fake endpoint behind the one-off test CA from tlstest,
// which lets a test exercise the real certificate-verification path.
func newFakeS3TLS(t *testing.T, bucket string, ca *tlstest.CA) *fakeS3 {
	t.Helper()
	f := &fakeS3{bucket: bucket, objects: make(map[string][]byte)}
	f.server = ca.NewTLSServer(t, http.HandlerFunc(f.handle))
	return f
}

// endpoint is the store-facing base URL.
func (f *fakeS3) endpoint() string { return f.server.URL }

// object returns a stored object and whether it exists.
func (f *fakeS3) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	content, ok := f.objects[key]
	return append([]byte(nil), content...), ok
}

// objectCount reports how many objects are currently stored.
func (f *fakeS3) objectCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objects)
}

// remove deletes one object out from under the backend, simulating an operator
// or lifecycle policy cleaning the bucket.
func (f *fakeS3) remove(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
}

// handle implements the minimal path-style S3 wire protocol.
func (f *fakeS3) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requestPaths = append(f.requestPaths, r.URL.Path)
	f.authHeaders = append(f.authHeaders, r.Header.Get("Authorization"))
	// Path-style addressing: /<bucket>/<key...>. A request for another bucket is
	// a test bug, answered like a missing bucket.
	raw := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, ok := strings.Cut(raw, "/")
	if !ok || bucket != f.bucket {
		http.Error(w, "unexpected bucket", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPut:
		f.putCalls++
		if f.failPut != 0 || f.putSucceeded < f.failPutAfter {
			status := f.failPut
			if status == 0 {
				status = http.StatusInternalServerError
			}
			f.lastPutStatus = status
			w.WriteHeader(status)
			return
		}
		content, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.objects[key] = content
		f.putSucceeded++
		f.lastPutStatus = http.StatusOK
		w.Header().Set("ETag", `"fake-etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		f.getCalls++
		if f.missingBucket {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist.</Message></Error>`)
			return
		}
		if f.failGet != 0 {
			w.WriteHeader(f.failGet)
			return
		}
		content, exists := f.objects[key]
		if !exists {
			f.writeMissing(w, key)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", intToString(int64(len(content))))
		w.Header().Set("ETag", `"fake-etag"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	case http.MethodDelete:
		f.deleteCalls++
		if f.failDelete != 0 {
			w.WriteHeader(f.failDelete)
			return
		}
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodHead:
		f.headCalls++
		if _, exists := f.objects[key]; !exists {
			f.writeMissing(w, key)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// writeMissing renders the NoSuchKey 404 an S3-compatible service returns for a
// missing object.
func (f *fakeS3) writeMissing(w http.ResponseWriter, key string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
		`<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message>`+
		`<Key>`+key+`</Key><RequestId>fake</RequestId><HostId>fake</HostId></Error>`)
}

// intToString formats a content length without importing strconv in every call
// site (the fake only needs the decimal form).
func intToString(value int64) string {
	if value == 0 {
		return "0"
	}
	var digits [20]byte
	position := len(digits)
	for value > 0 {
		position--
		digits[position] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[position:])
}

// assertSigV4 fails when a recorded request lacks the AWS SigV4 Authorization
// header. The signature itself is not recomputed: the point is to prove the SDK
// signs the requests (a fake endpoint never returns a signature error).
func (f *fakeS3) assertSigV4(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.authHeaders) == 0 {
		t.Fatal("the fake S3 endpoint received no requests")
	}
	for index, header := range f.authHeaders {
		if !strings.HasPrefix(header, "AWS4-HMAC-SHA256 Credential=") {
			t.Fatalf("request %d has no SigV4 Authorization header: %q", index, header)
		}
	}
}

// fakeS3Store builds the real S3 artifact backend against the fake endpoint. The
// retry bound is 1 so an injected failure is deterministic and fast.
func fakeS3Store(t *testing.T, fake *fakeS3, tweaks ...func(*S3ArtifactOptions)) artifactStore {
	t.Helper()
	options := S3ArtifactOptions{
		Endpoint:           fake.endpoint(),
		Bucket:             fake.bucket,
		AccessKey:          "fake-access-key",
		SecretKey:          "fake-secret-key",
		Region:             "us-east-1",
		PathStyle:          true,
		RetryMaxAttempts:   1,
		InsecureSkipVerify: false,
	}
	for _, tweak := range tweaks {
		tweak(&options)
	}
	store, err := NewS3ArtifactStore(options)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// TestS3ArtifactStoreRoundTripAndSigV4 covers the backend contract against a fake
// S3 endpoint: every request is SigV4-signed, PUT/GET/DELETE round-trip the bytes
// under the bucket/key, a missing object maps to errArtifactNotFound, and
// deleting a missing object stays idempotent (S3 semantics).
func TestS3ArtifactStoreRoundTripAndSigV4(t *testing.T) {
	fake := newFakeS3(t, "aegis-artifacts")
	store := fakeS3Store(t, fake)
	ctx := context.Background()
	objects := map[string]string{
		"build-1/0001-report.txt": "hello-artifact",
		"build-1/0002-empty.txt":  "",
		"build-2/0001-app.bin":    strings.Repeat("x", 4096),
	}
	for key, content := range objects {
		if err := store.Put(ctx, key, strings.NewReader(content), int64(len(content))); err != nil {
			t.Fatalf("put %q: %v", key, err)
		}
	}
	if fake.objectCount() != len(objects) {
		t.Fatalf("fake bucket holds %d objects, want %d", fake.objectCount(), len(objects))
	}
	for key, content := range objects {
		stored, ok := fake.object(key)
		if !ok || string(stored) != content {
			t.Fatalf("fake object %q = %q", key, stored)
		}
		reader, err := store.Open(ctx, key)
		if err != nil {
			t.Fatalf("open %q: %v", key, err)
		}
		data, readErr := io.ReadAll(reader)
		_ = reader.Close()
		if readErr != nil || string(data) != content {
			t.Fatalf("read %q = %q err=%v", key, data, readErr)
		}
	}
	fake.assertSigV4(t)
	// A missing object is the not-found sentinel, never a generic error.
	if _, err := store.Open(ctx, "build-1/missing.txt"); !errors.Is(err, errArtifactNotFound) {
		t.Fatalf("missing object error = %v", err)
	}
	// Delete removes exactly one object.
	if err := store.Delete(ctx, "build-1/0001-report.txt"); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.object("build-1/0001-report.txt"); ok {
		t.Fatal("deleted object still stored")
	}
	if fake.objectCount() != len(objects)-1 {
		t.Fatalf("fake bucket holds %d objects after delete", fake.objectCount())
	}
	// Deleting a missing object is idempotent (the fake answers 204 like S3).
	if err := store.Delete(ctx, "build-1/0001-report.txt"); err != nil {
		t.Fatalf("deleting a missing object: %v", err)
	}
	// Open on the deleted object is a 404.
	if _, err := store.Open(ctx, "build-1/0001-report.txt"); !errors.Is(err, errArtifactNotFound) {
		t.Fatalf("deleted object open error = %v", err)
	}
}

// TestS3ArtifactStorePrefixAndPathStyle proves the configured object prefix is
// prepended with exactly one '/' separator and that path-style addressing puts the
// bucket in the request path.
func TestS3ArtifactStorePrefixAndPathStyle(t *testing.T) {
	fake := newFakeS3(t, "aegis-artifacts")
	store := fakeS3Store(t, fake, func(options *S3ArtifactOptions) {
		options.Prefix = "team/aegisflow"
	})
	if err := store.Put(context.Background(), "build-3/0001-report.txt", strings.NewReader("prefixed"), 8); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.object("team/aegisflow/build-3/0001-report.txt"); !ok {
		t.Fatalf("prefixed object not stored; paths=%v", fake.requestPaths)
	}
	fake.mu.Lock()
	requestPath := fake.requestPaths[len(fake.requestPaths)-1]
	fake.mu.Unlock()
	if !strings.HasPrefix(requestPath, "/aegis-artifacts/team/aegisflow/") {
		t.Fatalf("path-style request path = %q", requestPath)
	}
}

// TestS3ArtifactStoreErrorMapping covers the failure contract: a PUT/GET/DELETE
// 5xx is an internal error (never the not-found sentinel), a missing GET is the
// not-found sentinel, and no credential value leaks into an error message.
func TestS3ArtifactStoreErrorMapping(t *testing.T) {
	ctx := context.Background()
	fake := newFakeS3(t, "aegis-artifacts")
	store := fakeS3Store(t, fake)

	fake.failPut = http.StatusInternalServerError
	err := store.Put(ctx, "build-4/0001-report.txt", strings.NewReader("content"), 7)
	if err == nil || errors.Is(err, errArtifactNotFound) {
		t.Fatalf("failed put error = %v", err)
	}
	if strings.Contains(err.Error(), "fake-secret-key") || strings.Contains(err.Error(), "fake-access-key") {
		t.Fatalf("put error echoes a credential: %v", err)
	}
	if fake.objectCount() != 0 {
		t.Fatalf("failed put stored %d objects", fake.objectCount())
	}

	fake.failGet = http.StatusInternalServerError
	if _, err = store.Open(ctx, "build-4/0001-report.txt"); err == nil || errors.Is(err, errArtifactNotFound) {
		t.Fatalf("failed get error = %v", err)
	}

	// A missing bucket is a configuration error, not a missing artifact: it must
	// surface as an internal failure instead of a misleading download 404.
	fake.failGet = 0
	fake.missingBucket = true
	_, err = store.Open(ctx, "build-4/0001-report.txt")
	if err == nil || errors.Is(err, errArtifactNotFound) || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("missing bucket error = %v", err)
	}
	fake.missingBucket = false

	fake.failDelete = http.StatusInternalServerError
	if err = store.Delete(ctx, "build-4/0001-report.txt"); err == nil {
		t.Fatal("failed delete reported success")
	}
}

// TestS3ArtifactStoreTLSWithCustomCA proves the shared outbound TLS
// configuration is used for the S3 client: a self-signed endpoint works only
// when its CA is configured, exactly like every other outbound client.
func TestS3ArtifactStoreTLSWithCustomCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	fake := newFakeS3TLS(t, "aegis-artifacts", ca)
	tlsConfig, err := tlsutil.Build(ca.File(), false, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	store := fakeS3Store(t, fake, func(options *S3ArtifactOptions) {
		options.TLSConfig = tlsConfig
	})
	ctx := context.Background()
	if err = store.Put(ctx, "build-5/0001-report.txt", strings.NewReader("secure"), 6); err != nil {
		t.Fatalf("put over TLS with custom CA: %v", err)
	}
	reader, err := store.Open(ctx, "build-5/0001-report.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "secure" {
		t.Fatalf("read over TLS = %q", data)
	}
	// Without the CA the verification fails, so the test would catch a client
	// that silently disabled verification.
	unverified := fakeS3Store(t, fake, func(options *S3ArtifactOptions) {
		options.TLSConfig = nil
	})
	if err = unverified.Put(ctx, "build-5/0002-report.txt", strings.NewReader("x"), 1); err == nil {
		t.Fatal("self-signed endpoint accepted without the configured CA")
	}
}

// TestS3ArtifactStoreRejectsUnsafeKeys proves a corrupt storage key is refused
// before any request reaches the endpoint.
func TestS3ArtifactStoreRejectsUnsafeKeys(t *testing.T) {
	fake := newFakeS3(t, "aegis-artifacts")
	store := fakeS3Store(t, fake)
	for _, key := range []string{"", "../escape.txt", "/absolute.txt", "build/../../escape", "build//file.txt", "build/./file.txt", strings.Repeat("k", maxArtifactStorageKeyBytes+1)} {
		if err := store.Put(context.Background(), key, strings.NewReader("x"), 1); err == nil {
			t.Fatalf("unsafe key %q accepted", key)
		}
		if _, err := store.Open(context.Background(), key); err == nil {
			t.Fatalf("unsafe key %q opened", key)
		}
		if err := store.Delete(context.Background(), key); err == nil {
			t.Fatalf("unsafe key %q deleted", key)
		}
	}
	if fake.putCalls+fake.getCalls+fake.deleteCalls != 0 {
		t.Fatal("an unsafe key produced an S3 request")
	}
}

// s3ArtifactTestService wires the real build service (worker-capable) with the
// fake S3 backend and the project registry accepting artifact globs.
func s3ArtifactTestService(t *testing.T) (*Service, *fakeS3) {
	t.Helper()
	s, registry := testService(t)
	fake := newFakeS3(t, "aegis-artifacts")
	s.WithArtifactStore(fakeS3Store(t, fake), DefaultArtifactMaxBytes, DefaultArtifactMaxFiles)
	registry.WithArtifactPathsEnabled(true)
	return s, fake
}

// storeArtifactKey is the single key of a one-artifact build, or fails when the
// bucket does not hold exactly one object.
func storeArtifactKey(t *testing.T, fake *fakeS3) string {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.objects) != 1 {
		t.Fatalf("fake bucket holds %d objects, want 1", len(fake.objects))
	}
	for key := range fake.objects {
		return key
	}
	return ""
}

// TestWorkerS3CollectsAndDownloads is the end-to-end S3 path: a successful build
// streams its artifact into the fake bucket, records one row whose sha256/size
// match the stored bytes, and the service opens the object for download.
func TestWorkerS3CollectsAndDownloads(t *testing.T) {
	s, fake := s3ArtifactTestService(t)
	startWorker(t, s)
	project := createArtifactProject(t, s, "s3-artifact-collect", artifactCommand("hello-s3-artifact"), []string{"out/**"})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)

	key := storeArtifactKey(t, fake)
	if !strings.HasPrefix(key, build.ID+"/") || !strings.HasSuffix(key, "-report.txt") {
		t.Fatalf("object key = %q", key)
	}
	content, ok := fake.object(key)
	if !ok || !strings.Contains(string(content), "hello-s3-artifact") {
		t.Fatalf("stored object = %q ok=%v", content, ok)
	}
	items, err := s.Artifacts(context.Background(), testActor, build.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("artifacts = %+v err=%v", items, err)
	}
	item := items[0]
	if item.Size != int64(len(content)) || item.SHA256 != sha256Hex(string(content)) {
		t.Fatalf("row metadata = size %d sha %q, object %d bytes sha %q", item.Size, item.SHA256, len(content), sha256Hex(string(content)))
	}
	opened, reader, err := s.OpenArtifact(context.Background(), testActor, build.ID, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil || string(data) != string(content) || opened.SHA256 != item.SHA256 {
		t.Fatalf("downloaded artifact = %q err=%v", data, readErr)
	}
	// Every request was SigV4-signed by the SDK.
	fake.assertSigV4(t)
}

// TestWorkerS3PutFailureFailsBuild proves an S3 write error fails the build like a
// local disk error: no row, no object, a log line without credentials, and the
// build is failed rather than silently successful.
func TestWorkerS3PutFailureFailsBuild(t *testing.T) {
	s, fake := s3ArtifactTestService(t)
	fake.failPut = http.StatusInternalServerError
	startWorker(t, s)
	project := createArtifactProject(t, s, "s3-artifact-put-failure", artifactCommand("hello-s3"), []string{"out/**"})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusFailed)
	text := waitForLog(t, s, build.ID, "build artifacts could not be collected")
	if strings.Contains(text, "fake-secret-key") || strings.Contains(text, "fake-access-key") {
		t.Fatalf("build log leaked a credential: %s", text)
	}
	if fake.objectCount() != 0 {
		t.Fatalf("failed put left %d objects", fake.objectCount())
	}
	items, err := s.Artifacts(context.Background(), testActor, build.ID)
	if err != nil || len(items) != 0 {
		t.Fatalf("artifacts after failed put = %+v err=%v", items, err)
	}
}

// TestWorkerS3DatabaseFailureCleansObjects proves that when the artifact rows
// cannot commit, the uploaded objects are deleted again and the build fails
// instead of reporting success with unrecorded output.
func TestWorkerS3DatabaseFailureCleansObjects(t *testing.T) {
	s, fake := s3ArtifactTestService(t)
	startWorker(t, s)
	project := createArtifactProject(t, s, "s3-artifact-db-failure", artifactCommand("hello-s3"), []string{"out/**"})
	// Remove the target table after migration so the insert fails. The test's
	// isolated schema makes this safe and the build row/log tables stay usable.
	if _, err := s.db.ExecContext(context.Background(), `DROP TABLE build_artifacts CASCADE`); err != nil {
		t.Fatal(err)
	}
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusFailed)
	waitForLog(t, s, build.ID, "build artifacts could not be recorded")
	if fake.objectCount() != 0 {
		t.Fatalf("database failure left %d objects", fake.objectCount())
	}
}

// TestS3ArtifactMissingObjectIs404 proves a database row whose object vanished
// from the bucket answers ErrNotFound, never an internal error.
func TestS3ArtifactMissingObjectIs404(t *testing.T) {
	s, fake := s3ArtifactTestService(t)
	startWorker(t, s)
	project := createArtifactProject(t, s, "s3-artifact-missing", artifactCommand("hello-s3"), []string{"out/**"})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)
	items, err := s.Artifacts(context.Background(), testActor, build.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("artifacts = %+v err=%v", items, err)
	}
	fake.remove(storeArtifactKey(t, fake))
	if _, _, err = s.OpenArtifact(context.Background(), testActor, build.ID, items[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing object error = %v", err)
	}
}

// seedS3Artifact creates one project/build row, one object through the backend and
// one artifact row for the GC tests. createdAt is the retention timestamp.
func seedS3Artifact(t *testing.T, s *Service, store artifactStore, content string, createdAt int64) (buildID, artifactID, storageKey string) {
	t.Helper()
	seed, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.projects.Create(context.Background(), testActor, projects.Input{
		Name:         "s3-gc-" + seed[:12],
		BuildCommand: "echo ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	buildID, err = newID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,branch,command,triggered_by,created_at)
	 VALUES($1,(SELECT tenant_id FROM projects WHERE id=$2),$2,1,'succeeded','main','echo ok',$3,$4)`,
		buildID, project.ID, testActor.ID, createdAt); err != nil {
		t.Fatal(err)
	}
	artifactID, err = newID()
	if err != nil {
		t.Fatal(err)
	}
	storageKey = path.Join(buildID, "0001-file.txt")
	if err = store.Put(context.Background(), storageKey, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		artifactID, buildID, "file.txt", "out/file.txt", int64(len(content)), sha256Hex(content), storageKey, createdAt); err != nil {
		t.Fatal(err)
	}
	return buildID, artifactID, storageKey
}

// gcTestOptionsForS3 wires the S3 backend into a GC pass without a local root.
func gcTestOptionsForS3(store artifactStore) ArtifactGCOptions {
	return ArtifactGCOptions{Store: store}
}

// TestArtifactGCS3DryRunAndApply covers the retention pass against the S3
// backend: the dry run only reports (no DELETE reaches the bucket), -apply
// removes the object first and then the row, and the report counts stay the same
// shape as the local backend.
func TestArtifactGCS3DryRunAndApply(t *testing.T) {
	s, _ := gcTestEnv(t)
	fake := newFakeS3(t, "aegis-artifacts")
	store := fakeS3Store(t, fake)
	now := time.Unix(1_800_000_000, 0)
	_, artifactID, storageKey := seedS3Artifact(t, s, store, "old s3 bytes", now.Add(-30*24*time.Hour).Unix())
	seedS3Artifact(t, s, store, "fresh s3 bytes", now.Add(-time.Hour).Unix())
	if fake.objectCount() != 2 {
		t.Fatalf("fake bucket holds %d objects", fake.objectCount())
	}

	options := gcTestOptionsForS3(store)
	options.RetentionDays = 7
	options.Batch = 100
	options.Now = now
	report, err := GCArtifacts(context.Background(), s.db, options)
	if err != nil {
		t.Fatal(err)
	}
	if report.Applied || report.Rows != 1 || report.Files != 1 || report.Bytes != int64(len("old s3 bytes")) || report.Failed != 0 {
		t.Fatalf("s3 dry-run report = %+v", report)
	}
	if fake.deleteCalls != 0 || fake.objectCount() != 2 {
		t.Fatalf("s3 dry run deleted objects: calls=%d count=%d", fake.deleteCalls, fake.objectCount())
	}
	if countArtifacts(t, s) != 2 {
		t.Fatalf("s3 dry run changed the database: %d rows", countArtifacts(t, s))
	}

	options.Apply = true
	report, err = GCArtifacts(context.Background(), s.db, options)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Applied || report.Rows != 1 || report.Files != 1 || report.Failed != 0 {
		t.Fatalf("s3 apply report = %+v", report)
	}
	if _, ok := fake.object(storageKey); ok {
		t.Fatal("apply kept the old object")
	}
	if fake.objectCount() != 1 {
		t.Fatalf("apply left %d objects, want 1", fake.objectCount())
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, artifactID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("old row kept: %d err=%v", rows, err)
	}
	if countArtifacts(t, s) != 1 {
		t.Fatalf("apply changed the wrong rows: %d", countArtifacts(t, s))
	}
}

// TestArtifactGCS3MissingObjectIsCleaned proves a row whose object already
// vanished is still removed without failing the pass. An S3 DELETE of a missing
// key answers success (idempotent), so -apply counts it as deleted; the dry run
// is the mode that can report it as missing (it opens the object and sees the
// 404).
func TestArtifactGCS3MissingObjectIsCleaned(t *testing.T) {
	s, _ := gcTestEnv(t)
	fake := newFakeS3(t, "aegis-artifacts")
	store := fakeS3Store(t, fake)
	now := time.Unix(1_800_000_000, 0)
	_, artifactID, storageKey := seedS3Artifact(t, s, store, "gone s3 bytes", now.Add(-30*24*time.Hour).Unix())
	fake.remove(storageKey)
	options := gcTestOptionsForS3(store)
	options.RetentionDays = 7
	options.Batch = 100
	options.Now = now
	// The dry run reports the missing object.
	report, err := GCArtifacts(context.Background(), s.db, options)
	if err != nil {
		t.Fatal(err)
	}
	if report.MissingFiles != 1 || report.Files != 0 || report.Rows != 1 || report.Failed != 0 {
		t.Fatalf("missing-object dry-run report = %+v", report)
	}
	options.Apply = true
	report, err = GCArtifacts(context.Background(), s.db, options)
	if err != nil {
		t.Fatal(err)
	}
	if report.MissingFiles != 0 || report.Failed != 0 || report.Rows != 1 {
		t.Fatalf("missing-object apply report = %+v", report)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, artifactID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("row with missing object kept: %d err=%v", rows, err)
	}
}

// TestArtifactGCS3RejectsOrphanPruning proves -prune-orphans is a local-only
// operation: the S3 backend has no directory tree or list/scan in this batch, so
// the pass fails before touching any row or object and points at the lifecycle
// policy instead.
func TestArtifactGCS3RejectsOrphanPruning(t *testing.T) {
	s, _ := gcTestEnv(t)
	fake := newFakeS3(t, "aegis-artifacts")
	store := fakeS3Store(t, fake)
	_, _, _ = seedS3Artifact(t, s, store, "kept bytes", time.Now().Add(-30*24*time.Hour).Unix())
	options := gcTestOptionsForS3(store)
	options.RetentionDays = 7
	options.PruneOrphans = true
	options.Apply = true
	_, err := GCArtifacts(context.Background(), s.db, options)
	if err == nil || !strings.Contains(err.Error(), "local") || !strings.Contains(err.Error(), "lifecycle") {
		t.Fatalf("s3 orphan pruning error = %v", err)
	}
	if fake.deleteCalls != 0 || fake.objectCount() != 1 {
		t.Fatalf("rejected pass touched objects: calls=%d count=%d", fake.deleteCalls, fake.objectCount())
	}
	if countArtifacts(t, s) != 1 {
		t.Fatalf("rejected pass changed rows: %d", countArtifacts(t, s))
	}
}
