package deployments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/tlstest"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlsutil"
)

// customCAConfig builds the production outbound TLS configuration that trusts
// exactly the throwaway test CA.
func customCAConfig(t *testing.T, ca *tlstest.CA) *tls.Config {
	t.Helper()
	config, err := tlsutil.Build(ca.File(), false, tlsutil.Version12)
	if err != nil {
		t.Fatalf("build custom-CA TLS config: %v", err)
	}
	return config
}

// systemRootsConfig is what an operator without AEGIS_TLS_* gets: system roots,
// verification on and the TLS 1.2 floor.
func systemRootsConfig(t *testing.T) *tls.Config {
	t.Helper()
	config, err := tlsutil.Build("", false, tlsutil.Version12)
	if err != nil {
		t.Fatalf("build default TLS config: %v", err)
	}
	return config
}

// okTLSServer starts a TLS server signed by ca whose every request answers 200.
func okTLSServer(t *testing.T, ca *tlstest.CA, hosts ...string) *httptest.Server {
	t.Helper()
	return ca.NewTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), hosts...)
}

// TestProbeTLSWithConfiguredCA proves a deployment probe reaches an HTTPS target
// whose certificate chains to the configured private CA.
func TestProbeTLSWithConfiguredCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := okTLSServer(t, ca)
	s, db := testServiceWith(t, Options{SecretKey: []byte(testSecretKey), TLSConfig: customCAConfig(t, ca)})
	ctx := context.Background()
	target, err := s.Create(ctx, testActor, validInput("private-ca-probe", server.URL))
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Check(ctx, testActor, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.StatusCode != http.StatusOK || result.Detail != "ok" {
		t.Fatalf("probe result = %+v", result)
	}
	persisted, err := s.Get(ctx, testActor, target.ID)
	if err != nil || !persisted.LastCheckOK || persisted.LastCheckDetail != "ok" {
		t.Fatalf("persisted probe state = %+v err=%v", persisted, err)
	}
	rows := auditRows(t, db, target.ID)
	checkRows := 0
	for _, row := range rows {
		if strings.HasPrefix(row, ActionCheck+"|status=200 ok") {
			checkRows++
		}
	}
	if checkRows != 1 {
		t.Fatalf("probe audit rows = %v", rows)
	}
}

// TestProbeTLSWithoutCAFails proves the secure default: without the private CA
// in the trust store the probe fails with a certificate verification error
// instead of silently skipping verification.
func TestProbeTLSWithoutCAFails(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := okTLSServer(t, ca)
	s, _ := testServiceWith(t, Options{SecretKey: []byte(testSecretKey), TLSConfig: systemRootsConfig(t)})
	target, err := s.Create(context.Background(), testActor, validInput("untrusted-ca-probe", server.URL))
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Check(context.Background(), testActor, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.OK {
		t.Fatalf("probe with an untrusted CA succeeded: %+v", result)
	}
	if !strings.Contains(result.Detail, "x509") {
		t.Fatalf("detail does not report a certificate error: %q", result.Detail)
	}
}

// TestProbeTLSInsecureSkipVerify proves the explicit debug fallback accepts the
// same untrusted server; the startup warning itself is cmd/server's concern.
func TestProbeTLSInsecureSkipVerify(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := okTLSServer(t, ca)
	insecure, err := tlsutil.Build("", true, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := testServiceWith(t, Options{SecretKey: []byte(testSecretKey), TLSConfig: insecure})
	target, err := s.Create(context.Background(), testActor, validInput("insecure-probe", server.URL))
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Check(context.Background(), testActor, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Detail != "ok" {
		t.Fatalf("insecure probe result = %+v", result)
	}
}

// TestProbeTLSHostnameMismatch proves a certificate that chains to the trusted
// CA but names another host is still rejected: trusting a private CA does not
// disable host-name verification.
func TestProbeTLSHostnameMismatch(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := okTLSServer(t, ca, "not-the-probe-target.example")
	s, _ := testServiceWith(t, Options{SecretKey: []byte(testSecretKey), TLSConfig: customCAConfig(t, ca)})
	target, err := s.Create(context.Background(), testActor, validInput("mismatch-probe", server.URL))
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Check(context.Background(), testActor, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.OK {
		t.Fatalf("probe accepted a certificate for another host: %+v", result)
	}
	if !strings.Contains(result.Detail, "x509") {
		t.Fatalf("detail does not report a host-name failure: %q", result.Detail)
	}
}

// TestDeployWorkerUsesConfiguredCA proves the deploy request (the same guarded
// client as the probe) also uses the shared TLS configuration end to end.
func TestDeployWorkerUsesConfiguredCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	requests := make(chan struct{}, 4)
	server := ca.NewTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "deployed\n")
	}))
	s, _, registry := taskService(t, Options{TLSConfig: customCAConfig(t, ca)})
	project := taskProject(t, registry, "tls-deploy")
	target := taskTarget(t, s, "private-ca-deploy", server.URL)
	startDeployWorker(t, s)
	deployment, err := s.CreateDeployment(context.Background(), testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	waitDeploymentStatus(t, s, deployment.ID, DeploySucceeded)
	select {
	case <-requests:
	case <-time.After(5 * time.Second):
		t.Fatal("deploy request did not reach the TLS target")
	}
}

// TestApprovalWebhookTLSWithConfiguredCA proves approval notifications are
// delivered and signed to an HTTPS receiver whose certificate chains to the
// configured private CA.
func TestApprovalWebhookTLSWithConfiguredCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	const secret = "0123456789abcdef"
	type captured struct {
		body    []byte
		headers http.Header
	}
	received := make(chan captured, 4)
	server := ca.NewTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read webhook body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		received <- captured{body: body, headers: r.Header.Clone()}
		w.WriteHeader(http.StatusNoContent)
	}))
	s, _, registry := taskService(t, Options{
		ApprovalEnvironments:   []string{EnvironmentProduction},
		ApprovalWebhookURL:     server.URL,
		ApprovalWebhookSecret:  []byte(secret),
		ApprovalWebhookTimeout: 5 * time.Second,
		TLSConfig:              customCAConfig(t, ca),
	})
	ctx := context.Background()
	project := taskProject(t, registry, "tls-webhook")
	target := approvalTarget(t, s, "tls-webhook-target", server.URL, EnvironmentProduction)
	deployment, err := s.CreateDeployment(ctx, testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	s.deliverNotifications(ctx, testNotifierLogger())
	var notification captured
	select {
	case notification = <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("approval webhook was not delivered over TLS")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(notification.body)
	wantSignature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := notification.headers.Get("X-AegisFlow-Signature"); got != wantSignature {
		t.Fatalf("webhook signature = %q, want %q", got, wantSignature)
	}
	if status, attempts, lastError := notificationRow(t, s, deployment.ApprovalID, notificationRequested); status != notificationDelivered || attempts != 1 || lastError != "" {
		t.Fatalf("outbox row = status %q attempts %d error %q", status, attempts, lastError)
	}
}

// TestApprovalWebhookTLSWithoutCAFailsAndRetries proves that without the private
// CA the delivery fails at the TLS handshake and stays retryable: the row is
// pending with a sanitized "network error" instead of being marked delivered.
func TestApprovalWebhookTLSWithoutCAFailsAndRetries(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := okTLSServer(t, ca)
	s, _, registry := taskService(t, Options{
		ApprovalEnvironments:   []string{EnvironmentProduction},
		ApprovalWebhookURL:     server.URL,
		ApprovalWebhookTimeout: 5 * time.Second,
		TLSConfig:              systemRootsConfig(t),
	})
	ctx := context.Background()
	project := taskProject(t, registry, "tls-webhook-untrusted")
	target := approvalTarget(t, s, "tls-webhook-untrusted-target", server.URL, EnvironmentProduction)
	deployment, err := s.CreateDeployment(ctx, testActor, project.ID, DeployInput{TargetID: target.ID, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	s.deliverNotifications(ctx, testNotifierLogger())
	status, attempts, lastError := notificationRow(t, s, deployment.ApprovalID, notificationRequested)
	if status != notificationPending || attempts != 1 || lastError != "network error" {
		t.Fatalf("first attempt = status %q attempts %d error %q", status, attempts, lastError)
	}
	// The outbox retries the same row: a later attempt increments the counter.
	if _, err = s.db.Exec(`UPDATE approval_notifications SET next_attempt_at=0 WHERE approval_id=$1`, deployment.ApprovalID); err != nil {
		t.Fatal(err)
	}
	s.deliverNotifications(ctx, testNotifierLogger())
	status, attempts, lastError = notificationRow(t, s, deployment.ApprovalID, notificationRequested)
	if status != notificationPending || attempts != 2 || lastError != "network error" {
		t.Fatalf("second attempt = status %q attempts %d error %q", status, attempts, lastError)
	}
}
