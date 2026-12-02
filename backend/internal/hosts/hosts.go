package hosts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/hostcommand"
)

var (
	ErrValidation   = errors.New("validation failed")
	ErrNotFound     = errors.New("host not found")
	ErrUnauthorized = errors.New("agent unauthorized")
)

const (
	// ActionEnrollmentTokenCreate and ActionHostEnroll are the audit actions for
	// the enrollment handshake. Command completion is audited separately.
	ActionEnrollmentTokenCreate = "host.enrollment_token.create"
	ActionHostEnroll            = "host.enroll"
	ActionHostCommandQueue      = "host.command.queue"
	ActionHostCommandComplete   = "host.command.complete"

	// DefaultOnlineWindow is how long after the last heartbeat a host is shown
	// as online. The agent heartbeats every 15 seconds by default.
	DefaultOnlineWindow = 90 * time.Second

	defaultEnrollmentTTL = time.Hour
	maxEnrollmentTTL     = 24 * time.Hour
	maxMetricsBytes      = 64 << 10
	maxInventoryBytes    = 128 << 10
	maxCommandResult     = 64 << 10
	maxCommandError      = 500
	maxCommandBatch      = 16
)

// Host is the public view of a managed machine. Metrics and Inventory are
// bounded JSON snapshots reported by the agent; they never contain credentials.
type Host struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Hostname     string          `json:"hostname"`
	OS           string          `json:"os"`
	Arch         string          `json:"arch"`
	AgentVersion string          `json:"agentVersion"`
	Address      string          `json:"address"`
	Online       bool            `json:"online"`
	LastSeenAt   int64           `json:"lastSeenAt"`
	Metrics      json.RawMessage `json:"metrics"`
	Inventory    json.RawMessage `json:"inventory"`
	CreatedAt    int64           `json:"createdAt"`
	UpdatedAt    int64           `json:"updatedAt"`

	TenantID string `json:"-"`
}

// EnrollmentToken is returned exactly once when an administrator creates it.
type EnrollmentToken struct {
	ID        string `json:"id"`
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expiresAt"`
}

// Agent identifies the authenticated host behind an agent token.
type Agent struct {
	HostID   string
	TenantID string
}

type EnrollInput struct {
	Token        string `json:"token"`
	Name         string `json:"name"`
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agentVersion"`
	Address      string `json:"address"`
}

type EnrollResult struct {
	HostID                   string `json:"hostId"`
	AgentToken               string `json:"agentToken"`
	HeartbeatIntervalSeconds int    `json:"heartbeatIntervalSeconds"`
}

type HeartbeatInput struct {
	AgentVersion string          `json:"agentVersion"`
	Metrics      json.RawMessage `json:"metrics"`
	Inventory    json.RawMessage `json:"inventory"`
}

// Command is one queued action for an agent. Phase 1 only defines and stores
// the envelope; concrete service, process and container kinds arrive in the
// next phase and are rejected until then by the executor's allowlist.
type Command struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	Payload    json.RawMessage `json:"payload"`
	Status     string          `json:"status"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
	CreatedAt  int64           `json:"createdAt"`
	StartedAt  int64           `json:"startedAt"`
	FinishedAt int64           `json:"finishedAt"`
	ExpiresAt  int64           `json:"expiresAt"`
}

type HeartbeatResult struct {
	Commands []Command `json:"commands"`
}

type CommandResultInput struct {
	Status string          `json:"status"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

type Service struct {
	db           *sql.DB
	now          func() time.Time
	onlineWindow time.Duration
}

func New(db *sql.DB) *Service {
	return &Service{db: db, now: time.Now, onlineWindow: DefaultOnlineWindow}
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func cleanText(value string, max int, field string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) > max {
		return "", fmt.Errorf("%w: %s is too long", ErrValidation, field)
	}
	for _, r := range value {
		if r < 0x20 {
			return "", fmt.Errorf("%w: %s contains control characters", ErrValidation, field)
		}
	}
	return value, nil
}

func normalizeJSONObject(raw json.RawMessage, max int, field string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if len(raw) > max {
		return nil, fmt.Errorf("%w: %s is too large", ErrValidation, field)
	}
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, "{") || !json.Valid([]byte(trimmed)) {
		return nil, fmt.Errorf("%w: %s must be a JSON object", ErrValidation, field)
	}
	return json.RawMessage(trimmed), nil
}

func (s *Service) nowUnix() int64 {
	return s.now().Unix()
}

func (s *Service) CreateEnrollmentToken(ctx context.Context, actor auth.Actor, ttl time.Duration) (EnrollmentToken, error) {
	if actor.ID == "" || actor.TenantID == "" {
		return EnrollmentToken{}, ErrUnauthorized
	}
	if ttl == 0 {
		ttl = defaultEnrollmentTTL
	}
	if ttl < time.Minute || ttl > maxEnrollmentTTL {
		return EnrollmentToken{}, fmt.Errorf("%w: ttl must be between 1m and 24h", ErrValidation)
	}
	token, err := randomToken()
	if err != nil {
		return EnrollmentToken{}, err
	}
	id, err := newID()
	if err != nil {
		return EnrollmentToken{}, err
	}
	now := s.nowUnix()
	expires := s.now().Add(ttl).Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EnrollmentToken{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO host_enrollment_tokens(id,tenant_id,token_hash,expires_at,used_at,created_by,created_at)
		 VALUES($1,$2,$3,$4,0,$5,$6)`,
		id, actor.TenantID, tokenHash(token), expires, actor.ID, now); err != nil {
		return EnrollmentToken{}, err
	}
	if err = writeAudit(ctx, tx, actor, ActionEnrollmentTokenCreate, "host_enrollment_token", id, "success", fmt.Sprintf("ttlSeconds=%d", int64(ttl.Seconds()))); err != nil {
		return EnrollmentToken{}, err
	}
	if err = tx.Commit(); err != nil {
		return EnrollmentToken{}, err
	}
	return EnrollmentToken{ID: id, Token: token, ExpiresAt: expires}, nil
}

func (s *Service) Enroll(ctx context.Context, input EnrollInput) (EnrollResult, error) {
	input.Token = strings.TrimSpace(input.Token)
	if len(input.Token) < 20 || len(input.Token) > 200 {
		return EnrollResult{}, ErrUnauthorized
	}
	name, err := cleanText(input.Name, 128, "name")
	if err != nil {
		return EnrollResult{}, err
	}
	if name == "" {
		return EnrollResult{}, fmt.Errorf("%w: name is required", ErrValidation)
	}
	hostname, err := cleanText(input.Hostname, 255, "hostname")
	if err != nil {
		return EnrollResult{}, err
	}
	osName, err := cleanText(input.OS, 64, "os")
	if err != nil {
		return EnrollResult{}, err
	}
	arch, err := cleanText(input.Arch, 64, "arch")
	if err != nil {
		return EnrollResult{}, err
	}
	agentVersion, err := cleanText(input.AgentVersion, 64, "agentVersion")
	if err != nil {
		return EnrollResult{}, err
	}
	address, err := cleanText(input.Address, 128, "address")
	if err != nil {
		return EnrollResult{}, err
	}
	agentToken, err := randomToken()
	if err != nil {
		return EnrollResult{}, err
	}
	hostID, err := newID()
	if err != nil {
		return EnrollResult{}, err
	}
	now := s.nowUnix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EnrollResult{}, err
	}
	defer tx.Rollback()
	var tokenID, tenantID string
	var expiresAt, usedAt int64
	err = tx.QueryRowContext(ctx,
		`SELECT id,tenant_id,expires_at,used_at FROM host_enrollment_tokens WHERE token_hash=$1 FOR UPDATE`,
		tokenHash(input.Token)).Scan(&tokenID, &tenantID, &expiresAt, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return EnrollResult{}, ErrUnauthorized
	}
	if err != nil {
		return EnrollResult{}, err
	}
	if usedAt != 0 || expiresAt <= now {
		return EnrollResult{}, ErrUnauthorized
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO hosts(id,tenant_id,name,hostname,os,arch,agent_version,address,metrics,inventory,last_seen_at,created_by,created_at,updated_at)
		 VALUES($1,$2,$3,$4,$5,$6,$7,$8,'{}'::jsonb,'{}'::jsonb,0,'agent',$9,$9)`,
		hostID, tenantID, name, hostname, osName, arch, agentVersion, address, now); err != nil {
		return EnrollResult{}, err
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO host_agents(host_id,token_hash,created_at) VALUES($1,$2,$3)`,
		hostID, tokenHash(agentToken), now); err != nil {
		return EnrollResult{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE host_enrollment_tokens SET used_at=$1 WHERE id=$2`, now, tokenID); err != nil {
		return EnrollResult{}, err
	}
	agentActor := auth.Actor{ID: "agent:" + hostID, TenantID: tenantID, Username: "agent"}
	if err = writeAudit(ctx, tx, agentActor, ActionHostEnroll, "host", hostID, "success", "name="+name); err != nil {
		return EnrollResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return EnrollResult{}, err
	}
	return EnrollResult{HostID: hostID, AgentToken: agentToken, HeartbeatIntervalSeconds: 15}, nil
}

func (s *Service) AuthenticateAgent(ctx context.Context, token string) (Agent, error) {
	token = strings.TrimSpace(token)
	if len(token) < 20 || len(token) > 200 {
		return Agent{}, ErrUnauthorized
	}
	var agent Agent
	err := s.db.QueryRowContext(ctx,
		`SELECT a.host_id,h.tenant_id
		 FROM host_agents a JOIN hosts h ON h.id=a.host_id
		 WHERE a.token_hash=$1`, tokenHash(token)).Scan(&agent.HostID, &agent.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, ErrUnauthorized
	}
	if err != nil {
		return Agent{}, err
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE host_agents SET last_used_at=$1 WHERE host_id=$2`, s.nowUnix(), agent.HostID)
	return agent, nil
}

func (s *Service) Heartbeat(ctx context.Context, agent Agent, input HeartbeatInput) (HeartbeatResult, error) {
	if agent.HostID == "" || agent.TenantID == "" {
		return HeartbeatResult{}, ErrUnauthorized
	}
	version, err := cleanText(input.AgentVersion, 64, "agentVersion")
	if err != nil {
		return HeartbeatResult{}, err
	}
	metrics, err := normalizeJSONObject(input.Metrics, maxMetricsBytes, "metrics")
	if err != nil {
		return HeartbeatResult{}, err
	}
	inventory, err := normalizeJSONObject(input.Inventory, maxInventoryBytes, "inventory")
	if err != nil {
		return HeartbeatResult{}, err
	}
	now := s.nowUnix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HeartbeatResult{}, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		`UPDATE hosts SET agent_version=$1,metrics=$2,inventory=$3,last_seen_at=$4,updated_at=$4
		 WHERE id=$5 AND tenant_id=$6`,
		version, metrics, inventory, now, agent.HostID, agent.TenantID)
	if err != nil {
		return HeartbeatResult{}, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return HeartbeatResult{}, ErrUnauthorized
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id,kind,payload,created_at,expires_at
		 FROM host_commands
		 WHERE host_id=$1 AND tenant_id=$2 AND status='pending' AND expires_at>$3
		 ORDER BY created_at,id LIMIT $4 FOR UPDATE SKIP LOCKED`,
		agent.HostID, agent.TenantID, now, maxCommandBatch)
	if err != nil {
		return HeartbeatResult{}, err
	}
	commands := make([]Command, 0, maxCommandBatch)
	for rows.Next() {
		var command Command
		if err = rows.Scan(&command.ID, &command.Kind, &command.Payload, &command.CreatedAt, &command.ExpiresAt); err != nil {
			rows.Close()
			return HeartbeatResult{}, err
		}
		command.Status = "running"
		command.StartedAt = now
		commands = append(commands, command)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return HeartbeatResult{}, err
	}
	for _, command := range commands {
		if _, err = tx.ExecContext(ctx,
			`UPDATE host_commands SET status='running',started_at=$1 WHERE id=$2`,
			now, command.ID); err != nil {
			return HeartbeatResult{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return HeartbeatResult{}, err
	}
	return HeartbeatResult{Commands: commands}, nil
}

func (s *Service) CompleteCommand(ctx context.Context, agent Agent, commandID string, input CommandResultInput) error {
	if agent.HostID == "" || agent.TenantID == "" {
		return ErrUnauthorized
	}
	commandID = strings.TrimSpace(commandID)
	if commandID == "" || len(commandID) > 128 {
		return fmt.Errorf("%w: command id is invalid", ErrValidation)
	}
	status := strings.TrimSpace(input.Status)
	if status != "succeeded" && status != "failed" {
		return fmt.Errorf("%w: status must be succeeded or failed", ErrValidation)
	}
	result, err := normalizeJSONObject(input.Result, maxCommandResult, "result")
	if err != nil {
		return err
	}
	errorText, err := cleanText(input.Error, maxCommandError, "error")
	if err != nil {
		return err
	}
	now := s.nowUnix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row := tx.QueryRowContext(ctx,
		`UPDATE host_commands SET status=$1,result=$2,error=$3,finished_at=$4
		 WHERE id=$5 AND host_id=$6 AND tenant_id=$7 AND status='running'
		 RETURNING kind,created_by`,
		status, result, errorText, now, commandID, agent.HostID, agent.TenantID)
	var kind, createdBy string
	if err = row.Scan(&kind, &createdBy); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	actor := auth.Actor{ID: "agent:" + agent.HostID, TenantID: agent.TenantID, Username: "agent"}
	if err = writeAudit(ctx, tx, actor, ActionHostCommandComplete, "host_command", commandID, "success", "kind="+kind+" status="+status); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) ListHosts(ctx context.Context, actor auth.Actor) ([]Host, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id,tenant_id,name,hostname,os,arch,agent_version,address,metrics,inventory,last_seen_at,created_at,updated_at
		 FROM hosts WHERE tenant_id=$1 ORDER BY created_at DESC,id DESC LIMIT 500`, actor.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.nowUnix()
	hosts := make([]Host, 0)
	for rows.Next() {
		host, err := scanHost(rows, now, s.onlineWindow)
		if err != nil {
			return nil, err
		}
		hosts = append(hosts, host)
	}
	return hosts, rows.Err()
}

func (s *Service) GetHost(ctx context.Context, actor auth.Actor, hostID string) (Host, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id,tenant_id,name,hostname,os,arch,agent_version,address,metrics,inventory,last_seen_at,created_at,updated_at
		 FROM hosts WHERE id=$1 AND tenant_id=$2`, hostID, actor.TenantID)
	host, err := scanHost(row, s.nowUnix(), s.onlineWindow)
	if errors.Is(err, sql.ErrNoRows) {
		return Host{}, ErrNotFound
	}
	return host, err
}

// QueueCommand validates a typed allowlisted action and queues it for the next
// heartbeat. The agent re-validates the payload before executing it.
func (s *Service) QueueCommand(ctx context.Context, actor auth.Actor, hostID, kind string, payload json.RawMessage, ttl time.Duration) (Command, error) {
	if actor.ID == "" || actor.TenantID == "" {
		return Command{}, ErrUnauthorized
	}
	normalized, err := hostcommand.Normalize(kind, payload)
	if err != nil {
		return Command{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if strings.TrimSpace(hostID) == "" || len(hostID) > 128 {
		return Command{}, fmt.Errorf("%w: host id is invalid", ErrValidation)
	}
	if ttl == 0 {
		ttl = 5 * time.Minute
	}
	if ttl < time.Minute || ttl > 30*time.Minute {
		return Command{}, fmt.Errorf("%w: ttl must be between 1m and 30m", ErrValidation)
	}
	commandID, err := newID()
	if err != nil {
		return Command{}, err
	}
	now := s.nowUnix()
	command := Command{
		ID:        commandID,
		Kind:      kind,
		Payload:   normalized,
		Status:    "pending",
		CreatedAt: now,
		ExpiresAt: s.now().Add(ttl).Unix(),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Command{}, err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRowContext(ctx, `SELECT 1 FROM hosts WHERE id=$1 AND tenant_id=$2`, hostID, actor.TenantID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return Command{}, ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO host_commands(id,tenant_id,host_id,kind,payload,status,result,error,created_by,created_at,started_at,finished_at,expires_at)
		 VALUES($1,$2,$3,$4,$5,'pending',NULL,'',$6,$7,0,0,$8)`,
		commandID, actor.TenantID, hostID, kind, normalized, actor.ID, now, command.ExpiresAt); err != nil {
		return Command{}, err
	}
	if err = writeAudit(ctx, tx, actor, ActionHostCommandQueue, "host_command", commandID, "success", "kind="+kind+" host="+hostID); err != nil {
		return Command{}, err
	}
	if err = tx.Commit(); err != nil {
		return Command{}, err
	}
	return command, nil
}

func (s *Service) ListCommands(ctx context.Context, actor auth.Actor, hostID string) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id,kind,payload,status,COALESCE(result,'{}'::jsonb),error,created_at,started_at,finished_at,expires_at
		 FROM host_commands WHERE host_id=$1 AND tenant_id=$2 ORDER BY created_at DESC,id DESC LIMIT 100`,
		hostID, actor.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commands := make([]Command, 0)
	for rows.Next() {
		var command Command
		if err = rows.Scan(&command.ID, &command.Kind, &command.Payload, &command.Status, &command.Result, &command.Error,
			&command.CreatedAt, &command.StartedAt, &command.FinishedAt, &command.ExpiresAt); err != nil {
			return nil, err
		}
		commands = append(commands, command)
	}
	return commands, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanHost(row scanner, now int64, onlineWindow time.Duration) (Host, error) {
	var host Host
	if err := row.Scan(&host.ID, &host.TenantID, &host.Name, &host.Hostname, &host.OS, &host.Arch,
		&host.AgentVersion, &host.Address, &host.Metrics, &host.Inventory, &host.LastSeenAt, &host.CreatedAt, &host.UpdatedAt); err != nil {
		return Host{}, err
	}
	host.Online = host.LastSeenAt > 0 && now-host.LastSeenAt <= int64(onlineWindow.Seconds())
	return host, nil
}

func writeAudit(ctx context.Context, tx *sql.Tx, actor auth.Actor, action, objectType, objectID, result, detail string) error {
	if actor.TenantID == "" {
		return nil
	}
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO auth_audit(id,tenant_id,created_at,actor_id,actor_username,action,object_type,object_id,result,detail,request_id)
		 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, actor.TenantID, time.Now().Unix(), actor.ID, actor.Username, action, objectType, objectID, result, detail, actor.RequestID)
	return err
}
