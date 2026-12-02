package k8s

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

func k8sService(t *testing.T) (*Service, auth.Actor, func()) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	authService := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	ctx := context.Background()
	if err := authService.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := authService.Bootstrap(ctx, "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	var actor auth.Actor
	if err := db.QueryRow(`SELECT id,tenant_id,username,role FROM auth_users WHERE username='admin'`).Scan(&actor.ID, &actor.TenantID, &actor.Username, &actor.Role); err != nil {
		t.Fatal(err)
	}
	return New(db, []byte(strings.Repeat("s", 32))), actor, func() { _ = db.Close() }
}

func fakeKubernetes(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/version":
			_, _ = w.Write([]byte(`{"major":"1"}`))
		case r.URL.Path == "/api/v1/namespaces":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"default"},"status":{"phase":"Active"}}]}`))
		case r.URL.Path == "/apis/apps/v1/namespaces/default/deployments":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"web"},"spec":{"replicas":2,"template":{"spec":{"containers":[{"image":"nginx:1"}]}}},"status":{"readyReplicas":2}}]}`))
		case r.URL.Path == "/apis/apps/v1/namespaces/default/statefulsets":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"db"},"spec":{"replicas":1},"status":{"readyReplicas":1}}]}`))
		case r.URL.Path == "/api/v1/namespaces/default/pods":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"web-1"},"spec":{"nodeName":"node-a"},"status":{"phase":"Running","containerStatuses":[{"ready":true,"restartCount":2}]}},{"metadata":{"name":"pending"},"status":{"phase":"Pending"}}]}`))
		case strings.Contains(r.URL.Path, "/pods/missing/"):
			http.NotFound(w, r)
		case strings.Contains(r.URL.Path, "/forbidden"):
			http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
		case strings.HasSuffix(r.URL.Path, "/scale") && r.Method == http.MethodPatch:
			_, _ = w.Write([]byte(`{"spec":{"replicas":1}}`))
		case strings.HasSuffix(r.URL.Path, "/log"):
			_, _ = w.Write([]byte("line one\nline two\n"))
		case r.Method == http.MethodPatch:
			_, _ = w.Write([]byte(`{}`))
		case strings.Contains(r.URL.Path, "/forbidden"):
			http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestServiceClusterLifecycle(t *testing.T) {
	service, actor, cleanup := k8sService(t)
	defer cleanup()
	fake := fakeKubernetes(t)
	defer fake.Close()
	ctx := context.Background()
	cluster, err := service.CreateCluster(ctx, actor, ClusterInput{Name: "dev", APIServer: fake.URL, Token: "cluster-token"})
	if err != nil {
		t.Fatal(err)
	}
	if cluster.ID == "" || !cluster.LastCheckOK {
		t.Fatalf("cluster = %+v", cluster)
	}
	if _, err = service.CreateCluster(ctx, actor, ClusterInput{Name: "dev", APIServer: fake.URL, Token: "cluster-token"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("duplicate cluster = %v", err)
	}
	if _, err = service.CreateCluster(ctx, actor, ClusterInput{Name: "bad", APIServer: "https://127.0.0.1:1", Token: "token"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable cluster = %v", err)
	}
	if _, err = service.CreateCluster(ctx, actor, ClusterInput{Name: "bad-ca", APIServer: fake.URL, Token: "token", CAPEM: "bad"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid CA = %v", err)
	}
	clusters, err := service.ListClusters(ctx, actor)
	if err != nil || len(clusters) != 1 {
		t.Fatalf("clusters = %+v, %v", clusters, err)
	}
	if got, err := service.GetCluster(ctx, actor, cluster.ID); err != nil || got.Name != "dev" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err = service.GetCluster(ctx, actor, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing cluster = %v", err)
	}
	if checked, err := service.CheckCluster(ctx, actor, cluster.ID); err != nil || !checked.LastCheckOK {
		t.Fatalf("check = %+v, %v", checked, err)
	}
	if items, err := service.Namespaces(ctx, actor, cluster.ID); err != nil || len(items) != 1 || items[0].Name != "default" {
		t.Fatalf("namespaces = %+v, %v", items, err)
	}
	if items, err := service.Workloads(ctx, actor, cluster.ID, "default", "deployment"); err != nil || len(items) != 1 || items[0].ReadyReplicas != 2 {
		t.Fatalf("deployments = %+v, %v", items, err)
	}
	if items, err := service.Workloads(ctx, actor, cluster.ID, "default", "statefulset"); err != nil || len(items) != 1 || items[0].Name != "db" {
		t.Fatalf("statefulsets = %+v, %v", items, err)
	}
	if items, err := service.Pods(ctx, actor, cluster.ID, "default"); err != nil || len(items) != 2 || items[0].Restarts != 2 {
		t.Fatalf("pods = %+v, %v", items, err)
	}
	if err = service.RestartWorkload(ctx, actor, cluster.ID, "default", "deployment", "web"); err != nil {
		t.Fatal(err)
	}
	if err = service.ScaleWorkload(ctx, actor, cluster.ID, "default", "deployment", "web", 3); err != nil {
		t.Fatal(err)
	}
	if err = service.ScaleWorkload(ctx, actor, cluster.ID, "default", "daemonset", "web", 3); !errors.Is(err, ErrValidation) {
		t.Fatalf("daemonset scale = %v", err)
	}
	if err = service.ScaleWorkload(ctx, actor, cluster.ID, "default", "deployment", "web", -1); !errors.Is(err, ErrValidation) {
		t.Fatalf("negative replicas = %v", err)
	}
	logs, err := service.PodLogs(ctx, actor, cluster.ID, "default", "web-1", "", 50)
	if err != nil || !strings.Contains(logs, "line one") {
		t.Fatalf("logs = %q, %v", logs, err)
	}
	if _, err = service.PodLogs(ctx, actor, cluster.ID, "default", "web-1", "", 1); !errors.Is(err, ErrValidation) {
		t.Fatalf("small tail = %v", err)
	}
	if _, err = service.PodLogs(ctx, actor, cluster.ID, "default", "missing", "", 50); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing pod logs = %v", err)
	}
	if err = service.DeleteCluster(ctx, actor, cluster.ID); err != nil {
		t.Fatal(err)
	}
	if err = service.DeleteCluster(ctx, actor, cluster.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing = %v", err)
	}
}

func TestServiceErrorMapping(t *testing.T) {
	service, actor, cleanup := k8sService(t)
	defer cleanup()
	fake := fakeKubernetes(t)
	defer fake.Close()
	ctx := context.Background()
	cluster, err := service.CreateCluster(ctx, actor, ClusterInput{Name: "dev", APIServer: fake.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Namespaces(ctx, actor, cluster.ID); err != nil {
		t.Fatalf("namespaces = %v", err)
	}
	if _, err = service.Pods(ctx, actor, cluster.ID, "Bad"); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid namespace = %v", err)
	}
	if _, err = service.Workloads(ctx, actor, cluster.ID, "default", "cronjob"); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid kind = %v", err)
	}
}

func TestServiceWithoutSecretKey(t *testing.T) {
	db := testutil.OpenPostgres(t)
	defer db.Close()
	service := New(db, nil)
	if _, err := service.CreateCluster(context.Background(), auth.Actor{ID: "a", TenantID: "t"}, ClusterInput{Name: "dev", APIServer: "http://127.0.0.1:1", Token: "t"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("create without key = %v", err)
	}
}
