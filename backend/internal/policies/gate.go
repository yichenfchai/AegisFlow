package policies

import (
	"context"
	"database/sql"
	"errors"
)

// DeploymentGate returns the per-project gate inputs a deployment must apply
// inside the caller's transaction. It exists so the deployment service can read
// the policy and the project's latest scan verdict in the same snapshot as the
// deployment insert without importing this package: the method returns plain
// primitives, which lets internal/deployments declare its own small interface.
//
// The returned values are the effective gate inputs, not a decision: the
// deployment service combines requireReview with its environment review gate,
// compares latestScanVerdict with requiredScanVerdict, and applies aiMode (off,
// advisory or gate) to the optional AI assessment. A project with no policy row
// yields the disabled defaults, including aiMode=off.
//
// Scans are ordered exactly like the scan list (received_at DESC, id DESC), so
// "latest scan" means the same row a reader sees first.
func (s *Service) DeploymentGate(ctx context.Context, tx *sql.Tx, projectID string) (requireReview bool, requiredScanVerdict, latestScanVerdict, aiMode string, err error) {
	requiredScanVerdict = RequiredScanVerdictNone
	aiMode = AIModeOff
	err = tx.QueryRowContext(ctx, `SELECT require_review,required_scan_verdict,ai_mode FROM project_policies WHERE project_id=$1`,
		projectID).Scan(&requireReview, &requiredScanVerdict, &aiMode)
	if errors.Is(err, sql.ErrNoRows) {
		// No row is the default (all gates off); keep reading the latest scan
		// anyway so tests and future policy extensions share one query shape.
		err = nil
		requiredScanVerdict = RequiredScanVerdictNone
		aiMode = AIModeOff
	}
	if err != nil {
		return false, "", "", "", err
	}
	var verdict sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT verdict FROM scans WHERE project_id=$1
	 ORDER BY received_at DESC,id DESC LIMIT 1`, projectID).Scan(&verdict)
	if errors.Is(err, sql.ErrNoRows) {
		return requireReview, requiredScanVerdict, "", aiMode, nil
	}
	if err != nil {
		return false, "", "", "", err
	}
	return requireReview, requiredScanVerdict, verdict.String, aiMode, nil
}
