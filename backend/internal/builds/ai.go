package builds

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/ai"
	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

var (
	// ErrAIDisabled means no provider is configured. The HTTP layer maps it to
	// 503 and the feature stays completely absent until an operator opts in.
	ErrAIDisabled = errors.New("ai is not configured")
	// ErrAIUnavailable means the provider failed (transport, timeout, non-2xx
	// or an invalid model response). Callers may retry; nothing was stored.
	ErrAIUnavailable = errors.New("ai is unavailable")
)

// WithAI wires the optional diagnosis client. A nil client keeps the feature
// disabled while leaving every other build path unchanged.
func (s *Service) WithAI(client *ai.Client) *Service {
	s.aiClient = client
	return s
}

// attachDiagnosis loads the cached diagnosis for a build detail read. The
// column is nullable and is only filled after a diagnosis has been generated.
func (s *Service) attachDiagnosis(ctx context.Context, build *Build) error {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT ai_diagnosis FROM builds WHERE id=$1 AND tenant_id=$2`, build.ID, build.TenantID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	var diagnosis ai.Diagnosis
	if err = json.Unmarshal(raw, &diagnosis); err != nil {
		return fmt.Errorf("decode build diagnosis: %w", err)
	}
	build.AIDiagnosis = &diagnosis
	return nil
}

// GetDiagnosis returns the cached diagnosis of one visible build. It never
// calls the model; a build that has not been diagnosed returns ErrNotFound.
func (s *Service) GetDiagnosis(ctx context.Context, actor auth.Actor, buildID string) (*ai.Diagnosis, error) {
	build, err := s.Get(ctx, actor, buildID)
	if err != nil {
		return nil, err
	}
	if build.AIDiagnosis == nil {
		return nil, ErrNotFound
	}
	return build.AIDiagnosis, nil
}

// Diagnose generates (or returns the cached) diagnosis for one terminal build.
// The model only sees the build metadata and the already-redacted log tail; it
// never receives the build command, environment or project secrets.
func (s *Service) Diagnose(ctx context.Context, actor auth.Actor, buildID string, refresh bool) (*ai.Diagnosis, error) {
	if s.aiClient == nil {
		return nil, ErrAIDisabled
	}
	build, err := s.Get(ctx, actor, buildID)
	if err != nil {
		return nil, err
	}
	switch build.Status {
	case StatusFailed, StatusCancelled, StatusInterrupted:
	default:
		return nil, fmt.Errorf("%w: only failed, cancelled or interrupted builds can be diagnosed", ErrValidation)
	}
	if build.AIDiagnosis != nil && !refresh {
		return build.AIDiagnosis, nil
	}
	lines, err := s.recentLogLines(ctx, buildID, 300)
	if err != nil {
		return nil, err
	}
	input := ai.BuildInfo{Number: build.BuildNumber, Status: build.Status, Branch: build.Branch, Logs: lines}
	for _, stage := range build.Stages {
		input.Stages = append(input.Stages, ai.StageInfo{Name: stage.Name, Status: stage.Status, ExitCode: stage.ExitCode})
	}
	started := time.Now()
	diagnosis, err := s.aiClient.Diagnose(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAIUnavailable, err)
	}
	latency := time.Since(started).Milliseconds()
	payload, err := json.Marshal(diagnosis)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE builds SET ai_diagnosis=$1 WHERE id=$2 AND tenant_id=$3`, payload, build.ID, actor.TenantID); err != nil {
		return nil, err
	}
	detail := fmt.Sprintf("model=%s prompt=%s confidence=%s anchors=%d latencyMs=%d", diagnosis.Model, diagnosis.PromptVersion, diagnosis.Confidence, len(diagnosis.Anchors), latency)
	if err = writeAudit(ctx, tx, actor, "build.diagnose", build.ID, detail); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &diagnosis, nil
}

// recentLogLines returns the newest events in chronological order. The model
// input is bounded again by the ai package before it is sent.
func (s *Service) recentLogLines(ctx context.Context, buildID string, limit int) ([]ai.LogLine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,stream,message FROM build_log_events WHERE build_id=$1 ORDER BY id DESC LIMIT $2`, buildID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lines := make([]ai.LogLine, 0, limit)
	for rows.Next() {
		var line ai.LogLine
		if err := rows.Scan(&line.Seq, &line.Stream, &line.Message); err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for left, right := 0, len(lines)-1; left < right; left, right = left+1, right-1 {
		lines[left], lines[right] = lines[right], lines[left]
	}
	return lines, nil
}
