package reviews

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/tlstest"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlsutil"
)

// TestReviewNotifierDeliversOverConfiguredCA proves review notifications reach
// an HTTPS receiver whose certificate chains to the private CA configured for
// every outbound client; the signature covers the exact delivered body.
func TestReviewNotifierDeliversOverConfiguredCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	tlsConfig, err := tlsutil.Build(ca.File(), false, tlsutil.Version12)
	if err != nil {
		t.Fatalf("build custom-CA TLS config: %v", err)
	}
	const secret = "0123456789abcdef"
	type captured struct {
		body    []byte
		headers http.Header
	}
	received := make(chan captured, 4)
	server := ca.NewTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read review webhook body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		received <- captured{body: body, headers: r.Header.Clone()}
		w.WriteHeader(http.StatusNoContent)
	}))
	s, registry, db := testNotificationService(t, Options{
		WebhookURL: server.URL, WebhookSecret: []byte(secret), WebhookTimeout: 5 * time.Second, TLSConfig: tlsConfig,
	})
	seedUser(t, db, adminActor)
	project := createProject(t, registry, adminActor, "tls-review-notify", "public")
	review := createReview(t, s, adminActor, project.ID)
	s.deliverNotifications(context.Background(), testReviewNotifierLogger())
	var notification captured
	select {
	case notification = <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("review webhook was not delivered over TLS")
	}
	if got := notification.headers.Get("X-AegisFlow-Event"); got != EventRequested {
		t.Fatalf("event header = %q", got)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(notification.body)
	wantSignature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := notification.headers.Get("X-AegisFlow-Signature"); got != wantSignature {
		t.Fatalf("signature = %q, want %q", got, wantSignature)
	}
	if status, attempts, lastError := reviewNotificationRow(t, s, review.ID, EventRequested); status != notificationDelivered || attempts != 1 || lastError != "" {
		t.Fatalf("outbox row = status %q attempts %d error %q", status, attempts, lastError)
	}
}

// TestReviewNotifierWithoutCAFailsAndRetries proves the secure default: without
// the private CA the review delivery fails at the TLS handshake and the outbox
// row stays pending with a sanitized error, so it will be retried.
func TestReviewNotifierWithoutCAFailsAndRetries(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := ca.NewTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	systemRoots, err := tlsutil.Build("", false, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	s, registry, _ := testNotificationService(t, Options{
		WebhookURL: server.URL, WebhookTimeout: 5 * time.Second, TLSConfig: systemRoots,
	})
	project := createProject(t, registry, adminActor, "tls-review-untrusted", "public")
	review := createReview(t, s, adminActor, project.ID)
	s.deliverNotifications(context.Background(), testReviewNotifierLogger())
	status, attempts, lastError := reviewNotificationRow(t, s, review.ID, EventRequested)
	if status != notificationPending || attempts != 1 || lastError != "network error" {
		t.Fatalf("first attempt = status %q attempts %d error %q", status, attempts, lastError)
	}
	if _, err = s.db.Exec(`UPDATE review_notifications SET next_attempt_at=0 WHERE review_id=$1`, review.ID); err != nil {
		t.Fatal(err)
	}
	s.deliverNotifications(context.Background(), testReviewNotifierLogger())
	status, attempts, lastError = reviewNotificationRow(t, s, review.ID, EventRequested)
	if status != notificationPending || attempts != 2 || lastError != "network error" {
		t.Fatalf("second attempt = status %q attempts %d error %q", status, attempts, lastError)
	}
}

// TestReviewNotifierInsecureSkipVerify proves the explicit debug override also
// reaches an untrusted TLS receiver; production should prefer the CA bundle.
func TestReviewNotifierInsecureSkipVerify(t *testing.T) {
	ca := tlstest.NewCA(t)
	server := ca.NewTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); !strings.HasPrefix(got, "AegisFlow-review-webhook") {
			t.Errorf("user agent = %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	insecure, err := tlsutil.Build("", true, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	s, registry, _ := testNotificationService(t, Options{
		WebhookURL: server.URL, WebhookTimeout: 5 * time.Second, TLSConfig: insecure,
	})
	project := createProject(t, registry, adminActor, "tls-review-insecure", "public")
	review := createReview(t, s, adminActor, project.ID)
	s.deliverNotifications(context.Background(), testReviewNotifierLogger())
	if status, attempts, lastError := reviewNotificationRow(t, s, review.ID, EventRequested); status != notificationDelivered || attempts != 1 || lastError != "" {
		t.Fatalf("outbox row = status %q attempts %d error %q", status, attempts, lastError)
	}
}
