package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// cacheHTTPTestServer wires the real build pipeline (worker included) with or
// without per-project/branch build-cache storage against a disposable
// PostgreSQL schema. The returned root is the cache storage directory (only
// meaningful when enabled).
func cacheHTTPTestServer(t *testing.T, enabled bool) (http.Handler, *sql.DB, string) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	service := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	if err := service.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := service.Bootstrap(context.Background(), "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db).WithCachePathsEnabled(enabled)
	root := ""
	pipeline := builds.New(db, registry)
	if enabled {
		root = t.TempDir()
		pipeline.WithBuildCache(root, builds.DefaultBuildCacheMaxBytes, builds.DefaultBuildCacheMaxFiles)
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

// cacheProjectEnvelope is the response data shape of one project for the
// cachePaths contract.
type cacheProjectEnvelope struct {
	Data struct {
		ID         string   `json:"id"`
		CachePaths []string `json:"cachePaths"`
	} `json:"data"`
}

// jsonBody marshals a project create/PATCH payload.
func jsonBody(t *testing.T, fields map[string]any) string {
	t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// createCacheProjectHTTP creates a project through the real API and returns its
// id plus the cache paths echoed by the response.
func createCacheProjectHTTP(t *testing.T, h http.Handler, token, name, command string, paths []string) (string, []string) {
	t.Helper()
	body := jsonBody(t, map[string]any{"name": name, "buildCommand": command, "cachePaths": paths})
	w := request(h, "POST", "/api/v1/projects", body, token)
	if w.Code != 201 {
		t.Fatalf("create project: %d %s", w.Code, w.Body.String())
	}
	var envelope cacheProjectEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.ID == "" {
		t.Fatalf("create project payload: %s err=%v", w.Body.String(), err)
	}
	return envelope.Data.ID, envelope.Data.CachePaths
}

// triggerCacheBuildHTTP enqueues one build (optionally on a branch) and waits
// for the given terminal status. It returns the build id.
func triggerCacheBuildHTTP(t *testing.T, h http.Handler, token, projectID, branch, want string) string {
	t.Helper()
	body := `{}`
	if branch != "" {
		body = jsonBody(t, map[string]any{"branch": branch})
	}
	w := request(h, "POST", "/api/v1/projects/"+projectID+"/builds", body, token)
	if w.Code != 201 {
		t.Fatalf("trigger build: %d %s", w.Code, w.Body.String())
	}
	var envelope artifactBuildEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data.ID == "" {
		t.Fatalf("trigger payload: %s err=%v", w.Body.String(), err)
	}
	waitBuildHTTP(t, h, token, envelope.Data.ID, want)
	return envelope.Data.ID
}

// TestBuildCacheHTTPContract covers the HTTP surface of the project cachePaths
// configuration: the echoed array, the dedicated 400 code when the deployment
// has no cache storage, the shared relative-glob validation and PATCH
// replacement. The restore/save worker path is covered by internal/builds.
func TestBuildCacheHTTPContract(t *testing.T) {
	h, _, _ := cacheHTTPTestServer(t, true)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")

	projectID, paths := createCacheProjectHTTP(t, h, adminToken, "cache-http", "echo cache-http", []string{"node_modules/**", ".cache/*.bin"})
	if len(paths) != 2 || paths[0] != "node_modules/**" || paths[1] != ".cache/*.bin" {
		t.Fatalf("cache paths in project response = %v", paths)
	}
	w := request(h, "GET", "/api/v1/projects/"+projectID, "", adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cachePaths":["node_modules/**",".cache/*.bin"]`) {
		t.Fatalf("project detail cachePaths = %d %s", w.Code, w.Body.String())
	}

	// A PATCH replaces the whole ordered list; an invalid one is rejected and
	// leaves the stored list untouched.
	w = request(h, "PATCH", "/api/v1/projects/"+projectID, jsonBody(t, map[string]any{"cachePaths": []string{".cache/**"}}), adminToken)
	if w.Code != 200 {
		t.Fatalf("replace cache paths: %d %s", w.Code, w.Body.String())
	}
	var updated cacheProjectEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil || len(updated.Data.CachePaths) != 1 || updated.Data.CachePaths[0] != ".cache/**" {
		t.Fatalf("patched cachePaths = %+v err=%v", updated.Data.CachePaths, err)
	}
	for _, cachePaths := range [][]string{
		{"../escape"},
		{"/abs/**"},
		{`out\report`},
		{"out/[unclosed"},
	} {
		body := jsonBody(t, map[string]any{"cachePaths": cachePaths})
		if w = request(h, "PATCH", "/api/v1/projects/"+projectID, body, adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
			t.Fatalf("invalid cache paths %v: %d %s", cachePaths, w.Code, w.Body.String())
		}
	}
	w = request(h, "GET", "/api/v1/projects/"+projectID, "", adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cachePaths":[".cache/**"]`) {
		t.Fatalf("cachePaths after failed updates = %d %s", w.Code, w.Body.String())
	}

	// With cache storage disabled, saving a non-empty list answers the dedicated
	// 400 code; clearing/omitting it is accepted.
	disabled, _, _ := cacheHTTPTestServer(t, false)
	disabledToken, _, _ := loginHTTP(t, disabled, "admin", "a-strong-password")
	w = request(disabled, "POST", "/api/v1/projects", jsonBody(t, map[string]any{"name": "cache-disabled-project", "cachePaths": []string{"node_modules/**"}}), disabledToken)
	if w.Code != 400 || errorCode(t, w) != "cache_paths_disabled" {
		t.Fatalf("disabled cache storage create: %d %s", w.Code, w.Body.String())
	}
	if w = request(disabled, "POST", "/api/v1/projects", `{"name":"cache-disabled-plain"}`, disabledToken); w.Code != 201 {
		t.Fatalf("plain create with cache storage disabled: %d %s", w.Code, w.Body.String())
	}
}

// cacheMarkerCommand writes a cacheable marker on the first run, and on later
// runs reports whether the cache restore already provided it (it never creates
// it in that mode). The marker is printed so the test can assert restored
// content, not just a log line.
func cacheMarkerCommand(first bool) string {
	if first {
		if runtime.GOOS == "windows" {
			return "mkdir cache 2>nul & echo cached-payload> cache/payload.txt"
		}
		return "mkdir -p cache && echo cached-payload > cache/payload.txt"
	}
	if runtime.GOOS == "windows" {
		return "if exist cache\\payload.txt (type cache\\payload.txt) else (echo cache-miss)"
	}
	return "[ -f cache/payload.txt ] && cat cache/payload.txt || echo cache-miss"
}

// TestBuildCacheHTTPRestoresAndSaves runs real builds through the HTTP API: the
// first saves a cache entry, the second restores it before its command runs and
// proves the restored bytes, and a different branch does not see the entry.
func TestBuildCacheHTTPRestoresAndSaves(t *testing.T) {
	h, _, _ := cacheHTTPTestServer(t, true)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")

	projectID, _ := createCacheProjectHTTP(t, h, adminToken, "cache-restore-http", cacheMarkerCommand(true), []string{"cache/**"})
	first := triggerCacheBuildHTTP(t, h, adminToken, projectID, "main", "succeeded")
	waitForLogs(t, h, adminToken, first, "saved 1 build cache file(s)")

	// Switch the command to the restore assertion and run the same branch again.
	body := jsonBody(t, map[string]any{"buildCommand": cacheMarkerCommand(false), "cachePaths": []string{"cache/**"}})
	if w := request(h, "PATCH", "/api/v1/projects/"+projectID, body, adminToken); w.Code != 200 {
		t.Fatalf("update restore command: %d %s", w.Code, w.Body.String())
	}
	second := triggerCacheBuildHTTP(t, h, adminToken, projectID, "main", "succeeded")
	waitForLogs(t, h, adminToken, second, "restored 1 build cache file(s)", "cached-payload")

	// A different branch has its own key: no restore from main's entry, and the
	// command therefore reports cache-miss.
	third := triggerCacheBuildHTTP(t, h, adminToken, projectID, "release/2026", "succeeded")
	waitForLogs(t, h, adminToken, third, "no build cache entry for this project/branch", "cache-miss")
}
