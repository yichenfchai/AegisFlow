package main

import (
	"context"
	"database/sql"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
