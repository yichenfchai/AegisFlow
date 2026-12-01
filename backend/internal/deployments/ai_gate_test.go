package deployments

import (
	"context"
	"errors"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

// TestAssessDeploymentWithoutProvider pins the fail-closed split without a
// database: off never touches the provider, advisory degrades to no assessment,
// and gate refuses to proceed when no client is configured.
func TestAssessDeploymentWithoutProvider(t *testing.T) {
	service := &Service{}
	actor := auth.Actor{TenantID: "tenant", ID: "actor"}

	assessment, err := service.assessDeployment(context.Background(), nil, actor, "project", "production", "v1", "", "", "", "off")
	if err != nil || assessment != nil {
		t.Fatalf("off = %+v, %v", assessment, err)
	}

	assessment, err = service.assessDeployment(context.Background(), nil, actor, "project", "production", "v1", "", "", "", "advisory")
	if err != nil || assessment != nil {
		t.Fatalf("advisory without provider = %+v, %v", assessment, err)
	}

	assessment, err = service.assessDeployment(context.Background(), nil, actor, "project", "production", "v1", "", "", "", "gate")
	if !errors.Is(err, ErrAIUnavailable) || assessment != nil {
		t.Fatalf("gate without provider = %+v, %v", assessment, err)
	}
}

func TestAIGateError(t *testing.T) {
	err := &AIGateError{Reasons: []string{"缺少扫描结论", "构建状态未知"}}
	if !errors.Is(err, ErrAIGateBlocked) {
		t.Fatal("AIGateError must unwrap to ErrAIGateBlocked")
	}
	if got := err.Error(); got == "" || !contains(got, "缺少扫描结论") {
		t.Fatalf("error text = %q", got)
	}
}

func contains(value, part string) bool {
	for i := 0; i+len(part) <= len(value); i++ {
		if value[i:i+len(part)] == part {
			return true
		}
	}
	return false
}
