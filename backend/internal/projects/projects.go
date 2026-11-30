// Package projects is the project registry: validation, active/archived
// lifecycle, visibility and membership, pagination, and audit rows committed
// atomically with each mutation. Reads are filtered by project visibility: a
// private project is invisible (404, never 403) to anyone who is not a global
// admin, its creator, or a member. Writes are still bounded by the caller's
// global role; the project-maintainer overlay lands with the next slice of the
// permissions design. The HTTP layer owns role checks; this package never
// depends on Gin.
package projects

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

var (
	ErrValidation = errors.New("validation failed")
	ErrConflict   = errors.New("conflict")
	ErrNotFound   = errors.New("not found")
	// ErrForbidden means the caller may see the project but not modify it: the
	// global role is a ceiling and a private project additionally requires the
	// caller to be one of its maintainers.
	ErrForbidden = errors.New("forbidden")
	// ErrArtifactPathsDisabled means the project tried to configure build
	// artifact globs while the deployment has no artifact storage
	// (AEGIS_ARTIFACT_DIR unset). It is separate from ErrValidation so the API
	// can explain the actual remedy instead of a generic field error.
	ErrArtifactPathsDisabled = errors.New("artifact storage is not configured")
	// ErrCachePathsDisabled means the project tried to configure build-cache
	// globs while the deployment has no build-cache storage
	// (AEGIS_BUILD_CACHE_DIR unset). It is separate from ErrValidation so the
	// API can explain the actual remedy instead of a generic field error.
	ErrCachePathsDisabled = errors.New("build cache storage is not configured")
)

// archivedProjectError is the shared rejection for every mutation of an
// archived project except restoring it: field edits, membership changes and the
// deployment write paths all report the same read-only reason.
func archivedProjectError() error {
	return fmt.Errorf("%w: archived project is read-only until restored", ErrConflict)
}

// isUniqueViolation reports a PostgreSQL unique_violation (SQLSTATE 23505). The
// rename pre-check narrows the race but cannot close it, so the unique index
// stays the authority and its violation must surface as a conflict.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// Audited project actions, recorded in the shared auth_audit trail.
const (
	ActionCreate    = "project.create"
	ActionUpdate    = "project.update"
	ActionArchive   = "project.archive"
	ActionUnarchive = "project.unarchive"
	// Membership changes are audited on the project object, inside the same
	// transaction as the membership row.
	ActionMemberAdd    = "project.member_add"
	ActionMemberUpdate = "project.member_update"
	ActionMemberRemove = "project.member_remove"
)

const (
	StatusActive   = "active"
	StatusArchived = "archived"
)

const (
	// VisibilityPublic is the default: every authenticated role can read the
	// project, exactly like the behaviour before membership existed.
	VisibilityPublic = "public"
	// VisibilityPrivate restricts reads to global admins, the creator and
	// project members.
	VisibilityPrivate = "private"
)

const (
	// RoleMaintainer can read the project and, once the write overlay lands,
	// modify it and its builds.
	RoleMaintainer = "maintainer"
	// RoleViewer can only read the project, its builds and its logs.
	RoleViewer = "viewer"
)

// globalAdminRole is the role that is never subject to project visibility or
// membership; it mirrors the auth package's role vocabulary.
const globalAdminRole = "admin"

// globalMemberRole is the only non-admin role that may write at all; whether it
// may write a specific project is decided by AuthorizeWrite.
const globalMemberRole = "member"

// ProjectStage is one configured build stage of a project. The position is the
// slice index in the project's ordered list (0-based) and is never sent: the
// array order is the contract. The stage name is unique within the project
// (comparison is case-sensitive and on the raw value).
type ProjectStage struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

// ProjectStage limits. Commands are longer than the legacy single buildCommand
// because one stage frequently needs a multi-line shell script; names stay
// short and single-line because they label the timeline.
const (
	maxProjectStages     = 20
	maxStageNameBytes    = 64
	maxStageCommandBytes = 4096
)

// Build-artifact and build-cache path limits. Patterns are relative globs
// matched against the build workspace; the worker refuses to leave the
// workspace, so the project layer rejects absolute or escaping patterns up
// front. Both lists share the same syntax rules and per-entry byte bound.
const (
	maxProjectArtifactPaths = 10
	maxArtifactPathBytes    = 256
	maxProjectCachePaths    = 10
	maxCachePathBytes       = 256
)

// Project is the registry record plus its ordered build stages and artifact
// globs.
type Project struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	RepoURL       string `json:"repoUrl"`
	DefaultBranch string `json:"defaultBranch"`
	BuildCommand  string `json:"buildCommand"`
	// Stages is the configured multi-stage build list in position order. It is
	// always serialized (an empty array for the legacy single-command mode) so
	// clients never need to distinguish "missing" from "no stages".
	Stages []ProjectStage `json:"stages"`
	// ArtifactPaths is the configured build-artifact glob list in position
	// order. It is always serialized (an empty array means the build collects
	// nothing) and only accepted when the deployment configured artifact
	// storage.
	ArtifactPaths []string `json:"artifactPaths"`
	// CachePaths is the configured build-cache glob list in position order. It
	// is always serialized (an empty array means the project uses no build
	// cache) and only accepted when the deployment configured build-cache
	// storage. Matching files are restored before the first stage and saved
	// after a successful build.
	CachePaths []string `json:"cachePaths"`
	Status     string   `json:"status"`
	Visibility string   `json:"visibility"`
	CreatedBy  string   `json:"createdBy"`
	CreatedAt  int64    `json:"createdAt"`
	UpdatedAt  int64    `json:"updatedAt"`
}

// Member is one project membership row. Username is resolved from auth_users
// for display; userID is the stable identity used by the API.
type Member struct {
	ProjectID string `json:"projectId"`
	UserID    string `json:"userId"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	CreatedBy string `json:"createdBy"`
	CreatedAt int64  `json:"createdAt"`
}

type Input struct {
	Name          string
	Description   string
	RepoURL       string
	DefaultBranch string
	BuildCommand  string
	Visibility    string
	// Stages is optional on create: nil and an empty slice both mean "no
	// multi-stage configuration" (legacy single buildCommand mode).
	Stages []ProjectStage
	// ArtifactPaths is optional on create: nil and an empty slice mean "collect
	// no build artifacts".
	ArtifactPaths []string
	// CachePaths is optional on create: nil and an empty slice mean "use no
	// build cache".
	CachePaths []string
}

type Patch struct {
	Name          *string
	Description   *string
	RepoURL       *string
	DefaultBranch *string
	BuildCommand  *string
	Visibility    *string
	Archived      *bool
	// Stages replaces the whole ordered stage list when non-nil. A pointer to
	// an empty slice clears the stage configuration; nil leaves it untouched.
	Stages *[]ProjectStage
	// ArtifactPaths replaces the whole ordered glob list when non-nil. A
	// pointer to an empty slice clears the configuration; nil leaves it
	// untouched.
	ArtifactPaths *[]string
	// CachePaths replaces the whole ordered build-cache glob list when
	// non-nil. A pointer to an empty slice clears the configuration; nil
	// leaves it untouched.
	CachePaths *[]string
}

type Service struct {
	db *sql.DB
	// artifactPathsEnabled gates non-empty project artifact globs. The feature
	// is closed unless the deployment configured AEGIS_ARTIFACT_DIR, so a
	// project cannot promise artifacts the server never stores; reads still
	// return whatever the project already has.
	artifactPathsEnabled bool
	// cachePathsEnabled gates non-empty project build-cache globs for the same
	// reason: the feature is closed unless AEGIS_BUILD_CACHE_DIR is configured,
	// while reads still return whatever the project already has.
	cachePathsEnabled bool
}

func New(db *sql.DB) *Service { return &Service{db: db} }

// WithArtifactPathsEnabled opens project artifact configuration. cmd/server
// wires it from AEGIS_ARTIFACT_DIR; tests that do not care keep the closed
// default.
func (s *Service) WithArtifactPathsEnabled(enabled bool) *Service {
	s.artifactPathsEnabled = enabled
	return s
}

// WithCachePathsEnabled opens project build-cache configuration. cmd/server
// wires it from AEGIS_BUILD_CACHE_DIR; tests that do not care keep the closed
// default.
func (s *Service) WithCachePathsEnabled(enabled bool) *Service {
	s.cachePathsEnabled = enabled
	return s
}

const projectColumns = `p.id,p.name,p.description,p.repo_url,p.default_branch,p.build_command,p.status,p.visibility,p.created_by,p.created_at,p.updated_at`

// VisiblePredicate renders the SQL condition that restricts a query to projects
// the actor may see. It is the single definition of project visibility and
// tenant isolation for project-scoped data: every builder of builds,
// deployments, reviews, scans, policies and their lists embeds it, so a joined
// query filters both the tenant and the per-project visibility identically.
//
// alias is the projects table alias in the caller's query, tenantParam is the
// 1-based index of the caller's tenant id parameter, adminParam is the index of
// the "is global admin" boolean and actorParam is the index of the caller's user
// id. Every parameter appears more than once, so PostgreSQL requires their
// placeholders to be reused verbatim.
func VisiblePredicate(alias string, tenantParam, adminParam, actorParam int) string {
	return fmt.Sprintf(`(%[1]s.tenant_id=$%[2]d AND (%[1]s.visibility='%[3]s' OR $%[4]d OR %[1]s.created_by=$%[5]d OR EXISTS (
		SELECT 1 FROM project_members pm WHERE pm.project_id=%[1]s.id AND pm.user_id=$%[5]d)))`,
		alias, tenantParam, VisibilityPublic, adminParam, actorParam)
}

// VisibilityArgs returns the non-tenant parameter pair VisiblePredicate expects
// for this actor: whether the actor is a global admin, and the actor's user id.
// Callers pass actor.TenantID as the tenant parameter and must never derive it
// from client input.
func VisibilityArgs(actor auth.Actor) (isAdmin bool, userID string) {
	return actor.Role == globalAdminRole, actor.ID
}

// RowQuerier is satisfied by both *sql.DB and *sql.Tx, so a caller that already
// holds the project row in a transaction can pass that transaction and see the
// same snapshot.
type RowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// projectVisibility resolves one project inside the actor's tenant. A project of
// another tenant is reported as not found (404): cross-tenant ids are never an
// existence oracle. Tenant isolation is checked before role or visibility, so a
// global admin cannot reach another tenant's project either.
func projectVisibility(ctx context.Context, q RowQuerier, actor auth.Actor, projectID string) (string, error) {
	var visibility string
	err := q.QueryRowContext(ctx, `SELECT visibility FROM projects WHERE id=$1 AND tenant_id=$2`, projectID, actor.TenantID).Scan(&visibility)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return visibility, nil
}

// AuthorizeWrite applies the project-maintainer overlay on top of the global
// role. The global role stays a ceiling: a viewer never writes, an admin always
// may. A private project additionally requires the caller to be one of its
// maintainers; a public project keeps the pre-membership rule where any member
// may write. An invisible project is reported as not found, never as forbidden,
// and a project belonging to another tenant is also not found.
func (s *Service) AuthorizeWrite(ctx context.Context, q RowQuerier, actor auth.Actor, projectID string) error {
	visibility, err := projectVisibility(ctx, q, actor, projectID)
	if err != nil {
		return err
	}
	if actor.Role == globalAdminRole {
		return nil
	}
	if actor.Role != globalMemberRole {
		return fmt.Errorf("%w: read-only roles cannot modify projects", ErrForbidden)
	}
	if visibility != VisibilityPrivate {
		return nil
	}
	role, ok, err := memberRole(ctx, q, actor.ID, projectID)
	if err != nil {
		return err
	}
	if !ok || role != RoleMaintainer {
		return fmt.Errorf("%w: only a project maintainer can modify a private project", ErrForbidden)
	}
	return nil
}

// AuthorizeDecide applies the reviewer overlay used by the review center: a
// global admin may always decide, and a global member must additionally be a
// maintainer of that project. It is deliberately stricter than AuthorizeWrite:
// being allowed to write a public project does not imply being allowed to
// approve or reject its reviews. Visibility stays the caller's responsibility,
// so an invisible project is a 404 before this check runs; a project of another
// tenant is a 404 as well.
func (s *Service) AuthorizeDecide(ctx context.Context, q RowQuerier, actor auth.Actor, projectID string) error {
	if _, err := projectVisibility(ctx, q, actor, projectID); err != nil {
		return err
	}
	if actor.Role == globalAdminRole {
		return nil
	}
	if actor.Role != globalMemberRole {
		return fmt.Errorf("%w: read-only roles cannot decide reviews", ErrForbidden)
	}
	role, ok, err := memberRole(ctx, q, actor.ID, projectID)
	if err != nil {
		return err
	}
	if !ok || role != RoleMaintainer {
		return fmt.Errorf("%w: only a project maintainer or a global admin can decide reviews", ErrForbidden)
	}
	return nil
}

// memberRole reads one membership row; ok is false when the user is not a member.
func memberRole(ctx context.Context, q RowQuerier, userID, projectID string) (role string, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT role FROM project_members WHERE project_id=$1 AND user_id=$2`, projectID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return role, true, nil
}

// requireActiveProject locks the project row and rejects writes to an archived
// project. Taking the lock inside the write transaction orders a membership
// change against the archive transition: whichever commits first wins, and a
// caller that arrives after the archive sees the archived status. FOR SHARE is
// enough (the archive path takes FOR UPDATE on the same row) and, unlike FOR
// UPDATE, cannot deadlock two concurrent membership writes.
func requireActiveProject(ctx context.Context, tx *sql.Tx, projectID, tenantID string) error {
	var status string
	err := tx.QueryRowContext(ctx, `SELECT status FROM projects WHERE id=$1 AND tenant_id=$2 FOR SHARE`, projectID, tenantID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status == StatusArchived {
		return archivedProjectError()
	}
	return nil
}

// Source locations serve different deployment scenarios: http/https git URLs
// for hosted repositories, ssh:// and scp-like git@ URLs for SSH deploy-key
// repositories, absolute local paths for single-node checkout deployments.
// Plain http is accepted for a git server on a trusted local network (and for
// local smart-HTTP test servers); production repositories should use https,
// especially when they carry a repository credential. The branch keeps a light
// git-ref shape check; full ref validation happens where refs are actually used
// (builds).
var (
	repoURLPatterns = []*regexp.Regexp{
		regexp.MustCompile(`^https://[^\s]+$`),
		regexp.MustCompile(`^http://[^\s]+$`),
		regexp.MustCompile(`^ssh://[^\s]+$`),
		regexp.MustCompile(`^git@[A-Za-z0-9._-]+:[^\s]+$`),
		regexp.MustCompile(`^file:///[^\s]*$`),
		regexp.MustCompile(`^/[^\s]*$`),
		regexp.MustCompile(`^[A-Za-z]:[\\/][^\s]*$`),
	}
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

func validateName(name string) error {
	if !utf8.ValidString(name) || len(name) < 3 || len(name) > 64 {
		return fmt.Errorf("%w: name must be 3-64 UTF-8 bytes", ErrValidation)
	}
	if strings.TrimSpace(name) != name || name[0] == '.' || name[0] == '-' || name[0] == ' ' {
		return fmt.Errorf("%w: name must not start with a dot, hyphen or space or have surrounding whitespace", ErrValidation)
	}
	if strings.ContainsAny(name, "/\\:?!*\"<>|") {
		return fmt.Errorf("%w: name must not contain path or shell meta characters", ErrValidation)
	}
	return nil
}

func validateText(field, value string, max int) error {
	if !utf8.ValidString(value) || len(value) > max {
		return fmt.Errorf("%w: %s must be valid UTF-8 of at most %d bytes", ErrValidation, field, max)
	}
	return nil
}

func validateRepoURL(repoURL string) error {
	if err := validateText("repoUrl", repoURL, 512); err != nil {
		return err
	}
	if repoURL == "" {
		return nil
	}
	// http(s) and ssh:// URLs must never embed a password: the API and every
	// project/build response echo repoUrl, so inline credentials would leak to
	// viewers and end up in the build snapshot. An SSH login name (git@) is
	// transport syntax, not a credential; a password is not allowed. Private
	// repositories carry a token or deploy key through the encrypted credential
	// store instead.
	if RepoURLHasInlineCredentials(repoURL) {
		return fmt.Errorf("%w: repoUrl must not embed a username or password; remove the inline credentials and save a repository credential instead", ErrValidation)
	}
	// An ssh:// URL must include a host; the light pattern below only rejects
	// whitespace and non-URL schemes, and a malformed SSH URL would otherwise
	// reach the clone worker.
	if strings.HasPrefix(repoURL, "ssh://") {
		parsed, err := url.Parse(repoURL)
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("%w: repoUrl must be an ssh:// URL with a host (for example ssh://git@github.com/example/repo.git)", ErrValidation)
		}
	}
	for _, pattern := range repoURLPatterns {
		if pattern.MatchString(repoURL) {
			return nil
		}
	}
	return fmt.Errorf("%w: repoUrl must be an http(s)://, ssh:// or git@ URL, a file:/// URL, or an absolute local path", ErrValidation)
}

// RepoURLHasInlineCredentials reports whether a repository URL carries an inline
// credential. For http(s) URLs any userinfo component (username and/or password
// before the host) counts. For ssh:// URLs the login name is legitimate
// transport syntax and only a password counts. The check is exported for the
// build trigger: projects saved before this validation existed may still hold an
// inline-credential URL, and the trigger must reject them explicitly instead of
// relying on the clone-time failure.
func RepoURLHasInlineCredentials(repoURL string) bool {
	value := strings.TrimSpace(repoURL)
	if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "ssh://") {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.Scheme == "ssh" {
		if parsed.User == nil {
			return false
		}
		_, hasPassword := parsed.User.Password()
		return hasPassword
	}
	return parsed.User != nil
}

// hasDisallowedControl reports control characters other than the three shell
// whitespace characters. Build commands are scripts, so tab, newline and
// carriage return are legitimate; every other C0/C1 control character
// (including NUL) would corrupt a log line, the database row or exec.
func hasDisallowedControl(value string) bool {
	return strings.IndexFunc(value, func(r rune) bool {
		switch r {
		case '\t', '\n', '\r':
			return false
		}
		return unicode.IsControl(r)
	}) >= 0
}

func validateBuildCommand(command string) error {
	if err := validateText("buildCommand", command, 512); err != nil {
		return err
	}
	if strings.ContainsAny(command, "\r\n") {
		return fmt.Errorf("%w: buildCommand must be a single line", ErrValidation)
	}
	if hasDisallowedControl(command) {
		return fmt.Errorf("%w: buildCommand must not contain control characters other than tab", ErrValidation)
	}
	return nil
}

// validateStages bounds the optional multi-stage build list. Every rule is
// checked before the write transaction opens, so a rejected request never
// touches the project row. Commands are deliberately allowed to contain
// newlines (a multi-line shell script is the normal case) and tabs, but every
// other control character is rejected; names are single-line labels without any
// control character that must be unique inside one project, compared
// case-sensitively on the raw value.
func validateStages(stages []ProjectStage) error {
	if len(stages) > maxProjectStages {
		return fmt.Errorf("%w: at most %d build stages are allowed", ErrValidation, maxProjectStages)
	}
	seen := make(map[string]struct{}, len(stages))
	for index, stage := range stages {
		position := index + 1
		if !utf8.ValidString(stage.Name) || len(stage.Name) < 1 || len(stage.Name) > maxStageNameBytes {
			return fmt.Errorf("%w: stage %d name must be 1-%d UTF-8 bytes", ErrValidation, position, maxStageNameBytes)
		}
		if strings.ContainsAny(stage.Name, "\r\n") {
			return fmt.Errorf("%w: stage %d name must be a single line", ErrValidation, position)
		}
		// A name is a label: every control character is rejected (NUL would even
		// fail the PostgreSQL insert as a 500), not only the line breaks.
		if strings.IndexFunc(stage.Name, unicode.IsControl) >= 0 {
			return fmt.Errorf("%w: stage %d name must not contain control characters", ErrValidation, position)
		}
		if strings.TrimSpace(stage.Name) != stage.Name {
			return fmt.Errorf("%w: stage %d name must not have surrounding whitespace", ErrValidation, position)
		}
		if _, duplicate := seen[stage.Name]; duplicate {
			return fmt.Errorf("%w: stage names must be unique within a project", ErrValidation)
		}
		seen[stage.Name] = struct{}{}
		if !utf8.ValidString(stage.Command) || len(stage.Command) < 1 || len(stage.Command) > maxStageCommandBytes {
			return fmt.Errorf("%w: stage %d command must be 1-%d UTF-8 bytes", ErrValidation, position, maxStageCommandBytes)
		}
		if strings.TrimSpace(stage.Command) == "" {
			return fmt.Errorf("%w: stage %d command must not be empty", ErrValidation, position)
		}
		// Multi-line scripts are the normal case, so tab/newline/CR are allowed;
		// other control characters (including NUL) are rejected before exec.
		if hasDisallowedControl(stage.Command) {
			return fmt.Errorf("%w: stage %d command must not contain control characters other than tab, newline or carriage return", ErrValidation, position)
		}
	}
	return nil
}

// normalizeStages copies a stage list into a non-nil slice so responses always
// serialize stages as an array.
func normalizeStages(stages []ProjectStage) []ProjectStage {
	normalized := make([]ProjectStage, len(stages))
	copy(normalized, stages)
	return normalized
}

// normalizeArtifactPaths trims and validates the project's build-artifact glob
// list. Patterns are relative, '/'-separated globs matched against the build
// workspace (repo/ after a clone, the workspace root otherwise); absolute
// paths, '..', '.' or empty segments, backslashes, control characters and
// malformed glob syntax are rejected before any write. Entries are trimmed so
// a pasted line with surrounding whitespace is accepted as its value.
func normalizeArtifactPaths(paths []string) ([]string, error) {
	return normalizeWorkspaceGlobPaths("artifact", paths, maxProjectArtifactPaths, maxArtifactPathBytes)
}

// normalizeCachePaths trims and validates the project's build-cache glob list.
// The syntax and safety rules are identical to the artifact globs: they match
// files inside the build workspace that the worker copies into (and later out
// of) the per-project/branch cache directory, so an escaping pattern would let
// a project read or write outside both roots.
func normalizeCachePaths(paths []string) ([]string, error) {
	return normalizeWorkspaceGlobPaths("cache", paths, maxProjectCachePaths, maxCachePathBytes)
}

// normalizeWorkspaceGlobPaths is the shared validator of the workspace-relative
// glob lists (artifactPaths and cachePaths). label names the list in error
// messages ("artifact"/"cache") so a client can tell which field failed.
func normalizeWorkspaceGlobPaths(label string, paths []string, maxPaths, maxPathBytes int) ([]string, error) {
	if len(paths) > maxPaths {
		return nil, fmt.Errorf("%w: at most %d %s paths are allowed", ErrValidation, maxPaths, label)
	}
	normalized := make([]string, 0, len(paths))
	for index, raw := range paths {
		position := index + 1
		value := strings.TrimSpace(raw)
		if !utf8.ValidString(value) || len(value) < 1 || len(value) > maxPathBytes {
			return nil, fmt.Errorf("%w: %s path %d must be 1-%d UTF-8 bytes", ErrValidation, label, position, maxPathBytes)
		}
		if strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("%w: %s path %d must not contain control characters", ErrValidation, label, position)
		}
		if strings.Contains(value, "\\") {
			return nil, fmt.Errorf("%w: %s path %d must use '/' separators, not backslashes", ErrValidation, label, position)
		}
		if strings.HasPrefix(value, "/") || (len(value) >= 2 && value[1] == ':') {
			return nil, fmt.Errorf("%w: %s path %d must be a path relative to the build workspace", ErrValidation, label, position)
		}
		for _, segment := range strings.Split(value, "/") {
			if segment == "" {
				return nil, fmt.Errorf("%w: %s path %d must not contain empty segments", ErrValidation, label, position)
			}
			if segment == ".." || segment == "." {
				return nil, fmt.Errorf("%w: %s path %d must not contain '.' or '..' segments", ErrValidation, label, position)
			}
		}
		if !doublestar.ValidatePattern(value) {
			return nil, fmt.Errorf("%w: %s path %d is not a valid glob pattern", ErrValidation, label, position)
		}
		normalized = append(normalized, value)
	}
	return normalized, nil
}

// artifactPathsDisabledError is the explicit rejection of artifact globs while
// the deployment has no artifact storage.
func artifactPathsDisabledError() error {
	return fmt.Errorf("%w: build artifact storage is disabled on this server (AEGIS_ARTIFACT_DIR is unset); clear artifactPaths or ask an operator to configure it", ErrArtifactPathsDisabled)
}

// cachePathsDisabledError is the explicit rejection of build-cache globs while
// the deployment has no build-cache storage.
func cachePathsDisabledError() error {
	return fmt.Errorf("%w: build cache storage is disabled on this server (AEGIS_BUILD_CACHE_DIR is unset); clear cachePaths or ask an operator to configure it", ErrCachePathsDisabled)
}

func validateBranch(branch string) error {
	if err := validateText("defaultBranch", branch, 128); err != nil {
		return err
	}
	if branch == "" {
		return nil
	}
	if !branchPattern.MatchString(branch) || strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".lock") || strings.HasSuffix(branch, ".") {
		return fmt.Errorf("%w: defaultBranch must be a plain git ref name", ErrValidation)
	}
	return nil
}

// normalizeVisibility maps an omitted visibility to the backward-compatible
// default and rejects values outside the documented enumeration.
func normalizeVisibility(value string) (string, error) {
	if value == "" {
		return VisibilityPublic, nil
	}
	if value != VisibilityPublic && value != VisibilityPrivate {
		return "", fmt.Errorf("%w: visibility must be public or private", ErrValidation)
	}
	return value, nil
}

// validateMemberRole bounds project roles to the two documented values.
func validateMemberRole(role string) error {
	if role != RoleMaintainer && role != RoleViewer {
		return fmt.Errorf("%w: role must be maintainer or viewer", ErrValidation)
	}
	return nil
}

func validateInput(input Input) error {
	if err := validateName(input.Name); err != nil {
		return err
	}
	if err := validateText("description", input.Description, 512); err != nil {
		return err
	}
	if err := validateRepoURL(input.RepoURL); err != nil {
		return err
	}
	if err := validateBuildCommand(input.BuildCommand); err != nil {
		return err
	}
	// Stages are additive: a project may keep a single buildCommand (no stages)
	// or configure stages and leave buildCommand empty. Neither field is
	// mandatory at project level; the trigger decides what to run.
	if err := validateStages(input.Stages); err != nil {
		return err
	}
	if _, err := normalizeArtifactPaths(input.ArtifactPaths); err != nil {
		return err
	}
	if _, err := normalizeCachePaths(input.CachePaths); err != nil {
		return err
	}
	return validateBranch(input.DefaultBranch)
}

func newID() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func writeAudit(ctx context.Context, tx *sql.Tx, actor auth.Actor, action, objectID, detail string) error {
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO auth_audit(id,tenant_id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id)
	 VALUES($1,$2,$3,$4,$5,$6,'project',$7,'success',$8,$9)`, id, actor.TenantID, time.Now().Unix(), actor.ID, actor.Username, action, objectID, detail, actor.RequestID)
	return err
}

type rowScanner interface{ Scan(dest ...any) error }

// stageQuerier is satisfied by *sql.DB and *sql.Tx; stage reads happen inside
// the same transaction as the project write that replaces them.
type stageQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanProject(row rowScanner) (*Project, error) {
	var p Project
	if err := row.Scan(&p.ID, &p.Name, &p.Description, &p.RepoURL, &p.DefaultBranch, &p.BuildCommand, &p.Status, &p.Visibility, &p.CreatedBy, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return nil, err
	}
	p.Stages = make([]ProjectStage, 0)
	p.ArtifactPaths = make([]string, 0)
	p.CachePaths = make([]string, 0)
	return &p, nil
}

// loadStages reads the configured stages of the given projects in one query and
// returns them keyed by project id, ordered by position. The dynamic IN list is
// bounded by the project-list page size (at most 100 ids) and keeps the read
// portable across the database/sql driver. Projects without rows are absent
// from the map.
func loadStages(ctx context.Context, q stageQuerier, projectIDs []string) (map[string][]ProjectStage, error) {
	stagesByProject := make(map[string][]ProjectStage, len(projectIDs))
	if len(projectIDs) == 0 {
		return stagesByProject, nil
	}
	placeholders := make([]string, len(projectIDs))
	args := make([]any, len(projectIDs))
	for i, id := range projectIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT project_id,name,command FROM project_build_stages
	 WHERE project_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY project_id,position`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var projectID string
		var stage ProjectStage
		if err := rows.Scan(&projectID, &stage.Name, &stage.Command); err != nil {
			return nil, err
		}
		stagesByProject[projectID] = append(stagesByProject[projectID], stage)
	}
	return stagesByProject, rows.Err()
}

// attachStages copies the loaded stage lists onto the projects, always leaving a
// non-nil slice so the JSON contract shows an array.
func attachStages(projects []Project, stagesByProject map[string][]ProjectStage) {
	for i := range projects {
		projects[i].Stages = normalizeStages(stagesByProject[projects[i].ID])
	}
}

// replaceStages rewrites the ordered stage list of one project inside the
// caller's transaction; the primary key is (project_id, position), so the list
// order is the position. An empty list deletes every row (legacy single-command
// mode).
func replaceStages(ctx context.Context, tx *sql.Tx, projectID string, stages []ProjectStage) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_build_stages WHERE project_id=$1`, projectID); err != nil {
		return err
	}
	for position, stage := range stages {
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_build_stages(project_id,position,name,command) VALUES($1,$2,$3,$4)`,
			projectID, position, stage.Name, stage.Command); err != nil {
			return err
		}
	}
	return nil
}

// loadArtifactPaths reads the configured artifact globs of the given projects in
// one query, keyed by project id and ordered by position. The dynamic IN list is
// bounded by the project-list page size like loadStages.
func loadArtifactPaths(ctx context.Context, q stageQuerier, projectIDs []string) (map[string][]string, error) {
	pathsByProject := make(map[string][]string, len(projectIDs))
	if len(projectIDs) == 0 {
		return pathsByProject, nil
	}
	placeholders := make([]string, len(projectIDs))
	args := make([]any, len(projectIDs))
	for i, id := range projectIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT project_id,path FROM project_artifact_paths
	 WHERE project_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY project_id,position`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var projectID, artifactPath string
		if err := rows.Scan(&projectID, &artifactPath); err != nil {
			return nil, err
		}
		pathsByProject[projectID] = append(pathsByProject[projectID], artifactPath)
	}
	return pathsByProject, rows.Err()
}

// attachArtifactPaths copies the loaded glob lists onto the projects, always
// leaving a non-nil slice so the JSON contract shows an array.
func attachArtifactPaths(projects []Project, pathsByProject map[string][]string) {
	for i := range projects {
		paths := pathsByProject[projects[i].ID]
		if paths == nil {
			paths = make([]string, 0)
		}
		projects[i].ArtifactPaths = paths
	}
}

// replaceArtifactPaths rewrites the ordered glob list of one project inside the
// caller's transaction. An empty list deletes every row, so the build collects
// nothing.
func replaceArtifactPaths(ctx context.Context, tx *sql.Tx, projectID string, paths []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_artifact_paths WHERE project_id=$1`, projectID); err != nil {
		return err
	}
	for position, artifactPath := range paths {
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_artifact_paths(project_id,position,path) VALUES($1,$2,$3)`,
			projectID, position, artifactPath); err != nil {
			return err
		}
	}
	return nil
}

// ArtifactPaths returns the configured artifact globs of one project for the
// build worker. It is visibility-free by design, exactly like the worker's other
// claimed-row reads: the caller has already claimed a build whose project is
// identified by the claimed row, never by client input.
func (s *Service) ArtifactPaths(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM project_artifact_paths WHERE project_id=$1 ORDER BY position`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := make([]string, 0)
	for rows.Next() {
		var artifactPath string
		if err := rows.Scan(&artifactPath); err != nil {
			return nil, err
		}
		paths = append(paths, artifactPath)
	}
	return paths, rows.Err()
}

// CachePaths returns the configured build-cache globs of one project for the
// build worker. It is visibility-free by design, exactly like ArtifactPaths: the
// caller has already claimed a build whose project is identified by the claimed
// row, never by client input.
func (s *Service) CachePaths(ctx context.Context, projectID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM project_cache_paths WHERE project_id=$1 ORDER BY position`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := make([]string, 0)
	for rows.Next() {
		var cachePath string
		if err := rows.Scan(&cachePath); err != nil {
			return nil, err
		}
		paths = append(paths, cachePath)
	}
	return paths, rows.Err()
}

// loadCachePaths reads the configured build-cache globs of the given projects
// in one query, keyed by project id and ordered by position, for the project
// list/get responses.
func loadCachePaths(ctx context.Context, q stageQuerier, projectIDs []string) (map[string][]string, error) {
	pathsByProject := make(map[string][]string, len(projectIDs))
	if len(projectIDs) == 0 {
		return pathsByProject, nil
	}
	placeholders := make([]string, len(projectIDs))
	args := make([]any, len(projectIDs))
	for i, id := range projectIDs {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT project_id,path FROM project_cache_paths
	 WHERE project_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY project_id,position`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var projectID, cachePath string
		if err := rows.Scan(&projectID, &cachePath); err != nil {
			return nil, err
		}
		pathsByProject[projectID] = append(pathsByProject[projectID], cachePath)
	}
	return pathsByProject, rows.Err()
}

// attachCachePaths copies the loaded cache glob lists onto the projects, always
// leaving a non-nil slice so the JSON contract shows an array.
func attachCachePaths(projects []Project, pathsByProject map[string][]string) {
	for i := range projects {
		paths := pathsByProject[projects[i].ID]
		if paths == nil {
			paths = make([]string, 0)
		}
		projects[i].CachePaths = paths
	}
}

// replaceCachePaths rewrites the ordered build-cache glob list of one project
// inside the caller's transaction. An empty list deletes every row, so the
// project uses no build cache.
func replaceCachePaths(ctx context.Context, tx *sql.Tx, projectID string, paths []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_cache_paths WHERE project_id=$1`, projectID); err != nil {
		return err
	}
	for position, cachePath := range paths {
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_cache_paths(project_id,position,path) VALUES($1,$2,$3)`,
			projectID, position, cachePath); err != nil {
			return err
		}
	}
	return nil
}

// Create registers a new active project; names are unique case-insensitively.
// The creator becomes the first maintainer in the same transaction, so owner
// access survives a later switch to private visibility.
func (s *Service) Create(ctx context.Context, actor auth.Actor, input Input) (*Project, error) {
	if err := validateInput(input); err != nil {
		return nil, err
	}
	artifactPaths, err := normalizeArtifactPaths(input.ArtifactPaths)
	if err != nil {
		return nil, err
	}
	if len(artifactPaths) > 0 && !s.artifactPathsEnabled {
		return nil, artifactPathsDisabledError()
	}
	cachePaths, err := normalizeCachePaths(input.CachePaths)
	if err != nil {
		return nil, err
	}
	if len(cachePaths) > 0 && !s.cachePathsEnabled {
		return nil, cachePathsDisabledError()
	}
	visibility, err := normalizeVisibility(input.Visibility)
	if err != nil {
		return nil, err
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	project := &Project{ID: id, Name: input.Name, Description: input.Description, RepoURL: input.RepoURL, DefaultBranch: input.DefaultBranch, BuildCommand: input.BuildCommand, Stages: normalizeStages(input.Stages), ArtifactPaths: artifactPaths, CachePaths: cachePaths, Status: StatusActive, Visibility: visibility, CreatedBy: actor.ID, CreatedAt: now, UpdatedAt: now}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,description,repo_url,default_branch,build_command,status,visibility,created_by,created_at,updated_at)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$11) ON CONFLICT (tenant_id, lower(name)) DO NOTHING`, id, actor.TenantID, input.Name, input.Description, input.RepoURL, input.DefaultBranch, input.BuildCommand, StatusActive, visibility, actor.ID, now)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, fmt.Errorf("%w: project name already exists", ErrConflict)
	}
	if err = replaceStages(ctx, tx, id, input.Stages); err != nil {
		return nil, err
	}
	if err = replaceArtifactPaths(ctx, tx, id, artifactPaths); err != nil {
		return nil, err
	}
	if err = replaceCachePaths(ctx, tx, id, cachePaths); err != nil {
		return nil, err
	}
	if actor.ID != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO project_members(project_id,user_id,role,created_by,created_at)
		 VALUES($1,$2,$3,$2,$4) ON CONFLICT DO NOTHING`, id, actor.ID, RoleMaintainer, now); err != nil {
			return nil, err
		}
	}
	if err = writeAudit(ctx, tx, actor, ActionCreate, id, input.Name); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return project, nil
}

// Get returns one project by id when the actor may see it. An invisible
// project is reported as ErrNotFound so private ids cannot be enumerated.
func (s *Service) Get(ctx context.Context, actor auth.Actor, id string) (*Project, error) {
	if !auth.ValidID(id) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	isAdmin, userID := VisibilityArgs(actor)
	project, err := scanProject(s.db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects p
	 WHERE p.id=$1 AND `+VisiblePredicate("p", 2, 3, 4), id, actor.TenantID, isAdmin, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	stagesByProject, err := loadStages(ctx, s.db, []string{project.ID})
	if err != nil {
		return nil, err
	}
	project.Stages = normalizeStages(stagesByProject[project.ID])
	pathsByProject, err := loadArtifactPaths(ctx, s.db, []string{project.ID})
	if err != nil {
		return nil, err
	}
	project.ArtifactPaths = pathsByProject[project.ID]
	if project.ArtifactPaths == nil {
		project.ArtifactPaths = make([]string, 0)
	}
	cachePathsByProject, err := loadCachePaths(ctx, s.db, []string{project.ID})
	if err != nil {
		return nil, err
	}
	project.CachePaths = cachePathsByProject[project.ID]
	if project.CachePaths == nil {
		project.CachePaths = make([]string, 0)
	}
	return project, nil
}

// List pages the projects the actor may see, ordered by name; status must be
// empty, active or archived.
func (s *Service) List(ctx context.Context, actor auth.Actor, status string, limit, offset int) ([]Project, int, error) {
	if status != "" && status != StatusActive && status != StatusArchived {
		return nil, 0, fmt.Errorf("%w: status filter must be active or archived", ErrValidation)
	}
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be 1-100 and offset non-negative", ErrValidation)
	}
	isAdmin, userID := VisibilityArgs(actor)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects p WHERE ($1='' OR p.status=$1) AND `+VisiblePredicate("p", 2, 3, 4), status, actor.TenantID, isAdmin, userID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectColumns+` FROM projects p
	 WHERE ($1='' OR p.status=$1) AND `+VisiblePredicate("p", 4, 5, 6)+`
	 ORDER BY lower(p.name),p.id LIMIT $2 OFFSET $3`, status, limit, offset, actor.TenantID, isAdmin, userID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	projects := make([]Project, 0)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, 0, err
		}
		projects = append(projects, *project)
	}
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	ids := make([]string, len(projects))
	for i := range projects {
		ids[i] = projects[i].ID
	}
	stagesByProject, err := loadStages(ctx, s.db, ids)
	if err != nil {
		return nil, 0, err
	}
	attachStages(projects, stagesByProject)
	pathsByProject, err := loadArtifactPaths(ctx, s.db, ids)
	if err != nil {
		return nil, 0, err
	}
	attachArtifactPaths(projects, pathsByProject)
	cachePathsByProject, err := loadCachePaths(ctx, s.db, ids)
	if err != nil {
		return nil, 0, err
	}
	attachCachePaths(projects, cachePathsByProject)
	return projects, total, nil
}

// Update applies a partial update. Archived projects are read-only except for
// unarchiving; archive/unarchive and field edits commit in one transaction
// with their audit rows.
func (s *Service) Update(ctx context.Context, actor auth.Actor, id string, patch Patch) (*Project, error) {
	if !auth.ValidID(id) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if patch.Name == nil && patch.Description == nil && patch.RepoURL == nil && patch.DefaultBranch == nil && patch.BuildCommand == nil && patch.Visibility == nil && patch.Archived == nil && patch.Stages == nil && patch.ArtifactPaths == nil && patch.CachePaths == nil {
		return nil, fmt.Errorf("%w: at least one field is required", ErrValidation)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	isAdmin, userID := VisibilityArgs(actor)
	// The visibility predicate runs inside the locking read, so an actor who
	// cannot see the project cannot update it either (404, not 403); the same
	// predicate also rejects a project of another tenant.
	current, err := scanProject(tx.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects p
	 WHERE p.id=$1 AND `+VisiblePredicate("p", 2, 3, 4)+` FOR UPDATE`, id, actor.TenantID, isAdmin, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// Visibility decides whether the actor can see the row; the maintainer
	// overlay then decides whether it may change it.
	if err = s.AuthorizeWrite(ctx, tx, actor, id); err != nil {
		return nil, err
	}
	// Stage rows are read in the same locking transaction: a concurrent update
	// waits on the project row above, so the merge cannot mix two revisions.
	currentStagesByProject, err := loadStages(ctx, tx, []string{id})
	if err != nil {
		return nil, err
	}
	current.Stages = normalizeStages(currentStagesByProject[current.ID])
	currentPathsByProject, err := loadArtifactPaths(ctx, tx, []string{id})
	if err != nil {
		return nil, err
	}
	current.ArtifactPaths = currentPathsByProject[current.ID]
	if current.ArtifactPaths == nil {
		current.ArtifactPaths = make([]string, 0)
	}
	currentCachePathsByProject, err := loadCachePaths(ctx, tx, []string{id})
	if err != nil {
		return nil, err
	}
	current.CachePaths = currentCachePathsByProject[current.ID]
	if current.CachePaths == nil {
		current.CachePaths = make([]string, 0)
	}
	updated := *current
	fieldChange := false
	if patch.Name != nil {
		updated.Name = *patch.Name
		fieldChange = true
	}
	if patch.Description != nil {
		updated.Description = *patch.Description
		fieldChange = true
	}
	if patch.RepoURL != nil {
		updated.RepoURL = *patch.RepoURL
		fieldChange = true
	}
	if patch.DefaultBranch != nil {
		updated.DefaultBranch = *patch.DefaultBranch
		fieldChange = true
	}
	if patch.BuildCommand != nil {
		updated.BuildCommand = *patch.BuildCommand
		fieldChange = true
	}
	if patch.Visibility != nil {
		visibility, err := normalizeVisibility(*patch.Visibility)
		if err != nil {
			return nil, err
		}
		updated.Visibility = visibility
		fieldChange = true
	}
	if patch.Stages != nil {
		updated.Stages = normalizeStages(*patch.Stages)
		fieldChange = true
	}
	if patch.ArtifactPaths != nil {
		artifactPaths, err := normalizeArtifactPaths(*patch.ArtifactPaths)
		if err != nil {
			return nil, err
		}
		if len(artifactPaths) > 0 && !s.artifactPathsEnabled {
			return nil, artifactPathsDisabledError()
		}
		updated.ArtifactPaths = artifactPaths
		fieldChange = true
	}
	if patch.CachePaths != nil {
		cachePaths, err := normalizeCachePaths(*patch.CachePaths)
		if err != nil {
			return nil, err
		}
		if len(cachePaths) > 0 && !s.cachePathsEnabled {
			return nil, cachePathsDisabledError()
		}
		updated.CachePaths = cachePaths
		fieldChange = true
	}
	// An archived project is read-only; only restoring it (or repeating the
	// archive no-op) is accepted.
	if current.Status == StatusArchived && fieldChange {
		return nil, archivedProjectError()
	}
	if fieldChange {
		if err = validateInput(Input{Name: updated.Name, Description: updated.Description, RepoURL: updated.RepoURL, DefaultBranch: updated.DefaultBranch, BuildCommand: updated.BuildCommand, Stages: updated.Stages, ArtifactPaths: updated.ArtifactPaths, CachePaths: updated.CachePaths}); err != nil {
			return nil, err
		}
	}
	archiveChanged := false
	if patch.Archived != nil {
		want := StatusActive
		if *patch.Archived {
			want = StatusArchived
		}
		if want != current.Status {
			archiveChanged = true
			updated.Status = want
		}
	}
	if !fieldChange && !archiveChanged {
		return current, nil
	}
	if fieldChange && updated.Name != current.Name {
		var conflict int
		if err = tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE lower(name)=lower($1) AND id<>$2 AND tenant_id=$3`, updated.Name, id, actor.TenantID).Scan(&conflict); errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		if err != nil {
			return nil, err
		}
		if conflict == 1 {
			return nil, fmt.Errorf("%w: project name already exists", ErrConflict)
		}
	}
	updated.UpdatedAt = time.Now().Unix()
	if _, err = tx.ExecContext(ctx, `UPDATE projects SET name=$2,description=$3,repo_url=$4,default_branch=$5,build_command=$6,visibility=$7,status=$8,updated_at=$9 WHERE id=$1 AND tenant_id=$10`,
		id, updated.Name, updated.Description, updated.RepoURL, updated.DefaultBranch, updated.BuildCommand, updated.Visibility, updated.Status, updated.UpdatedAt, actor.TenantID); err != nil {
		// A concurrent rename can pass the pre-check above before either
		// transaction commits; the unique index still rejects the loser.
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: project name already exists", ErrConflict)
		}
		return nil, err
	}
	// Replacing the stage rows is part of the same transaction as the project
	// field update and its audit row: a failed insert rolls everything back.
	if patch.Stages != nil {
		if err = replaceStages(ctx, tx, id, updated.Stages); err != nil {
			return nil, err
		}
	}
	if patch.ArtifactPaths != nil {
		if err = replaceArtifactPaths(ctx, tx, id, updated.ArtifactPaths); err != nil {
			return nil, err
		}
	}
	if patch.CachePaths != nil {
		if err = replaceCachePaths(ctx, tx, id, updated.CachePaths); err != nil {
			return nil, err
		}
	}
	action, detail := ActionUpdate, ""
	switch {
	case archiveChanged && updated.Status == StatusArchived:
		action = ActionArchive
	case archiveChanged:
		action = ActionUnarchive
	}
	if action == ActionUpdate {
		detail = "fields updated"
	}
	if err = writeAudit(ctx, tx, actor, action, id, detail); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &updated, nil
}

const memberColumns = `pm.project_id,pm.user_id,COALESCE(u.username,''),pm.role,pm.created_by,pm.created_at`

func scanMember(row rowScanner) (*Member, error) {
	var m Member
	if err := row.Scan(&m.ProjectID, &m.UserID, &m.Username, &m.Role, &m.CreatedBy, &m.CreatedAt); err != nil {
		return nil, err
	}
	return &m, nil
}

// ListMembers returns the members of a project the actor may see, maintainers
// first. Membership is never readable for an invisible project, so the caller
// cannot probe a private project's member list.
func (s *Service) ListMembers(ctx context.Context, actor auth.Actor, projectID string) ([]Member, error) {
	if _, err := s.Get(ctx, actor, projectID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+memberColumns+` FROM project_members pm
	 LEFT JOIN auth_users u ON u.id=pm.user_id AND u.tenant_id=$2
	 WHERE pm.project_id=$1
	 ORDER BY CASE pm.role WHEN '`+RoleMaintainer+`' THEN 0 ELSE 1 END, COALESCE(u.username,''), pm.user_id`, projectID, actor.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := make([]Member, 0)
	for rows.Next() {
		member, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		members = append(members, *member)
	}
	return members, rows.Err()
}

// AddMember grants a user a role on the project. Adding an existing member is a
// conflict; the target account must exist so membership cannot hold dangling ids.
// Membership changes are audited inside the same transaction as the row.
func (s *Service) AddMember(ctx context.Context, actor auth.Actor, projectID, userID, role string) (*Member, error) {
	if !auth.ValidID(projectID) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if !auth.ValidID(userID) {
		return nil, fmt.Errorf("%w: invalid user id", ErrValidation)
	}
	if err := validateMemberRole(role); err != nil {
		return nil, err
	}
	if _, err := s.Get(ctx, actor, projectID); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.AuthorizeWrite(ctx, tx, actor, projectID); err != nil {
		return nil, err
	}
	if err = requireActiveProject(ctx, tx, projectID, actor.TenantID); err != nil {
		return nil, err
	}
	// Membership is always intra-tenant: a user id from another tenant is
	// indistinguishable from a missing account (404), never a cross-tenant add.
	var username string
	err = tx.QueryRowContext(ctx, `SELECT username FROM auth_users WHERE id=$1 AND tenant_id=$2`, userID, actor.TenantID).Scan(&username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: user not found", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	result, err := tx.ExecContext(ctx, `INSERT INTO project_members(project_id,user_id,role,created_by,created_at)
	 VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, projectID, userID, role, actor.ID, now)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, fmt.Errorf("%w: user is already a member of this project", ErrConflict)
	}
	if err = writeAudit(ctx, tx, actor, ActionMemberAdd, projectID, fmt.Sprintf("user=%s role=%s", username, role)); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Member{ProjectID: projectID, UserID: userID, Username: username, Role: role, CreatedBy: actor.ID, CreatedAt: now}, nil
}

// UpdateMemberRole changes one membership role; a missing membership is not
// found rather than silently created.
func (s *Service) UpdateMemberRole(ctx context.Context, actor auth.Actor, projectID, userID, role string) (*Member, error) {
	if !auth.ValidID(projectID) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if !auth.ValidID(userID) {
		return nil, fmt.Errorf("%w: invalid user id", ErrValidation)
	}
	if err := validateMemberRole(role); err != nil {
		return nil, err
	}
	project, err := s.Get(ctx, actor, projectID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.AuthorizeWrite(ctx, tx, actor, projectID); err != nil {
		return nil, err
	}
	if err = requireActiveProject(ctx, tx, projectID, actor.TenantID); err != nil {
		return nil, err
	}
	// The creator keeps owner access for the lifetime of the project; like
	// removal, a demotion is rejected as a validation error instead of silently
	// dropping the owner role.
	if userID == project.CreatedBy && role != RoleMaintainer {
		return nil, fmt.Errorf("%w: the project creator cannot be demoted", ErrValidation)
	}
	member, err := scanMember(tx.QueryRowContext(ctx, `UPDATE project_members pm SET role=$3
	 WHERE pm.project_id=$1 AND pm.user_id=$2
	 RETURNING pm.project_id,pm.user_id,(SELECT username FROM auth_users WHERE id=pm.user_id AND tenant_id=$4),pm.role,pm.created_by,pm.created_at`,
		projectID, userID, role, actor.TenantID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: membership not found", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if err = writeAudit(ctx, tx, actor, ActionMemberUpdate, projectID, fmt.Sprintf("user=%s role=%s", member.Username, member.Role)); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return member, nil
}

// RemoveMember deletes one membership. The project creator keeps owner access
// for the lifetime of the project and cannot be removed.
func (s *Service) RemoveMember(ctx context.Context, actor auth.Actor, projectID, userID string) error {
	if !auth.ValidID(projectID) {
		return fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	if !auth.ValidID(userID) {
		return fmt.Errorf("%w: invalid user id", ErrValidation)
	}
	project, err := s.Get(ctx, actor, projectID)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.AuthorizeWrite(ctx, tx, actor, projectID); err != nil {
		return err
	}
	if err = requireActiveProject(ctx, tx, projectID, actor.TenantID); err != nil {
		return err
	}
	if userID == project.CreatedBy {
		return fmt.Errorf("%w: the project creator cannot be removed", ErrValidation)
	}
	var role string
	err = tx.QueryRowContext(ctx, `DELETE FROM project_members WHERE project_id=$1 AND user_id=$2 RETURNING role`, projectID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: membership not found", ErrNotFound)
	}
	if err != nil {
		return err
	}
	var username string
	_ = tx.QueryRowContext(ctx, `SELECT username FROM auth_users WHERE id=$1 AND tenant_id=$2`, userID, actor.TenantID).Scan(&username)
	if err = writeAudit(ctx, tx, actor, ActionMemberRemove, projectID, fmt.Sprintf("user=%s role=%s", username, role)); err != nil {
		return err
	}
	return tx.Commit()
}
