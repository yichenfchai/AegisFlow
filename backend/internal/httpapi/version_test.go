package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// versionEngine builds the production router without PostgreSQL/Redis: /version
// touches no business service, so the contract must be testable on its own.
func versionEngine(t *testing.T, build BuildInfo) *gin.Engine {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	return New(nil, logger, func(context.Context) error { return nil }, []string{"http://localhost:5173"}, Options{Build: build})
}

type versionEnvelope struct {
	Data struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
		Date    string `json:"date"`
	} `json:"data"`
	RequestID string `json:"requestId"`
}

func decodeVersion(t *testing.T, body []byte) versionEnvelope {
	t.Helper()
	var envelope versionEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode /version response: %v (%s)", err, body)
	}
	return envelope
}

// The release pipeline injects the tag, commit and build date; the endpoint must
// report exactly those values and nothing else.
func TestVersionEndpointReportsInjectedBuild(t *testing.T) {
	handler := versionEngine(t, BuildInfo{Version: "1.2.3", Commit: "0123456789abcdef", Date: "2026-11-30T08:00:00Z"})
	w := request(handler, "GET", "/version", "", "")

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if contentType := w.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		t.Fatalf("content type = %q", contentType)
	}
	if cacheControl := w.Header().Get("Cache-Control"); cacheControl != "no-store" {
		t.Fatalf("cache control = %q", cacheControl)
	}
	if w.Header().Get("X-Request-ID") == "" {
		t.Fatal("missing X-Request-ID")
	}
	envelope := decodeVersion(t, w.Body.Bytes())
	if envelope.RequestID == "" {
		t.Fatal("missing requestId in the response envelope")
	}
	want := BuildInfo{Version: "1.2.3", Commit: "0123456789abcdef", Date: "2026-11-30T08:00:00Z"}
	if got := (BuildInfo{Version: envelope.Data.Version, Commit: envelope.Data.Commit, Date: envelope.Data.Date}); got != want {
		t.Fatalf("build info = %+v, want %+v", got, want)
	}
}

// A plain `go build`/`go run` must not pretend to be a release: the zero
// BuildInfo answers the documented development defaults field by field.
func TestVersionEndpointDefaultsToDevelopmentBuild(t *testing.T) {
	handler := versionEngine(t, BuildInfo{})
	w := request(handler, "GET", "/version", "", "")
	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	envelope := decodeVersion(t, w.Body.Bytes())
	if envelope.Data.Version != DevVersion || envelope.Data.Commit != UnknownBuildMetadata || envelope.Data.Date != UnknownBuildMetadata {
		t.Fatalf("default build info = %+v, want version=%q commit=%q date=%q",
			envelope.Data, DevVersion, UnknownBuildMetadata, UnknownBuildMetadata)
	}
}

// A partially injected build still answers a complete object instead of mixing
// a released version with empty metadata.
func TestVersionEndpointFillsMissingFields(t *testing.T) {
	handler := versionEngine(t, BuildInfo{Version: "2.0.0"})
	envelope := decodeVersion(t, request(handler, "GET", "/version", "", "").Body.Bytes())
	if envelope.Data.Version != "2.0.0" || envelope.Data.Commit != UnknownBuildMetadata || envelope.Data.Date != UnknownBuildMetadata {
		t.Fatalf("partial build info = %+v", envelope.Data)
	}
}

// The public identity endpoint is outside /api/v1 (no bearer token, no session)
// and exposes only the three documented fields; it must not leak configuration
// values such as the database URL, secrets or the environment.
func TestVersionEndpointIsPublicMinimalAndOutsideAPIPrefix(t *testing.T) {
	handler := versionEngine(t, BuildInfo{Version: "1.0.0", Commit: "abc", Date: "2026-11-30T00:00:00Z"})

	// No Authorization header: any 401/403 would mean it joined the auth contract.
	if w := request(handler, "GET", "/version", "", ""); w.Code != 200 {
		t.Fatalf("unauthenticated /version status = %d", w.Code)
	}
	// The unauthenticated endpoint lives outside /api/v1; the API keeps its own
	// route table and must not answer an accidental /api/v1/version.
	if w := request(handler, "GET", "/api/v1/version", "", ""); w.Code != 404 {
		t.Fatalf("/api/v1/version status = %d, want 404", w.Code)
	}
	// Only GET is registered; other methods fall through to the JSON 404.
	if w := request(handler, "POST", "/version", "{}", ""); w.Code != 404 {
		t.Fatalf("POST /version status = %d, want 404", w.Code)
	}

	body := request(handler, "GET", "/version", "", "").Body.String()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(fields) != 2 { // data + requestId, the shared envelope
		t.Fatalf("unexpected top-level fields: %s", body)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(fields["data"], &data); err != nil {
		t.Fatalf("decode data: %v", err)
	}
	if len(data) != 3 {
		t.Fatalf("/version data must contain exactly version, commit and date: %s", body)
	}
	for _, forbidden := range []string{"AEGIS_", "postgres://", "redis://", "secret", "token", "password", "cookie"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(forbidden)) {
			t.Fatalf("/version response leaks %q: %s", forbidden, body)
		}
	}
}
