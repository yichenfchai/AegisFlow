package hosts

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

func TestTokenHashIsStable(t *testing.T) {
	first := tokenHash("agent-token")
	second := tokenHash("agent-token")
	if first != second || len(first) != 64 {
		t.Fatalf("token hash = %q / %q", first, second)
	}
	if tokenHash("another") == first {
		t.Fatal("different tokens produced the same hash")
	}
}

func TestCleanText(t *testing.T) {
	if got, err := cleanText(" edge-01 ", 64, "name"); err != nil || got != "edge-01" {
		t.Fatalf("cleanText = %q, %v", got, err)
	}
	if _, err := cleanText(strings.Repeat("a", 5), 4, "name"); !errors.Is(err, ErrValidation) {
		t.Fatalf("long text error = %v", err)
	}
	if _, err := cleanText("bad\x00name", 32, "name"); !errors.Is(err, ErrValidation) {
		t.Fatalf("control text error = %v", err)
	}
}

func TestNormalizeJSONObject(t *testing.T) {
	if got, err := normalizeJSONObject(nil, 100, "metrics"); err != nil || string(got) != `{}` {
		t.Fatalf("empty = %s, %v", got, err)
	}
	if got, err := normalizeJSONObject(json.RawMessage(` {"cpu":1} `), 100, "metrics"); err != nil || string(got) != `{"cpu":1}` {
		t.Fatalf("object = %s, %v", got, err)
	}
	for _, raw := range []json.RawMessage{json.RawMessage(`[]`), json.RawMessage(`null`), json.RawMessage(`{"a":`), json.RawMessage(strings.Repeat("x", 20))} {
		if _, err := normalizeJSONObject(raw, 10, "metrics"); !errors.Is(err, ErrValidation) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
}

func TestValidationShortCircuitsWithoutDatabase(t *testing.T) {
	service := &Service{}
	actor := auth.Actor{ID: "actor", TenantID: "tenant"}
	if _, err := service.CreateEnrollmentToken(context.Background(), auth.Actor{}, 0); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("anonymous token = %v", err)
	}
	if _, err := service.CreateEnrollmentToken(context.Background(), actor, time.Second); !errors.Is(err, ErrValidation) {
		t.Fatalf("short ttl = %v", err)
	}
	if _, err := service.Enroll(context.Background(), EnrollInput{Token: "short"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("short enrollment token = %v", err)
	}
	if _, err := service.Enroll(context.Background(), EnrollInput{Token: strings.Repeat("t", 32), Name: ""}); !errors.Is(err, ErrValidation) {
		t.Fatalf("missing name = %v", err)
	}
	if _, err := service.AuthenticateAgent(context.Background(), "short"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("short agent token = %v", err)
	}
	if _, err := service.QueueCommand(context.Background(), actor, "host", "shell.exec", json.RawMessage(`{}`), 0); !errors.Is(err, ErrValidation) {
		t.Fatalf("unknown command kind = %v", err)
	}
}
