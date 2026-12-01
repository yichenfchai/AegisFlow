package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/hosts"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

func hostsTestServer(t *testing.T) (http.Handler, *hosts.Service, *sql.DB) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	authService := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	if err := authService.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := authService.Bootstrap(context.Background(), "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	hostService := hosts.New(db)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	handler := New(authService, logger, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:  newTestLimiter(),
		Projects: projects.New(db),
		Hosts:    hostService,
	})
	return handler, hostService, db
}

func TestHostEnrollmentHeartbeatAndRBAC(t *testing.T) {
	h, _, db := hostsTestServer(t)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	createUserHTTP(t, h, adminToken, "host-member", "member-password-01", "member")
	memberToken, _, _ := loginHTTP(t, h, "host-member", "member-password-01")

	if w := request(h, "GET", "/api/v1/hosts", "", memberToken); w.Code != 403 {
		t.Fatalf("member list hosts = %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "POST", "/api/v1/hosts/enrollment-tokens", "", memberToken); w.Code != 403 {
		t.Fatalf("member mint token = %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "POST", "/api/v1/hosts/enrollment-tokens", `{"ttlSeconds":1}`, adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
		t.Fatalf("short ttl = %d %s", w.Code, w.Body.String())
	}

	w := request(h, "POST", "/api/v1/hosts/enrollment-tokens", `{}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("mint token = %d %s", w.Code, w.Body.String())
	}
	var minted struct {
		Data hosts.EnrollmentToken `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &minted); err != nil {
		t.Fatal(err)
	}
	if minted.Data.Token == "" || minted.Data.ID == "" || minted.Data.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("minted token = %+v", minted.Data)
	}

	enrollBody, _ := json.Marshal(map[string]string{
		"token":        minted.Data.Token,
		"name":         "edge-01",
		"hostname":     "edge-01.local",
		"os":           "linux",
		"arch":         "amd64",
		"agentVersion": "0.1.0",
		"address":      "10.0.0.10",
	})
	w = request(h, "POST", "/api/v1/agent/enroll", string(enrollBody), "")
	if w.Code != 201 {
		t.Fatalf("enroll = %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), minted.Data.Token) {
		t.Fatal("enrollment response must not echo the enrollment token")
	}
	var enrolled struct {
		Data hosts.EnrollResult `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &enrolled); err != nil {
		t.Fatal(err)
	}
	if enrolled.Data.HostID == "" || enrolled.Data.AgentToken == "" || enrolled.Data.HeartbeatIntervalSeconds != 15 {
		t.Fatalf("enroll result = %+v", enrolled.Data)
	}
	if w = request(h, "POST", "/api/v1/agent/enroll", string(enrollBody), ""); w.Code != 401 {
		t.Fatalf("enrollment token replay = %d %s", w.Code, w.Body.String())
	}

	w = request(h, "GET", "/api/v1/hosts", "", adminToken)
	if w.Code != 200 {
		t.Fatalf("list hosts = %d %s", w.Code, w.Body.String())
	}
	var listed struct {
		Data struct {
			Items []hosts.Host `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Data.Items) != 1 || listed.Data.Items[0].Online || listed.Data.Items[0].Name != "edge-01" {
		t.Fatalf("hosts before heartbeat = %+v", listed.Data.Items)
	}

	heartbeat := `{"agentVersion":"0.1.0","metrics":{"cpuPercent":12.5,"memoryUsedBytes":1024},"inventory":{"services":[]}}`
	if w = request(h, "POST", "/api/v1/agent/heartbeat", heartbeat, ""); w.Code != 401 {
		t.Fatalf("anonymous heartbeat = %d", w.Code)
	}
	w = request(h, "POST", "/api/v1/agent/heartbeat", heartbeat, enrolled.Data.AgentToken)
	if w.Code != 200 {
		t.Fatalf("heartbeat = %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "agentToken") {
		t.Fatal("heartbeat response leaks token field")
	}
	w = request(h, "GET", "/api/v1/hosts/"+enrolled.Data.HostID, "", adminToken)
	if w.Code != 200 {
		t.Fatalf("get host = %d %s", w.Code, w.Body.String())
	}
	var detail struct {
		Data hosts.Host `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.Data.Online || detail.Data.LastSeenAt == 0 || !strings.Contains(string(detail.Data.Metrics), "cpuPercent") {
		t.Fatalf("host after heartbeat = %+v", detail.Data)
	}
	w = request(h, "GET", "/api/v1/hosts/"+enrolled.Data.HostID+"/commands", "", adminToken)
	if w.Code != 200 {
		t.Fatalf("list commands = %d %s", w.Code, w.Body.String())
	}

	// Audit rows are written in the same transaction as enrollment.
	var auditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action IN ($1,$2)`, hosts.ActionEnrollmentTokenCreate, hosts.ActionHostEnroll).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount < 2 {
		t.Fatalf("audit rows = %d, want at least 2", auditCount)
	}
}
