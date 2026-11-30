package builds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// gcTestEnv opens a disposable PostgreSQL schema migrated to the current version
// plus one temporary artifact root. The returned service is only used for its
// project registry and database handle; the GC engine itself takes a *sql.DB.
func gcTestEnv(t *testing.T) (*Service, string) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	s := New(db, registry)
	return s, t.TempDir()
}

// seedStoredArtifact creates one project, one succeeded build, one artifact row
// and the corresponding stored file. createdAt is the artifact row's retention
// timestamp; the returned ids are real server-generated ids.
func seedStoredArtifact(t *testing.T, s *Service, root, content string, createdAt int64) (buildID, artifactID string) {
	t.Helper()
	seed, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.projects.Create(context.Background(), testActor, projects.Input{
		Name:         "gc-" + seed[:12],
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
	storageKey := path.Join(buildID, "file-"+seed[:8]+".txt")
	writeStoredFile(t, root, storageKey, content)
	sum := sha256.Sum256([]byte(content))
	if _, err = s.db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		artifactID, buildID, "file-"+seed[:8]+".txt", "out/file.txt", int64(len(content)), hex.EncodeToString(sum[:]), storageKey, createdAt); err != nil {
		t.Fatal(err)
	}
	return buildID, artifactID
}

// writeStoredFile writes one artifact file inside the storage root.
func writeStoredFile(t *testing.T, root, storageKey, content string) string {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(storageKey))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

// seedReferencedDeployment links one artifact row to a succeeded deployment the
// way a real deployment creation does (live artifact_id plus the metadata
// snapshot), and returns the deployment id so the test can inspect the foreign
// key behavior after a GC pass.
func seedReferencedDeployment(t *testing.T, s *Service, artifactID, buildID, name string, size int64, sha string) string {
	t.Helper()
	seed, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	targetID, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	var projectID, tenantID string
	if err = s.db.QueryRow(`SELECT b.project_id,p.tenant_id FROM build_artifacts a
		JOIN builds b ON b.id=a.build_id JOIN projects p ON p.id=b.project_id WHERE a.id=$1`, artifactID).
		Scan(&projectID, &tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO deployment_targets(id,tenant_id,name,kind,environment,endpoint,status,created_by,created_at,updated_at)
	 VALUES($1,$2,$3,'http','production','https://target.example.com','active',$4,$5,$5)`,
		targetID, tenantID, "target-"+seed[:12], testActor.ID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	deploymentID, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO deployments(id,tenant_id,project_id,target_id,target_name,target_endpoint,target_environment,deployment_number,status,version,build_id,triggered_by,created_at,artifact_id,artifact_name,artifact_path,artifact_size,artifact_sha256)
	 VALUES($1,$2,$3,$4,'ref-target','https://target.example.com','production',1,'succeeded','v1',$5,$6,$7,$8,$9,'out/file.txt',$10,$11)`,
		deploymentID, tenantID, projectID, targetID, buildID, testActor.ID, time.Now().Unix(), artifactID, name, size, sha); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE projects SET deploy_count=1 WHERE id=$1`, projectID); err != nil {
		t.Fatal(err)
	}
	return deploymentID
}

// countArtifacts returns the number of build_artifacts rows.
func countArtifacts(t *testing.T, s *Service) int {
	t.Helper()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// TestArtifactGCDryRunHasNoSideEffects proves the default mode only reports: old
// rows are counted, referenced rows are skipped, and nothing on disk or in the
// database changes.
func TestArtifactGCDryRunHasNoSideEffects(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	content := "old artifact bytes"
	_, oldArtifact := seedStoredArtifact(t, s, root, content, now.Add(-30*24*time.Hour).Unix())
	var storageKey string
	if err := s.db.QueryRow(`SELECT storage_key FROM build_artifacts WHERE id=$1`, oldArtifact).Scan(&storageKey); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(root, filepath.FromSlash(storageKey))
	if _, statErr := os.Stat(oldFile); statErr != nil {
		t.Fatal(statErr)
	}
	// A second old artifact is referenced by a deployment: skipped by default.
	refBuild, refArtifact := seedStoredArtifact(t, s, root, "referenced bytes", now.Add(-30*24*time.Hour).Unix())
	seedReferencedDeployment(t, s, refArtifact, refBuild, "file-referenced.txt", int64(len("referenced bytes")), strings.Repeat("a", 64))
	// A recent artifact is never considered at all.
	seedStoredArtifact(t, s, root, "fresh bytes", now.Add(-24*time.Hour).Unix())

	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 100, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Applied || report.Scanned != 2 || report.Rows != 1 || report.Files != 1 ||
		report.ReferencedSkipped != 1 || report.Failed != 0 || report.Bytes != int64(len(content)) {
		t.Fatalf("dry-run report = %+v", report)
	}
	if report.Cutoff != now.Add(-7*24*time.Hour).Unix() {
		t.Fatalf("cutoff = %d", report.Cutoff)
	}
	if countArtifacts(t, s) != 3 {
		t.Fatalf("dry run changed the database: %d rows", countArtifacts(t, s))
	}
	if _, statErr := os.Stat(oldFile); statErr != nil {
		t.Fatalf("dry run deleted the file: %v", statErr)
	}
}

// TestArtifactGCApplyDeletesOldUnreferencedOnly proves -apply removes exactly the
// old, unreferenced row and its file, keeps the referenced row/file and the
// recent row, and cleans the now-empty build directory.
func TestArtifactGCApplyDeletesOldUnreferencedOnly(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	oldBuild, oldArtifact := seedStoredArtifact(t, s, root, "old bytes", now.Add(-30*24*time.Hour).Unix())
	var oldStorageKey string
	if err := s.db.QueryRow(`SELECT storage_key FROM build_artifacts WHERE id=$1`, oldArtifact).Scan(&oldStorageKey); err != nil {
		t.Fatal(err)
	}
	refBuild, refArtifact := seedStoredArtifact(t, s, root, "referenced bytes", now.Add(-30*24*time.Hour).Unix())
	deploymentID := seedReferencedDeployment(t, s, refArtifact, refBuild, "file-referenced.txt", int64(len("referenced bytes")), strings.Repeat("a", 64))
	_, newArtifact := seedStoredArtifact(t, s, root, "fresh bytes", now.Add(-time.Hour).Unix())

	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 100, Now: now, Apply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Applied || report.Rows != 1 || report.Files != 1 || report.ReferencedSkipped != 1 ||
		report.Failed != 0 || len(report.Errors) != 0 {
		t.Fatalf("apply report = %+v", report)
	}
	var exists int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, oldArtifact).Scan(&exists); err != nil || exists != 0 {
		t.Fatalf("old artifact row still present: %d err=%v", exists, err)
	}
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(oldStorageKey))); !os.IsNotExist(statErr) {
		t.Fatalf("old artifact file still present: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, oldBuild)); !os.IsNotExist(statErr) {
		t.Fatalf("empty build directory not removed: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, refBuild)); statErr != nil {
		t.Fatalf("referenced artifact build directory removed: %v", statErr)
	}
	var refCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id IN ($1,$2)`, refArtifact, newArtifact).Scan(&refCount); err != nil {
		t.Fatal(err)
	}
	if refCount != 2 {
		t.Fatalf("referenced/recent rows changed: %d", refCount)
	}
	// The referenced deployment still downloads (the artifact file is intact):
	// its live id and snapshot are unchanged.
	var artifactID, snapshotName string
	if err := s.db.QueryRow(`SELECT COALESCE(artifact_id,''),artifact_name FROM deployments WHERE id=$1`, deploymentID).Scan(&artifactID, &snapshotName); err != nil {
		t.Fatal(err)
	}
	if artifactID != refArtifact || snapshotName != "file-referenced.txt" {
		t.Fatalf("referenced deployment changed: id=%q name=%q", artifactID, snapshotName)
	}
}

// TestArtifactGCIncludeReferencedDeletesRowButKeepsSnapshot proves the documented
// opt-in trade-off: the row and file are deleted, the deployment's artifact_id
// becomes NULL (ON DELETE SET NULL) and the snapshot columns stay readable.
func TestArtifactGCIncludeReferencedDeletesRowButKeepsSnapshot(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	buildID, artifactID := seedStoredArtifact(t, s, root, "referenced bytes", now.Add(-30*24*time.Hour).Unix())
	var storageKey, sha string
	if err := s.db.QueryRow(`SELECT storage_key,sha256 FROM build_artifacts WHERE id=$1`, artifactID).Scan(&storageKey, &sha); err != nil {
		t.Fatal(err)
	}
	deploymentID := seedReferencedDeployment(t, s, artifactID, buildID, "release.bin", int64(len("referenced bytes")), sha)

	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 100, Now: now, Apply: true, IncludeReferenced: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.ReferencedSkipped != 0 || report.Rows != 1 || report.Files != 1 {
		t.Fatalf("include-referenced report = %+v", report)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, artifactID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("referenced artifact row kept: %d err=%v", rows, err)
	}
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(storageKey))); !os.IsNotExist(statErr) {
		t.Fatalf("referenced artifact file kept: %v", statErr)
	}
	var liveID, snapshotName, snapshotSHA string
	var snapshotSize int64
	if err := s.db.QueryRow(`SELECT COALESCE(artifact_id,''),artifact_name,artifact_size,artifact_sha256
		FROM deployments WHERE id=$1`, deploymentID).Scan(&liveID, &snapshotName, &snapshotSize, &snapshotSHA); err != nil {
		t.Fatal(err)
	}
	if liveID != "" {
		t.Fatalf("deployment artifact_id = %q after ON DELETE SET NULL", liveID)
	}
	if snapshotName != "release.bin" || snapshotSize != int64(len("referenced bytes")) || snapshotSHA != sha {
		t.Fatalf("deployment snapshot rewritten: %q %d %q", snapshotName, snapshotSize, snapshotSHA)
	}
}

// TestArtifactGCMissingFileIsCleanedGracefully proves a row whose file already
// vanished is counted as missing and still removed, without failing the pass.
func TestArtifactGCMissingFileIsCleanedGracefully(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	_, artifactID := seedStoredArtifact(t, s, root, "gone bytes", now.Add(-30*24*time.Hour).Unix())
	var storageKey string
	if err := s.db.QueryRow(`SELECT storage_key FROM build_artifacts WHERE id=$1`, artifactID).Scan(&storageKey); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(storageKey))); err != nil {
		t.Fatal(err)
	}
	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 100, Now: now, Apply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.MissingFiles != 1 || report.Files != 0 || report.Rows != 1 || report.Failed != 0 {
		t.Fatalf("missing-file report = %+v", report)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, artifactID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("row with missing file kept: %d err=%v", rows, err)
	}
}

// TestArtifactGCRetentionBoundaryAndBatch pins the strict created_at < cutoff
// rule and proves keyset pagination deletes every old row across several pages.
func TestArtifactGCRetentionBoundaryAndBatch(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	cutoff := now.Add(-7 * 24 * time.Hour).Unix()
	// Exactly at the cutoff is not older than the window: kept.
	_, atCutoff := seedStoredArtifact(t, s, root, "at cutoff", cutoff)
	// One second older and several more old rows: deleted across batch pages.
	_, firstOld := seedStoredArtifact(t, s, root, "old one", cutoff-1)
	_, secondOld := seedStoredArtifact(t, s, root, "old two", cutoff-2)
	_, thirdOld := seedStoredArtifact(t, s, root, "old three", cutoff-3)

	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 2, Now: now, Apply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Scanned != 3 || report.Rows != 3 || report.Files != 3 || report.Failed != 0 {
		t.Fatalf("boundary/batch report = %+v", report)
	}
	var kept int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, atCutoff).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("row at the cutoff was deleted: %d err=%v", kept, err)
	}
	var gone int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id IN ($1,$2,$3)`, firstOld, secondOld, thirdOld).Scan(&gone); err != nil || gone != 0 {
		t.Fatalf("old rows kept: %d err=%v", gone, err)
	}
}

// TestArtifactGCPruneOrphans covers the explicit orphan pass: files without a
// row and empty directories are reported by the dry run and removed only with
// -apply, while referenced files and their non-empty directories stay.
func TestArtifactGCPruneOrphans(t *testing.T) {
	s, root := gcTestEnv(t)
	// A referenced artifact row/file (created now, so the retention pass itself
	// deletes nothing) plus orphan entries.
	_, artifactID := seedStoredArtifact(t, s, root, "kept bytes", time.Now().Unix())
	var storageKey string
	if err := s.db.QueryRow(`SELECT storage_key FROM build_artifacts WHERE id=$1`, artifactID).Scan(&storageKey); err != nil {
		t.Fatal(err)
	}
	orphanKey := path.Join("orphan-build", "orphan.txt")
	orphanPath := writeStoredFile(t, root, orphanKey, "orphan bytes")
	orphanDir := filepath.Join(root, "orphan-build", "empty-nested")
	if err := os.MkdirAll(orphanDir, 0o700); err != nil {
		t.Fatal(err)
	}
	emptyTopDir := filepath.Join(root, "empty-top")
	if err := os.MkdirAll(emptyTopDir, 0o700); err != nil {
		t.Fatal(err)
	}

	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 3650, Batch: 100, PruneOrphans: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Rows != 0 || report.OrphanFiles != 1 || report.OrphanBytes != int64(len("orphan bytes")) ||
		report.OrphanDirs != 2 || report.OrphanFilesDeleted != 0 {
		t.Fatalf("orphan dry-run report = %+v", report)
	}
	if _, statErr := os.Stat(orphanPath); statErr != nil {
		t.Fatalf("dry run removed the orphan file: %v", statErr)
	}

	report, err = GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 3650, Batch: 100, PruneOrphans: true, Apply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The two empty directories are removed, and the orphan build directory
	// becomes empty once its last file is gone and is removed in the same pass.
	if report.OrphanFilesDeleted != 1 || report.OrphanDirsDeleted != 3 || report.Failed != 0 {
		t.Fatalf("orphan apply report = %+v", report)
	}
	if _, statErr := os.Stat(orphanPath); !os.IsNotExist(statErr) {
		t.Fatalf("orphan file kept: %v", statErr)
	}
	if _, statErr := os.Stat(orphanDir); !os.IsNotExist(statErr) {
		t.Fatalf("empty nested directory kept: %v", statErr)
	}
	if _, statErr := os.Stat(emptyTopDir); !os.IsNotExist(statErr) {
		t.Fatalf("empty top directory kept: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(storageKey))); statErr != nil {
		t.Fatalf("referenced artifact file removed: %v", statErr)
	}
	if countArtifacts(t, s) != 1 {
		t.Fatalf("orphan prune changed the database rows")
	}
}

// TestArtifactGCSingleFailureContinuesAndRedactsPaths proves one bad row is
// recorded, the pass continues with the rest, and the recorded message never
// contains the host storage root.
func TestArtifactGCSingleFailureContinuesAndRedactsPaths(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	// A row with an escaping storage key fails and must be kept.
	seed, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.projects.Create(context.Background(), testActor, projects.Input{Name: "gc-bad-" + seed[:8], BuildCommand: "echo ok"})
	if err != nil {
		t.Fatal(err)
	}
	buildID, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,command,created_at)
	 VALUES($1,(SELECT tenant_id FROM projects WHERE id=$2),$2,1,'succeeded','echo ok',$3)`, buildID, project.ID, now.Add(-30*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	badArtifact, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,'bad.txt','out/bad.txt',1,$3,'../escape.txt',$4)`, badArtifact, buildID, strings.Repeat("b", 64), now.Add(-30*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	_, goodArtifact := seedStoredArtifact(t, s, root, "good bytes", now.Add(-30*24*time.Hour).Unix())

	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 100, Now: now, Apply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Failed != 1 || report.Rows != 1 || len(report.Errors) != 1 {
		t.Fatalf("failure report = %+v", report)
	}
	if strings.Contains(report.Errors[0], root) {
		t.Fatalf("error leaked the storage root: %q", report.Errors[0])
	}
	var badKept, goodGone int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, badArtifact).Scan(&badKept); err != nil || badKept != 1 {
		t.Fatalf("failed row deleted: %d err=%v", badKept, err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, goodArtifact).Scan(&goodGone); err != nil || goodGone != 0 {
		t.Fatalf("pass did not continue after a failure: %d err=%v", goodGone, err)
	}
	// The report helper redacts the host path for any error it stores.
	redacted := ArtifactGCReport{}
	redacted.recordError(fmt.Errorf("remove %s/abc: permission denied", root), root)
	if len(redacted.Errors) != 1 || strings.Contains(redacted.Errors[0], root) || !strings.Contains(redacted.Errors[0], "<artifact root>") {
		t.Fatalf("recordError did not redact: %v", redacted.Errors)
	}
}

// TestArtifactGCRejectsInvalidOptions pins the fail-closed option matrix: an
// accidental retention=0 or a missing storage mount must abort before touching
// anything.
func TestArtifactGCRejectsInvalidOptions(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name string
		opts ArtifactGCOptions
	}{
		{"retention zero", ArtifactGCOptions{Store: newLocalArtifactStore(root), Root: root, RetentionDays: 0, Now: now}},
		{"retention too large", ArtifactGCOptions{Store: newLocalArtifactStore(root), Root: root, RetentionDays: 3651, Now: now}},
		{"batch too large", ArtifactGCOptions{Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: MaxArtifactGCBatch + 1, Now: now}},
		{"missing root", ArtifactGCOptions{RetentionDays: 7, Now: now}},
		{"not a directory", ArtifactGCOptions{Store: newLocalArtifactStore(filepath.Join(root, "nope")), Root: filepath.Join(root, "nope"), RetentionDays: 7, Now: now}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := GCArtifacts(context.Background(), s.db, tc.opts); err == nil {
				t.Fatal("invalid options accepted")
			}
		})
	}
	if _, err := GCArtifacts(context.Background(), nil, ArtifactGCOptions{Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Now: now}); err == nil {
		t.Fatal("nil database accepted")
	}
}

// TestArtifactGCOpenFileRaceIsHandled proves the pass never panics when the file
// being deleted is open (a concurrent download): on POSIX the unlink succeeds and
// the row is removed; on Windows the removal fails, the row is kept and the
// failure is counted so the next run retries.
func TestArtifactGCOpenFileRaceIsHandled(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	_, artifactID := seedStoredArtifact(t, s, root, "busy bytes", now.Add(-30*24*time.Hour).Unix())
	var storageKey string
	if err := s.db.QueryRow(`SELECT storage_key FROM build_artifacts WHERE id=$1`, artifactID).Scan(&storageKey); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(filepath.Join(root, filepath.FromSlash(storageKey)))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	report, err := GCArtifacts(context.Background(), s.db, ArtifactGCOptions{
		Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 100, Now: now, Apply: true,
	})
	if err != nil {
		t.Fatalf("GC panicked or aborted on an open file: %v", err)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM build_artifacts WHERE id=$1`, artifactID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows == 0 {
		if report.Failed != 0 || report.Rows != 1 {
			t.Fatalf("deleted row report = %+v", report)
		}
		return
	}
	if report.Failed == 0 {
		t.Fatalf("row kept after a failed removal but no failure was counted: %+v", report)
	}
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(storageKey))); statErr != nil {
		t.Fatalf("failed row was deleted without its file: %v", statErr)
	}
}

// TestArtifactGCContextCancellation proves a cancelled pass stops promptly and
// reports the cancellation instead of silently finishing.
func TestArtifactGCContextCancellation(t *testing.T) {
	s, root := gcTestEnv(t)
	now := time.Unix(1_800_000_000, 0)
	seedStoredArtifact(t, s, root, "old bytes", now.Add(-30*24*time.Hour).Unix())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := GCArtifacts(ctx, s.db, ArtifactGCOptions{Store: newLocalArtifactStore(root), Root: root, RetentionDays: 7, Batch: 100, Now: now, Apply: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled pass error = %v", err)
	}
	if countArtifacts(t, s) != 1 {
		t.Fatalf("cancelled pass deleted a row")
	}
}
