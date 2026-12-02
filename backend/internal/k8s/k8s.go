// Package k8s manages explicitly registered Kubernetes clusters with a closed
// set of operations: list namespaces/workloads/pods, restart a workload, scale a
// Deployment/StatefulSet and read bounded Pod logs. It never applies arbitrary
// manifests and never exposes an exec endpoint.
package k8s

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/secretbox"
)

var (
	ErrValidation    = errors.New("validation failed")
	ErrNotFound      = errors.New("not found")
	ErrUnauthorized  = errors.New("unauthorized")
	ErrForbidden     = errors.New("kubernetes forbade the request")
	ErrUnavailable   = errors.New("kubernetes cluster unavailable")
	ErrNotConfigured = errors.New("cluster credential storage is not configured")
)

const (
	ActionClusterCreate   = "k8s.cluster.create"
	ActionClusterDelete   = "k8s.cluster.delete"
	ActionClusterCheck    = "k8s.cluster.check"
	ActionWorkloadScale   = "k8s.workload.scale"
	ActionWorkloadRestart = "k8s.workload.restart"
	ActionPodLogs         = "k8s.pod.logs"

	maxCredentialBytes = 96 << 10
	maxResponseBytes   = 2 << 20
	maxLogBytes        = 64 << 10
	requestTimeout     = 10 * time.Second
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Cluster is the public view; credentials are never returned.
type Cluster struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	APIServer     string `json:"apiServer"`
	Status        string `json:"status"`
	LastCheckAt   int64  `json:"lastCheckAt"`
	LastCheckOK   bool   `json:"lastCheckOk"`
	LastCheckNote string `json:"lastCheckDetail"`
	CreatedAt     int64  `json:"createdAt"`
	UpdatedAt     int64  `json:"updatedAt"`

	TenantID string `json:"-"`
}

type ClusterInput struct {
	Name      string `json:"name"`
	APIServer string `json:"apiServer"`
	Token     string `json:"token"`
	CAPEM     string `json:"caPem"`
}

type credentials struct {
	Token string `json:"token"`
	CAPEM string `json:"caPem"`
}

type Namespace struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

type Workload struct {
	Kind            string   `json:"kind"`
	Namespace       string   `json:"namespace"`
	Name            string   `json:"name"`
	DesiredReplicas int      `json:"desiredReplicas"`
	ReadyReplicas   int      `json:"readyReplicas"`
	Available       bool     `json:"available"`
	Images          []string `json:"images"`
}

type Pod struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Phase     string `json:"phase"`
	Node      string `json:"node"`
	Ready     bool   `json:"ready"`
	Restarts  int    `json:"restarts"`
}

type Service struct {
	db  *sql.DB
	box *secretbox.Box
	now func() time.Time
}

func New(db *sql.DB, secretKey []byte) *Service {
	return &Service{db: db, box: secretbox.New(secretKey), now: time.Now}
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (s *Service) nowUnix() int64 { return s.now().Unix() }

func validateName(value, field string) (string, error) {
	value = strings.TrimSpace(value)
	if !namePattern.MatchString(value) || strings.Contains(value, "..") {
		return "", fmt.Errorf("%w: %s must be a DNS label", ErrValidation, field)
	}
	return value, nil
}

func validateAPIServer(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: apiServer must be an http(s) origin", ErrValidation)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("%w: apiServer must not contain a path", ErrValidation)
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		host := parsed.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("%w: plain http is allowed only for loopback development clusters", ErrValidation)
		}
	default:
		return "", fmt.Errorf("%w: apiServer scheme must be https", ErrValidation)
	}
	return raw, nil
}

func validateClusterInput(input ClusterInput) (ClusterInput, error) {
	name, err := validateName(input.Name, "name")
	if err != nil {
		return ClusterInput{}, err
	}
	apiServer, err := validateAPIServer(input.APIServer)
	if err != nil {
		return ClusterInput{}, err
	}
	token := strings.TrimSpace(input.Token)
	if token == "" || len(token) > 4096 {
		return ClusterInput{}, fmt.Errorf("%w: token is required", ErrValidation)
	}
	for _, r := range token {
		if r < 0x20 || r == 0x7f {
			return ClusterInput{}, fmt.Errorf("%w: token contains control characters", ErrValidation)
		}
	}
	caPEM := strings.TrimSpace(input.CAPEM)
	if len(caPEM) > maxCredentialBytes/2 {
		return ClusterInput{}, fmt.Errorf("%w: caPem is too large", ErrValidation)
	}
	if caPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(caPEM)) {
			return ClusterInput{}, fmt.Errorf("%w: caPem is not valid PEM", ErrValidation)
		}
	}
	return ClusterInput{Name: name, APIServer: apiServer, Token: token, CAPEM: caPEM}, nil
}

func (s *Service) CreateCluster(ctx context.Context, actor auth.Actor, input ClusterInput) (Cluster, error) {
	if actor.ID == "" || actor.TenantID == "" {
		return Cluster{}, ErrUnauthorized
	}
	if !s.box.Configured() {
		return Cluster{}, ErrNotConfigured
	}
	validated, err := validateClusterInput(input)
	if err != nil {
		return Cluster{}, err
	}
	id, err := newID()
	if err != nil {
		return Cluster{}, err
	}
	payload, err := json.Marshal(credentials{Token: validated.Token, CAPEM: validated.CAPEM})
	if err != nil {
		return Cluster{}, err
	}
	sealed, err := s.box.Seal([]byte("aegisflow:k8s_cluster:"+id), string(payload))
	if err != nil {
		return Cluster{}, ErrNotConfigured
	}
	if err = s.ping(ctx, validated.APIServer, validated.Token, validated.CAPEM); err != nil {
		return Cluster{}, err
	}
	now := s.nowUnix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Cluster{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO k8s_clusters(id,tenant_id,name,api_server,credential_cipher,status,last_check_at,last_check_ok,last_check_detail,created_by,created_at,updated_at)
		 VALUES($1,$2,$3,$4,$5,'active',$6,1,'ok',$7,$6,$6)`,
		id, actor.TenantID, validated.Name, validated.APIServer, sealed, now, actor.ID); err != nil {
		if strings.Contains(err.Error(), "k8s_clusters_tenant_name_idx") {
			return Cluster{}, fmt.Errorf("%w: a cluster with this name already exists", ErrValidation)
		}
		return Cluster{}, err
	}
	if err = writeAudit(ctx, tx, actor, ActionClusterCreate, "k8s_cluster", id, "success", "name="+validated.Name); err != nil {
		return Cluster{}, err
	}
	if err = tx.Commit(); err != nil {
		return Cluster{}, err
	}
	return Cluster{ID: id, Name: validated.Name, APIServer: validated.APIServer, Status: "active", LastCheckAt: now, LastCheckOK: true, LastCheckNote: "ok", CreatedAt: now, UpdatedAt: now, TenantID: actor.TenantID}, nil
}

func (s *Service) ListClusters(ctx context.Context, actor auth.Actor) ([]Cluster, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id,tenant_id,name,api_server,status,last_check_at,last_check_ok,last_check_detail,created_at,updated_at
		 FROM k8s_clusters WHERE tenant_id=$1 ORDER BY created_at DESC,id DESC`, actor.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	clusters := make([]Cluster, 0)
	for rows.Next() {
		cluster, err := scanCluster(rows)
		if err != nil {
			return nil, err
		}
		clusters = append(clusters, cluster)
	}
	return clusters, rows.Err()
}

func (s *Service) GetCluster(ctx context.Context, actor auth.Actor, id string) (Cluster, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id,tenant_id,name,api_server,status,last_check_at,last_check_ok,last_check_detail,created_at,updated_at
		 FROM k8s_clusters WHERE id=$1 AND tenant_id=$2`, id, actor.TenantID)
	cluster, err := scanCluster(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Cluster{}, ErrNotFound
	}
	return cluster, err
}

func (s *Service) DeleteCluster(ctx context.Context, actor auth.Actor, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM k8s_clusters WHERE id=$1 AND tenant_id=$2`, id, actor.TenantID)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return ErrNotFound
	}
	if err = writeAudit(ctx, tx, actor, ActionClusterDelete, "k8s_cluster", id, "success", ""); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) CheckCluster(ctx context.Context, actor auth.Actor, id string) (Cluster, error) {
	cluster, creds, err := s.loadCredentials(ctx, actor, id)
	if err != nil {
		return Cluster{}, err
	}
	now := s.nowUnix()
	checkErr := s.ping(ctx, cluster.APIServer, creds.Token, creds.CAPEM)
	ok := checkErr == nil
	detail := "ok"
	result := "success"
	if !ok {
		detail = trimText(checkErr.Error(), 300)
		result = "failure"
	}
	if _, err = s.db.ExecContext(ctx,
		`UPDATE k8s_clusters SET last_check_at=$1,last_check_ok=$2,last_check_detail=$3,updated_at=$1 WHERE id=$4`,
		now, boolInt(ok), detail, id); err != nil {
		return Cluster{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Cluster{}, err
	}
	defer tx.Rollback()
	_ = result
	if err = writeAudit(ctx, tx, actor, ActionClusterCheck, "k8s_cluster", id, result, detail); err != nil {
		return Cluster{}, err
	}
	if err = tx.Commit(); err != nil {
		return Cluster{}, err
	}
	cluster.LastCheckAt = now
	cluster.LastCheckOK = ok
	cluster.LastCheckNote = detail
	cluster.UpdatedAt = now
	if checkErr != nil {
		return cluster, checkErr
	}
	return cluster, nil
}

func (s *Service) Namespaces(ctx context.Context, actor auth.Actor, id string) ([]Namespace, error) {
	body, err := s.get(ctx, actor, id, "/api/v1/namespaces?limit=500", nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err = json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("%w: invalid kubernetes response", ErrUnavailable)
	}
	items := make([]Namespace, 0, len(list.Items))
	for _, item := range list.Items {
		items = append(items, Namespace{Name: item.Metadata.Name, Status: item.Status.Phase})
	}
	return items, nil
}

func (s *Service) Workloads(ctx context.Context, actor auth.Actor, id, namespace, kind string) ([]Workload, error) {
	namespace, err := validateName(namespace, "namespace")
	if err != nil {
		return nil, err
	}
	resource, err := workloadResource(kind)
	if err != nil {
		return nil, err
	}
	body, err := s.get(ctx, actor, id, "/apis/apps/v1/namespaces/"+namespace+"/"+resource+"?limit=500", nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int `json:"replicas"`
				Template struct {
					Spec struct {
						Containers []struct {
							Image string `json:"image"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
			Status struct {
				ReadyReplicas     int `json:"readyReplicas"`
				AvailableReplicas int `json:"availableReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err = json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("%w: invalid kubernetes response", ErrUnavailable)
	}
	items := make([]Workload, 0, len(list.Items))
	for _, item := range list.Items {
		desired := 0
		if item.Spec.Replicas != nil {
			desired = *item.Spec.Replicas
		}
		images := make([]string, 0, len(item.Spec.Template.Spec.Containers))
		for _, container := range item.Spec.Template.Spec.Containers {
			images = append(images, container.Image)
		}
		items = append(items, Workload{
			Kind:            strings.TrimSuffix(resource, "s"),
			Namespace:       namespace,
			Name:            item.Metadata.Name,
			DesiredReplicas: desired,
			ReadyReplicas:   item.Status.ReadyReplicas,
			Available:       item.Status.ReadyReplicas >= desired && desired > 0,
			Images:          images,
		})
	}
	return items, nil
}

func (s *Service) Pods(ctx context.Context, actor auth.Actor, id, namespace string) ([]Pod, error) {
	namespace, err := validateName(namespace, "namespace")
	if err != nil {
		return nil, err
	}
	body, err := s.get(ctx, actor, id, "/api/v1/namespaces/"+namespace+"/pods?limit=500", nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
			Status struct {
				Phase      string `json:"phase"`
				Containers []struct {
					Ready        bool `json:"ready"`
					RestartCount int  `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err = json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("%w: invalid kubernetes response", ErrUnavailable)
	}
	items := make([]Pod, 0, len(list.Items))
	for _, item := range list.Items {
		ready := true
		restarts := 0
		for _, container := range item.Status.Containers {
			if !container.Ready {
				ready = false
			}
			restarts += container.RestartCount
		}
		items = append(items, Pod{
			Name:      item.Metadata.Name,
			Namespace: namespace,
			Phase:     item.Status.Phase,
			Node:      item.Spec.NodeName,
			Ready:     ready,
			Restarts:  restarts,
		})
	}
	return items, nil
}

func (s *Service) RestartWorkload(ctx context.Context, actor auth.Actor, id, namespace, kind, name string) error {
	namespace, err := validateName(namespace, "namespace")
	if err != nil {
		return err
	}
	name, err = validateName(name, "name")
	if err != nil {
		return err
	}
	resource, err := workloadResource(kind)
	if err != nil {
		return err
	}
	body := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`,
		s.now().UTC().Format(time.RFC3339))
	_, err = s.request(ctx, actor, id, http.MethodPatch, "/apis/apps/v1/namespaces/"+namespace+"/"+resource+"/"+name, []byte(body), "application/merge-patch+json")
	if err != nil {
		return err
	}
	return s.audit(ctx, actor, ActionWorkloadRestart, "k8s_workload", id, "kind="+strings.TrimSuffix(resource, "s")+" namespace="+namespace+" name="+name)
}

func (s *Service) ScaleWorkload(ctx context.Context, actor auth.Actor, id, namespace, kind, name string, replicas int) error {
	namespace, err := validateName(namespace, "namespace")
	if err != nil {
		return err
	}
	name, err = validateName(name, "name")
	if err != nil {
		return err
	}
	if kind != "deployment" && kind != "statefulset" {
		return fmt.Errorf("%w: only deployment and statefulset can be scaled", ErrValidation)
	}
	if replicas < 0 || replicas > 1000 {
		return fmt.Errorf("%w: replicas must be between 0 and 1000", ErrValidation)
	}
	resource := kind + "s"
	body := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
	_, err = s.request(ctx, actor, id, http.MethodPatch, "/apis/apps/v1/namespaces/"+namespace+"/"+resource+"/"+name+"/scale", body, "application/merge-patch+json")
	if err != nil {
		return err
	}
	return s.audit(ctx, actor, ActionWorkloadScale, "k8s_workload", id, "kind="+kind+" namespace="+namespace+" name="+name+" replicas="+strconv.Itoa(replicas))
}

func (s *Service) PodLogs(ctx context.Context, actor auth.Actor, id, namespace, pod, container string, tail int) (string, error) {
	namespace, err := validateName(namespace, "namespace")
	if err != nil {
		return "", err
	}
	pod, err = validateName(pod, "pod")
	if err != nil {
		return "", err
	}
	if container != "" {
		if container, err = validateName(container, "container"); err != nil {
			return "", err
		}
	}
	if tail == 0 {
		tail = 200
	}
	if tail < 10 || tail > 1000 {
		return "", fmt.Errorf("%w: tail must be between 10 and 1000", ErrValidation)
	}
	path := "/api/v1/namespaces/" + namespace + "/pods/" + pod + "/log?tailLines=" + strconv.Itoa(tail)
	if container != "" {
		path += "&container=" + container
	}
	body, err := s.get(ctx, actor, id, path, nil)
	if err != nil {
		return "", err
	}
	if len(body) > maxLogBytes {
		body = body[len(body)-maxLogBytes:]
	}
	if err = s.audit(ctx, actor, ActionPodLogs, "k8s_pod", id, "namespace="+namespace+" pod="+pod+" tail="+strconv.Itoa(tail)); err != nil {
		return "", err
	}
	return string(body), nil
}

func workloadResource(kind string) (string, error) {
	switch kind {
	case "deployment", "deployments":
		return "deployments", nil
	case "statefulset", "statefulsets":
		return "statefulsets", nil
	case "daemonset", "daemonsets":
		return "daemonsets", nil
	default:
		return "", fmt.Errorf("%w: kind must be deployment, statefulset or daemonset", ErrValidation)
	}
}

func (s *Service) get(ctx context.Context, actor auth.Actor, id, path string, _ []byte) ([]byte, error) {
	return s.request(ctx, actor, id, http.MethodGet, path, nil, "")
}

func (s *Service) request(ctx context.Context, actor auth.Actor, id, method, path string, body []byte, contentType string) ([]byte, error) {
	cluster, creds, err := s.loadCredentials(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	client, err := newClient(creds)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, method, cluster.APIServer+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+creds.Token)
	request.Header.Set("Accept", "application/json")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	// lgtm[go/request-forgery] The API server origin is an administrator-
	// registered trusted endpoint; registration requires https (loopback http
	// only in development) and a successful /version probe before it is stored.
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, trimText(err.Error(), 300))
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: read response: %v", ErrUnavailable, err)
	}
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return payload, nil
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return nil, ErrForbidden
	case response.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case response.StatusCode >= 400 && response.StatusCode < 500:
		return nil, fmt.Errorf("%w: kubernetes returned %d: %s", ErrValidation, response.StatusCode, trimText(string(payload), 300))
	default:
		return nil, fmt.Errorf("%w: kubernetes returned %d", ErrUnavailable, response.StatusCode)
	}
}

func (s *Service) ping(ctx context.Context, apiServer, token, caPEM string) error {
	client, err := newClient(credentials{Token: token, CAPEM: caPEM})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiServer, "/")+"/version", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	// lgtm[go/request-forgery] The API server origin is an administrator-
	// registered trusted endpoint; registration requires https (loopback http
	// only in development) and a successful /version probe before it is stored.
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, trimText(err.Error(), 300))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			return ErrForbidden
		}
		return fmt.Errorf("%w: /version returned %d", ErrUnavailable, response.StatusCode)
	}
	return nil
}

func newClient(creds credentials) (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if creds.CAPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(creds.CAPEM)) {
			return nil, fmt.Errorf("%w: cluster CA is invalid", ErrValidation)
		}
		tlsConfig.RootCAs = pool
	}
	return &http.Client{
		Timeout:   requestTimeout,
		Transport: &http.Transport{TLSClientConfig: tlsConfig},
	}, nil
}

func (s *Service) loadCredentials(ctx context.Context, actor auth.Actor, id string) (Cluster, credentials, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id,tenant_id,name,api_server,status,last_check_at,last_check_ok,last_check_detail,created_at,updated_at,credential_cipher
		 FROM k8s_clusters WHERE id=$1 AND tenant_id=$2`, id, actor.TenantID)
	var cluster Cluster
	var sealed []byte
	var checkOK int
	err := row.Scan(&cluster.ID, &cluster.TenantID, &cluster.Name, &cluster.APIServer, &cluster.Status,
		&cluster.LastCheckAt, &checkOK, &cluster.LastCheckNote, &cluster.CreatedAt, &cluster.UpdatedAt, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return Cluster{}, credentials{}, ErrNotFound
	}
	if err != nil {
		return Cluster{}, credentials{}, err
	}
	cluster.LastCheckOK = checkOK == 1
	if cluster.Status != "active" {
		return Cluster{}, credentials{}, ErrForbidden
	}
	data, err := s.box.Open([]byte("aegisflow:k8s_cluster:"+id), sealed)
	if err != nil {
		return Cluster{}, credentials{}, ErrNotConfigured
	}
	var creds credentials
	if err = json.Unmarshal([]byte(data), &creds); err != nil {
		return Cluster{}, credentials{}, ErrNotConfigured
	}
	return cluster, creds, nil
}

func (s *Service) audit(ctx context.Context, actor auth.Actor, action, objectType, objectID, detail string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = writeAudit(ctx, tx, actor, action, objectType, objectID, "success", detail); err != nil {
		return err
	}
	return tx.Commit()
}

type scanner interface{ Scan(dest ...any) error }

func scanCluster(row scanner) (Cluster, error) {
	var cluster Cluster
	var checkOK int
	if err := row.Scan(&cluster.ID, &cluster.TenantID, &cluster.Name, &cluster.APIServer, &cluster.Status,
		&cluster.LastCheckAt, &checkOK, &cluster.LastCheckNote, &cluster.CreatedAt, &cluster.UpdatedAt); err != nil {
		return Cluster{}, err
	}
	cluster.LastCheckOK = checkOK == 1
	return cluster, nil
}

func writeAudit(ctx context.Context, tx *sql.Tx, actor auth.Actor, action, objectType, objectID, result, detail string) error {
	if actor.TenantID == "" {
		return nil
	}
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO auth_audit(id,tenant_id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id)
		 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, actor.TenantID, time.Now().Unix(), actor.ID, actor.Username, action, objectType, objectID, result, trimText(detail, 500), actor.RequestID)
	return err
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func trimText(value string, max int) string {
	value = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > max {
		return string(runes[:max])
	}
	return value
}
