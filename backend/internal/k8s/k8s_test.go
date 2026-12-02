package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

func TestValidateAPIServer(t *testing.T) {
	valid := []string{"https://k8s.example.com", "https://k8s.example.com/", "http://127.0.0.1:6443", "http://localhost:6443"}
	for _, value := range valid {
		if _, err := validateAPIServer(value); err != nil {
			t.Fatalf("valid %q rejected: %v", value, err)
		}
	}
	invalid := []string{
		"http://example.com",
		"ftp://k8s.example.com",
		"https://user:pass@k8s.example.com",
		"https://k8s.example.com/api",
		"https://k8s.example.com?x=1",
		"not-a-url",
	}
	for _, value := range invalid {
		if _, err := validateAPIServer(value); !errors.Is(err, ErrValidation) {
			t.Fatalf("invalid %q accepted: %v", value, err)
		}
	}
}

func TestValidateClusterInput(t *testing.T) {
	valid := ClusterInput{Name: "dev", APIServer: "https://k8s.example.com", Token: "token"}
	if _, err := validateClusterInput(valid); err != nil {
		t.Fatal(err)
	}
	for _, input := range []ClusterInput{
		{Name: "Bad Name", APIServer: "https://k8s.example.com", Token: "t"},
		{Name: "dev", APIServer: "https://k8s.example.com", Token: ""},
		{Name: "dev", APIServer: "https://k8s.example.com", Token: "bad\ntoken"},
		{Name: "dev", APIServer: "https://k8s.example.com", Token: "t", CAPEM: "not pem"},
	} {
		if _, err := validateClusterInput(input); !errors.Is(err, ErrValidation) {
			t.Fatalf("accepted %+v: %v", input, err)
		}
	}
}

func TestWorkloadResource(t *testing.T) {
	for _, kind := range []string{"deployment", "deployments", "statefulset", "statefulsets", "daemonset", "daemonsets"} {
		if _, err := workloadResource(kind); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if _, err := workloadResource("cronjob"); !errors.Is(err, ErrValidation) {
		t.Fatalf("cronjob accepted: %v", err)
	}
}

func TestNewClientRejectsInvalidCA(t *testing.T) {
	if _, err := newClient(credentials{Token: "t", CAPEM: "not a certificate"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid CA = %v", err)
	}
	if _, err := newClient(credentials{Token: "t"}); err != nil {
		t.Fatal(err)
	}
}

func TestTrimText(t *testing.T) {
	if got := trimText("  hello\nworld\t ", 20); got != "hello world" {
		t.Fatalf("trimText = %q", got)
	}
	if got := trimText(strings.Repeat("界", 5), 3); got != "界界界" {
		t.Fatalf("rune trim = %q", got)
	}
	if boolInt(true) != 1 || boolInt(false) != 0 {
		t.Fatal("boolInt mismatch")
	}
}

func TestCreateClusterWithoutSecretKey(t *testing.T) {
	service := New(nil, nil)
	_, err := service.CreateCluster(context.Background(), auth.Actor{ID: "actor", TenantID: "tenant"}, ClusterInput{
		Name: "dev", APIServer: "https://k8s.example.com", Token: "token",
	})
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconfigured create = %v", err)
	}
}

func TestNameValidation(t *testing.T) {
	if _, err := validateName("default", "namespace"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "Bad", "a..b", strings.Repeat("a", 254)} {
		if _, err := validateName(name, "namespace"); !errors.Is(err, ErrValidation) {
			t.Fatalf("accepted %q: %v", name, err)
		}
	}
}
