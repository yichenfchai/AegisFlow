package deployments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/yichenfchai/AegisFlow/backend/internal/ai"
	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

const aiModeGate = "gate"

var (
	// ErrAIGateBlocked means the project's aiMode=gate provider rated the
	// deployment high risk. Nothing was enqueued.
	ErrAIGateBlocked = errors.New("deployment blocked by ai risk gate")
	// ErrAIUnavailable means aiMode=gate could not obtain an assessment
	// (provider disabled, transport error or invalid output). The gate fails
	// closed instead of allowing a deployment it could not review.
	ErrAIUnavailable = errors.New("ai assessment unavailable")
)

// AIGateError carries the model's reasons for a blocked deployment. The HTTP
// layer only exposes these reasons, never the raw prompt or model response.
type AIGateError struct {
	Reasons []string
}

func (e *AIGateError) Error() string {
	if len(e.Reasons) == 0 {
		return "deployment blocked by ai risk gate"
	}
	return "deployment blocked by ai risk gate: " + strings.Join(e.Reasons, "; ")
}

func (e *AIGateError) Unwrap() error { return ErrAIGateBlocked }

// WithAI wires the optional assessment client. Nil keeps aiMode=off behavior
// for every project; aiMode=gate then fails closed at deployment creation.
func (s *Service) WithAI(client *ai.Client) *Service {
	s.aiClient = client
	return s
}

// assessDeployment applies the project's aiMode to one deployment attempt.
// off makes no call; advisory stores whatever the provider returns and never
// blocks; gate blocks a high-risk result and fails closed on any provider
// error. The assessment is stored on the deployment row by the caller.
func (s *Service) assessDeployment(ctx context.Context, tx *sql.Tx, actor auth.Actor, projectID, environment, version, buildID, reviewID, scanVerdict, aiMode string) (*ai.Assessment, error) {
	if aiMode == "" || aiMode == "off" {
		return nil, nil
	}
	if s.aiClient == nil {
		if aiMode == aiModeGate {
			return nil, ErrAIUnavailable
		}
		return nil, nil
	}
	var projectName string
	if err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id=$1 AND tenant_id=$2`, projectID, actor.TenantID).Scan(&projectName); err != nil {
		return nil, err
	}
	buildStatus := ""
	if buildID != "" {
		// Best effort: a missing build row is already rejected by the deploy
		// path; an empty status only makes the assessment more conservative.
		_ = tx.QueryRowContext(ctx, `SELECT status FROM builds WHERE id=$1 AND project_id=$2`, buildID, projectID).Scan(&buildStatus)
	}
	info := ai.DeployInfo{
		Project:        projectName,
		Environment:    environment,
		Version:        version,
		BuildStatus:    buildStatus,
		ScanVerdict:    scanVerdict,
		RequireReview:  reviewID != "",
		ReviewApproved: reviewID != "",
	}
	assessment, err := s.aiClient.Assess(ctx, info)
	if err != nil {
		if aiMode == aiModeGate {
			return nil, fmt.Errorf("%w: %v", ErrAIUnavailable, err)
		}
		slog.Default().Warn("ai deployment assessment skipped", "project", projectID, "error", err)
		return nil, nil
	}
	if aiMode == aiModeGate && assessment.RiskLevel == "high" {
		reasons := assessment.Reasons
		if len(reasons) > 3 {
			reasons = reasons[:3]
		}
		return &assessment, &AIGateError{Reasons: reasons}
	}
	return &assessment, nil
}
