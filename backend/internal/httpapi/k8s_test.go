package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/k8s"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

func k8sTestServer(t *testing.T) (http.Handler, *k8s.Service, *sql.DB) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	authService := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	if err := authService.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := authService.Bootstrap(context.Background(), "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	service := k8s.New(db, bytes.Repeat([]byte{7}, 32))
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	handler := New(authService, logger, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter:  newTestLimiter(),
		Projects: projects.New(db),
		K8s:      service,
	})
	return handler, service, db
}

func TestK8sClusterWorkloadsAndRBAC(t *testing.T) {
	var scaleBody, restartBody []byte
	clusterAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"30"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"default"},"status":{"phase":"Active"}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apps/v1/namespaces/default/deployments":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"web"},"spec":{"replicas":2,"template":{"spec":{"containers":[{"image":"nginx:1"}]}}},"status":{"readyReplicas":2}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/default/pods":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"web-1"},"spec":{"nodeName":"node-a"},"status":{"phase":"Running","containerStatuses":[{"ready":true,"restartCount":1}]}}]}`))
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/scale"):
			scaleBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"spec":{"replicas":3}}`))
		case r.Method == http.MethodPatch:
			restartBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/log"):
			_, _ = w.Write([]byte("line one\nline two\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer clusterAPI.Close()

	h, _, db := k8sTestServer(t)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	createUserHTTP(t, h, adminToken, "k8s-member", "member-password-01", "member")
	memberToken, _, _ := loginHTTP(t, h, "k8s-member", "member-password-01")

	if w := request(h, "GET", "/api/v1/k8s/clusters", "", memberToken); w.Code != 403 {
		t.Fatalf("member list clusters = %d", w.Code)
	}
	if w := request(h, "POST", "/api/v1/k8s/clusters", `{"name":"dev","apiServer":"http://example.com","token":"t"}`, adminToken); w.Code != 400 {
		t.Fatalf("non-loopback http cluster = %d %s", w.Code, w.Body.String())
	}
	createBody := `{"name":"dev-cluster","apiServer":"` + clusterAPI.URL + `","token":"cluster-token-value"}`
	w := request(h, "POST", "/api/v1/k8s/clusters", createBody, adminToken)
	if w.Code != 201 {
		t.Fatalf("create cluster = %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "cluster-token-value") {
		t.Fatal("cluster token leaked in create response")
	}
	var created struct {
		Data k8s.Cluster `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	clusterID := created.Data.ID
	if clusterID == "" || !created.Data.LastCheckOK || created.Data.Status != "active" {
		t.Fatalf("cluster = %+v", created.Data)
	}
	var cipher []byte
	if err := db.QueryRow(`SELECT credential_cipher FROM k8s_clusters WHERE id=$1`, clusterID).Scan(&cipher); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(cipher, []byte("cluster-token-value")) {
		t.Fatal("cluster token stored in plaintext")
	}

	w = request(h, "GET", "/api/v1/k8s/clusters/"+clusterID+"/namespaces", "", adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"default"`) {
		t.Fatalf("namespaces = %d %s", w.Code, w.Body.String())
	}
	w = request(h, "GET", "/api/v1/k8s/clusters/"+clusterID+"/namespaces/default/workloads?kind=deployment", "", adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"web"`) || !strings.Contains(w.Body.String(), `"desiredReplicas":2`) {
		t.Fatalf("workloads = %d %s", w.Code, w.Body.String())
	}
	w = request(h, "GET", "/api/v1/k8s/clusters/"+clusterID+"/namespaces/default/pods", "", adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"restarts":1`) {
		t.Fatalf("pods = %d %s", w.Code, w.Body.String())
	}
	w = request(h, "POST", "/api/v1/k8s/clusters/"+clusterID+"/namespaces/default/workloads/deployment/web/scale", `{"replicas":3}`, adminToken)
	if w.Code != 200 {
		t.Fatalf("scale = %d %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(scaleBody, []byte(`"replicas":3`)) {
		t.Fatalf("scale patch body = %s", scaleBody)
	}
	w = request(h, "POST", "/api/v1/k8s/clusters/"+clusterID+"/namespaces/default/workloads/deployment/web/restart", `{}`, adminToken)
	if w.Code != 200 || !bytes.Contains(restartBody, []byte("restartedAt")) {
		t.Fatalf("restart = %d %s body=%s", w.Code, w.Body.String(), restartBody)
	}
	w = request(h, "GET", "/api/v1/k8s/clusters/"+clusterID+"/namespaces/default/pods/web-1/logs?tailLines=50", "", adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "line one") {
		t.Fatalf("logs = %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "POST", "/api/v1/k8s/clusters/"+clusterID+"/check", `{}`, adminToken); w.Code != 200 || !strings.Contains(w.Body.String(), `"reachable":true`) {
		t.Fatalf("check = %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "GET", "/api/v1/k8s/clusters/"+clusterID+"/namespaces/default/workloads?kind=cronjob", "", adminToken); w.Code != 400 {
		t.Fatalf("invalid kind = %d", w.Code)
	}
	if w = request(h, "GET", "/api/v1/k8s/clusters/"+clusterID+"/namespaces/default/pods/web-1/logs?tailLines=1", "", adminToken); w.Code != 400 {
		t.Fatalf("invalid log tail = %d", w.Code)
	}
	if w = request(h, "DELETE", "/api/v1/k8s/clusters/"+clusterID, "", adminToken); w.Code != 200 {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}

	var auditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE action IN ($1,$2,$3,$4,$5,$6)`,
		k8s.ActionClusterCreate, k8s.ActionClusterCheck, k8s.ActionWorkloadScale, k8s.ActionWorkloadRestart, k8s.ActionPodLogs, k8s.ActionClusterDelete).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount < 5 {
		t.Fatalf("k8s audit rows = %d", auditCount)
	}
}
