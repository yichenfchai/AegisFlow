package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/deployments"
)

// TestDeploymentArtifactHTTPContract covers the HTTP contract of the deployment
// artifact association (batch H4): creation with an optional artifactId derives
// the buildId snapshot, the deployment JSON always carries artifact (null when
// absent), every invalid reference is 400 validation_failed, rollback inherits
// the source artifact snapshot, and an artifact row cleanup keeps the historical
// snapshot readable with an empty id. No storage key or file path ever leaks.
func TestDeploymentArtifactHTTPContract(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	h, _, _, db := deploymentTestServerWithDB(t, nil, deployments.Options{ApprovalEnvironments: []string{}})
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")

	w := request(h, "POST", "/api/v1/projects", `{"name":"deploy-artifact-http"}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("create project: %d %s", w.Code, w.Body.String())
	}
	var project struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &project); err != nil || project.Data.ID == "" {
		t.Fatalf("project payload: %s", w.Body.String())
	}
	projectID := project.Data.ID
	w = request(h, "POST", "/api/v1/deployment-targets", `{"name":"artifact-http-target","endpoint":"`+upstream.URL+`"}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("create target: %d %s", w.Code, w.Body.String())
	}
	var target struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &target); err != nil || target.Data.ID == "" {
		t.Fatalf("target payload: %s", w.Body.String())
	}
	targetID := target.Data.ID

	// Seed a succeeded build with one artifact (the build pipeline itself is
	// covered by the builds package; this test drives the deployment routes).
	const buildID = "artifact-http-build-0001"
	const artifactID = "artifact-http-artifact-01"
	sha := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	if _, err := db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,command,created_at)
	 VALUES($1,(SELECT tenant_id FROM projects WHERE id=$2),$2,1,'succeeded','echo artifact',100)`, buildID, projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,'report.txt','out/report.txt',15,$3,'internal-storage-key',$4)`, artifactID, buildID, sha, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	const otherBuildID = "artifact-http-build-0002"
	const otherArtifactID = "artifact-http-artifact-02"
	if _, err := db.Exec(`INSERT INTO builds(id,tenant_id,project_id,build_number,status,command,created_at)
	 VALUES($1,(SELECT tenant_id FROM projects WHERE id=$2),$2,2,'succeeded','echo other',100)`, otherBuildID, projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
	 VALUES($1,$2,'other.txt','out/other.txt',3,$3,'internal-storage-key-2',$4)`, otherArtifactID, otherBuildID, sha, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	// Creation with artifactId only adopts the artifact's build as the buildId
	// snapshot and records the metadata snapshot.
	w = request(h, "POST", "/api/v1/projects/"+projectID+"/deployments",
		`{"targetId":"`+targetID+`","version":"v1.0.0","artifactId":"`+artifactID+`"}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("create with artifact: %d %s", w.Code, w.Body.String())
	}
	created := parseDeployment(t, w)
	if created.BuildID != buildID {
		t.Fatalf("derived buildId = %q, want %q", created.BuildID, buildID)
	}
	wantArtifact := deployments.DeploymentArtifact{ID: artifactID, Name: "report.txt", Path: "out/report.txt", Size: 15, SHA256: sha}
	if created.Artifact == nil || *created.Artifact != wantArtifact {
		t.Fatalf("created deployment artifact = %+v, want %+v", created.Artifact, wantArtifact)
	}
	if body := w.Body.String(); strings.Contains(body, "storage_key") || strings.Contains(body, "internal-storage-key") {
		t.Fatalf("deployment response leaked the artifact storage key: %s", body)
	}

	// A deployment without an artifact serializes artifact: null.
	w = request(h, "POST", "/api/v1/projects/"+projectID+"/deployments",
		`{"targetId":"`+targetID+`","version":"v1.0.1"}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("create without artifact: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"artifact":null`) {
		t.Fatalf("artifact field missing/null contract: %s", w.Body.String())
	}

	// Invalid artifact references are 400 validation_failed: mismatched buildId,
	// another build's artifact paired with a wrong buildId, unknown artifact,
	// malformed id.
	for _, body := range []string{
		`{"targetId":"` + targetID + `","version":"v2","artifactId":"` + artifactID + `","buildId":"` + otherBuildID + `"}`,
		`{"targetId":"` + targetID + `","version":"v2","artifactId":"missing-0000000000000001"}`,
		`{"targetId":"` + targetID + `","version":"v2","artifactId":"short"}`,
	} {
		if w = request(h, "POST", "/api/v1/projects/"+projectID+"/deployments", body, adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
			t.Fatalf("invalid artifact reference %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	// A missing project stays 404 regardless of the artifact id.
	if w = request(h, "POST", "/api/v1/projects/missing-0000000000000001/deployments",
		`{"targetId":"`+targetID+`","version":"v2","artifactId":"`+artifactID+`"}`, adminToken); w.Code != 404 {
		t.Fatalf("missing project: %d %s", w.Code, w.Body.String())
	}

	// Detail and list return the artifact snapshot.
	w = request(h, "GET", "/api/v1/deployments/"+created.ID, "", adminToken)
	if w.Code != 200 {
		t.Fatalf("get deployment: %d %s", w.Code, w.Body.String())
	}
	if got := parseDeployment(t, w); got.Artifact == nil || *got.Artifact != wantArtifact {
		t.Fatalf("detail artifact = %+v", got.Artifact)
	}
	w = request(h, "GET", "/api/v1/deployments?projectId="+projectID, "", adminToken)
	if w.Code != 200 {
		t.Fatalf("list deployments: %d %s", w.Code, w.Body.String())
	}
	var page struct {
		Data struct {
			Items []deployments.Deployment `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("list payload: %s", w.Body.String())
	}
	listed := false
	for _, item := range page.Data.Items {
		if item.ID == created.ID && item.Artifact != nil && *item.Artifact == wantArtifact {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("created deployment artifact not listed: %s", w.Body.String())
	}

	// Rollback inherits the source artifact snapshot. The source becomes failed
	// and an earlier succeeded deployment exists (the first create above).
	if _, err := db.Exec(`UPDATE deployments SET status='succeeded' WHERE id=$1`, created.ID); err != nil {
		t.Fatal(err)
	}
	w = request(h, "POST", "/api/v1/projects/"+projectID+"/deployments",
		`{"targetId":"`+targetID+`","version":"v2.0.0","artifactId":"`+otherArtifactID+`"}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("create rollback source: %d %s", w.Code, w.Body.String())
	}
	source := parseDeployment(t, w)
	if _, err := db.Exec(`UPDATE deployments SET status='failed' WHERE id=$1`, source.ID); err != nil {
		t.Fatal(err)
	}
	w = request(h, "POST", "/api/v1/deployments/"+source.ID+"/rollback", `{}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("rollback: %d %s", w.Code, w.Body.String())
	}
	rollback := parseDeployment(t, w)
	if rollback.Version != "v1.0.0" || rollback.RollbackOf != source.ID {
		t.Fatalf("rollback = %+v", rollback)
	}
	if rollback.Artifact == nil || rollback.Artifact.ID != otherArtifactID || rollback.Artifact.Name != "other.txt" {
		t.Fatalf("rollback artifact = %+v", rollback.Artifact)
	}

	// Cleaning the upstream artifact rows (here by deleting the build) keeps the
	// historical snapshot readable while the live id becomes empty.
	if _, err := db.Exec(`DELETE FROM builds WHERE id=$1`, otherBuildID); err != nil {
		t.Fatal(err)
	}
	w = request(h, "GET", "/api/v1/deployments/"+source.ID, "", adminToken)
	if w.Code != 200 {
		t.Fatalf("get cleaned deployment: %d %s", w.Code, w.Body.String())
	}
	cleaned := parseDeployment(t, w)
	if cleaned.Artifact == nil || cleaned.Artifact.ID != "" || cleaned.Artifact.Name != "other.txt" || cleaned.Artifact.Path != "out/other.txt" {
		t.Fatalf("cleaned artifact = %+v", cleaned.Artifact)
	}
}
