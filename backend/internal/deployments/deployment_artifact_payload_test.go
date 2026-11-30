package deployments

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeArtifactLinker records the signing requests of the deployment worker and
// returns a canned URL. It stands in for internal/builds without that package's
// database/storage dependencies.
type fakeArtifactLinker struct {
	mu      sync.Mutex
	url     string
	expires int64
	ok      bool
	calls   []struct{ buildID, artifactID string }
}

func (f *fakeArtifactLinker) SignedArtifactDownload(buildID, artifactID string, now time.Time) (string, int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, struct{ buildID, artifactID string }{buildID, artifactID})
	return f.url, f.expires, f.ok
}

func (f *fakeArtifactLinker) snapshot() []struct{ buildID, artifactID string } {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]struct{ buildID, artifactID string }(nil), f.calls...)
}

// payloadRecorder captures the raw deploy request bodies of one test target.
type payloadRecorder struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (r *payloadRecorder) add(body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, append([]byte(nil), body...))
}

func (r *payloadRecorder) snapshot() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.bodies...)
}

// deployTargetWithRecorder starts an httptest target that answers 200 and records
// every request body.
func deployTargetWithRecorder(t *testing.T) (*httptest.Server, *payloadRecorder) {
	t.Helper()
	recorder := &payloadRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read deploy payload: %v", err)
		}
		recorder.add(body)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "deployed\n")
	}))
	t.Cleanup(upstream.Close)
	return upstream, recorder
}

// waitOneDeployPayload waits until the worker sent exactly one payload and
// returns its raw JSON bytes.
func waitOneDeployPayload(t *testing.T, recorder *payloadRecorder) []byte {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if bodies := recorder.snapshot(); len(bodies) > 0 {
			if len(bodies) != 1 {
				t.Fatalf("deploy payloads = %d", len(bodies))
			}
			return bodies[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the deploy payload")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// deployArtifactPayload decodes only the artifact block, keeping the raw shape
// available for the "field must be absent" assertions.
func decodeArtifactBlock(t *testing.T, body []byte) (map[string]json.RawMessage, *deployArtifact) {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode deploy payload: %v (%s)", err, body)
	}
	raw, present := envelope["artifact"]
	if !present {
		return envelope, nil
	}
	var artifact deployArtifact
	if err := json.Unmarshal(raw, &artifact); err != nil {
		t.Fatalf("decode artifact block: %v", err)
	}
	return envelope, &artifact
}

// TestDeployPayloadCarriesSignedArtifact proves a deployment with an artifact
// snapshot sends the metadata plus the signed download URL offered by the
// configured linker, and that the URL is not copied into the deployment events.
func TestDeployPayloadCarriesSignedArtifact(t *testing.T) {
	const downloadURL = "https://aegis.example.com/api/v1/artifacts/download?buildId=b&artifactId=a&expires=1800000900&signature=abc"
	linker := &fakeArtifactLinker{url: downloadURL, expires: 1_800_000_900, ok: true}
	upstream, recorder := deployTargetWithRecorder(t)
	s, db, registry := taskService(t, Options{ArtifactLinks: linker})
	project := taskProject(t, registry, "deploy-payload-artifact")
	target := taskTarget(t, s, "artifact-target", upstream.URL)
	buildID := artifactBuild(t, db, project.ID, 1, "succeeded")
	sha := artifactTestDigest("a")
	artifactID := artifactRow(t, db, buildID, "release.bin", "dist/release.bin", 42, sha)
	startDeployWorker(t, s)

	deployment, err := s.CreateDeployment(context.Background(), testActor, project.ID,
		DeployInput{TargetID: target.ID, Version: "v1.2.3", ArtifactID: artifactID})
	if err != nil {
		t.Fatal(err)
	}
	deployment = waitDeploymentStatus(t, s, deployment.ID, DeploySucceeded)
	body := waitOneDeployPayload(t, recorder)
	envelope, artifact := decodeArtifactBlock(t, body)
	if artifact == nil {
		t.Fatalf("payload has no artifact block: %s", body)
	}
	if artifact.Name != "release.bin" || artifact.Size != 42 || artifact.SHA256 != sha {
		t.Fatalf("artifact metadata = %+v", artifact)
	}
	if artifact.DownloadURL != downloadURL || artifact.ExpiresAt != 1_800_000_900 {
		t.Fatalf("signed artifact = %+v", artifact)
	}
	// The payload keeps the pre-artifact fields unchanged.
	var basic deployPayload
	if err = json.Unmarshal(body, &basic); err != nil {
		t.Fatal(err)
	}
	if basic.DeploymentID != deployment.ID || basic.Project != project.Name || basic.Version != "v1.2.3" ||
		basic.Environment != EnvironmentProduction || basic.Rollback || basic.RollbackVersion != "" {
		t.Fatalf("payload base = %+v", basic)
	}
	if _, ok := envelope["deploymentId"]; !ok {
		t.Fatalf("payload lost deploymentId: %s", body)
	}
	calls := linker.snapshot()
	if len(calls) != 1 || calls[0].buildID != buildID || calls[0].artifactID != artifactID {
		t.Fatalf("linker calls = %+v", calls)
	}
	// The signed URL is a bearer capability: it must never reach an event line.
	for _, event := range deploymentEvents(t, s, deployment.ID) {
		if strings.Contains(event.Message, downloadURL) || strings.Contains(event.Message, "signature=") {
			t.Fatalf("deployment event leaked the signed URL: %q", event.Message)
		}
	}
}

// TestDeployPayloadArtifactMetadataWhenDistributionDisabled proves that without
// a linker the artifact block carries metadata only: no URL, no expiry.
func TestDeployPayloadArtifactMetadataWhenDistributionDisabled(t *testing.T) {
	upstream, recorder := deployTargetWithRecorder(t)
	s, db, registry := taskService(t, Options{})
	project := taskProject(t, registry, "deploy-payload-metadata")
	target := taskTarget(t, s, "metadata-target", upstream.URL)
	buildID := artifactBuild(t, db, project.ID, 1, "succeeded")
	artifactID := artifactRow(t, db, buildID, "bundle.tar.gz", "dist/bundle.tar.gz", 7, artifactTestDigest("b"))
	startDeployWorker(t, s)
	if _, err := s.CreateDeployment(context.Background(), testActor, project.ID,
		DeployInput{TargetID: target.ID, Version: "v1", ArtifactID: artifactID}); err != nil {
		t.Fatal(err)
	}
	body := waitOneDeployPayload(t, recorder)
	_, artifact := decodeArtifactBlock(t, body)
	if artifact == nil {
		t.Fatalf("payload has no artifact block: %s", body)
	}
	if artifact.DownloadURL != "" || artifact.ExpiresAt != 0 {
		t.Fatalf("unsigned distribution added a URL: %+v", artifact)
	}
	if artifact.Name != "bundle.tar.gz" || artifact.Size != 7 || artifact.SHA256 != artifactTestDigest("b") {
		t.Fatalf("artifact metadata = %+v", artifact)
	}
}

// TestDeployPayloadWithoutArtifactKeepsPreviousShape proves the payload of a
// deployment without an artifact snapshot is byte-for-byte compatible with the
// pre-distribution contract: the artifact key must be absent, not null.
func TestDeployPayloadWithoutArtifactKeepsPreviousShape(t *testing.T) {
	upstream, recorder := deployTargetWithRecorder(t)
	s, _, registry := taskService(t, Options{})
	project := taskProject(t, registry, "deploy-payload-plain")
	target := taskTarget(t, s, "plain-target", upstream.URL)
	startDeployWorker(t, s)
	if _, err := s.CreateDeployment(context.Background(), testActor, project.ID,
		DeployInput{TargetID: target.ID, Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	body := waitOneDeployPayload(t, recorder)
	envelope, artifact := decodeArtifactBlock(t, body)
	if artifact != nil {
		t.Fatalf("plain deployment payload has an artifact block: %s", body)
	}
	if _, present := envelope["artifact"]; present {
		t.Fatalf("artifact key present for a plain deployment: %s", body)
	}
}

// TestDeployPayloadSkipsURLWhenLinkerDeclines covers the degraded snapshot (the
// live artifact row was cleaned up) and a linker that cannot sign: metadata is
// still sent but no URL is invented.
func TestDeployPayloadSkipsURLWhenLinkerDeclines(t *testing.T) {
	linker := &fakeArtifactLinker{ok: false}
	s, _ := testService(t)
	now := time.Unix(1_800_000_000, 0)
	payload := s.artifactPayloadFor(Deployment{
		BuildID:  "build-0000000000000001",
		Artifact: &DeploymentArtifact{ID: "artifact-0000000000000001", Name: "release.bin", Size: 9, SHA256: "abc"},
	}, now)
	if payload == nil || payload.DownloadURL != "" || payload.ExpiresAt != 0 {
		t.Fatalf("declining linker payload = %+v", payload)
	}
	s.artifactLinks = linker
	degraded := s.artifactPayloadFor(Deployment{
		BuildID:  "build-0000000000000001",
		Artifact: &DeploymentArtifact{Name: "release.bin", Size: 9, SHA256: "abc"},
	}, now)
	if degraded == nil || degraded.DownloadURL != "" || degraded.ExpiresAt != 0 {
		t.Fatalf("degraded snapshot payload = %+v", degraded)
	}
	if calls := linker.snapshot(); len(calls) != 0 {
		t.Fatalf("a snapshot without a live artifact id was signed: %+v", calls)
	}
	// A deployment without an artifact serializes without the key entirely.
	plain := s.artifactPayloadFor(Deployment{}, now)
	if plain != nil {
		t.Fatalf("plain deployment artifact payload = %+v", plain)
	}
}
