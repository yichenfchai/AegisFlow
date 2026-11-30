// Package repoauth owns the private repository credential of a project: an
// HTTPS token (batch H1) or an SSH deploy key (enhancement batch 4), stored
// encrypted at rest and resolved in plaintext only by the build worker for the
// duration of one clone.
//
// Supported kinds:
//   - https_token: an optional username plus a token/password (GitHub PAT,
//     GitLab token, private registry password, ...). It can only be bound to an
//     http(s) project repoUrl — https everywhere, plain http only for a loopback
//     host (localhost, 127.0.0.0/8, ::1) because the token travels as a
//     cleartext Basic header otherwise.
//   - ssh_key: an unencrypted OpenSSH/PEM private key (a deploy key) plus the
//     known_hosts file that pins the SSH server host key. It can only be bound
//     to an SSH project repoUrl (ssh://... or the scp-like git@host:path form).
//     Passphrase-protected keys are rejected with a clear 400: an interactive
//     prompt cannot be answered by an unattended build worker, so the operator
//     must provide a dedicated unencrypted deploy key.
//
// A project whose repoUrl transport does not match the requested kind is a
// validation error (the API reports it as a kind mismatch): SSH key material is
// never stored against an http(s) repository and a token is never stored
// against an SSH one.
//
// Security properties:
//   - no credential material is ever stored in plaintext; ciphertext is
//     AES-256-GCM with the shared secretbox layout [12-byte nonce][ciphertext+tag]
//     and AAD aegisflow:repo_credential:<project_id>, so a blob cannot be
//     swapped to another project. An https_token row seals the raw token (the
//     pre-existing layout, so v21 rows stay readable); an ssh_key row seals a
//     JSON document {"private_key":...,"known_hosts":...};
//   - every row stores the project repo_url it was saved for (schema v25).
//     ForBuild returns that snapshot and the build worker refuses to inject the
//     credential when it differs from the build's repo_url (or is empty), so a
//     later project repoUrl edit can never redirect an existing credential to
//     another host;
//   - there is no read path that returns key material: GetMetadata exposes only
//     configured/kind/username/updater/timestamp, and ForBuild is the internal
//     worker path;
//   - the audit detail records only project id, kind and username — never the
//     token, the private key, known_hosts content, its ciphertext or any header
//     derived from it;
//   - errors never embed private-key or known_hosts content, not even the
//     parser's raw error text;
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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/secretbox"
)

const (
	// KindHTTPSToken is the username (optional) plus token/password kind, sent
	// as HTTP Basic authentication over http(s).
	KindHTTPSToken = "https_token"
	// KindSSHKey is the SSH deploy-key kind: an unencrypted private key plus the
	// known_hosts file that pins the server host key, injected into git through
	// GIT_SSH_COMMAND on the build host.
	KindSSHKey = "ssh_key"
	// ObjectType is the audit object type of every repository credential action.
	ObjectType = "project"
	// ActionSet is audited inside the Set transaction.
	ActionSet = "project.repo_credential.set"
	// ActionClear is audited inside the Clear transaction when a row is removed.
	ActionClear = "project.repo_credential.clear"
	// ClearReasonRepoURLChanged is the audit detail reason used by
	// InvalidateForURLChange when a project repoUrl edit removes the credential:
	// the stored credential is bound to the old URL and must be saved again.
	ClearReasonRepoURLChanged = "repo_url_changed"

	// maxUsernameBytes bounds the optional Basic-auth username. An empty
	// username means the worker injects the fixed x-access-token placeholder.
	maxUsernameBytes = 256
	// maxTokenBytes bounds the token; the value is never echoed in an error.
	maxTokenBytes = 4096
	// maxPrivateKeyBytes bounds the accepted private-key text. Real deploy keys
	// are a few KiB; the cap keeps a hostile request from growing the row.
	maxPrivateKeyBytes = 32 << 10
	// maxKnownHostsBytes bounds the accepted known_hosts text.
	maxKnownHostsBytes = 32 << 10
	// credentialAADPrefix binds a ciphertext to the project it belongs to.
	credentialAADPrefix = "aegisflow:repo_credential:"

	// sshCredentialPayloadVersion is embedded in the sealed ssh_key JSON for
	// forward-compatible parsing; the current worker understands version 1 only.
	sshCredentialPayloadVersion = 1
)

var (
	// ErrValidation covers a malformed project id, unsupported kind, an invalid
	// username/token/private key/known_hosts and a project repoUrl that cannot
	// carry the requested credential kind.
	ErrValidation = errors.New("validation failed")
	// ErrEncryptedPrivateKey is the validation error for a passphrase-protected
	// private key. The message tells the operator to use an unencrypted deploy
	// key; it is a distinct code because an interactive passphrase cannot be
	// supplied by an unattended worker.
	ErrEncryptedPrivateKey = fmt.Errorf("%w: the SSH private key is passphrase-protected; deploy keys must be unencrypted (create the key without a passphrase)", ErrValidation)
	// ErrInvalidPrivateKey is the validation error for key material that is not
	// an unencrypted OpenSSH/PEM private key. It never embeds parser output.
	ErrInvalidPrivateKey = fmt.Errorf("%w: privateKey must be a valid unencrypted OpenSSH or PEM private key", ErrValidation)
	// ErrInvalidKnownHosts is the validation error for an empty known_hosts file
	// or content with no parsable host-key line. The x/crypto parser skips lines
	// it cannot parse, so a file that still contains at least one valid line is
	// accepted (OpenSSH behaves the same way); only all-invalid content is
	// rejected. It never embeds the file content or parser output.
	ErrInvalidKnownHosts = fmt.Errorf("%w: knownHosts must be a known_hosts file with at least one parsable host key line (unparsable lines are ignored; content with no valid host-key line is rejected)", ErrValidation)
	// ErrRepoKindMismatch is the validation error when the project repoUrl
	// transport does not match the requested credential kind (an https_token for
	// an SSH repository or an ssh_key for an http(s) one).
	ErrRepoKindMismatch = fmt.Errorf("%w: the project repoUrl transport does not match the credential kind (https_token needs http(s), ssh_key needs ssh:// or git@host:path)", ErrValidation)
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
	// the ciphertext, the token, the private key, known_hosts or parser output.
	ErrDecrypt = errors.New("repository credential cannot be decrypted")
)

// SetInput is the write-only credential payload of one project. Exactly one
// shape is accepted per kind: https_token reads Username+Token and requires
// PrivateKey/KnownHosts to be empty; ssh_key reads PrivateKey+KnownHosts and
// requires Username/Token to be empty. The fields are never logged, audited or
// returned; the service seals them before they reach the database.
type SetInput struct {
	Kind       string
	Username   string
	Token      string
	PrivateKey string
	KnownHosts string
}

// Credential is the plaintext credential handed to the build worker. Token,
// PrivateKey and KnownHosts are live memory only: they must never be logged,
// audited or written to the database in plaintext. RepoURL is the project
// repo_url the credential was saved for; the worker must only inject the
// credential for a build whose repo_url snapshot is the same value (trimmed), so
// an existing credential can never be redirected to a different repository host.
// Kind tells the worker which transport (and which injection mechanism) the
// credential belongs to.
type Credential struct {
	Kind       string
	Username   string
	Token      string
	PrivateKey string
	KnownHosts string
	RepoURL    string
}

// Metadata is the public view of one project's credential. It deliberately has
// no token, private key, known_hosts or ciphertext field. UpdatedBy is the actor
// id snapshot (server side) while UpdatedByUsername is the display value
// resolved from auth_users. Username is HTTPS-token only and omitted for an SSH
// credential.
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

// sshCredentialPayload is the sealed JSON document of an ssh_key row. The
// version field keeps a future migration able to distinguish payload layouts;
// the worker only accepts the current version.
type sshCredentialPayload struct {
	Version    int    `json:"version"`
	PrivateKey string `json:"private_key"`
	KnownHosts string `json:"known_hosts"`
}

// validateKind accepts the two documented credential kinds.
func validateKind(kind string) error {
	switch kind {
	case KindHTTPSToken, KindSSHKey:
		return nil
	default:
		return fmt.Errorf("%w: kind must be https_token or ssh_key", ErrValidation)
	}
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

// validatePrivateKey checks the ssh_key private key: bounded size, and a real,
// unencrypted OpenSSH/PEM private key. A passphrase-protected key is reported
// with its own sentinel so the caller can explain that an unattended worker
// cannot answer a passphrase prompt. The raw parser error is deliberately not
// wrapped: it could otherwise echo key material into a log line.
func validatePrivateKey(privateKey string) error {
	if !utf8.ValidString(privateKey) || len(privateKey) < 1 || len(privateKey) > maxPrivateKeyBytes {
		return ErrInvalidPrivateKey
	}
	if _, err := ssh.ParsePrivateKey([]byte(privateKey)); err != nil {
		var passphrase *ssh.PassphraseMissingError
		if errors.As(err, &passphrase) {
			return ErrEncryptedPrivateKey
		}
		return ErrInvalidPrivateKey
	}
	return nil
}

// validateKnownHosts checks the ssh_key known_hosts payload: bounded size, at
// least one host-key line, and a format that golang.org/x/crypto/ssh/knownhosts
// accepts. That parser skips lines it cannot parse and only fails when no valid
// line remains, so mixed content with at least one parsable host key is
// accepted (like OpenSSH); the hasHostKey pre-check additionally rejects
// empty/comment-only files, which the parser itself accepts silently. The
// package parses the content as a plain list of lines; it does not implement
// OpenSSH's Include directive, so no external file can be pulled in. The content
// is written to a private temporary file only for the duration of the parser
// call and removed afterwards; neither the content nor the parser error ever
// reaches a log or a response.
func validateKnownHosts(knownHosts string) error {
	if !utf8.ValidString(knownHosts) || len(knownHosts) < 1 || len(knownHosts) > maxKnownHostsBytes {
		return ErrInvalidKnownHosts
	}
	hasHostKey := false
	for _, line := range strings.Split(knownHosts, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		hasHostKey = true
		break
	}
	if !hasHostKey {
		return ErrInvalidKnownHosts
	}
	file, err := os.CreateTemp("", "aegisflow-known-hosts-*")
	if err != nil {
		return err
	}
	path := file.Name()
	defer os.Remove(path)
	if _, err = file.WriteString(knownHosts); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if _, err = knownhosts.New(path); err != nil {
		return ErrInvalidKnownHosts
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

// scpLikeRepoURL matches the scp-like SSH form git understands, e.g.
// git@github.com:team/app.git. The user part is a standard SSH login name, not
// an inline credential.
var scpLikeRepoURL = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+:[^\s]+$`)

// sshRepoURL reports whether repoURL uses an SSH transport: an ssh:// URL or an
// scp-like git@host:path form. The project validator accepts the same two forms
// (and rejects ssh:// URLs that embed a password as inline credentials).
func sshRepoURL(repoURL string) bool {
	if strings.HasPrefix(repoURL, "ssh://") {
		parsed, err := url.Parse(repoURL)
		return err == nil && parsed.Hostname() != ""
	}
	return scpLikeRepoURL.MatchString(repoURL)
}

// httpRepoURL reports whether repoURL uses an http(s) transport.
func httpRepoURL(repoURL string) bool {
	parsed, err := url.Parse(repoURL)
	if err != nil {
		return false
	}
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// validateHTTPRepoURL grants an https_token credential only to an https project
// repository, or to a loopback http one (plain http would carry the Basic token
// in cleartext over the network). It also refuses URLs that embed their own
// credentials: the stored credential would be unused, and an inline credential
// must never become the fallback path. An SSH repoUrl is reported as a kind
// mismatch so the UI can point at the SSH key option.
func validateHTTPRepoURL(repoURL string) error {
	if repoURL == "" {
		return fmt.Errorf("%w: project has no repository URL; set an https:// repoUrl (or a loopback http:// one) before adding a credential", ErrValidation)
	}
	parsed, err := url.Parse(repoURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		if sshRepoURL(repoURL) {
			return ErrRepoKindMismatch
		}
		return fmt.Errorf("%w: https_token credentials require an https:// (or loopback http://) project repoUrl; file:/// and local paths are not supported", ErrValidation)
	}
	if parsed.User != nil {
		return fmt.Errorf("%w: project repoUrl must not embed credentials; remove the userinfo part and store the token as a repository credential", ErrValidation)
	}
	if parsed.Scheme == "http" && !loopbackHost(parsed.Hostname()) {
		return fmt.Errorf("%w: repository credentials require https://; plain http:// is only allowed for a loopback host (localhost, 127.0.0.0/8, ::1)", ErrValidation)
	}
	return nil
}

// validateSSHRepoURL grants an ssh_key credential only to an SSH project
// repository (ssh://... or the scp-like git@host:path form). An SSH URL may
// carry a login name (git@) — that is part of the transport, not a credential —
// but never a password; the private key is the only SSH secret. An http(s)
// repoUrl is reported as a kind mismatch so the UI can point at the token
// option. file:/// and local paths cannot carry SSH credentials.
func validateSSHRepoURL(repoURL string) error {
	if repoURL == "" {
		return fmt.Errorf("%w: project has no repository URL; set an ssh:// or git@host:path repoUrl before adding an SSH key", ErrValidation)
	}
	if strings.HasPrefix(repoURL, "ssh://") {
		parsed, err := url.Parse(repoURL)
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("%w: ssh:// project repoUrl must include a host", ErrValidation)
		}
		if parsed.User != nil {
			if _, hasPassword := parsed.User.Password(); hasPassword {
				return fmt.Errorf("%w: project repoUrl must not embed a password; the SSH deploy key is the credential", ErrValidation)
			}
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("%w: ssh:// project repoUrl must not carry a query or fragment", ErrValidation)
		}
		return nil
	}
	if scpLikeRepoURL.MatchString(repoURL) {
		return nil
	}
	if httpRepoURL(repoURL) {
		return ErrRepoKindMismatch
	}
	return fmt.Errorf("%w: ssh_key credentials require an ssh:// or git@host:path project repoUrl; file:/// and local paths are not supported", ErrValidation)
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

// validateSetInput validates one credential write before it touches the
// database: per-kind field shapes, key material syntax and the repoUrl
// transport rule. It returns the normalized username and the exact bytes to
// seal. Errors are static sentinels/messages: no field value is echoed.
func validateSetInput(input SetInput) (username string, plaintext []byte, err error) {
	if err = validateKind(input.Kind); err != nil {
		return "", nil, err
	}
	switch input.Kind {
	case KindHTTPSToken:
		if input.PrivateKey != "" || input.KnownHosts != "" {
			return "", nil, fmt.Errorf("%w: privateKey and knownHosts are only accepted for kind ssh_key", ErrValidation)
		}
		username, err = validateUsername(input.Username)
		if err != nil {
			return "", nil, err
		}
		if err = validateToken(input.Token); err != nil {
			return "", nil, err
		}
		return username, []byte(input.Token), nil
	default: // KindSSHKey
		if input.Username != "" || input.Token != "" {
			return "", nil, fmt.Errorf("%w: username and token are only accepted for kind https_token", ErrValidation)
		}
		if err = validatePrivateKey(input.PrivateKey); err != nil {
			return "", nil, err
		}
		if err = validateKnownHosts(input.KnownHosts); err != nil {
			return "", nil, err
		}
		payload := sshCredentialPayload{Version: sshCredentialPayloadVersion, PrivateKey: input.PrivateKey, KnownHosts: input.KnownHosts}
		encoded, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return "", nil, marshalErr
		}
		return "", encoded, nil
	}
}

// Set validates and stores (upserts) the project's credential. The secret bytes
// are sealed before they reach the database, and project.repo_credential.set is
// written in the same transaction; the audit detail contains only the project
// id, kind and username (empty for ssh_key). The current project repo_url is
// read under the same transaction and stored on the row (trimmed), binding the
// credential to the repository it was configured for. The repoUrl must match the
// requested kind: http(s) for https_token (https everywhere, loopback http
// only), SSH for ssh_key.
func (s *Service) Set(ctx context.Context, actor auth.Actor, projectID string, input SetInput) (*Metadata, error) {
	if !auth.ValidID(projectID) {
		return nil, fmt.Errorf("%w: invalid project id", ErrValidation)
	}
	username, plaintext, err := validateSetInput(input)
	if err != nil {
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
	// The credential is bound to the URL it is saved for. The value is trimmed
	// so the stored snapshot and the worker's comparison share the same normal
	// form; the comparison is otherwise exact (no scheme/host normalization that
	// could be abused to make two different repositories compare equal).
	repoURL = strings.TrimSpace(repoURL)
	switch input.Kind {
	case KindHTTPSToken:
		err = validateHTTPRepoURL(repoURL)
	default:
		err = validateSSHRepoURL(repoURL)
	}
	if err != nil {
		return nil, err
	}
	sealed, err := s.box.Seal(aad(projectID), string(plaintext))
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	// A replace bumps key_version: it counts how many times the stored secret was
	// rewritten, mirroring the secret store's rotation counter. repo_url is
	// refreshed on every write, so re-saving a credential always rebinds it to
	// the current project URL.
	if _, err = tx.ExecContext(ctx, `INSERT INTO project_repo_credentials(project_id,kind,username,ciphertext,repo_url,key_version,created_by,updated_by,created_at,updated_at)
	 VALUES($1,$2,$3,$4,$5,1,$6,$6,$7,$7)
	 ON CONFLICT (project_id) DO UPDATE SET
	  kind=EXCLUDED.kind, username=EXCLUDED.username, ciphertext=EXCLUDED.ciphertext,
	  repo_url=EXCLUDED.repo_url, key_version=project_repo_credentials.key_version+1,
	  updated_by=EXCLUDED.updated_by, updated_at=EXCLUDED.updated_at`,
		projectID, input.Kind, username, sealed, repoURL, actor.ID, now); err != nil {
		return nil, err
	}
	detail := fmt.Sprintf("project=%s kind=%s username=%s", projectID, input.Kind, username)
	if err = writeAudit(ctx, tx, actor, ActionSet, projectID, detail); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Metadata{Configured: true, Kind: input.Kind, Username: username, UpdatedBy: actor.ID,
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
// reason=repo_url_changed in the same transaction, so the credential of the old
// repository can never be reused for the new URL (the caller is expected to
// guide the operator to save it again). It is an internal trusted path for the
// project PATCH handler: the handler has already authorized the project write
// and read the old URL, so this method deliberately performs no second
// visibility/permission check. It also works without AEGIS_SECRET_KEY: removing
// a credential is always a security improvement and needs no decryption. The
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
// It never selects the ciphertext or any secret field, so there is no response
// path that could leak them. A project without a stored credential reports
// Configured=false; an invisible project is ErrNotFound. Username is empty (and
// omitted from JSON) for an ssh_key credential.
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
// with the build's repo_url and also check that Credential.Kind matches the
// build's repository transport. It must fail closed (without sending any
// credential) when either check fails. ErrNotFound means "no credential
// configured" (clone without one); any other error means the build must fail
// instead of silently retrying unauthenticated.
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
	if kind != KindHTTPSToken && kind != KindSSHKey {
		return Credential{}, ErrUnsupportedKind
	}
	plaintext, err := s.box.Open(aad(projectID), sealed)
	if err != nil {
		if errors.Is(err, secretbox.ErrNotConfigured) {
			return Credential{}, ErrNotConfigured
		}
		return Credential{}, ErrDecrypt
	}
	if kind == KindHTTPSToken {
		// The empty token cannot be produced by Set; treating it as an open
		// failure keeps a corrupted row fail-closed instead of cloning with an
		// empty credential.
		if plaintext == "" {
			return Credential{}, ErrDecrypt
		}
		return Credential{Kind: kind, Username: username, Token: plaintext, RepoURL: repoURL}, nil
	}
	var payload sshCredentialPayload
	if err := json.Unmarshal([]byte(plaintext), &payload); err != nil || payload.Version != sshCredentialPayloadVersion ||
		payload.PrivateKey == "" || payload.KnownHosts == "" {
		return Credential{}, ErrDecrypt
	}
	return Credential{Kind: kind, PrivateKey: payload.PrivateKey, KnownHosts: payload.KnownHosts, RepoURL: repoURL}, nil
}
