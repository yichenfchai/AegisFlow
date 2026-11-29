package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// artifactHTTPTestServer wires the real build pipeline (worker included) with or
// without artifact storage against a disposable PostgreSQL schema. The returned
// root is the artifact storage directory (only meaningful when enabled).
func artifactHTTPTestServer(t *testing.T, enabled bool) (http.Handler, *sql.DB, string) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	service := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	if err := service.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := service.Bootstrap(context.Background(), "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db).WithArtifactPathsEnabled(enabled)
	root := ""
	pipeline := builds.New(db, registry)
	if enabled {
		root = t.TempDir()
		pipeline.WithArtifacts(root, builds.DefaultArtifactMaxBytes, builds.DefaultArtifactMaxFiles)
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	workerCtx, stopWorker := context.WithCancel(context.Background())
	go pipeline.RunWorker(workerCtx, logger)
	t.Cleanup(stopWorker)
	handler := New(service, logger, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:  newTestLimiter(),
		Projects: registry,
		Builds:   pipeline,
	})
	return handler, db, root
}

// artifactProjectEnvelope is the createResponse/data shape of one project.
type artifactProjectEnvelope struct {
	Data struct {
		ID            string   `json:"id"`
		ArtifactPaths []string `json:"artifactPaths"`
	} `json:"data"`
}

type artifactBuildEnvelope struct {
	Data struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"data"`
}

type artifactListEnvelope struct {
	Data struct {
		Items []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Path        string `json:"path"`
			Size        int64  `json:"size"`
			SHA256      string `json:"sha256"`
			CreatedAt   int64  `json:"createdAt"`
			DownloadURL string `json:"downloadUrl"`
			StorageKey  string `json:"storageKey"`
		} `json:"items"`
	} `json:"data"`
}

// createArtifactProjectHTTP creates a project through the real API and returns
// its id plus the artifact paths echoed by the response.
func createArtifactProjectHTTP(t *testing.T, h http.Handler, token, name, command string, paths []string) (string, []string) {
	t.Helper()
	body := `{"name":"` + name + `","buildCommand":"` + command + `","artifactPaths":[`
	for i, path := range paths {
		if i > 0 {
			body += ","
		}
		body += `"` + path + `"`
	}
	body += `]}`
	w := request(h, "POST", "/api/v1/projects", body, token)
	if w.Code != 201 {
		t.Fatalf("create project: %d %s", w.Code, w.Body.String())
	}
	var envelope artifactProjectEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.ID == "" {
		t.Fatalf("create project payload: %s err=%v", w.Body.String(), err)
	}
	return envelope.Data.ID, envelope.Data.ArtifactPaths
}

// waitBuildHTTP polls the build detail until it reaches the wanted status.
func waitBuildHTTP(t *testing.T, h http.Handler, token, buildID, want string) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for {
		w := request(h, "GET", "/api/v1/builds/"+buildID, "", token)
		if w.Code != 200 {
			t.Fatalf("get build: %d %s", w.Code, w.Body.String())
		}
		var envelope artifactBuildEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		if envelope.Data.Status == want {
			return
		}
		if builds.Terminal(envelope.Data.Status) {
			t.Fatalf("build settled in %s, want %s", envelope.Data.Status, want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s, status=%s", want, envelope.Data.Status)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// triggerArtifactBuildHTTP enqueues one build and waits for it to succeed.
func triggerArtifactBuildHTTP(t *testing.T, h http.Handler, token, projectID string) string {
	t.Helper()
	w := request(h, "POST", "/api/v1/projects/"+projectID+"/builds", `{}`, token)
	if w.Code != 201 {
		t.Fatalf("trigger build: %d %s", w.Code, w.Body.String())
	}
	var envelope artifactBuildEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.ID == "" {
		t.Fatalf("trigger payload: %s err=%v", w.Body.String(), err)
	}
	waitBuildHTTP(t, h, token, envelope.Data.ID, "succeeded")
	return envelope.Data.ID
}

func TestBuildArtifactsHTTPListAndDownload(t *testing.T) {
	h, db, root := artifactHTTPTestServer(t, true)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")

	projectID, paths := createArtifactProjectHTTP(t, h, adminToken, "artifact-http",
		"mkdir out && echo hello-artifact> out/report.txt", []string{"out/**"})
	if len(paths) != 1 || paths[0] != "out/**" {
		t.Fatalf("artifact paths in project response = %v", paths)
	}
	buildID := triggerArtifactBuildHTTP(t, h, adminToken, projectID)

	// The list is the documented envelope; storageKey and other internals never
	// appear.
	w := request(h, "GET", "/api/v1/builds/"+buildID+"/artifacts", "", adminToken)
	if w.Code != 200 {
		t.Fatalf("list artifacts: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "storageKey") || strings.Contains(w.Body.String(), "storage_key") {
		t.Fatalf("artifact list leaked the storage key: %s", w.Body.String())
	}
	var list artifactListEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data.Items) != 1 {
		t.Fatalf("artifact items = %+v", list.Data)
	}
	item := list.Data.Items[0]
	if item.Name != "report.txt" || item.Path != "out/report.txt" {
		t.Fatalf("artifact identity = %+v", item)
	}
	if item.Size <= 0 || len(item.SHA256) != 64 || item.CreatedAt == 0 {
		t.Fatalf("artifact metadata = %+v", item)
	}
	wantDownloadURL := "/api/v1/builds/" + buildID + "/artifacts/" + item.ID
	if item.DownloadURL != wantDownloadURL {
		t.Fatalf("downloadUrl = %q, want %q", item.DownloadURL, wantDownloadURL)
	}

	// The download streams the stored bytes with the documented headers.
	w = request(h, "GET", wantDownloadURL, "", adminToken)
	if w.Code != 200 {
		t.Fatalf("download artifact: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got, want := w.Header().Get("Content-Disposition"), `attachment; filename="report.txt"`; got != want {
		t.Fatalf("Content-Disposition = %q, want %q", got, want)
	}
	if got, want := w.Header().Get("ETag"), `"`+item.SHA256+`"`; got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
	if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := w.Header().Get("Content-Length"); got != "" && got != strconv.Itoa(w.Body.Len()) {
		t.Fatalf("Content-Length = %q for %d bytes", got, w.Body.Len())
	}
	if !strings.Contains(w.Body.String(), "hello-artifact") {
		t.Fatalf("downloaded body = %q", w.Body.String())
	}

	// Unknown artifact ids and malformed ids are 404/400, never 500.
	if w = request(h, "GET", "/api/v1/builds/"+buildID+"/artifacts/AAAAAAAAAAAAAAAAAAAAAAAA", "", adminToken); w.Code != 404 {
		t.Fatalf("unknown artifact = %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", "/api/v1/builds/"+buildID+"/artifacts/short", "", adminToken); w.Code != 400 {
		t.Fatalf("invalid artifact id = %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", "/api/v1/builds/AAAAAAAAAAAAAAAAAAAAAAAA/artifacts", "", adminToken); w.Code != 404 {
		t.Fatalf("unknown build list = %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", "/api/v1/builds/"+buildID+"/artifacts", "", ""); w.Code != 401 {
		t.Fatalf("unauthenticated list = %d", w.Code)
	}

	// Visibility follows the project: after making it private, a plain member
	// without membership gets 404 for both list and download.
	createUserHTTP(t, h, adminToken, "artifact-outsider", "artifact-out-pass-1", "member")
	memberToken, _, _ := loginHTTP(t, h, "artifact-outsider", "artifact-out-pass-1")
	if w = request(h, "PATCH", "/api/v1/projects/"+projectID, `{"visibility":"private"}`, adminToken); w.Code != 200 {
		t.Fatalf("make project private: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", "/api/v1/builds/"+buildID+"/artifacts", "", memberToken); w.Code != 404 {
		t.Fatalf("invisible list = %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", wantDownloadURL, "", memberToken); w.Code != 404 {
		t.Fatalf("invisible download = %d %s", w.Code, w.Body.String())
	}

	// A stored file removed out from under its row is a 404, not a 500.
	var storageKey string
	if err := db.QueryRow(`SELECT storage_key FROM build_artifacts WHERE id=$1`, item.ID).Scan(&storageKey); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(storageKey))); err != nil {
		t.Fatal(err)
	}
	if w = request(h, "GET", wantDownloadURL, "", adminToken); w.Code != 404 {
		t.Fatalf("missing file download = %d %s", w.Code, w.Body.String())
	}
}

func TestBuildArtifactsHTTPEmptyAndValidation(t *testing.T) {
	h, _, _ := artifactHTTPTestServer(t, true)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")

	// A successful build whose globs match nothing lists an empty array and is
	// still successful.
	projectID, _ := createArtifactProjectHTTP(t, h, adminToken, "artifact-http-empty", "echo nothing-here", []string{"dist/**"})
	buildID := triggerArtifactBuildHTTP(t, h, adminToken, projectID)
	w := request(h, "GET", "/api/v1/builds/"+buildID+"/artifacts", "", adminToken)
	if w.Code != 200 {
		t.Fatalf("empty list: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Fatalf("empty artifact list = %s", w.Body.String())
	}

	// Invalid globs are rejected as validation_failed before any write.
	for _, body := range []string{
		`{"name":"bad-artifact-1","artifactPaths":["../escape"]}`,
		`{"name":"bad-artifact-2","artifactPaths":["/abs/**"]}`,
		`{"name":"bad-artifact-3","artifactPaths":["out\\report"]}`,
		`{"name":"bad-artifact-4","artifactPaths":["out/[unclosed"]}`,
	} {
		if w = request(h, "POST", "/api/v1/projects", body, adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
			t.Fatalf("invalid artifact paths %s: %d %s", body, w.Code, w.Body.String())
		}
	}

	// With artifact storage disabled, saving a non-empty list answers the
	// dedicated 400 code instead of a generic field error.
	disabled, _, _ := artifactHTTPTestServer(t, false)
	disabledToken, _, _ := loginHTTP(t, disabled, "admin", "a-strong-password")
	w = request(disabled, "POST", "/api/v1/projects",
		`{"name":"artifact-disabled-project","artifactPaths":["out/**"]}`, disabledToken)
	if w.Code != 400 || errorCode(t, w) != "artifact_paths_disabled" {
		t.Fatalf("disabled artifact storage create: %d %s", w.Code, w.Body.String())
	}
	// Clearing the list (or omitting it) is accepted while disabled.
	if w = request(disabled, "POST", "/api/v1/projects", `{"name":"artifact-disabled-plain"}`, disabledToken); w.Code != 201 {
		t.Fatalf("plain create with storage disabled: %d %s", w.Code, w.Body.String())
	}
}

// TestArtifactDownloadFilename proves the Content-Disposition file name cannot
// be broken by a hostile artifact name: only printable ASCII survives, quotes,
// separators, header delimiters and non-ASCII become '_', and the fallback and
// length cap keep the header well formed.
func TestArtifactDownloadFilename(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"report.txt", "report.txt"},
		{"a/b\\c.txt", "a_b_c.txt"},
		{"a\nb.txt", "a_b.txt"},
		{`a";b.txt`, "a__b.txt"},
		// Unicode bidirectional/format characters (Cf) are not printable ASCII,
		// so the Content-Disposition allowlist replaces them instead of letting
		// a save dialog display a reordered name.
		{"a\u202Eb.txt", "a_b.txt"},
		{"\u2066report\u2069.txt", "_report_.txt"},
		{"a\u200Eb.txt", "a_b.txt"},
		{"\u061Creport.txt", "_report.txt"},
		{"报告.txt", "__.txt"},
		{"   ", "artifact"},
		{"", "artifact"},
		{".", "artifact"},
		{"..", "artifact"},
		{strings.Repeat("x", 300), strings.Repeat("x", 100)},
	} {
		if got := artifactDownloadFilename(tc.name); got != tc.want {
			t.Fatalf("artifactDownloadFilename(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestBuildArtifactsHTTPListOrderAndCap proves the list contract's ordering and
// size bound independently of the collector: rows are inserted directly so the
// test can create more than the 100-item cap, with tied createdAt values that
// require the id tiebreaker.
func TestBuildArtifactsHTTPListOrderAndCap(t *testing.T) {
	h, db, _ := artifactHTTPTestServer(t, true)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	projectID, _ := createArtifactProjectHTTP(t, h, adminToken, "artifact-http-order", "echo no-artifacts", nil)
	buildID := triggerArtifactBuildHTTP(t, h, adminToken, projectID)

	// created_at pairs up (i/2) so the id tiebreaker decides within each pair.
	for i := 1; i <= 105; i++ {
		if _, err := db.Exec(`INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
			fmt.Sprintf("artifact-%04d", i), buildID, fmt.Sprintf("file-%04d.txt", i),
			fmt.Sprintf("out/file-%04d.txt", i), int64(i), strings.Repeat("a", 64),
			fmt.Sprintf("build/%04d", i), 1000+i/2); err != nil {
			t.Fatal(err)
		}
	}
	w := request(h, "GET", "/api/v1/builds/"+buildID+"/artifacts", "", adminToken)
	if w.Code != 200 {
		t.Fatalf("list artifacts: %d %s", w.Code, w.Body.String())
	}
	var list artifactListEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data.Items) != 100 {
		t.Fatalf("listed %d artifacts, want the 100-item cap", len(list.Data.Items))
	}
	// Oldest first: i=1 (createdAt 1000), then the i=2/i=3 pair ordered by id.
	wantFirst := []string{"artifact-0001", "artifact-0002", "artifact-0003", "artifact-0100"}
	gotFirst := []string{list.Data.Items[0].ID, list.Data.Items[1].ID, list.Data.Items[2].ID, list.Data.Items[99].ID}
	for i := range wantFirst {
		if gotFirst[i] != wantFirst[i] {
			t.Fatalf("artifact order = %v, want %v", gotFirst, wantFirst)
		}
	}
}
