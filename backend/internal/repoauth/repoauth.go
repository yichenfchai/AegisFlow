// Package repoauth owns the private repository credential of a project (batch
// H1): an HTTPS token, stored encrypted at rest and resolved in plaintext only
// by the build worker for the duration of one clone.
//
// Scope: kind https_token only — an optional username plus a token/password
// (GitHub PAT, GitLab token, private registry password, ...). SSH private keys
// are deliberately not implemented: Set answers ErrValidation with a clear
// message and the documentation lists SSH as a later boundary. A project whose
// repoUrl is not http(s) (file:///, git@, local paths) cannot carry a
// credential and Set answers ErrValidation; plain http is accepted only for a
// loopback host (localhost, 127.0.0.0/8, ::1) because the token travels as a
// cleartext Basic header otherwise.
//
// Security properties:
//   - the token is never stored in plaintext; ciphertext is AES-256-GCM with the
//     shared secretbox layout [12-byte nonce][ciphertext+tag] and AAD
//     aegisflow:repo_credential:<project_id>, so a blob cannot be swapped to
//     another project;
//   - every row stores the project repo_url it was saved for (schema v25).
//     ForBuild returns that snapshot and the build worker refuses to inject the
//     token when it differs from the build's repo_url (or is empty), so a later
//     project repoUrl edit can never redirect an existing token to another
//     host;
//   - there is no read path that returns the token: GetMetadata exposes only
//     configured/kind/username/updater/timestamp, and ForBuild is the internal
//     worker path;
//   - the audit detail records only project id, kind and username — never the
//     token, its ciphertext or the base64 header derived from it;
//   - without AEGIS_SECRET_KEY, Set and Clear answer ErrNotConfigured (503)
//     instead of silently degrading.
//
// The package depends on context.Context, never on Gin: the HTTP layer owns the
// response envelope.
package repoauth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/secretbox"
)

const (
	// KindHTTPSToken is the only supported credential kind: username (optional)
	// plus token/password sent as HTTP Basic authentication over http(s).
	KindHTTPSToken = "https_token"
	// ObjectType is the audit object type of every repository credential action.
	ObjectType = "project"
	// ActionSet is audited inside the Set transaction.
	ActionSet = "project.repo_credential.set"
	// ActionClear is audited inside the Clear transaction when a row is removed.
	ActionClear = "project.repo_credential.clear"
	// ClearReasonRepoURLChanged is the audit detail reason used by
	// InvalidateForURLChange when a project repoUrl edit removes the credential:
	// the stored token is bound to the old URL and must be saved again.
	ClearReasonRepoURLChanged = "repo_url_changed"

	// maxUsernameBytes bounds the optional username. An empty username means the
	// worker injects the fixed x-access-token placeholder.
	maxUsernameBytes = 256
	// maxTokenBytes bounds the token; the value is never echoed in an error.
	maxTokenBytes = 4096
	// credentialAADPrefix binds a ciphertext to the project it belongs to.
	credentialAADPrefix = "aegisflow:repo_credential:"
)

var (
	// ErrValidation covers a malformed project id, unsupported kind, invalid
	// username/token and a project repoUrl that cannot carry a credential.
	ErrValidation = errors.New("validation failed")
	// ErrNotFound means the project is missing or invisible (404, never 403).
	ErrNotFound = errors.New("not found")
	// ErrForbidden means the caller can see the project but may not change its
	// credential: the global role is a ceiling and the project must be writable
	// through the review-decision overlay (admin, or a maintainer of it).
	ErrForbidden = errors.New("forbidden")
	// ErrNotConfigured means AEGIS_SECRET_KEY is unset (or not 32 bytes): Set
	// and Clear are impossible and answer 503. The message is part of the
	// documented HTTP contract.
	ErrNotConfigured = errors.New("secrets are not configured")
	// ErrUnsupportedKind is returned by ForBuild for a row of an unknown kind;
	// the CHECK constraint makes it unreachable today, but a worker must fail
	// closed instead of guessing.
	ErrUnsupportedKind = errors.New("unsupported repository credential kind")
	// ErrDecrypt is the generic open failure ForBuild reports. It never contains
	// the ciphertext, the token or key material.
	ErrDecrypt = errors.New("repository credential cannot be decrypted")
)

// Credential is the plaintext credential handed to the build worker. Token is
// live memory only: it must never be logged, audited or written to the database
// in plaintext. RepoURL is the project repo_url the credential was saved for;
// the worker must only inject the token for a build whose repo_url snapshot is
// the same value (trimmed), so an existing token can never be redirected to a
// different repository host.
type Credential struct {
	Kind     string
	Username string
	Token    string
	RepoURL  string
}

// Metadata is the public view of one project's credential. It deliberately has
// no token or ciphertext field. UpdatedBy is the actor id snapshot (server side)
// while UpdatedByUsername is the display value resolved from auth_users.
type Metadata struct {
	Configured        bool   `json:"configured"`
	Kind              string `json:"kind,omitempty"`
	Username          string `json:"username,omitempty"`
	UpdatedBy         string `json:"-"`
	UpdatedByUsername string `json:"updatedByUsername,omitempty"`
	UpdatedAt         int64  `json:"updatedAt,omitempty"`
}

// Options is explicit dependency configuration. An empty SecretKey disables
// writes (Set/Clear answer ErrNotConfigured) while metadata reads keep working.
type Options struct {
	SecretKey []byte
}

// Service reads and writes repository credentials. The project registry supplies
// the shared visibility predicate and the write overlay; nil registry keeps
// every write forbidden (fail closed) while metadata reads stay available.
type Service struct {
	db       *sql.DB
	projects *projects.Service
	box      *secretbox.Box
}

// New builds the credential store. The key is copied by secretbox so the caller
// cannot mutate it later.
func New(db *sql.DB, registry *projects.Service, opts Options) *Service {
	return &Service{db: db, projects: registry, box: secretbox.New(opts.SecretKey)}
}

// aad binds a ciphertext to the project it belongs to.
func aad(projectID string) []byte { return []byte(credentialAADPrefix + projectID) }

// validateKind accepts only the documented HTTPS-token kind. SSH is called out
// explicitly so an operator gets a clear boundary message instead of a generic
// enum error.
func validateKind(kind string) error {
	if kind == KindHTTPSToken {
		return nil
	}
	if strings.Contains(strings.ToLower(kind), "ssh") {
		return fmt.Errorf("%w: SSH private-key credentials are not supported; only https_token (optional username + token/password) can be stored", ErrValidation)
	}
	return fmt.Errorf("%w: kind must be https_token", ErrValidation)
}

// validateUsername trims the optional username and bounds it to one display
// line. Empty means "no username": the worker uses x-access-token.
func validateUsername(username string) (string, error) {
	username = strings.TrimSpace(username)
	if !utf8.ValidString(username) || len(username) > maxUsernameBytes {
		return "", fmt.Errorf("%w: username must be valid UTF-8 of at most %d bytes", ErrValidation, maxUsernameBytes)
	}
	if strings.ContainsFunc(username, unicode.IsControl) {
		return "", fmt.Errorf("%w: username must be a single line without control characters", ErrValidation)
	}
	return username, nil
}

// validateToken bounds the write-only token; the value is never part of an
// error message.
func validateToken(token string) error {
	if !utf8.ValidString(token) || len(token) < 1 || len(token) > maxTokenBytes {
		return fmt.Errorf("%w: token must be 1-%d UTF-8 bytes", ErrValidation, maxTokenBytes)
	}
	if strings.ContainsFunc(token, unicode.IsControl) {
		return fmt.Errorf("%w: token must be a single line without control characters", ErrValidation)
	}
	return nil
}

// loopbackHost reports whether host (the parsed URL hostname) points at the
// local machine: the name localhost or any address of 127.0.0.0/8 / ::1. The
// credential transport rule mirrors the deployment-target credential rule: a
// plain http endpoint is allowed only when the traffic cannot leave the host.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateRepoURL grants credentials only to an https project repository, or to
// a loopback http one (plain http would carry the Basic token in cleartext over
// the network). It also refuses URLs that embed their own credentials: the
// stored credential would be unused, and an inline credential must never become
// the fallback path.
func validateRepoURL(repoURL string) error {
	if repoURL == "" {
		return fmt.Errorf("%w: project has no repository URL; set an https:// repoUrl (or a loopback http:// one) before adding a credential", ErrValidation)
	}
	parsed, err := url.Parse(repoURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%w: repository credentials require an https:// (or loopback http://) project repoUrl; SSH, file:/// and local paths are not supported", ErrValidation)
	}
	if parsed.User != nil {
		return fmt.Errorf("%w: project repoUrl must not embed credentials; remove the userinfo part and store the token as a repository credential", ErrValidation)
	}
	if parsed.Scheme == "http" && !loopbackHost(parsed.Hostname()) {
		return fmt.Errorf("%w: repository credentials require https://; plain http:// is only allowed for a loopback host (localhost, 127.0.0.0/8, ::1)", ErrValidation)
	}
	return nil
}

func newID() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// writeAudit inserts one project audit row inside the caller's transaction so
// the change and its evidence commit together.
func writeAudit(ctx context.Context, tx *sql.Tx, actor auth.Actor, action, projectID, detail string) error {
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO auth_audit(id,tenant_id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8,'success',$9,$10)`,
		id, actor.TenantID, time.Now().Unix(), actor.ID, actor.Username, action, ObjectType, projectID, detail, actor.RequestID)
	return err
}

type rowScanner interface{ Scan(dest ...any) error }

// loadVisibleProject locks one project of the actor's tenant and returns its
// repoUrl. The shared visibility predicate runs inside the locking read, so a
// private project the actor cannot see is ErrNotFound (404) and a project of
// another tenant is not found either.
func loadVisibleProject(ctx context.Context, tx *sql.Tx, actor auth.Actor, projectID string) (string, error) {
	isAdmin, userID := projects.VisibilityArgs(actor)
	var repoURL string
	err := tx.QueryRowContext(ctx, `SELECT p.repo_url FROM projects p
	 WHERE p.id=$1 AND `+projects.VisiblePredicate("p", 2, 3, 4)+` FOR SHARE`,
		projectID, actor.TenantID, isAdmin, userID).Scan(&repoURL)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return repoURL, nil
}

// authorizeWrite applies the credential write overlay: a global admin may
// always write, a global member must be a maintainer of this project
// (projects.AuthorizeDecide, the same rule the review decision and the
// automation policy use). A public project's ordinary member is forbidden, and
// a viewer never writes. Visibility was already resolved by
// loadVisibleProject, so an invisible project is a 404 before this check. The
// registry errors are translated to this package's sentinel values so the HTTP
// layer (and callers) can classify them.
func (s *Service) authorizeWrite(ctx context.Context, tx *sql.Tx, actor auth.Actor, projectID string) error {
	if s.projects == nil {
		return fmt.Errorf("%w: project registry is not configured", ErrForbidden)
	}
	err := s.projects.AuthorizeDecide(ctx, tx, actor, projectID)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, projects.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, projects.ErrForbidden):
		return fmt.Errorf("%w: only a project maintainer or a global admin can manage repository credentials", ErrForbidden)
	default:
		return err
	}
}

// Set validates and stores (upserts) the project's https_token credential. The
// token is sealed before it reaches the database, and project.repo_credential.set
// is written in the same transaction; the audit detail contains only the
// project id, kind and username. The current project repo_url is read under the
// same transaction and stored on the row (trimmed), binding the token to the
// repository it was configured for. Only https URLs, or http URLs on a loopback
// host, can carry a credential.
func (s *Service) Set(ctx context.Context, actor auth.Actor, projectID, kind, username, token string) (*Metadata, error) {
	if !auth.ValidID(projectID) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if err := validateKind(kind); err != nil {
		return nil, err
	}
	username, err := validateUsername(username)
	if err != nil {
		return nil, err
	}
	if err = validateToken(token); err != nil {
		return nil, err
	}
	// A missing key is a deployment state, not a request error: report it before
	// touching the database, exactly like the independent secret store.
	if !s.box.Configured() {
		return nil, ErrNotConfigured
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	repoURL, err := loadVisibleProject(ctx, tx, actor, projectID)
	if err != nil {
		return nil, err
	}
	if err = s.authorizeWrite(ctx, tx, actor, projectID); err != nil {
		return nil, err
	}
	// The token is bound to the URL it is saved for. The value is trimmed so the
	// stored snapshot and the worker's comparison share the same normal form;
	// the comparison is otherwise exact (no scheme/host normalization that
	// could be abused to make two different repositories compare equal).
	repoURL = strings.TrimSpace(repoURL)
	if err = validateRepoURL(repoURL); err != nil {
		return nil, err
	}
	sealed, err := s.box.Seal(aad(projectID), token)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	// A replace bumps key_version: it counts how many times the stored token was
	// rewritten, mirroring the secret store's rotation counter. repo_url is
	// refreshed on every write, so re-saving a credential always rebinds it to
	// the current project URL.
	if _, err = tx.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,username,ciphertext,repo_url,key_version,created_by,updated_by,created_at,updated_at)
	 VALUES($1,$2,$3,$4,$5,1,$6,$6,$7,$7)
	 ON CONFLICT (project_id) DO UPDATE SET
	  kind=EXCLUDED.kind, username=EXCLUDED.username, ciphertext=EXCLUDED.ciphertext,
	  repo_url=EXCLUDED.repo_url, key_version=project_repo_credentials.key_version+1,
	  updated_by=EXCLUDED.updated_by, updated_at=EXCLUDED.updated_at`,
		projectID, kind, username, sealed, repoURL, actor.ID, now); err != nil {
		return nil, err
	}
	detail := fmt.Sprintf("project=%s kind=%s username=%s", projectID, kind, username)
	if err = writeAudit(ctx, tx, actor, ActionSet, projectID, detail); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Metadata{Configured: true, Kind: kind, Username: username, UpdatedBy: actor.ID,
		UpdatedByUsername: actor.Username, UpdatedAt: now}, nil
}

// Clear deletes the project's credential. It is idempotent: clearing an absent
// credential succeeds and writes no audit row (there is no state change to
// record). A missing encryption key answers ErrNotConfigured, matching Set.
func (s *Service) Clear(ctx context.Context, actor auth.Actor, projectID string) error {
	if !auth.ValidID(projectID) {
		return fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if !s.box.Configured() {
		return ErrNotConfigured
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = loadVisibleProject(ctx, tx, actor, projectID); err != nil {
		return err
	}
	if err = s.authorizeWrite(ctx, tx, actor, projectID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM project_repo_credentials WHERE project_id=$1`, projectID)
	if err != nil {
		return err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if deleted > 0 {
		if err = writeAudit(ctx, tx, actor, ActionClear, projectID, fmt.Sprintf("project=%s", projectID)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// InvalidateForURLChange deletes the project's credential after a project
// repoUrl edit and records project.repo_credential.clear with
// reason=repo_url_changed in the same transaction, so the token of the old
// repository can never be reused for the new URL (the caller is expected to
// guide the operator to save it again). It is an internal trusted path for the
// project PATCH handler: the handler has already authorized the project write
// and read the old URL, so this method deliberately performs no second
// visibility/permission check. It also works without AEGIS_SECRET_KEY: removing
// a token is always a security improvement and needs no decryption. The
// operation is idempotent: deleting an absent row succeeds and writes no audit
// row (there is no state change).
func (s *Service) InvalidateForURLChange(ctx context.Context, actor auth.Actor, projectID string) error {
	if !auth.ValidID(projectID) {
		return fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM project_repo_credentials WHERE project_id=$1`, projectID)
	if err != nil {
		return err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if deleted > 0 {
		detail := fmt.Sprintf("project=%s reason=%s", projectID, ClearReasonRepoURLChanged)
		if err = writeAudit(ctx, tx, actor, ActionClear, projectID, detail); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetMetadata returns the public credential view of a project the actor may see.
// It never selects the ciphertext or the token, so there is no response path
// that could leak them. A project without a stored credential reports
// Configured=false; an invisible project is ErrNotFound.
func (s *Service) GetMetadata(ctx context.Context, actor auth.Actor, projectID string) (*Metadata, error) {
	if !auth.ValidID(projectID) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	isAdmin, userID := projects.VisibilityArgs(actor)
	var kind, username, updatedBy, updatedByName sql.NullString
	var updatedAt sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT rc.kind,rc.username,rc.updated_by,COALESCE(u.username,''),rc.updated_at
	 FROM projects p
	 LEFT JOIN project_repo_credentials rc ON rc.project_id=p.id
	 LEFT JOIN auth_users u ON u.id=rc.updated_by AND u.tenant_id=p.tenant_id
	 WHERE p.id=$1 AND `+projects.VisiblePredicate("p", 2, 3, 4),
		projectID, actor.TenantID, isAdmin, userID).Scan(&kind, &username, &updatedBy, &updatedByName, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &Metadata{
		Configured:        kind.Valid,
		Kind:              kind.String,
		Username:          username.String,
		UpdatedBy:         updatedBy.String,
		UpdatedByUsername: updatedByName.String,
		UpdatedAt:         updatedAt.Int64,
	}, nil
}

// ForBuild resolves and decrypts the credential for the build worker. It is the
// only plaintext read path and deliberately takes no actor: the worker acts for
// a claimed build whose project id is already trusted. The returned RepoURL is
// the URL snapshot the credential was saved for; the worker must compare it
// with the build's repo_url and fail closed (without sending any credential
// request) when the two differ or the snapshot is empty. ErrNotFound means "no
// credential configured" (clone without one); any other error means the build
// must fail instead of silently retrying unauthenticated.
func (s *Service) ForBuild(ctx context.Context, projectID string) (Credential, error) {
	if !auth.ValidID(projectID) {
		return Credential{}, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	var kind, username, repoURL string
	var sealed []byte
	var keyVersion int
	err := s.db.QueryRowContext(ctx, `SELECT kind,username,ciphertext,repo_url,key_version
	 FROM project_repo_credentials WHERE project_id=$1`, projectID).Scan(&kind, &username, &sealed, &repoURL, &keyVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return Credential{}, ErrNotFound
	}
	if err != nil {
		return Credential{}, err
	}
	if kind != KindHTTPSToken {
		return Credential{}, ErrUnsupportedKind
	}
	token, err := s.box.Open(aad(projectID), sealed)
	if err != nil {
		if errors.Is(err, secretbox.ErrNotConfigured) {
			return Credential{}, ErrNotConfigured
		}
		return Credential{}, ErrDecrypt
	}
	return Credential{Kind: kind, Username: username, Token: token, RepoURL: repoURL}, nil
}
