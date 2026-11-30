package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestPublicConfigContract pins the session-less deployment probe: it works
// without Origin or Bearer, returns exactly tenantBaseDomain (null when the
// tenant-subdomain feature is unconfigured) and samlEnabled, is never cached and
// carries a requestId like every other API response. The SAML-enabled variant is
// covered end to end by saml_test.go with a real service provider.
func TestPublicConfigContract(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	handler := New(nil, logger, func(context.Context) error { return nil }, []string{"http://localhost:5173"})
	request := httptest.NewRequest(http.MethodGet, "/api/v1/public-config", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("public-config status = %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("public-config Cache-Control = %q", recorder.Header().Get("Cache-Control"))
	}
	var payload struct {
		Data      map[string]json.RawMessage `json:"data"`
		RequestID string                     `json:"requestId"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.RequestID == "" {
		t.Fatal("public-config has no requestId")
	}
	if len(payload.Data) != 2 {
		t.Fatalf("public-config exposes %d fields, want exactly tenantBaseDomain and samlEnabled: %s", len(payload.Data), recorder.Body.String())
	}
	if got := string(payload.Data["tenantBaseDomain"]); got != "null" {
		t.Fatalf("tenantBaseDomain = %s, want null", got)
	}
	if got := string(payload.Data["samlEnabled"]); got != "false" {
		t.Fatalf("samlEnabled = %s, want false", got)
	}
}
