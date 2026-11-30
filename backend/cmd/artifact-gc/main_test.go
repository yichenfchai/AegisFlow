package main

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// seededIDs makes every row of one test unique inside its disposable schema.
var seededIDs int

// cliTestEnv prepares an isolated PostgreSQL schema, exports the variables the
// command reads, and returns the database plus a temporary artifact root.
func cliTestEnv(t *testing.T) (*sql.DB, string) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := db.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(os.Getenv("AEGIS_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	t.Setenv("AEGIS_DATABASE_URL", parsed.String())
	root := t.TempDir()
	t.Setenv("AEGIS_ARTIFACT_DIR", root)
	t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", "")
	return db, root
}

// seedCLIArtifact creates one succeeded build and one stored artifact row/file,
// returning the ids. createdAt places the row relative to the retention cutoff;
// storageKeyOverride inserts a deliberately invalid key (used for the failure
// path) instead of writing a file.
func seedCLIArtifact(t *testing.T, db *sql.DB, root string, createdAt int64, storageKeyOverride string) (buildID, artifactID, storageKey string) {
	t.Helper()
	seededIDs++
	sequence := seededIDs
	projectID := "project-cli-00000000000001"
	if _, err := db.Exec(`INSERT INTO projects(id,tenant_id,name,status,created_by,created_at,updated_at)
	 VALUES($1,$2,$3,'active','',$4,$4) ON CONFLICT (id) DO NOTHING`,
		projectID, tenants.DefaultID, "cli-project", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	buildID = seedFixedID("build-cli-", sequence)
	if _, err := db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,branch,command,triggered_by,created_at)
	 VALUES($1,$2,$3,$4,'succeeded','main','echo ok','',$5)`,
		buildID, tenants.DefaultID, projectID, sequence, createdAt); err != nil {
		t.Fatal(err)
	}
	artifactID = seedFixedID("artifact-cli-", sequence)
	storageKey = buildID + "/file.txt"
	target := filepath.Join(root, filepath.FromSlash(storageKey))
	if storageKeyOverride != "" {
		storageKey = storageKeyOverride
	} else {
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("artifact bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,'file.txt','out/file.txt',14,$3,$4,$5)`,
		artifactID, buildID, strings.Repeat("a", 64), storageKey, createdAt); err != nil {
		t.Fatal(err)
	}
	return buildID, artifactID, storageKey
}

// seedFixedID renders a valid 16-64 character server id with a stable prefix.
func seedFixedID(prefix string, sequence int) string {
	return prefix + string([]byte{
		byte('0' + (sequence/1000)%10), byte('0' + (sequence/100)%10),
		byte('0' + (sequence/10)%10), byte('0' + sequence%10),
	}) + "0000000000000"
}

// artifactRowCount counts the artifact rows of the current schema.
func artifactRowCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM build_artifacts`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// captureRun runs the command in-process while capturing its stdout/stderr, so a
// test can assert the path-free reporting contract.
func captureRun(t *testing.T, fn func() error) (stdout, stderr string, err error) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	outRead, outWrite, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	errRead, errWrite, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	os.Stdout, os.Stderr = outWrite, errWrite
	outDone := make(chan string, 1)
	errDone := make(chan string, 1)
	go func() { data, _ := io.ReadAll(outRead); outDone <- string(data) }()
	go func() { data, _ := io.ReadAll(errRead); errDone <- string(data) }()
	defer func() {
		os.Stdout, os.Stderr = oldOut, oldErr
	}()
	runErr := fn()
	_ = outWrite.Close()
	_ = errWrite.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	return <-outDone, <-errDone, runErr
}

// TestRunDryRunAndApply proves the default is a side-effect-free dry run, the
// path-free report, and that -apply deletes only the old artifact.
func TestRunDryRunAndApply(t *testing.T) {
	db, root := cliTestEnv(t)
	now := time.Now()
	_, oldArtifact, oldKey := seedCLIArtifact(t, db, root, now.Add(-40*24*time.Hour).Unix(), "")
	_, newArtifact, _ := seedCLIArtifact(t, db, root, now.Unix(), "")
	oldPath := filepath.Join(root, filepath.FromSlash(oldKey))

	stdout, _, err := captureRun(t, func() error {
		return run([]string{"-retention-days", "30"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "dry run:") || !strings.Contains(stdout, "would_delete_rows=1") {
		t.Fatalf("dry-run output = %q", stdout)
	}
	if strings.Contains(stdout, root) {
		t.Fatalf("dry-run output leaked the storage root: %q", stdout)
	}
	if artifactRowCount(t, db) != 2 {
		t.Fatalf("dry run deleted rows: %d", artifactRowCount(t, db))
	}
	if _, statErr := os.Stat(oldPath); statErr != nil {
		t.Fatalf("dry run deleted the file: %v", statErr)
	}

	stdout, _, err = captureRun(t, func() error {
		return run([]string{"-retention-days", "30", "-apply", "-batch", "10"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "applied:") || !strings.Contains(stdout, "deleted_rows=1") {
		t.Fatalf("apply output = %q", stdout)
	}
	if strings.Contains(stdout, root) {
		t.Fatalf("apply output leaked the storage root: %q", stdout)
	}
	var oldRows, newRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, oldArtifact).Scan(&oldRows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, newArtifact).Scan(&newRows); err != nil {
		t.Fatal(err)
	}
	if oldRows != 0 || newRows != 1 {
		t.Fatalf("apply rows old=%d new=%d", oldRows, newRows)
	}
	if _, statErr := os.Stat(oldPath); !os.IsNotExist(statErr) {
		t.Fatalf("apply kept the old file: %v", statErr)
	}
}

// TestRunRetentionFromEnvironment proves the configured retention is used when
// the flag is absent and that retention=0 refuses to run (documented "not
// enabled" answer) without deleting anything.
func TestRunRetentionFromEnvironment(t *testing.T) {
	db, root := cliTestEnv(t)
	seedCLIArtifact(t, db, root, time.Now().Add(-40*24*time.Hour).Unix(), "")
	t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", "30")
	stdout, _, err := captureRun(t, func() error { return run(nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "retention_days=30") || !strings.Contains(stdout, "would_delete_rows=1") {
		t.Fatalf("environment retention output = %q", stdout)
	}
	t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", "0")
	_, _, err = captureRun(t, func() error { return run([]string{"-apply"}) })
	if err == nil || !strings.Contains(err.Error(), "retention is disabled") {
		t.Fatalf("retention=0 error = %v", err)
	}
	if artifactRowCount(t, db) != 1 {
		t.Fatalf("retention=0 deleted rows: %d", artifactRowCount(t, db))
	}
}

// TestRunFlagValidation proves invalid flags fail before any database or
// filesystem work.
func TestRunFlagValidation(t *testing.T) {
	cliTestEnv(t)
	for name, args := range map[string][]string{
		"batch zero":          {"-batch", "0"},
		"batch too large":     {"-batch", "10001"},
		"retention too large": {"-retention-days", "3651"},
		"retention negative":  {"-retention-days", "-2"},
		"unknown argument":    {"-retention-days", "30", "extra"},
		"bad duration":        {"-timeout", "soon"},
		"unknown flag":        {"-nope"},
	} {
		if _, _, err := captureRun(t, func() error { return run(args) }); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	// A missing artifact directory is refused: a GC pass must never treat an
	// unmounted storage root as "all files are already gone".
	t.Setenv("AEGIS_ARTIFACT_DIR", filepath.Join(t.TempDir(), "missing"))
	if _, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30"}) }); err == nil {
		t.Fatal("missing artifact directory accepted")
	}
	t.Setenv("AEGIS_ARTIFACT_DIR", "")
	if _, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30"}) }); err == nil {
		t.Fatal("unset artifact directory accepted")
	}
}

// TestRunPruneOrphansAndFailures proves -prune-orphans runs through the command,
// and that a single failing row makes the command exit non-zero while the rest
// of the pass still completes.
func TestRunPruneOrphansAndFailures(t *testing.T) {
	db, root := cliTestEnv(t)
	// Referenced-by-nothing file and empty directory: both are orphans.
	orphanPath := filepath.Join(root, "orphan-build", "orphan.bin")
	if err := os.MkdirAll(filepath.Dir(orphanPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanPath, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "empty-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := captureRun(t, func() error {
		return run([]string{"-retention-days", "30", "-apply", "-prune-orphans"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "orphans: deleted_files=1") {
		t.Fatalf("prune output = %q", stdout)
	}
	if _, statErr := os.Stat(orphanPath); !os.IsNotExist(statErr) {
		t.Fatalf("orphan file kept: %v", statErr)
	}

	// Prepare a failing row: a storage key escaping the artifact root. The row
	// must be kept, the failure counted, and the command must exit non-zero.
	_, _, _ = seedCLIArtifact(t, db, root, time.Now().Add(-40*24*time.Hour).Unix(), "../escape.txt")
	stdout, stderr, err := captureRun(t, func() error {
		return run([]string{"-retention-days", "30", "-apply"})
	})
	if err == nil || !strings.Contains(err.Error(), "could not be processed") {
		t.Fatalf("failing pass error = %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if artifactRowCount(t, db) != 1 {
		t.Fatalf("failing row deleted: %d", artifactRowCount(t, db))
	}
	if strings.Contains(stdout+stderr, root) {
		t.Fatalf("failure output leaked the storage root: %q / %q", stdout, stderr)
	}
}

// TestRunRejectsUnexpectedPositional proves the CLI refuses stray positional
// arguments instead of silently ignoring a mistyped flag value.
func TestRunRejectsUnexpectedPositional(t *testing.T) {
	cliTestEnv(t)
	if _, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30", "apply"}) }); err == nil {
		t.Fatal("positional argument ignored")
	}
}

// fakeGCS3Bucket is a minimal path-style S3-compatible endpoint for the CLI
// integration tests: it stores/seeds/deletes objects in memory and answers the
// S3 NoSuchKey 404 shape. It exists so the command's s3 wiring (config → store →
// GC) is exercised end to end without a real object store.
type fakeGCS3Bucket struct {
	bucket  string
	server  *httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	deletes int
}

// newFakeGCS3Bucket starts the fake endpoint.
func newFakeGCS3Bucket(t *testing.T, bucket string) *fakeGCS3Bucket {
	t.Helper()
	fake := &fakeGCS3Bucket{bucket: bucket, objects: make(map[string][]byte)}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

// seed stores one object directly, as if a build had uploaded it.
func (f *fakeGCS3Bucket) seed(key string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = append([]byte(nil), content...)
}

// has reports whether one object is still stored.
func (f *fakeGCS3Bucket) has(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[key]
	return ok
}

// count reports how many objects are stored.
func (f *fakeGCS3Bucket) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objects)
}

// handle implements the GET/DELETE/PUT subset the command uses.
func (f *fakeGCS3Bucket) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, ok := strings.Cut(raw, "/")
	if !ok || bucket != f.bucket {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		content, exists := f.objects[key]
		if !exists {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(content)
	case http.MethodDelete:
		f.deletes++
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPut:
		content, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.objects[key] = content
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// setS3CLIEnv switches the command environment to the S3 backend and clears the
// local directory (the two are mutually exclusive in this configuration).
func setS3CLIEnv(t *testing.T, fake *fakeGCS3Bucket) {
	t.Helper()
	t.Setenv("AEGIS_ARTIFACT_STORAGE", "s3")
	t.Setenv("AEGIS_ARTIFACT_S3_ENDPOINT", fake.server.URL)
	t.Setenv("AEGIS_ARTIFACT_S3_BUCKET", fake.bucket)
	t.Setenv("AEGIS_ARTIFACT_S3_ACCESS_KEY", "fake-access-key")
	t.Setenv("AEGIS_ARTIFACT_S3_SECRET_KEY", "fake-secret-key")
	t.Setenv("AEGIS_ARTIFACT_DIR", "")
}

// TestRunS3BackendApplyAndOrphanRejection proves the CLI works end to end against
// an S3-compatible bucket: the dry run reports without deleting, -apply deletes
// the old object and row, and -prune-orphans is refused with a pointer to the
// bucket lifecycle policy because an object store has no directory tree to walk.
func TestRunS3BackendApplyAndOrphanRejection(t *testing.T) {
	db, root := cliTestEnv(t)
	fake := newFakeGCS3Bucket(t, "aegis-artifacts")
	now := time.Now()
	oldBuild, oldArtifact, oldKey := seedCLIArtifact(t, db, root, now.Add(-40*24*time.Hour).Unix(), "")
	_ = oldBuild
	fake.seed(oldKey, []byte("artifact bytes"))
	_, newArtifact, newKey := seedCLIArtifact(t, db, root, now.Unix(), "")
	fake.seed(newKey, []byte("artifact bytes"))
	setS3CLIEnv(t, fake)

	// -prune-orphans is local-only and must fail before any row or object moves.
	_, _, err := captureRun(t, func() error {
		return run([]string{"-retention-days", "30", "-apply", "-prune-orphans"})
	})
	if err == nil || !strings.Contains(err.Error(), "lifecycle") || !strings.Contains(err.Error(), "local") {
		t.Fatalf("s3 prune-orphans error = %v", err)
	}
	if fake.deletes != 0 || fake.count() != 2 || artifactRowCount(t, db) != 2 {
		t.Fatalf("rejected prune touched state: deletes=%d objects=%d rows=%d", fake.deletes, fake.count(), artifactRowCount(t, db))
	}

	// Dry run: reports the S3 backend and deletes nothing.
	stdout, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "storage=s3") || !strings.Contains(stdout, "would_delete_rows=1") || strings.Contains(stdout, "storage=local") {
		t.Fatalf("s3 dry-run output = %q", stdout)
	}
	if fake.deletes != 0 || fake.count() != 2 || artifactRowCount(t, db) != 2 {
		t.Fatalf("s3 dry run changed state: deletes=%d objects=%d rows=%d", fake.deletes, fake.count(), artifactRowCount(t, db))
	}

	// Apply: the old object and row are deleted, the fresh pair stays.
	stdout, _, err = captureRun(t, func() error { return run([]string{"-retention-days", "30", "-apply"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "storage=s3") || !strings.Contains(stdout, "deleted_rows=1") {
		t.Fatalf("s3 apply output = %q", stdout)
	}
	if fake.has(oldKey) {
		t.Fatal("apply kept the old S3 object")
	}
	if !fake.has(newKey) {
		t.Fatal("apply deleted the fresh S3 object")
	}
	var oldRows, newRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, oldArtifact).Scan(&oldRows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, newArtifact).Scan(&newRows); err != nil {
		t.Fatal(err)
	}
	if oldRows != 0 || newRows != 1 {
		t.Fatalf("s3 apply rows old=%d new=%d", oldRows, newRows)
	}
}

// TestRunS3ConfigValidation covers the fail-closed configuration matrix of the
// maintenance command: the backend switch and its variables are validated before
// any object is touched, a local directory is rejected in s3 mode, credentials
// are never echoed, and a corrupt storage key is still reported as a failure.
func TestRunS3ConfigValidation(t *testing.T) {
	db, root := cliTestEnv(t)
	fake := newFakeGCS3Bucket(t, "aegis-artifacts")
	seedCLIArtifact(t, db, root, time.Now().Add(-40*24*time.Hour).Unix(), "")
	setS3CLIEnv(t, fake)
	_ = db

	// An invalid mode fails before anything else.
	t.Setenv("AEGIS_ARTIFACT_STORAGE", "minio")
	if _, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30"}) }); err == nil {
		t.Fatal("invalid storage mode accepted")
	}
	setS3CLIEnv(t, fake)

	// A stale local directory in s3 mode fails closed.
	t.Setenv("AEGIS_ARTIFACT_DIR", t.TempDir())
	if _, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30"}) }); err == nil || !strings.Contains(err.Error(), "AEGIS_ARTIFACT_DIR") {
		t.Fatalf("local directory in s3 mode error = %v", err)
	}
	setS3CLIEnv(t, fake)

	// Missing required values fail closed and never echo the secret.
	for _, tc := range []struct{ key, value, want string }{
		{"AEGIS_ARTIFACT_S3_ENDPOINT", "", "AEGIS_ARTIFACT_S3_ENDPOINT"},
		{"AEGIS_ARTIFACT_S3_BUCKET", "", "AEGIS_ARTIFACT_S3_BUCKET"},
		{"AEGIS_ARTIFACT_S3_ACCESS_KEY", "", "AEGIS_ARTIFACT_S3_ACCESS_KEY"},
		{"AEGIS_ARTIFACT_S3_SECRET_KEY", "", "AEGIS_ARTIFACT_S3_SECRET_KEY"},
		{"AEGIS_ARTIFACT_S3_BUCKET", "Bad_Bucket", "AEGIS_ARTIFACT_S3_BUCKET"},
	} {
		setS3CLIEnv(t, fake)
		t.Setenv(tc.key, tc.value)
		_, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30"}) })
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s=%q error = %v", tc.key, tc.value, err)
		}
		if tc.key == "AEGIS_ARTIFACT_S3_SECRET_KEY" && strings.Contains(err.Error(), "fake-secret-key") {
			t.Fatalf("configuration error echoes the secret: %v", err)
		}
	}
	// Local mode rejects S3 variables instead of ignoring them.
	t.Setenv("AEGIS_ARTIFACT_STORAGE", "local")
	t.Setenv("AEGIS_ARTIFACT_DIR", root)
	if _, _, err := captureRun(t, func() error { return run([]string{"-retention-days", "30"}) }); err == nil || !strings.Contains(err.Error(), "AEGIS_ARTIFACT_S3_") {
		t.Fatalf("s3 variable in local mode error = %v", err)
	}
}

// TestRunS3FailureRowKeepsObject proves a corrupt storage key is a counted
// failure (non-zero exit, row kept) and never reaches the bucket.
func TestRunS3FailureRowKeepsObject(t *testing.T) {
	db, root := cliTestEnv(t)
	fake := newFakeGCS3Bucket(t, "aegis-artifacts")
	setS3CLIEnv(t, fake)
	_, _, _ = seedCLIArtifact(t, db, root, time.Now().Add(-40*24*time.Hour).Unix(), "../escape.txt")
	_, stderr, err := captureRun(t, func() error {
		return run([]string{"-retention-days", "30", "-apply"})
	})
	if err == nil || !strings.Contains(err.Error(), "could not be processed") {
		t.Fatalf("failing s3 pass error = %v (stderr=%q)", err, stderr)
	}
	if artifactRowCount(t, db) != 1 {
		t.Fatalf("failing row deleted: %d", artifactRowCount(t, db))
	}
	if fake.deletes != 0 {
		t.Fatalf("invalid key produced %d S3 deletes", fake.deletes)
	}
}
