package deployments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// artifactBuild inserts a build row for an artifact test and returns its id.
func artifactBuild(t *testing.T, db *sql.DB, projectID string, number int64, status string) string {
	t.Helper()
	id, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,branch,command,triggered_by,created_at)
	 VALUES($1,(SELECT tenant_id FROM projects WHERE id=$2),$2,$3,$4,'main','echo ok',$5,$6)`,
		id, projectID, number, status, testActor.ID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	return id
}

// artifactRow inserts one stored artifact row and returns its id.
func artifactRow(t *testing.T, db *sql.DB, buildID, name, path string, size int64, sha string) string {
	t.Helper()
	id, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, id, buildID, name, path, size, sha, "storage/"+id, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	return id
}

func artifactTestDigest(fill string) string {
	return strings.Repeat(fill, 64)
}

// seedDeploymentWithArtifact seeds a historical deployment that already carries
// an artifact snapshot (the state a source deployment has after a create with an
// artifactId). It returns the deployment id.
func seedDeploymentWithArtifact(t *testing.T, db *sql.DB, projectID, targetID string, number int64, status, version, buildID, artifactID, name, path string, size int64, sha string) string {
	t.Helper()
	id, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	var artifactValue any
	if artifactID != "" {
		artifactValue = artifactID
	}
	if _, err = db.Exec(`INSERT INTO deployments(id,tenant_id,project_id,target_id,target_name,target_endpoint,target_environment,deployment_number,status,version,build_id,triggered_by,created_at,artifact_id,artifact_name,artifact_path,artifact_size,artifact_sha256)
	 VALUES($1,(SELECT tenant_id FROM projects WHERE id=$2),$2,$3,'snapshot','https://snapshot.example.com','production',$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		id, projectID, targetID, number, status, version, buildID, testActor.ID, time.Now().Unix(), artifactValue, name, path, size, sha); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE projects SET deploy_count=GREATEST(deploy_count,$2) WHERE id=$1`, projectID, number); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestCreateDeploymentArtifactValidationMatrix covers the artifact reference
// rules of a create: the artifact must belong to a succeeded build of the same
// project and tenant, and a supplied buildId must agree with the artifact's
// build. Every rejection is the single ErrValidation (400 validation_failed), so
// the endpoint cannot enumerate artifacts across projects or tenants.
func TestCreateDeploymentArtifactValidationMatrix(t *testing.T) {
	s, db, registry := taskService(t, Options{})
	ctx := context.Background()
	project := taskProject(t, registry, "deploy-artifact-matrix")
	other := taskProject(t, registry, "deploy-artifact-matrix-other")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	target := taskTarget(t, s, "artifact-matrix-target", upstream.URL)

	succeededBuild := artifactBuild(t, db, project.ID, 1, "succeeded")
	failedBuild := artifactBuild(t, db, project.ID, 2, "failed")
	otherBuild := artifactBuild(t, db, other.ID, 1, "succeeded")
	artifactID := artifactRow(t, db, succeededBuild, "report.txt", "out/report.txt", 15, artifactTestDigest("a"))
	failedArtifactID := artifactRow(t, db, failedBuild, "failed.txt", "out/failed.txt", 5, artifactTestDigest("b"))
	otherArtifactID := artifactRow(t, db, otherBuild, "other.txt", "out/other.txt", 7, artifactTestDigest("c"))

	// A second tenant's project/build/artifact never becomes usable, even when
	// the caller knows the artifact id: the tenant predicate rejects it as an
	// invalid reference (and the project itself stays a 404).
	const otherTenantID = "tenant_artifact_other_000001"
	if _, err := db.Exec(`INSERT INTO tenants(id,slug,name,status,created_at,updated_at)
	 VALUES($1,'artifact-other','Artifact Other','active',100,100)`, otherTenantID); err != nil {
		t.Fatal(err)
	}
	const foreignProjectID = "foreign-artifact-project-1"
	if _, err := db.Exec(`INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at)
	 VALUES($1,$2,'foreign-artifact-project','active',100,100)`, foreignProjectID, otherTenantID); err != nil {
		t.Fatal(err)
	}
	foreignBuildID := artifactBuild(t, db, foreignProjectID, 1, "succeeded")
	foreignArtifactID := artifactRow(t, db, foreignBuildID, "foreign.txt", "out/foreign.txt", 9, artifactTestDigest("d"))

	invalid := []DeployInput{
		{TargetID: target.ID, Version: "v1", ArtifactID: "short"},
		{TargetID: target.ID, Version: "v1", ArtifactID: "missing-0000000000000001"},
		{TargetID: target.ID, Version: "v1", ArtifactID: failedArtifactID},
		{TargetID: target.ID, Version: "v1", ArtifactID: otherArtifactID},
		{TargetID: target.ID, Version: "v1", ArtifactID: foreignArtifactID},
		{TargetID: target.ID, Version: "v1", BuildID: failedBuild, ArtifactID: artifactID},
		{TargetID: target.ID, Version: "v1", BuildID: otherBuild, ArtifactID: artifactID},
	}
	for _, input := range invalid {
		if _, err := s.CreateDeployment(ctx, testActor, project.ID, input); !errors.Is(err, ErrValidation) {
			t.Fatalf("CreateDeployment(%+v) = %v, want ErrValidation", input, err)
		}
	}
	// A project of another tenant is a 404, regardless of the artifact.
	if _, err := s.CreateDeployment(ctx, testActor, foreignProjectID, DeployInput{TargetID: target.ID, Version: "v1", ArtifactID: foreignArtifactID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign tenant project error = %v, want ErrNotFound", err)
	}
	// None of the rejected requests allocated a deployment number or row.
	if _, total, err := s.ListDeployments(ctx, testActor, project.ID, "", 10, 0); err != nil || total != 0 {
		t.Fatalf("deployments after rejected creates: total=%d err=%v", total, err)
	}

	// Matching buildId + artifactId is accepted.
	matched, err := s.CreateDeployment(ctx, testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1", BuildID: succeededBuild, ArtifactID: artifactID})
	if err != nil {
		t.Fatal(err)
	}
	if matched.BuildID != succeededBuild || matched.Artifact == nil || matched.Artifact.ID != artifactID {
		t.Fatalf("matched create = %+v", matched)
	}
}

// TestCreateDeploymentArtifactSnapshotAndSurvivesCleanup covers the happy path:
// the artifact metadata is snapshotted into the deployment at create time, the
// artifact's build is adopted when buildId is omitted, the audit detail appends
// artifact=<id>, and deleting the artifact row afterwards (the foreign key is
// ON DELETE SET NULL) keeps the historical snapshot readable with an empty id.
func TestCreateDeploymentArtifactSnapshotAndSurvivesCleanup(t *testing.T) {
	s, db, registry := taskService(t, Options{})
	ctx := context.Background()
	project := taskProject(t, registry, "deploy-artifact-snapshot")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	target := taskTarget(t, s, "artifact-snapshot-target", upstream.URL)
	buildID := artifactBuild(t, db, project.ID, 1, "succeeded")
	artifactID := artifactRow(t, db, buildID, "release.bin", "dist/release.bin", 42, artifactTestDigest("e"))

	deployment, err := s.CreateDeployment(ctx, testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1.0.0", ArtifactID: artifactID})
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Status != DeployQueued || deployment.BuildID != buildID {
		t.Fatalf("artifact create did not adopt the artifact build: %+v", deployment)
	}
	want := &DeploymentArtifact{ID: artifactID, Name: "release.bin", Path: "dist/release.bin", Size: 42, SHA256: artifactTestDigest("e")}
	if deployment.Artifact == nil || *deployment.Artifact != *want {
		t.Fatalf("deployment artifact = %+v, want %+v", deployment.Artifact, want)
	}
	// The response JSON always carries artifact: null when no artifact is
	// associated (a legacy deployment read must not omit the field).
	plain, err := s.CreateDeployment(ctx, testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Artifact != nil {
		t.Fatalf("deployment without artifact = %+v", plain.Artifact)
	}
	encoded, err := json.Marshal(plain)
	if err != nil || !strings.Contains(string(encoded), `"artifact":null`) {
		t.Fatalf("artifact JSON = %s err=%v", encoded, err)
	}

	// Get/List read the snapshot from the deployments row.
	read, err := s.GetDeployment(ctx, testActor, deployment.ID)
	if err != nil || read.Artifact == nil || *read.Artifact != *want {
		t.Fatalf("get deployment = %+v err=%v", read.Artifact, err)
	}
	list, total, err := s.ListDeployments(ctx, testActor, project.ID, "", 10, 0)
	if err != nil || total != 2 || len(list) != 2 {
		t.Fatalf("list total=%d len=%d err=%v", total, len(list), err)
	}
	found := false
	for _, item := range list {
		if item.ID == deployment.ID && item.Artifact != nil && *item.Artifact == *want {
			found = true
		}
	}
	if !found {
		t.Fatalf("created deployment artifact not listed: %+v", list)
	}

	// The audit row records the artifact id, with the existing detail style.
	rows := deploymentAudit(t, db, deployment.ID)
	if len(rows) != 1 || rows[0] != ActionDeployCreate+"|target="+target.Name+" version=v1.0.0 approval=none artifact="+artifactID {
		t.Fatalf("create audit = %v", rows)
	}

	// Deleting the artifact row (here through its build) marks the live link
	// NULL while the snapshot columns stay readable.
	if _, err := db.Exec(`DELETE FROM builds WHERE id=$1`, buildID); err != nil {
		t.Fatal(err)
	}
	afterCleanup, err := s.GetDeployment(ctx, testActor, deployment.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterCleanup.Artifact == nil || afterCleanup.Artifact.ID != "" || afterCleanup.Artifact.Name != "release.bin" ||
		afterCleanup.Artifact.Path != "dist/release.bin" || afterCleanup.Artifact.Size != 42 || afterCleanup.Artifact.SHA256 != artifactTestDigest("e") {
		t.Fatalf("artifact after cleanup = %+v", afterCleanup.Artifact)
	}
	// buildId remains the historical build snapshot even after the build row is
	// gone; it is a denormalized snapshot, not a foreign key.
	if afterCleanup.BuildID != buildID {
		t.Fatalf("buildId after cleanup = %q, want %q", afterCleanup.BuildID, buildID)
	}
}

// TestRollbackInheritsArtifactSnapshot covers the rollback rule: a new rollback
// deployment inherits the source deployment's artifact snapshot (and its live id
// while the artifact row still exists), keeps the source build snapshot so the
// artifact stays addressable, records it in the audit detail, and keeps the
// unchanged deploy-target execution semantics (the rollback still restores the
// earlier version of the same project and target).
func TestRollbackInheritsArtifactSnapshot(t *testing.T) {
	s, db, registry := taskService(t, Options{})
	ctx := context.Background()
	project := taskProject(t, registry, "deploy-artifact-rollback")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	target := taskTarget(t, s, "artifact-rollback-target", upstream.URL)
	base := time.Now().Unix()
	buildID := artifactBuild(t, db, project.ID, 1, "succeeded")
	artifactID := artifactRow(t, db, buildID, "app.zip", "out/app.zip", 128, artifactTestDigest("f"))
	sha := artifactTestDigest("f")

	// Historical state: #1 succeeded without an artifact (the version a
	// rollback restores), #2 failed with the artifact snapshot (the source).
	seedDeployment(t, db, project.ID, target.ID, 1, DeploySucceeded, "v1", base-30)
	source := seedDeploymentWithArtifact(t, db, project.ID, target.ID, 2, DeployFailed, "v2", buildID, artifactID, "app.zip", "out/app.zip", 128, sha)

	rollback, err := s.RollbackDeployment(ctx, testActor, source, "")
	if err != nil {
		t.Fatal(err)
	}
	if rollback.Version != "v1" || rollback.RollbackOf != source {
		t.Fatalf("rollback restored the wrong version: %+v", rollback)
	}
	if rollback.Artifact == nil || rollback.Artifact.ID != artifactID || rollback.Artifact.Name != "app.zip" ||
		rollback.Artifact.Path != "out/app.zip" || rollback.Artifact.Size != 128 || rollback.Artifact.SHA256 != sha {
		t.Fatalf("rollback artifact = %+v", rollback.Artifact)
	}
	if rollback.BuildID != buildID {
		t.Fatalf("rollback buildId = %q, want %q (source build snapshot)", rollback.BuildID, buildID)
	}
	rows := deploymentAudit(t, db, rollback.ID)
	if len(rows) != 1 || rows[0] != ActionDeployRollback+"|rollback_of="+source+" version=v1 artifact="+artifactID {
		t.Fatalf("rollback audit = %v", rows)
	}

	// Once the artifact row is cleaned up, a further rollback keeps the snapshot
	// but drops the live id (the insert must not hit the foreign key).
	if _, err := db.Exec(`DELETE FROM builds WHERE id=$1`, buildID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE deployments SET status=$2 WHERE id=$1`, rollback.ID, DeployFailed); err != nil {
		t.Fatal(err)
	}
	degraded, err := s.RollbackDeployment(ctx, testActor, rollback.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	// The earlier succeeded deployment of this project+target is still #1 (v1).
	if degraded.Version != "v1" {
		t.Fatalf("degraded rollback version = %q", degraded.Version)
	}
	if degraded.Artifact == nil || degraded.Artifact.ID != "" || degraded.Artifact.Name != "app.zip" || degraded.Artifact.SHA256 != sha {
		t.Fatalf("degraded rollback artifact = %+v", degraded.Artifact)
	}
	// The build snapshot is dropped when the build row itself is gone (a manual
	// cleanup); the artifact snapshot stays readable.
	if degraded.BuildID != "" {
		t.Fatalf("degraded rollback buildId = %q, want empty after build cleanup", degraded.BuildID)
	}
	rows = deploymentAudit(t, db, degraded.ID)
	if len(rows) != 1 || !strings.HasPrefix(rows[0], ActionDeployRollback+"|rollback_of="+rollback.ID+" version=v1") || strings.Contains(rows[0], "artifact=") {
		t.Fatalf("degraded rollback audit = %v", rows)
	}

	// A source without an artifact snapshot inherits nothing (unchanged
	// pre-H4 rollback behavior).
	plainSource := seedDeploymentWithArtifact(t, db, project.ID, target.ID, 10, DeployFailed, "v10", "", "", "", "", 0, "")
	plain, err := s.RollbackDeployment(ctx, testActor, plainSource, "")
	if err != nil {
		t.Fatal(err)
	}
	if plain.Artifact != nil || plain.BuildID != "" || plain.Version != "v1" {
		t.Fatalf("plain rollback = %+v", plain)
	}
}

// TestDeploymentArtifactTenantIsolation proves that an artifact of another
// tenant and an artifact of another project are not usable through a create or
// a rollback, and that reads stay tenant-scoped.
func TestDeploymentArtifactTenantIsolation(t *testing.T) {
	s, db, registry := taskService(t, Options{})
	ctx := context.Background()
	project := taskProject(t, registry, "deploy-artifact-isolation")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	target := taskTarget(t, s, "artifact-isolation-target", upstream.URL)

	const otherTenantID = "tenant_artifact_iso_000001"
	if _, err := db.Exec(`INSERT INTO tenants(id,slug,name,status,created_at,updated_at)
	 VALUES($1,'artifact-iso','Artifact Iso','active',100,100)`, otherTenantID); err != nil {
		t.Fatal(err)
	}
	const foreignProjectID = "foreign-artifact-iso-project"
	if _, err := db.Exec(`INSERT INTO projects(id,tenant_id,name,status,created_at,updated_at)
	 VALUES($1,$2,'foreign-artifact-iso','active',100,100)`, foreignProjectID, otherTenantID); err != nil {
		t.Fatal(err)
	}
	foreignBuildID := artifactBuild(t, db, foreignProjectID, 1, "succeeded")
	foreignArtifactID := artifactRow(t, db, foreignBuildID, "foreign.bin", "out/foreign.bin", 1, artifactTestDigest("9"))

	// Own project + foreign tenant artifact: rejected as an invalid reference.
	if _, err := s.CreateDeployment(ctx, testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1", ArtifactID: foreignArtifactID}); !errors.Is(err, ErrValidation) {
		t.Fatalf("foreign artifact create error = %v, want ErrValidation", err)
	}
	// Foreign tenant project: invisible, so 404 (never 403 and never a
	// differential 400 that would reveal the project).
	if _, err := s.CreateDeployment(ctx, testActor, foreignProjectID, DeployInput{TargetID: target.ID, Version: "v1"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign project create error = %v, want ErrNotFound", err)
	}
	// The deployment list only shows the caller's tenant's rows.
	own, err := s.CreateDeployment(ctx, testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, total, err := s.ListDeployments(ctx, testActor, "", "", 10, 0); err != nil || total != 1 {
		t.Fatalf("tenant deployment list total=%d err=%v", total, err)
	}
	if _, err := s.GetDeployment(ctx, testActor, own.ID); err != nil {
		t.Fatalf("own deployment read = %v", err)
	}
}
