// Package builds is the build pipeline: enqueue, claim, optionally clone the
// project repository into a temporary working directory, execute with a
// timeout and a workspace size cap, capture logs, and expose polling reads.
// Business logic never depends on Gin.
package builds

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/ai"
	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
)

var (
	ErrValidation = errors.New("validation failed")
	ErrConflict   = errors.New("conflict")
	ErrNotFound   = errors.New("not found")
)

const (
	StatusQueued      = "queued"
	StatusRunning     = "running"
	StatusSucceeded   = "succeeded"
	StatusFailed      = "failed"
	StatusCancelled   = "cancelled"
	StatusInterrupted = "interrupted"
)

// Build stage statuses. A stage is created queued with the build, becomes
// running before its command starts, and settles in exactly one terminal state:
// succeeded (exit code 0), failed (non-zero exit or a start failure), cancelled
// (the build was cancelled, timed out, interrupted by a shutdown or stopped by
// the disk watchdog while the stage ran) or skipped (a previous stage already
// failed/cancelled, so this one never started).
const (
	StageQueued    = "queued"
	StageRunning   = "running"
	StageSucceeded = "succeeded"
	StageFailed    = "failed"
	StageCancelled = "cancelled"
	StageSkipped   = "skipped"
)

// Terminal reports whether a status is final, so streaming readers know when a
// build can no longer change.
func Terminal(status string) bool {
	switch status {
	case StatusSucceeded, StatusFailed, StatusCancelled, StatusInterrupted:
		return true
	default:
		return false
	}
}

type Build struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	// TenantID is the owning tenant. It is server-side only: the API never
	// exposes another tenant's rows, so the field is not part of the JSON
	// contract. The worker carries it when it claims a row so its log writes and
	// any future tenant-scoped side effect never fall back to a default tenant.
	TenantID    string `json:"-"`
	BuildNumber int64  `json:"buildNumber"`
	Status      string `json:"status"`
	Branch      string `json:"branch"`
	Command     string `json:"command"`
	// RepoURL is the project repository snapshot taken at enqueue time. Empty
	// means the build ran without cloning, in an empty workspace.
	RepoURL     string `json:"repoUrl"`
	TriggeredBy string `json:"triggeredBy"`
	CreatedAt   int64  `json:"createdAt"`
	StartedAt   int64  `json:"startedAt"`
	FinishedAt  int64  `json:"finishedAt"`
	// Stages is the multi-stage snapshot taken at trigger time, ordered by
	// position. It is only filled by reads/creations that return one build
	// (detail, trigger, retry); list pages omit it to keep the page payload
	// small. Builds created before schema v22 have no stage rows and therefore
	// omit the field as well; their command field is the whole build.
	Stages []BuildStage `json:"stages,omitempty"`
	// AIDiagnosis is the cached, validated model output for this build. It is
	// filled only on the detail read (and after a diagnosis is generated);
	// list pages omit it. Nil means no diagnosis has been requested.
	AIDiagnosis *ai.Diagnosis `json:"aiDiagnosis,omitempty"`
}

// BuildStage is one immutable command snapshot of a build (name and command are
// copied from the project configuration at trigger time) plus its live execution
// outcome. Missing timestamps/exit code mean "not started / no process
// outcome", so they are pointers instead of the zero-value convention used by
// the parent build row.
type BuildStage struct {
	Position   int    `json:"position"`
	Name       string `json:"name"`
	Command    string `json:"command"`
	Status     string `json:"status"`
	StartedAt  *int64 `json:"startedAt,omitempty"`
	FinishedAt *int64 `json:"finishedAt,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
}

type LogEvent struct {
	ID        int64  `json:"id"`
	BuildID   string `json:"buildId"`
	Stream    string `json:"stream"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"createdAt"`
}

const (
	// Log lines longer than this are byte-truncated (runes split safely).
	maxLineBytes = 4096
	// A build stops recording output past this many events; one system line
	// marks the truncation.
	maxLogEvents = 5000
	// Upper bound of a single logs response.
	maxLogPageSize = 1000
	// maxBuildWorkers caps concurrent build executions per replica. The
	// configuration layer validates the same range so a typo fails startup
	// instead of being clamped silently.
	maxBuildWorkers = 16
)

type Service struct {
	db         *sql.DB
	projects   *projects.Service
	timeout    time.Duration
	maxEvents  int
	leaseRetry time.Duration
	sandbox    Sandbox
	// aiClient is the optional OpenAI-compatible provider. Nil disables the
	// diagnosis feature; the HTTP layer then answers 503.
	aiClient *ai.Client
	// workers is how many build executions this replica runs concurrently while
	// it holds the deployment-wide worker lease (AEGIS_BUILD_WORKERS, default
	// 1). The lease still allows only one replica to execute builds at a time:
	// this is per-replica concurrency, not a second worker. workerMu guards it
	// together with the per-worker wake channels below.
	workers  int
	workerMu sync.Mutex
	// wakes holds one buffered wake channel per execution goroutine. A trigger
	// nudges every worker at once so N queued builds can start immediately;
	// each worker drains its channel before it sleeps again, so a wake that
	// arrives while the worker is busy is not lost.
	wakes []chan struct{}
	// shutdownGrace bounds how long run waits for its executions after their
	// context is cancelled; zero uses defaultWorkerShutdownGrace. Tests shrink
	// it; production never changes it.
	shutdownGrace time.Duration
	// Source policy and workspace cap; zero values mean "no clone, no cap",
	// which keeps the test helpers on the pre-④c path.
	cloneEnabled   bool
	allowLocalRepo bool
	diskLimit      int64
	// repoCredentials resolves the stored private-repository credential of a
	// project for the worker. Nil keeps the credential-free behavior; the
	// interface (primitives only) keeps this package independent of the
	// credential store, so tests can inject a fake without PostgreSQL.
	repoCredentials RepoCredentialProvider
	// Build-artifact storage (batch H3, backend switch in batch 5). artifactStore
	// nil disables collection and download entirely; a local store additionally
	// keeps artifactRoot for path-free failure messages, while the S3 backend has
	// no host path at all. The limits always have the documented defaults.
	artifactStore    artifactStore
	artifactRoot     string
	artifactMaxBytes int64
	artifactMaxFiles int
	// Signed artifact distribution (batch "产物分发"). The secret is the master
	// switch: without it no URL is generated, deployment payloads stay
	// URL-free and the public download endpoint answers 503, so the existing
	// authenticated download is completely unchanged.
	artifactDownloadSecret []byte
	artifactPublicBaseURL  string
	artifactDownloadTTL    time.Duration
	// Build-cache storage (batch 2). buildCacheRoot empty disables restore and
	// save entirely; the per-entry limits always have the documented defaults.
	// cacheLockTimeout/cacheLockRetry are zero in production (the documented
	// 30s/100ms defaults apply); tests shrink them.
	buildCacheRoot     string
	buildCacheMaxBytes int64
	buildCacheMaxFiles int
	cacheLockTimeout   time.Duration
	cacheLockRetry     time.Duration
}

// RepoCredential is the plaintext repository credential injected into one git
// clone: either an HTTPS token (Kind https_token) or an SSH deploy key plus its
// known_hosts file (Kind ssh_key). It exists only in worker memory: it is never
// stored, logged, audited or placed on a command line. RepoURL is the repository
// URL the credential was saved for (schema v25); the worker only injects the
// credential when this value equals the build's repo_url snapshot, so a project
// repoUrl edit can never redirect an existing credential to another host. Kind
// must match the build repository transport, otherwise the build fails closed.
type RepoCredential struct {
	Kind       string
	Username   string
	Token      string
	PrivateKey string
	KnownHosts string
	RepoURL    string
}

// ErrRepoCredentialURLMismatch is the generic worker failure for a credential
// that is bound to a different repository URL (or to no URL at all). It never
// contains credential material and is also the message written to the build log:
// the operator must re-save the credential for the current repository.
var ErrRepoCredentialURLMismatch = errors.New("repository credential is bound to a different repository URL; re-save it for the current repository")

// RepoCredentialProvider resolves a project's repository credential for the
// build worker. ok is false when the project has no credential (clone without
// one); err reports a load/decrypt failure, and the worker must fail the build
// instead of retrying unauthenticated (no silent degradation). The returned
// RepoURL is the URL snapshot the credential is bound to; the worker compares it
// with the build's repo_url before injecting anything. Implemented by
// internal/repoauth and adapted in cmd/server so builds never imports the
// credential store.
type RepoCredentialProvider interface {
	ForBuild(ctx context.Context, projectID string) (credential RepoCredential, ok bool, err error)
}

// WithRepoCredentials wires the credential provider. A nil argument keeps the
// credential-free path (public repositories and local test builds).
func (s *Service) WithRepoCredentials(provider RepoCredentialProvider) *Service {
	s.repoCredentials = provider
	return s
}

// New uses the default execution timeout of ten minutes.
func New(db *sql.DB, projectRegistry *projects.Service) *Service {
	return newWithLimits(db, projectRegistry, 10*time.Minute, maxLogEvents)
}

// WithTimeout replaces the per-build execution deadline; a non-positive value
// keeps the current one. Callers wire it from AEGIS_BUILD_TIMEOUT: the service
// constructor cannot see configuration, and a silently ignored timeout would
// leave long builds running for the default ten minutes.
func (s *Service) WithTimeout(timeout time.Duration) *Service {
	if timeout > 0 {
		s.timeout = timeout
	}
	return s
}

// WithWorkers sets how many builds this replica executes concurrently while it
// holds the deployment-wide worker lease (AEGIS_BUILD_WORKERS, default 1). The
// lease keeps the "one replica executes builds at a time" rule; the value only
// adds concurrency inside the lease holder. A non-positive value keeps the
// current setting (the serial default) and a value above maxBuildWorkers is
// clamped there; the configuration layer already rejects both so this setter
// only protects other callers. It must be called before the worker starts.
func (s *Service) WithWorkers(workers int) *Service {
	if workers < 1 {
		return s
	}
	if workers > maxBuildWorkers {
		workers = maxBuildWorkers
	}
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	s.workers = workers
	s.wakes = newWakeChannels(workers)
	return s
}

// workerState snapshots the configured concurrency and its wake channels for
// one worker run. The channels are rebuilt if a caller changed the setting
// between runs; WithWorkers is documented as pre-start configuration, so no
// channel is closed and no wake is lost in a way the initial drain cannot fix.
func (s *Service) workerState() (int, []chan struct{}) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.workers < 1 {
		s.workers = 1
	}
	if len(s.wakes) != s.workers {
		s.wakes = newWakeChannels(s.workers)
	}
	return s.workers, s.wakes
}

// workerCount reports the configured per-replica build concurrency. It is safe
// to call while the worker runs and is used for the lease log line.
func (s *Service) workerCount() int {
	workers, _ := s.workerState()
	return workers
}

// newWakeChannels creates one buffered wake channel per execution goroutine.
func newWakeChannels(workers int) []chan struct{} {
	wakes := make([]chan struct{}, workers)
	for index := range wakes {
		wakes[index] = make(chan struct{}, 1)
	}
	return wakes
}

func newWithLimits(db *sql.DB, projectRegistry *projects.Service, timeout time.Duration, maxEvents int) *Service {
	return &Service{db: db, projects: projectRegistry, timeout: timeout, maxEvents: maxEvents, workers: 1, wakes: newWakeChannels(1), shutdownGrace: defaultWorkerShutdownGrace, leaseRetry: defaultLeaseRetry}
}

const buildColumns = `id,tenant_id,project_id,build_number,status,branch,command,repo_url,triggered_by,created_at,started_at,finished_at`

// buildColumnsQualified is buildColumns with the table alias needed by the
// visibility join: reads embed projects.VisiblePredicate, so a build of an
// invisible or other-tenant project is not found rather than forbidden.
const buildColumnsQualified = `b.id,b.tenant_id,b.project_id,b.build_number,b.status,b.branch,b.command,b.repo_url,b.triggered_by,b.created_at,b.started_at,b.finished_at`

type rowScanner interface{ Scan(dest ...any) error }

func newID() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// writeAudit records a build operation in the shared audit trail inside the
// caller's transaction, so the state change and its audit row commit together.
// The detail never contains the command: it may hold secrets from the project.
func writeAudit(ctx context.Context, tx *sql.Tx, actor auth.Actor, action, objectID, detail string) error {
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO auth_audit(id,tenant_id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id)
	 VALUES($1,$2,$3,$4,$5,$6,'build',$7,'success',$8,$9)`, id, actor.TenantID, time.Now().Unix(), actor.ID, actor.Username, action, objectID, detail, actor.RequestID)
	return err
}

func scanBuild(row rowScanner) (*Build, error) {
	var b Build
	if err := row.Scan(&b.ID, &b.TenantID, &b.ProjectID, &b.BuildNumber, &b.Status, &b.Branch, &b.Command, &b.RepoURL, &b.TriggeredBy, &b.CreatedAt, &b.StartedAt, &b.FinishedAt); err != nil {
		return nil, err
	}
	return &b, nil
}

// stageColumns is the column list shared by every build_stages read.
const stageColumns = `position,name,command,status,started_at,finished_at,exit_code`

// rowsQuerier is satisfied by *sql.DB and *sql.Tx; stage reads happen both on the
// request path (detail) and inside the trigger transaction (snapshot).
type rowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanBuildStage(row rowScanner) (*BuildStage, error) {
	var stage BuildStage
	var startedAt, finishedAt, exitCode sql.NullInt64
	if err := row.Scan(&stage.Position, &stage.Name, &stage.Command, &stage.Status, &startedAt, &finishedAt, &exitCode); err != nil {
		return nil, err
	}
	if startedAt.Valid {
		value := startedAt.Int64
		stage.StartedAt = &value
	}
	if finishedAt.Valid {
		value := finishedAt.Int64
		stage.FinishedAt = &value
	}
	if exitCode.Valid {
		value := int(exitCode.Int64)
		stage.ExitCode = &value
	}
	return &stage, nil
}

// loadBuildStages reads one build's stage snapshot in position order. An empty
// result means the build predates schema v22 (or its project had no stage rows
// at trigger time); the worker and the detail API fall back to the legacy
// single command then.
func loadBuildStages(ctx context.Context, q rowsQuerier, buildID string) ([]BuildStage, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+stageColumns+` FROM build_stages WHERE build_id=$1 ORDER BY position`, buildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stages := make([]BuildStage, 0)
	for rows.Next() {
		stage, err := scanBuildStage(rows)
		if err != nil {
			return nil, err
		}
		stages = append(stages, *stage)
	}
	return stages, rows.Err()
}

// projectStagesSnapshot reads a project's configured stages inside the trigger
// transaction (serialized by the project row lock) and turns them into queued
// build stage snapshots. Positions are contiguous from 0 in list order.
func projectStagesSnapshot(ctx context.Context, tx *sql.Tx, projectID string) ([]BuildStage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name,command FROM project_build_stages WHERE project_id=$1 ORDER BY position`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stages := make([]BuildStage, 0)
	for rows.Next() {
		var name, command string
		if err := rows.Scan(&name, &command); err != nil {
			return nil, err
		}
		stages = append(stages, BuildStage{Position: len(stages), Name: name, Command: command, Status: StageQueued})
	}
	return stages, rows.Err()
}

// insertBuildStages writes the trigger-time snapshot in the build's transaction:
// the build row and its stages commit together, so the worker never sees one
// without the other.
func insertBuildStages(ctx context.Context, tx *sql.Tx, buildID string, stages []BuildStage) error {
	for _, stage := range stages {
		if _, err := tx.ExecContext(ctx, `INSERT INTO build_stages(build_id,position,name,command,status) VALUES($1,$2,$3,$4,$5)`,
			buildID, stage.Position, stage.Name, stage.Command, StageQueued); err != nil {
			return err
		}
	}
	return nil
}

// Trigger enqueues a build. The project must exist, be active, and carry a
// build command; the row lock serializes the per-project number sequence.
func (s *Service) Trigger(ctx context.Context, actor auth.Actor, projectID, branch string) (*Build, error) {
	return s.enqueue(ctx, actor, projectID, branch, "build.trigger", "")
}

// Retry enqueues a new build for the branch of an existing terminal build. The
// command comes from the project's current configuration, so a retry after
// fixing the command builds the fix; the original row stays as the historical
// record of what ran. Queued and running builds cannot be retried (409).
func (s *Service) Retry(ctx context.Context, actor auth.Actor, id string) (*Build, error) {
	if !auth.ValidID(id) {
		return nil, fmt.Errorf("%w: invalid build id", ErrValidation)
	}
	original, err := s.Get(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if !Terminal(original.Status) {
		return nil, fmt.Errorf("%w: only terminal builds can be retried", ErrConflict)
	}
	return s.enqueue(ctx, actor, original.ProjectID, original.Branch, "build.retry", fmt.Sprintf(" retry_of=%d", original.BuildNumber))
}

// enqueue inserts a queued build and commits its audit row in the same
// transaction. action distinguishes a fresh trigger from a retry; detailSuffix
// carries the retry provenance and never contains the command.
func (s *Service) enqueue(ctx context.Context, actor auth.Actor, projectID, branch, action, detailSuffix string) (*Build, error) {
	if !auth.ValidID(projectID) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if len(branch) > 128 {
		return nil, fmt.Errorf("%w: branch too long", ErrValidation)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var status, command, defaultBranch, repoURL string
	var count int64
	isAdmin, userID := projects.VisibilityArgs(actor)
	// The visibility predicate runs inside the locking read: triggering a build
	// on an invisible project is a 404, exactly like reading it.
	err = tx.QueryRowContext(ctx, `SELECT p.status,p.build_command,p.default_branch,p.repo_url,p.build_count FROM projects p
	 WHERE p.id=$1 AND `+projects.VisiblePredicate("p", 2, 3, 4)+` FOR UPDATE`, projectID, actor.TenantID, isAdmin, userID).Scan(&status, &command, &defaultBranch, &repoURL, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != projects.StatusActive {
		return nil, fmt.Errorf("%w: archived project cannot start builds", ErrConflict)
	}
	// A project saved before the project-level validation existed may still hold
	// an inline-credential URL. Reject it here, explicitly, instead of relying
	// on the clone step: the build JSON echoes the snapshot and the rejection
	// tells the caller to use the encrypted credential store.
	if projects.RepoURLHasInlineCredentials(repoURL) {
		return nil, fmt.Errorf("%w: the project repository URL embeds a username or password; remove the inline credentials and save a repository credential instead", ErrValidation)
	}
	// Visibility decided whether the row was found; the maintainer overlay then
	// decides whether this actor may start work on the project.
	if err = s.projects.AuthorizeWrite(ctx, tx, actor, projectID); err != nil {
		return nil, err
	}
	// Snapshot the project's stages in the same transaction as the build row
	// (the project row is locked above, so a concurrent stage edit serializes
	// against this trigger). Projects without stage rows keep the legacy
	// single-command behavior: one implicit stage named "build". The legacy
	// builds.command column stores the whole command in single-command mode and
	// the first stage's command when stages are configured, so old clients and
	// logs keep showing a meaningful command snapshot.
	stages, err := projectStagesSnapshot(ctx, tx, projectID)
	if err != nil {
		return nil, err
	}
	compatCommand := command
	if len(stages) == 0 {
		if command == "" {
			return nil, fmt.Errorf("%w: project has no build command configured", ErrValidation)
		}
		stages = []BuildStage{{Position: 0, Name: "build", Command: command, Status: StageQueued}}
	} else {
		compatCommand = stages[0].Command
	}
	if branch == "" {
		branch = defaultBranch
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	build := &Build{ID: id, TenantID: actor.TenantID, ProjectID: projectID, BuildNumber: count + 1, Status: StatusQueued, Branch: branch, Command: compatCommand, RepoURL: repoURL, TriggeredBy: actor.ID, CreatedAt: now, Stages: stages}
	if _, err = tx.ExecContext(ctx, `INSERT INTO builds(id,tenant_id,project_id,build_number,status,branch,command,repo_url,triggered_by,created_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, id, actor.TenantID, projectID, build.BuildNumber, StatusQueued, branch, compatCommand, repoURL, actor.ID, now); err != nil {
		return nil, err
	}
	if err = insertBuildStages(ctx, tx, id, stages); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE projects SET build_count=$2 WHERE id=$1 AND tenant_id=$3`, projectID, build.BuildNumber, actor.TenantID); err != nil {
		return nil, err
	}
	if err = writeAudit(ctx, tx, actor, action, id, fmt.Sprintf("project=%s build=%d%s", projectID, build.BuildNumber, detailSuffix)); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	s.wake()
	return build, nil
}

// wake nudges every build worker without blocking the request path. Each
// worker has its own buffered channel so one trigger can start as many queued
// builds as there are workers; an already-pending wake is coalesced.
func (s *Service) wake() {
	s.workerMu.Lock()
	wakes := s.wakes
	s.workerMu.Unlock()
	for _, wake := range wakes {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// StatusCounts reports how many builds exist per status. Every known status is
// present even when the count is zero so a metrics scrape always exposes the
// same series. It is intentionally visibility-free: it is a deployment-wide
// operational signal, only exposed through the separate metrics listener.
func (s *Service) StatusCounts(ctx context.Context) (map[string]int, error) {
	counts := map[string]int{
		StatusQueued: 0, StatusRunning: 0, StatusSucceeded: 0,
		StatusFailed: 0, StatusCancelled: 0, StatusInterrupted: 0,
	}
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM builds GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		counts[status] = count
	}
	return counts, rows.Err()
}

// getByID is the internal, visibility-free read used by the worker's status
// watchdog: the worker must observe cancellation and shutdown regardless of who
// triggered the build. Request paths always go through Get.
func (s *Service) getByID(ctx context.Context, id string) (*Build, error) {
	build, err := scanBuild(s.db.QueryRowContext(ctx, `SELECT `+buildColumns+` FROM builds WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return build, nil
}

// Get returns one build the actor may see. A build whose project is invisible
// to the actor is reported as ErrNotFound (404) to avoid enumeration.
func (s *Service) Get(ctx context.Context, actor auth.Actor, id string) (*Build, error) {
	if !auth.ValidID(id) {
		return nil, fmt.Errorf("%w: invalid build id", ErrValidation)
	}
	isAdmin, userID := projects.VisibilityArgs(actor)
	build, err := scanBuild(s.db.QueryRowContext(ctx, `SELECT `+buildColumnsQualified+` FROM builds b
	 JOIN projects p ON p.id=b.project_id
	 WHERE b.id=$1 AND `+projects.VisiblePredicate("p", 2, 3, 4), id, actor.TenantID, isAdmin, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// The detail read carries the stage snapshot. List pages deliberately do
	// not load stages (the page stays small); a build created before schema v22
	// has no rows and therefore omits the field.
	stages, err := loadBuildStages(ctx, s.db, build.ID)
	if err != nil {
		return nil, err
	}
	if len(stages) > 0 {
		build.Stages = stages
	}
	if err = s.attachDiagnosis(ctx, build); err != nil {
		return nil, err
	}
	return build, nil
}

// List pages the builds of projects the actor may see, newest first; projectID
// may be empty for all visible projects.
func (s *Service) List(ctx context.Context, actor auth.Actor, projectID string, limit, offset int) ([]Build, int, error) {
	if projectID != "" && !auth.ValidID(projectID) {
		return nil, 0, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be 1-100 and offset non-negative", ErrValidation)
	}
	isAdmin, userID := projects.VisibilityArgs(actor)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM builds b JOIN projects p ON p.id=b.project_id
	 WHERE ($1='' OR b.project_id=$1) AND `+projects.VisiblePredicate("p", 2, 3, 4), projectID, actor.TenantID, isAdmin, userID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+buildColumnsQualified+` FROM builds b
	 JOIN projects p ON p.id=b.project_id
	 WHERE ($1='' OR b.project_id=$1) AND `+projects.VisiblePredicate("p", 4, 5, 6)+`
	 ORDER BY b.created_at DESC,b.id DESC LIMIT $2 OFFSET $3`, projectID, limit, offset, actor.TenantID, isAdmin, userID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	list := make([]Build, 0)
	for rows.Next() {
		build, err := scanBuild(rows)
		if err != nil {
			return nil, 0, err
		}
		list = append(list, *build)
	}
	return list, total, rows.Err()
}

// Logs returns events after the exclusive cursor, oldest first. The cursor is
// the last event id the client saw; it doubles as the SSE resume sequence. The
// project join keeps the SSE fallback channel behind the same visibility rule.
func (s *Service) Logs(ctx context.Context, actor auth.Actor, buildID string, after int64, limit int) ([]LogEvent, error) {
	if !auth.ValidID(buildID) {
		return nil, fmt.Errorf("%w: invalid build id", ErrValidation)
	}
	if after < 0 {
		return nil, fmt.Errorf("%w: after must be non-negative", ErrValidation)
	}
	if limit < 1 || limit > maxLogPageSize {
		limit = 200
	}
	// Resolve the build first so an invisible project yields ErrNotFound rather
	// than an empty page the client cannot distinguish from "no output yet".
	if _, err := s.Get(ctx, actor, buildID); err != nil {
		return nil, err
	}
	isAdmin, userID := projects.VisibilityArgs(actor)
	rows, err := s.db.QueryContext(ctx, `SELECT e.id,e.build_id,e.stream,e.message,e.created_at FROM build_log_events e
	 JOIN builds b ON b.id=e.build_id
	 JOIN projects p ON p.id=b.project_id
	 WHERE e.build_id=$1 AND e.id>$2 AND `+projects.VisiblePredicate("p", 4, 5, 6)+`
	 ORDER BY e.id LIMIT $3`, buildID, after, limit, actor.TenantID, isAdmin, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]LogEvent, 0)
	for rows.Next() {
		var e LogEvent
		if err = rows.Scan(&e.ID, &e.BuildID, &e.Stream, &e.Message, &e.CreatedAt); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// Cancel moves a queued or running build to cancelled. The executing worker
// notices through its status watchdog and terminates the process. Repeating on
// an already-cancelled build is idempotent and writes no second audit row.
func (s *Service) Cancel(ctx context.Context, actor auth.Actor, id string) (*Build, error) {
	if !auth.ValidID(id) {
		return nil, fmt.Errorf("%w: invalid build id", ErrValidation)
	}
	// Resolve the build first: this applies visibility (404) and yields the
	// project whose maintainer overlay then decides whether cancelling is
	// allowed (403).
	current, err := s.Get(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if err = s.projects.AuthorizeWrite(ctx, s.db, actor, current.ProjectID); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	build, err := scanBuild(tx.QueryRowContext(ctx, `UPDATE builds SET status=$2, finished_at=CASE WHEN finished_at=0 THEN $3 ELSE finished_at END
	 WHERE id=$1 AND tenant_id=$6 AND status IN ($4,$5) RETURNING `+buildColumns, id, StatusCancelled, time.Now().Unix(), StatusQueued, StatusRunning, actor.TenantID))
	if errors.Is(err, sql.ErrNoRows) {
		// Distinguish "already cancelled" from "finished another way"; the re-read
		// also keeps the visibility check on the fallback path.
		fresh, freshErr := s.Get(ctx, actor, id)
		if freshErr != nil {
			return nil, freshErr
		}
		if fresh.Status == StatusCancelled {
			return fresh, nil
		}
		return nil, fmt.Errorf("%w: only queued or running builds can be cancelled", ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	if err = writeAudit(ctx, tx, actor, "build.cancel", build.ID, fmt.Sprintf("project=%s build=%d", build.ProjectID, build.BuildNumber)); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return build, nil
}

// RecoverInterrupted marks running builds interrupted. Call once at startup
// before the worker starts; correct for single-instance deployments. A stage
// that was executing when the process died is marked cancelled (there is no
// "interrupted" stage state; the parent build carries the interruption) and the
// stages that never started are marked skipped, so a detail page never shows a
// build whose stages are stuck "running" forever.
func (s *Service) RecoverInterrupted(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if _, err = tx.ExecContext(ctx, `UPDATE build_stages SET status=$1, finished_at=$2
	 WHERE status=$3 AND build_id IN (SELECT id FROM builds WHERE status=$4)`, StageCancelled, now, StageRunning, StatusRunning); err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE build_stages SET status=$1
	 WHERE status=$2 AND build_id IN (SELECT id FROM builds WHERE status=$3)`, StageSkipped, StageQueued, StatusRunning); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE builds SET status=$1, finished_at=$2 WHERE status=$3`, StatusInterrupted, now, StatusRunning)
	if err != nil {
		return 0, err
	}
	recovered, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return recovered, nil
}
