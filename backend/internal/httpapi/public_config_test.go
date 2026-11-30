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

// publicConfigServer builds the production engine with no business services:
// the public configuration probe must work before login and without PostgreSQL.
func publicConfigServer(t *testing.T, baseDomain string) http.Handler {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	return New(nil, logger, func(context.Context) error { return nil }, []string{"http://localhost:5173"},
		Options{TenantBaseDomain: baseDomain})
}

// TestPublicConfigContract pins the session-less public-config probe: it works
// without any session or Origin header, always answers 200 with exactly two
// data fields (tenantBaseDomain, null when unconfigured, and samlEnabled,
// false while SAML is not wired), is never cached and leaks no other
// deployment configuration. The SAML-enabled variant is covered end to end by
// saml_test.go with a real service provider.
func TestPublicConfigContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		base string
		want *string
	}{
		{name: "unconfigured", base: "", want: nil},
		{name: "configured", base: "example.com", want: stringPointer("example.com")},
		{name: "nested domain", base: "aegis.example.com", want: stringPointer("aegis.example.com")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := publicConfigServer(t, tc.base)
			// No Origin header: the probe is a public GET and does not require one.
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/public-config", nil))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
			}
			if cache := recorder.Header().Get("Cache-Control"); cache != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", cache)
			}
			var payload struct {
				Data      map[string]json.RawMessage `json:"data"`
				RequestID string                     `json:"requestId"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode response: %v (%s)", err, recorder.Body.String())
			}
			if payload.RequestID == "" {
				t.Fatal("response carries no requestId")
			}
			if len(payload.Data) != 2 {
				t.Fatalf("public config exposes %d fields, want exactly tenantBaseDomain and samlEnabled: %s", len(payload.Data), recorder.Body.String())
			}
			raw, ok := payload.Data["tenantBaseDomain"]
			if !ok {
				t.Fatalf("response has no tenantBaseDomain field: %s", recorder.Body.String())
			}
			var got *string
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("decode tenantBaseDomain: %v", err)
			}
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("tenantBaseDomain = %q, want null", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("tenantBaseDomain = null, want %q", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("tenantBaseDomain = %q, want %q", *got, *tc.want)
			}
			// SAML is not wired in this engine: the probe must still report the
			// field explicitly instead of omitting it, so the login page can rely
			// on a stable shape.
			if rawSAML, ok := payload.Data["samlEnabled"]; !ok || string(rawSAML) != "false" {
				t.Fatalf("samlEnabled = %s (present=%v), want false: %s", rawSAML, ok, recorder.Body.String())
			}
		})
	}
}

func stringPointer(value string) *string { return &value }
