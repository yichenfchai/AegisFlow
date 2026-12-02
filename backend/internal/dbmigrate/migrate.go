// Package dbmigrate owns the single versioned schema ledger shared by every
// module. All DDL lives here so cross-module tables stay on one timeline;
// packages keep only their own advisory locks for runtime serialization.
package dbmigrate

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Each entry is an immutable schema version, applied atomically with its ledger row.
var Migrations = [][]string{{
	`CREATE TABLE auth_users (
 id TEXT PRIMARY KEY, username TEXT NOT NULL,
 password_hash TEXT NOT NULL, display_name TEXT NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('admin','member','viewer')))`,
	`CREATE UNIQUE INDEX auth_users_username_lower_idx ON auth_users(lower(username))`,
	`CREATE TABLE auth_sessions (
 id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES auth_users(id),
 expires_at BIGINT NOT NULL,
 revoked INTEGER NOT NULL DEFAULT 0 CHECK(revoked IN (0,1)),
 remember INTEGER NOT NULL DEFAULT 0 CHECK(remember IN (0,1)))`,
	`CREATE TABLE auth_refresh_tokens (
 token_hash TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES auth_sessions(id),
 consumed INTEGER NOT NULL DEFAULT 0 CHECK(consumed IN (0,1)))`,
	`CREATE INDEX auth_refresh_session_idx ON auth_refresh_tokens(session_id)`,
}, {
	// Account management: disable flag, row timestamps, and the persistent audit trail.
	`ALTER TABLE auth_users ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0 CHECK(disabled IN (0,1))`,
	`ALTER TABLE auth_users ADD COLUMN created_at BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE auth_sessions ADD COLUMN created_at BIGINT NOT NULL DEFAULT 0`,
	`CREATE TABLE auth_audit (
	 id TEXT PRIMARY KEY,
	 created_at BIGINT NOT NULL,
	 actor_id TEXT NOT NULL DEFAULT '',
	 actor_username TEXT NOT NULL DEFAULT '',
	 action TEXT NOT NULL,
	 object_type TEXT NOT NULL,
	 object_id TEXT NOT NULL DEFAULT '',
	 result TEXT NOT NULL CHECK(result IN ('success','failure')),
	 detail TEXT NOT NULL DEFAULT '',
	 request_id TEXT NOT NULL DEFAULT '')`,
	`CREATE INDEX auth_audit_time_idx ON auth_audit(created_at, id)`,
	`CREATE INDEX auth_audit_action_idx ON auth_audit(action, created_at)`,
}, {
	// Project registry (P2): global-role authorization only; per-project
	// membership is deliberately deferred. created_by is a denormalized actor
	// snapshot like the audit actor, not a foreign key.
	`CREATE TABLE projects (
	 id TEXT PRIMARY KEY,
	 name TEXT NOT NULL,
	 description TEXT NOT NULL DEFAULT '',
	 repo_url TEXT NOT NULL DEFAULT '',
	 default_branch TEXT NOT NULL DEFAULT '',
	 status TEXT NOT NULL CHECK(status IN ('active','archived')),
	 created_by TEXT NOT NULL DEFAULT '',
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
	`CREATE UNIQUE INDEX projects_name_lower_idx ON projects(lower(name))`,
	`CREATE INDEX projects_status_name_idx ON projects(status, lower(name))`,
}, {
	// Build pipeline (P3 first slice): per-project build counter and command
	// snapshot, build records with an interrupted terminal state for restart
	// recovery, and log events whose global monotonic id doubles as the
	// client resume cursor. Single-instance worker boundary documented in the
	// builds package; SKIP LOCKED claiming already serializes instances.
	`ALTER TABLE projects ADD COLUMN build_count BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE projects ADD COLUMN build_command TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE builds (
	 id TEXT PRIMARY KEY,
	 project_id TEXT NOT NULL REFERENCES projects(id),
	 build_number BIGINT NOT NULL,
	 status TEXT NOT NULL CHECK(status IN ('queued','running','succeeded','failed','cancelled','interrupted')),
	 branch TEXT NOT NULL DEFAULT '',
	 command TEXT NOT NULL,
	 triggered_by TEXT NOT NULL DEFAULT '',
	 created_at BIGINT NOT NULL,
	 started_at BIGINT NOT NULL DEFAULT 0,
	 finished_at BIGINT NOT NULL DEFAULT 0)`,
	`CREATE UNIQUE INDEX builds_project_number_idx ON builds(project_id, build_number)`,
	`CREATE INDEX builds_created_idx ON builds(created_at DESC, id)`,
	`CREATE TABLE build_log_events (
	 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	 build_id TEXT NOT NULL REFERENCES builds(id),
	 stream TEXT NOT NULL CHECK(stream IN ('stdout','stderr','system')),
	 message TEXT NOT NULL,
	 created_at BIGINT NOT NULL)`,
	`CREATE INDEX build_log_events_build_idx ON build_log_events(build_id, id)`,
}, {
	// Project visibility and membership (permissions design P1). Existing
	// projects stay public; the creator becomes the first maintainer so an
	// owner keeps access when the default visibility changes later. user_id is
	// a denormalized actor snapshot like created_by and the audit actor 鈥?not
	// a foreign key 鈥?so membership does not depend on auth row lifecycle
	// (accounts are disabled, never deleted) and the service validates the
	// user explicitly on insert.
	`ALTER TABLE projects ADD COLUMN visibility TEXT NOT NULL DEFAULT 'public' CHECK (visibility IN ('public','private'))`,
	`CREATE TABLE project_members (
	 project_id TEXT NOT NULL REFERENCES projects(id),
	 user_id TEXT NOT NULL,
	 role TEXT NOT NULL CHECK (role IN ('maintainer','viewer')),
	 created_by TEXT NOT NULL DEFAULT '',
	 created_at BIGINT NOT NULL,
	 PRIMARY KEY (project_id, user_id))`,
	`CREATE INDEX project_members_user_idx ON project_members(user_id, project_id)`,
	`INSERT INTO project_members(project_id,user_id,role,created_by,created_at)
	 SELECT id, created_by, 'maintainer', created_by, created_at FROM projects WHERE created_by <> ''`,
}, {
	// Repository snapshot for the controlled executor (P3 鈶): each build keeps
	// the repoUrl it was triggered with, so editing a project later does not
	// rewrite what a historical build says it cloned. Empty means "no
	// repository": the command runs in an empty workspace, the pre-鈶 behaviour.
	`ALTER TABLE builds ADD COLUMN repo_url TEXT NOT NULL DEFAULT ''`,
}, {
	// Deployment targets (P4 first slice): admin-only HTTP endpoints that P4
	// deploy tasks and approvals will reference. Secrets are encrypted at rest
	// with AES-256-GCM and an AAD bound to the target id; plaintext is never
	// stored or returned. last_check_* records the most recent connectivity
	// probe (HTTP GET, 2xx = healthy) so the UI can show freshness without a
	// separate status table. created_by is a denormalized actor snapshot like
	// projects.created_by and the audit actor, not a foreign key.
	`CREATE TABLE deployment_targets (
	 id TEXT PRIMARY KEY,
	 name TEXT NOT NULL,
	 kind TEXT NOT NULL CHECK(kind IN ('http')),
	 environment TEXT NOT NULL CHECK(environment IN ('development','staging','production')),
	 endpoint TEXT NOT NULL,
	 health_path TEXT NOT NULL DEFAULT '/',
	 secret_cipher BYTEA NOT NULL DEFAULT '',
	 status TEXT NOT NULL CHECK(status IN ('active','disabled')),
	 created_by TEXT NOT NULL DEFAULT '',
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL,
	 last_check_at BIGINT NOT NULL DEFAULT 0,
	 last_check_ok INTEGER NOT NULL DEFAULT 0 CHECK(last_check_ok IN (0,1)),
	 last_check_detail TEXT NOT NULL DEFAULT '')`,
	`CREATE UNIQUE INDEX deployment_targets_name_lower_idx ON deployment_targets(lower(name))`,
	`CREATE INDEX deployment_targets_status_name_idx ON deployment_targets(status, lower(name))`,
}, {
	// Deployment tasks (P4.2, design 搂2): deployments are new rows per attempt,
	// never mutated history, and snapshot the target name/endpoint/environment
	// at trigger time so a later target rename or edit stays explainable.
	// deployment_number is a per-project monotonic sequence allocated from
	// projects.deploy_count under the project row lock (the build_count
	// pattern). deployment_events is the response/lifecycle timeline: the
	// identity id doubles as the client cursor. approvals is created here, and
	// awaiting_approval/rejected are part of the status CHECK, so P4.3 can add
	// the approval service without another migration; P4.2 always enqueues
	// directly and leaves approval_id empty. deploy_path on the target is the
	// path appended to its endpoint for the deploy POST (default /deploy).
	`ALTER TABLE deployment_targets ADD COLUMN deploy_path TEXT NOT NULL DEFAULT '/deploy'`,
	`ALTER TABLE projects ADD COLUMN deploy_count BIGINT NOT NULL DEFAULT 0`,
	`CREATE TABLE deployments (
	 id TEXT PRIMARY KEY,
	 project_id TEXT NOT NULL REFERENCES projects(id),
	 target_id TEXT NOT NULL REFERENCES deployment_targets(id),
	 target_name TEXT NOT NULL DEFAULT '',
	 target_endpoint TEXT NOT NULL DEFAULT '',
	 target_environment TEXT NOT NULL DEFAULT '',
	 deployment_number BIGINT NOT NULL,
	 status TEXT NOT NULL CHECK(status IN ('queued','awaiting_approval','running','succeeded','failed','cancelled','interrupted','rejected')),
	 version TEXT NOT NULL,
	 build_id TEXT NOT NULL DEFAULT '',
	 rollback_of TEXT NOT NULL DEFAULT '',
	 approval_id TEXT NOT NULL DEFAULT '',
	 triggered_by TEXT NOT NULL DEFAULT '',
	 detail TEXT NOT NULL DEFAULT '',
	 created_at BIGINT NOT NULL,
	 started_at BIGINT NOT NULL DEFAULT 0,
	 finished_at BIGINT NOT NULL DEFAULT 0)`,
	`CREATE UNIQUE INDEX deployments_project_number_idx ON deployments(project_id, deployment_number)`,
	`CREATE INDEX deployments_status_created_idx ON deployments(status, created_at)`,
	`CREATE INDEX deployments_target_created_idx ON deployments(target_id, created_at DESC)`,
	`CREATE TABLE deployment_events (
	 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	 deployment_id TEXT NOT NULL REFERENCES deployments(id),
	 stream TEXT NOT NULL CHECK(stream IN ('system','response')),
	 message TEXT NOT NULL,
	 created_at BIGINT NOT NULL)`,
	`CREATE INDEX deployment_events_deployment_idx ON deployment_events(deployment_id, id)`,
	`CREATE TABLE approvals (
	 id TEXT PRIMARY KEY,
	 deployment_id TEXT NOT NULL REFERENCES deployments(id),
	 project_id TEXT NOT NULL REFERENCES projects(id),
	 status TEXT NOT NULL CHECK(status IN ('pending','approved','rejected','expired')),
	 requested_by TEXT NOT NULL DEFAULT '',
	 decided_by TEXT NOT NULL DEFAULT '',
	 reason TEXT NOT NULL DEFAULT '',
	 created_at BIGINT NOT NULL,
	 expires_at BIGINT NOT NULL,
	 decided_at BIGINT NOT NULL DEFAULT 0)`,
	`CREATE UNIQUE INDEX approvals_deployment_idx ON approvals(deployment_id)`,
	`CREATE INDEX approvals_pending_idx ON approvals(status, expires_at)`,
}, {
	// Approval webhook notifications (P4.4): a transactional outbox. Approval
	// state changes and the notification row commit together; delivery is
	// at-least-once, retried with backoff, and never affects the approval
	// state. The unique (approval_id,event) key makes repeated idempotent
	// approve/reject/cancel paths unable to enqueue duplicates.
	`CREATE TABLE approval_notifications (
	 id TEXT PRIMARY KEY,
	 approval_id TEXT NOT NULL REFERENCES approvals(id),
	 event TEXT NOT NULL CHECK(event IN ('approval.requested','approval.approved','approval.rejected','approval.expired')),
	 payload JSONB NOT NULL,
	 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','delivered','failed')),
	 attempts INTEGER NOT NULL DEFAULT 0,
	 next_attempt_at BIGINT NOT NULL,
	 delivered_at BIGINT NOT NULL DEFAULT 0,
	 last_error TEXT NOT NULL DEFAULT '',
	 created_at BIGINT NOT NULL,
	 UNIQUE (approval_id, event))`,
	`CREATE INDEX approval_notifications_pending_idx ON approval_notifications(status, next_attempt_at, id)`,
}, {
	// Revocation and retention query indexes (review P2-03). Sessions live for
	// the refresh TTL (30 days) and are scanned by user on every session list,
	// revoke-all, disable and cleanup; the audit trail is retained for years.
	// Build history filters by status, so builds(status,created_at,id) serves the
	// list page the same way builds_created_idx already serves the global one.
	// IF NOT EXISTS keeps the migration harmless if an operator pre-created a
	// replacement index with the same purpose under the expected name.
	`CREATE INDEX IF NOT EXISTS auth_sessions_user_idx ON auth_sessions(user_id)`,
	`CREATE INDEX IF NOT EXISTS auth_sessions_expires_idx ON auth_sessions(expires_at)`,
	`CREATE INDEX IF NOT EXISTS auth_audit_actor_idx ON auth_audit(actor_id)`,
	`CREATE INDEX IF NOT EXISTS builds_status_created_idx ON builds(status, created_at, id)`,
}, {
	// Review center (P5-A, gate-style): a review is one immutable request record
	// whose status only moves pending -> approved/rejected/cancelled. number is a
	// per-project monotonic sequence allocated from projects.review_count under
	// the project row lock (the build_count/deploy_count pattern), so it survives
	// concurrent creators and stays the human-facing reference for later
	// deployment-gate and external-result wiring. decided_by/decided_at/reason
	// stay NULL until a decision exists, so "not decided yet" is not encoded as a
	// zero timestamp. The project foreign key cascades on delete even though the
	// current API never deletes projects: review rows have no meaning without it.
	`ALTER TABLE projects ADD COLUMN review_count BIGINT NOT NULL DEFAULT 0`,
	`CREATE TABLE reviews (
	 id TEXT PRIMARY KEY,
	 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	 number BIGINT NOT NULL,
	 subject TEXT NOT NULL,
	 description TEXT NOT NULL DEFAULT '',
	 version TEXT NOT NULL DEFAULT '',
	 external_url TEXT NOT NULL DEFAULT '',
	 status TEXT NOT NULL CHECK(status IN ('pending','approved','rejected','cancelled')),
	 requested_by TEXT NOT NULL DEFAULT '',
	 decided_by TEXT,
	 decided_at BIGINT,
	 reason TEXT,
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
	`CREATE UNIQUE INDEX reviews_project_number_idx ON reviews(project_id, number)`,
	`CREATE INDEX reviews_project_status_created_idx ON reviews(project_id, status, created_at)`,
	`CREATE INDEX reviews_status_created_idx ON reviews(status, created_at)`,
}, {
	// Deployment review gate (P5-A E2): a deployment snapshots the approved
	// review that gated it. review_id is nullable so the default-off gate and
	// every historical row stay valid; ON DELETE SET NULL preserves deployment
	// history if a review (or its cascading project) is ever removed, and the
	// partial index serves that referential action plus "which deployments used
	// this review" lookups without indexing the common NULL rows.
	`ALTER TABLE deployments ADD COLUMN review_id TEXT REFERENCES reviews(id) ON DELETE SET NULL`,
	`CREATE INDEX deployments_review_idx ON deployments(review_id) WHERE review_id IS NOT NULL`,
}, {
	// Review center external integration (P5-A E4). review_external_results stores
	// one immutable result per signed inbound delivery: delivery_id is globally
	// unique so a retried webhook is idempotent, and the review foreign key
	// cascades on delete like the review itself. review_notifications is the
	// transactional outbox for review events delivered over the shared approval
	// webhook channel; UNIQUE(review_id,event) makes repeated idempotent
	// transitions unable to enqueue duplicates. both tables only ever hold
	// review-scoped data: subject/description/version/externalUrl and the actor
	// ids, never credentials, request headers or webhook secrets.
	`CREATE TABLE review_external_results (
	 id TEXT PRIMARY KEY,
	 review_id TEXT NOT NULL REFERENCES reviews(id) ON DELETE CASCADE,
	 delivery_id TEXT NOT NULL UNIQUE,
	 source TEXT NOT NULL,
	 verdict TEXT NOT NULL CHECK(verdict IN ('passed','failed','warning')),
	 summary TEXT NOT NULL DEFAULT '',
	 url TEXT,
	 received_at BIGINT NOT NULL)`,
	`CREATE INDEX review_external_results_review_idx ON review_external_results(review_id, received_at DESC, id)`,
	`CREATE TABLE review_notifications (
	 id TEXT PRIMARY KEY,
	 review_id TEXT NOT NULL REFERENCES reviews(id) ON DELETE CASCADE,
	 event TEXT NOT NULL CHECK(event IN ('review.requested','review.approved','review.rejected','review.cancelled')),
	 payload JSONB NOT NULL,
	 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','delivered','failed')),
	 attempts INTEGER NOT NULL DEFAULT 0,
	 next_attempt_at BIGINT NOT NULL,
	 last_error TEXT NOT NULL DEFAULT '',
	 delivered_at BIGINT,
	 created_at BIGINT NOT NULL,
	 UNIQUE (review_id, event))`,
	`CREATE INDEX review_notifications_pending_idx ON review_notifications(status, next_attempt_at, id)`,
}, {
	// Scan registry and defense events (P5 remaining modules, batch A). Both
	// tables are append-only evidence for signed inbound deliveries: the
	// delivery id is globally unique, so a retried webhook returns the stored row
	// instead of duplicating it. scans belongs to one project and cascades on
	// delete (a scan has no meaning without its project); verdict is the only
	// accepted external judgement. security_events is global (defense is not
	// project-scoped): a source reports one event that stays open until an admin
	// acknowledges it, and acknowledged_by/acknowledged_at stay NULL until then,
	// so "not acknowledged yet" is not encoded as a zero timestamp. Neither
	// table stores request headers or signing material.
	`CREATE TABLE scans (
	 id TEXT PRIMARY KEY,
	 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	 delivery_id TEXT NOT NULL UNIQUE,
	 source TEXT NOT NULL,
	 tool TEXT NOT NULL DEFAULT '',
	 version TEXT NOT NULL DEFAULT '',
	 verdict TEXT NOT NULL CHECK(verdict IN ('passed','failed','warning')),
	 summary TEXT NOT NULL DEFAULT '',
	 report_url TEXT,
	 received_at BIGINT NOT NULL)`,
	`CREATE INDEX scans_project_received_idx ON scans(project_id, received_at DESC, id)`,
	`CREATE INDEX scans_verdict_received_idx ON scans(verdict, received_at DESC)`,
	`CREATE TABLE security_events (
	 id TEXT PRIMARY KEY,
	 delivery_id TEXT NOT NULL UNIQUE,
	 source TEXT NOT NULL,
	 severity TEXT NOT NULL CHECK(severity IN ('low','medium','high','critical')),
	 event_type TEXT NOT NULL,
	 summary TEXT NOT NULL,
	 details_url TEXT,
	 status TEXT NOT NULL DEFAULT 'open' CHECK(status IN ('open','acknowledged')),
	 occurred_at BIGINT NOT NULL,
	 received_at BIGINT NOT NULL,
	 acknowledged_by TEXT,
	 acknowledged_at BIGINT)`,
	`CREATE INDEX security_events_status_occurred_idx ON security_events(status, occurred_at DESC, id)`,
	`CREATE INDEX security_events_severity_occurred_idx ON security_events(severity, occurred_at DESC)`,
}, {
	// Knowledge base and the independent write-only secret store (P5 remaining
	// modules, batch B). knowledge_docs stores plain-text/Markdown documents:
	// the server never renders or executes the body, it only validates and
	// stores it; safe rendering is a client responsibility. The
	// (updated_at DESC, id) index serves the "recently updated first" page
	// without a second sort, and title search uses ILIKE with escaped wildcards
	// (a btree index would not accelerate a leading-wildcard match, so none is
	// created for that). created_by/updated_by are denormalized actor snapshots
	// like every other module, not foreign keys.
	//
	// secrets is the write-only secret store: the plaintext value is encrypted
	// with AES-256-GCM before it ever reaches the database (ciphertext layout
	// [12-byte random nonce][ciphertext+tag], AAD aegisflow:secrets:<id>), so no
	// read path can return it. key_version records the rotation counter of the
	// row (bumped on every value rotation); it is informational, and this batch
	// implements no multi-key migration: a changed AEGIS_SECRET_KEY makes old
	// ciphertexts unreadable, which is acceptable because values are never read
	// back out. name is unique (case-sensitive) and is the human reference.
	`CREATE TABLE knowledge_docs (
	 id TEXT PRIMARY KEY,
	 title TEXT NOT NULL,
	 body TEXT NOT NULL,
	 tags TEXT NOT NULL DEFAULT '',
	 created_by TEXT NOT NULL,
	 updated_by TEXT NOT NULL,
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
	`CREATE INDEX knowledge_docs_updated_idx ON knowledge_docs(updated_at DESC, id)`,
	`CREATE TABLE secrets (
	 id TEXT PRIMARY KEY,
	 name TEXT NOT NULL UNIQUE,
	 ciphertext BYTEA NOT NULL,
	 key_version INTEGER NOT NULL DEFAULT 1,
	 created_by TEXT NOT NULL,
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
}, {
	// Per-project automation policy (P5 remaining modules, batch C). One row per
	// project; a project without a row uses the default policy (require_review
	// false, required_scan_verdict 'none'), so an upgrade keeps every existing
	// deployment path unchanged. The policy composes with the environment review
	// gate (AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS) and the approval state
	// machine: it can only add requirements, never remove them. updated_by is a
	// denormalized actor id like every other module, not a foreign key. No
	// secret, token or request body is stored here: the two gate values are the
	// whole policy.
	`CREATE TABLE project_policies (
	 project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
	 require_review BOOLEAN NOT NULL DEFAULT false,
	 required_scan_verdict TEXT NOT NULL DEFAULT 'none' CHECK(required_scan_verdict IN ('none','passed')),
	 updated_by TEXT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
}, {
	// OIDC single sign-on (P5 remaining modules, batch D). oidc_login_states is
	// the one-time authorization request record: state_hash is the SHA-256 of
	// the browser-visible state (the raw state lives only in the state cookie),
	// nonce is the id_token replay nonce, code_verifier is the PKCE verifier
	// and redirect_to is the validated post-login relative path. A row is
	// consumed atomically (UPDATE ... WHERE consumed_at IS NULL AND not
	// expired), so a replayed callback can never mint a second session. The
	// nonce/verifier are short-lived secrets that are deleted with the row; a
	// deterministic cleanup removes expired rows opportunistically.
	//
	// auth_users.email links an OIDC identity to a local account by verified
	// email (case-insensitive). Existing accounts keep the empty default and
	// therefore never match: linking needs an explicit email value, and the
	// empty string is excluded from the unique index so "no email" rows do not
	// collide. The column is intentionally not part of the User JSON: email is
	// identity-linkage data for SSO, not a profile field exposed by the account
	// APIs in this batch.
	`ALTER TABLE auth_users ADD COLUMN email TEXT NOT NULL DEFAULT ''`,
	`CREATE UNIQUE INDEX auth_users_email_lower_idx ON auth_users(lower(email)) WHERE email <> ''`,
	`CREATE TABLE oidc_login_states (
	 state_hash TEXT PRIMARY KEY,
	 nonce TEXT NOT NULL,
	 code_verifier TEXT NOT NULL,
	 redirect_to TEXT NOT NULL DEFAULT '',
	 expires_at BIGINT NOT NULL,
	 consumed_at BIGINT,
	 created_at BIGINT NOT NULL)`,
	`CREATE INDEX oidc_login_states_expires_idx ON oidc_login_states(expires_at)`,
}, {
	// Multi-tenant foundations (phase F1). Tenants are the isolation boundary;
	// this migration only introduces the tenant registry and the tenant column
	// on auth-owned tables, so a single-tenant deployment keeps exactly the
	// previous behavior. Business tables (projects, builds, deployments, ...)
	// intentionally stay global in F1: no tenant-creation entry point exists
	// until the batch that adds their tenant_id and isolation predicates, so
	// this deployment can never hold a second tenant's business data.
	//
	// The seeded tenant uses a fixed id rather than a random one because system
	// rows and startup checks must resolve the deployment's single tenant across
	// restarts and remains stable when AEGIS_DEFAULT_TENANT_SLUG renames the
	// slug (the startup rename only touches slug/updated_at). Existing rows are
	// backfilled before the NOT NULL constraints and foreign keys are added;
	// auth_users' global username/email uniqueness is replaced by the
	// per-tenant indexes, and auth_audit gets the tenant-scoped time index that
	// the admin audit pages will query. oidc_login_states stays nullable so the
	// one-time-state rows written before a tenant exists (there are none after
	// this migration) remain representable; new rows always record a tenant.
	`CREATE TABLE tenants (
	 id TEXT PRIMARY KEY,
	 slug TEXT NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$'),
	 name TEXT NOT NULL,
	 status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','suspended')),
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
	`INSERT INTO tenants(id,slug,name,status,created_at,updated_at)
	 VALUES ('tenant_default_0000000000000001','default','Default','active',
	   (EXTRACT(EPOCH FROM now()))::BIGINT,(EXTRACT(EPOCH FROM now()))::BIGINT)`,
	`ALTER TABLE auth_users ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE auth_sessions ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE auth_audit ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE oidc_login_states ADD COLUMN tenant_id TEXT`,
	`UPDATE auth_users SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE auth_sessions SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE auth_audit SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE oidc_login_states SET tenant_id='tenant_default_0000000000000001'`,
	`ALTER TABLE auth_users ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE auth_sessions ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE auth_audit ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE auth_users ADD CONSTRAINT auth_users_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE auth_sessions ADD CONSTRAINT auth_sessions_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE auth_audit ADD CONSTRAINT auth_audit_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE oidc_login_states ADD CONSTRAINT oidc_login_states_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`DROP INDEX auth_users_username_lower_idx`,
	`DROP INDEX auth_users_email_lower_idx`,
	`CREATE UNIQUE INDEX auth_users_tenant_username_lower_idx ON auth_users(tenant_id, lower(username))`,
	`CREATE UNIQUE INDEX auth_users_tenant_email_lower_idx ON auth_users(tenant_id, lower(email)) WHERE email <> ''`,
	`CREATE INDEX auth_audit_tenant_time_idx ON auth_audit(tenant_id, created_at DESC, id)`,
}, {
	// Business data isolation (phase F2). Every business table gains a
	// tenant_id NOT NULL foreign key so a row can never exist outside a tenant,
	// and every uniqueness rule that used to be deployment-global becomes
	// tenant-scoped: two tenants may each own the project "web", the secret
	// "deploy-key" or the same external delivery id. The backfill is safe
	// because schema v18 had no tenant-creation entry point: every row that can
	// exist at this point belongs to the seeded default tenant. The F1 seed id
	// is used literally for the same reason the v18 auth backfill used it: the
	// id is stable across AEGIS_DEFAULT_TENANT_SLUG renames.
	//
	// Child tables stay without a tenant column by design: build_log_events and
	// deployment_events are only ever written for a build/deployment row that
	// was itself loaded by id (worker claim) and only ever read through a query
	// that joins builds/deployments/projects and applies the tenant predicate.
	// Their SQL is audited in the package comments; adding a redundant column
	// would not add an isolation property (the parent id already bounds them).
	//
	// The list indexes put tenant_id first: every business list query now
	// filters by the caller's tenant before ordering and paginating, so the
	// pre-F2 global indexes would no longer serve them.
	`ALTER TABLE projects ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE builds ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE deployment_targets ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE deployments ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE approvals ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE approval_notifications ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE reviews ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE review_external_results ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE review_notifications ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE scans ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE security_events ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE knowledge_docs ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE secrets ADD COLUMN tenant_id TEXT`,
	`ALTER TABLE project_policies ADD COLUMN tenant_id TEXT`,
	`UPDATE projects SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE builds SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE deployment_targets SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE deployments SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE approvals SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE approval_notifications SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE reviews SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE review_external_results SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE review_notifications SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE scans SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE security_events SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE knowledge_docs SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE secrets SET tenant_id='tenant_default_0000000000000001'`,
	`UPDATE project_policies SET tenant_id='tenant_default_0000000000000001'`,
	`ALTER TABLE projects ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE builds ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE deployment_targets ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE deployments ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE approvals ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE approval_notifications ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE reviews ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE review_external_results ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE review_notifications ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE scans ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE security_events ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE knowledge_docs ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE secrets ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE project_policies ALTER COLUMN tenant_id SET NOT NULL`,
	`ALTER TABLE projects ADD CONSTRAINT projects_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE builds ADD CONSTRAINT builds_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE deployment_targets ADD CONSTRAINT deployment_targets_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE deployments ADD CONSTRAINT deployments_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE approvals ADD CONSTRAINT approvals_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE approval_notifications ADD CONSTRAINT approval_notifications_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE reviews ADD CONSTRAINT reviews_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE review_external_results ADD CONSTRAINT review_external_results_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE review_notifications ADD CONSTRAINT review_notifications_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE scans ADD CONSTRAINT scans_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE security_events ADD CONSTRAINT security_events_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE knowledge_docs ADD CONSTRAINT knowledge_docs_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE secrets ADD CONSTRAINT secrets_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`ALTER TABLE project_policies ADD CONSTRAINT project_policies_tenant_fk FOREIGN KEY (tenant_id) REFERENCES tenants(id) ON DELETE RESTRICT`,
	`DROP INDEX projects_name_lower_idx`,
	`DROP INDEX projects_status_name_idx`,
	`CREATE UNIQUE INDEX projects_tenant_name_lower_idx ON projects(tenant_id, lower(name))`,
	`CREATE INDEX projects_tenant_status_name_idx ON projects(tenant_id, status, lower(name))`,
	`CREATE INDEX builds_tenant_created_idx ON builds(tenant_id, created_at DESC, id)`,
	`DROP INDEX deployment_targets_name_lower_idx`,
	`DROP INDEX deployment_targets_status_name_idx`,
	`CREATE UNIQUE INDEX deployment_targets_tenant_name_lower_idx ON deployment_targets(tenant_id, lower(name))`,
	`CREATE INDEX deployment_targets_tenant_status_name_idx ON deployment_targets(tenant_id, status, lower(name))`,
	`CREATE INDEX deployments_tenant_created_idx ON deployments(tenant_id, created_at DESC, id)`,
	`CREATE INDEX approvals_tenant_created_idx ON approvals(tenant_id, created_at DESC, id)`,
	`CREATE INDEX reviews_tenant_created_idx ON reviews(tenant_id, created_at DESC, id)`,
	`ALTER TABLE review_external_results DROP CONSTRAINT review_external_results_delivery_id_key`,
	`ALTER TABLE review_external_results ADD CONSTRAINT review_external_results_tenant_delivery_key UNIQUE (tenant_id, delivery_id)`,
	`ALTER TABLE scans DROP CONSTRAINT scans_delivery_id_key`,
	`ALTER TABLE scans ADD CONSTRAINT scans_tenant_delivery_key UNIQUE (tenant_id, delivery_id)`,
	`ALTER TABLE security_events DROP CONSTRAINT security_events_delivery_id_key`,
	`ALTER TABLE security_events ADD CONSTRAINT security_events_tenant_delivery_key UNIQUE (tenant_id, delivery_id)`,
	`DROP INDEX scans_verdict_received_idx`,
	`CREATE INDEX scans_tenant_verdict_received_idx ON scans(tenant_id, verdict, received_at DESC, id)`,
	`DROP INDEX security_events_status_occurred_idx`,
	`DROP INDEX security_events_severity_occurred_idx`,
	`CREATE INDEX security_events_tenant_status_occurred_idx ON security_events(tenant_id, status, occurred_at DESC, id)`,
	`CREATE INDEX security_events_tenant_severity_occurred_idx ON security_events(tenant_id, severity, occurred_at DESC)`,
	`DROP INDEX knowledge_docs_updated_idx`,
	`CREATE INDEX knowledge_docs_tenant_updated_idx ON knowledge_docs(tenant_id, updated_at DESC, id)`,
	`ALTER TABLE secrets DROP CONSTRAINT secrets_name_key`,
	`ALTER TABLE secrets ADD CONSTRAINT secrets_tenant_name_key UNIQUE (tenant_id, name)`,
	`CREATE INDEX secrets_tenant_created_idx ON secrets(tenant_id, created_at DESC, id)`,
}, {
	// Platform administration (batch G2). is_platform_admin is a deployment-wide
	// capability of one local account, deliberately orthogonal to the tenant
	// role: a platform administrator may be an admin/member/viewer inside their
	// own tenant, and the flag does not widen any tenant-scoped read or write.
	// It is stored on the user row (not in the JWT) so every request reads the
	// current value from the database; promoting or demoting an account takes
	// effect on the next request without waiting for token expiry. The default
	// false keeps every existing account and every deployment unchanged.
	`ALTER TABLE auth_users ADD COLUMN is_platform_admin BOOLEAN NOT NULL DEFAULT false`,
	// The platform tenant list counts and tenant listing marker only need to
	// find flagged accounts per tenant; the partial index keeps that cheap
	// without indexing the common false rows.
	`CREATE INDEX auth_users_platform_admin_idx ON auth_users(tenant_id) WHERE is_platform_admin`,
}, {
	// Private repository credentials (batch H1). One credential per project,
	// stored as an HTTPS token: username (optional, empty for anonymous token
	// auth) plus the token sealed at rest with AEGIS_SECRET_KEY. The ciphertext
	// keeps the same layout as the deployment-target credentials and the secret
	// store ([12-byte random nonce][ciphertext+tag], AES-256-GCM) with a
	// project-bound AAD (aegisflow:repo_credential:<project_id>), so a sealed
	// value copied to another project cannot be opened there. kind is limited
	// to https_token: SSH private keys are deliberately unsupported and answer
	// a clear 400 at the API instead of being stored. key_version counts the
	// revisions of the row (bumped on every replace); this batch has no
	// multi-key migration, so a changed AEGIS_SECRET_KEY makes existing
	// ciphertexts unreadable and the credential must be saved again.
	//
	// The table has no tenant_id on purpose: the project foreign key (with
	// ON DELETE CASCADE) is the parent row that carries the tenant, and every
	// read first resolves the project through the shared visibility predicate,
	// exactly like build_log_events and project_members. Ciphertext is never
	// selected by a response path: the API only exposes
	// configured/kind/username/updater/timestamp, and the build worker decrypts
	// it in memory for one clone.
	`CREATE TABLE project_repo_credentials (
	 project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
	 kind TEXT NOT NULL CHECK(kind='https_token'),
	 username TEXT NOT NULL DEFAULT '',
	 ciphertext BYTEA NOT NULL,
	 key_version INTEGER NOT NULL DEFAULT 1,
	 created_by TEXT NOT NULL,
	 updated_by TEXT NOT NULL,
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
}, {
	// Multi-stage builds (batch H2). A project may configure an ordered list of
	// commands (0-20); the trigger snapshots it into build_stages in the same
	// transaction as the build row, so editing a project never rewrites what a
	// historical build ran. Projects without stages keep a single implicit
	// stage derived from the legacy build_command column, which therefore stays
	// in place for backward compatibility.
	//
	// Both tables intentionally omit tenant_id: the project/build foreign key
	// (ON DELETE CASCADE) is the parent row that carries the tenant, and every
	// read goes through the same visibility predicate as the parent, like
	// build_log_events and project_members. Position is part of the primary key
	// and therefore never null; the two tables share the same contiguous
	// 0-based positions. Stage status adds terminal "skipped" for stages after
	// the first failure, while a cancellation/timeout marks the in-flight stage
	// "cancelled". started_at/finished_at/exit_code stay nullable because a
	// queued or skipped stage has no process outcome at all (a successful stage
	// stores exit_code 0).
	`CREATE TABLE project_build_stages (
	 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	 position INTEGER NOT NULL,
	 name TEXT NOT NULL,
	 command TEXT NOT NULL,
	 PRIMARY KEY (project_id, position))`,
	`CREATE TABLE build_stages (
	 build_id TEXT NOT NULL REFERENCES builds(id) ON DELETE CASCADE,
	 position INTEGER NOT NULL,
	 name TEXT NOT NULL,
	 command TEXT NOT NULL,
	 status TEXT NOT NULL CHECK(status IN ('queued','running','succeeded','failed','cancelled','skipped')),
	 started_at BIGINT,
	 finished_at BIGINT,
	 exit_code INTEGER,
	 PRIMARY KEY (build_id, position))`,
}, {
	// Build artifacts (batch H3). project_artifact_paths is the project-level
	// ordered glob list (0-10 relative patterns); a project without rows keeps
	// collecting nothing. build_artifacts records the files the worker copied
	// out of one successful build: name is the display base name, path is the
	// '/'-separated path inside the build workspace (or repo/ after a clone),
	// size/sha256 describe the stored bytes and storage_key is the relative
	// location under AEGIS_ARTIFACT_DIR (never returned by the API, which
	// downloads by id instead). UNIQUE(build_id, path) makes a duplicate row
	// impossible; the foreign key cascades on build delete like build_stages.
	// Both tables omit tenant_id on purpose: the parent project/build row
	// carries the tenant and every read goes through the same visibility
	// predicate, exactly like build_log_events and build_stages. This is a
	// purely additive migration (new tables and one index, no altered columns),
	// so it can roll out with the previous release.
	`CREATE TABLE project_artifact_paths (
	 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	 position INTEGER NOT NULL,
	 path TEXT NOT NULL,
	 PRIMARY KEY (project_id, position))`,
	`CREATE TABLE build_artifacts (
	 id TEXT PRIMARY KEY,
	 build_id TEXT NOT NULL REFERENCES builds(id) ON DELETE CASCADE,
	 name TEXT NOT NULL,
	 path TEXT NOT NULL,
	 size BIGINT NOT NULL,
	 sha256 TEXT NOT NULL,
	 storage_key TEXT NOT NULL,
	 created_at BIGINT NOT NULL,
	 UNIQUE (build_id, path))`,
	`CREATE INDEX build_artifacts_build_idx ON build_artifacts(build_id, created_at, id)`,
}, {
	// Deployment artifact association (batch H4). A deployment optionally links
	// the build artifact it deploys, as a traceability record. The five snapshot
	// columns are copied out of build_artifacts at create time, so later artifact
	// row/file cleanup never rewrites what the deployment history says; the
	// nullable artifact_id keeps the live link and ON DELETE SET NULL preserves
	// the historical row (the snapshot columns stay populated, only the id
	// becomes NULL). Existing deployments get the empty defaults, which the API
	// renders as artifact=null, so the upgrade changes no historical read. The
	// partial index serves the referential action and "which deployments used
	// this artifact" lookups without indexing the common NULL rows (the same
	// pattern as deployments_review_idx).
	`ALTER TABLE deployments ADD COLUMN artifact_id TEXT REFERENCES build_artifacts(id) ON DELETE SET NULL`,
	`ALTER TABLE deployments ADD COLUMN artifact_name TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE deployments ADD COLUMN artifact_path TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE deployments ADD COLUMN artifact_size BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE deployments ADD COLUMN artifact_sha256 TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX deployments_artifact_idx ON deployments(artifact_id) WHERE artifact_id IS NOT NULL`,
}, {
	// Repository credential URL binding (review finding F1, security fix). A
	// credential row records the project repo_url it was saved for. Without this
	// snapshot the token was only bound to project_id, so a public project's
	// ordinary member could PATCH repoUrl (that route keeps the documented
	// public-project write model) and have the worker send the stored Basic
	// token to an arbitrary host. The build worker now compares the stored URL
	// with the build's repo_url snapshot and fails closed on a mismatch or an
	// empty binding; project.repoUrl edits additionally clear the credential
	// through the HTTP layer (audited as project.repo_credential.clear with
	// reason=repo_url_changed).
	//
	// The column is added with a NOT NULL '' default (metadata-only on
	// PostgreSQL, no table rewrite), then backfilled from projects. It is
	// deliberately NOT constrained with CHECK(repo_url <> ''): on a v24
	// deployment a project's repoUrl can have been cleared or rewritten after
	// the credential was saved, so an honest backfill can be empty. Adding the
	// CHECK would abort the upgrade on such legacy rows; the enforced invariant
	// lives in the write path (repoauth.Set always stores a validated URL) and
	// in the worker (empty binding = fail closed), not in the database.
	`ALTER TABLE project_repo_credentials ADD COLUMN repo_url TEXT NOT NULL DEFAULT ''`,
	`UPDATE project_repo_credentials c SET repo_url = p.repo_url FROM projects p WHERE p.id = c.project_id`,
}, {
	// Per-project/branch build cache (batch 2, "鏋勫缓缂撳瓨"). project_cache_paths is
	// the project-level ordered glob list (0-10 relative patterns) that the worker
	// restores before the first stage and saves after a successful build. The
	// cache itself is deliberately not a database object: it lives only as
	// directories under AEGIS_BUILD_CACHE_DIR keyed by project id and a hash of
	// the branch, so deleting a project cascades the configuration rows while an
	// operator (or a later GC) may clean the orphaned cache directories. Like
	// project_artifact_paths the table omits tenant_id: the parent project row
	// carries the tenant and every read goes through the same visibility
	// predicate. This is a purely additive migration (new table only), so it can
	// roll out with the previous release.
	`CREATE TABLE project_cache_paths (
	 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	 position INTEGER NOT NULL,
	 path TEXT NOT NULL,
	 PRIMARY KEY (project_id, position))`,
}, {
	// SSH deploy-key repository credentials (enhancement batch 4). The v21 table
	// limited kind to https_token because SSH private keys were deliberately out
	// of scope; this batch stores an ssh_key credential (an unencrypted OpenSSH
	// or PEM private key plus the known_hosts file that pins the server host
	// key) in the same write-only row. The sealed payload keeps the exact
	// existing layout 鈥?AES-256-GCM, [12-byte nonce][ciphertext+tag], AAD
	// aegisflow:repo_credential:<project_id> 鈥?but an ssh_key row seals a small
	// JSON document {"private_key":...,"known_hosts":...} instead of the raw
	// token; no column changes are needed, so the migration only relaxes the
	// kind CHECK. The v21 CHECK was created inline, so PostgreSQL named it
	// project_repo_credentials_kind_check; the DROP IF EXISTS keeps the
	// migration safe to reason about while the named ADD restores exactly one
	// constraint for both kinds. Existing https_token rows are untouched and
	// remain readable by the previous release; the enum widening is a no-op for
	// it, so this is a rolling-upgrade-safe additive migration.
	`ALTER TABLE project_repo_credentials DROP CONSTRAINT IF EXISTS project_repo_credentials_kind_check`,
	`ALTER TABLE project_repo_credentials ADD CONSTRAINT project_repo_credentials_kind_check CHECK(kind IN ('https_token','ssh_key'))`,
}, {
	// AI supervision and assistance (optional, provider disabled by default).
	// The diagnosis/assessment payloads are the validated model output, stored
	// next to the row they describe so the advice is auditable and reloadable
	// without a second table. ai_mode is the per-project policy: off (default),
	// advisory (show the assessment, never block) or gate (block high risk).
	// All three additions are nullable/defaulted and safe for a rolling
	// upgrade; existing rows keep the previous behavior.
	`ALTER TABLE builds ADD COLUMN ai_diagnosis JSONB`,
	`ALTER TABLE deployments ADD COLUMN ai_assessment JSONB`,
	`ALTER TABLE project_policies ADD COLUMN ai_mode TEXT NOT NULL DEFAULT 'off' CHECK (ai_mode IN ('off','advisory','gate'))`,
}, {
	// Host management (phase 1): hosts, one-time enrollment tokens and agent
	// commands. Agents authenticate with a per-host bearer token whose SHA-256
	// hash is stored here; the plaintext token is returned only once at
	// enrollment. Metrics and inventory are bounded JSON snapshots, never
	// credentials or command output.
	`CREATE TABLE hosts (
	 id TEXT PRIMARY KEY,
	 tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE RESTRICT,
	 name TEXT NOT NULL,
	 hostname TEXT NOT NULL DEFAULT '',
	 os TEXT NOT NULL DEFAULT '',
	 arch TEXT NOT NULL DEFAULT '',
	 agent_version TEXT NOT NULL DEFAULT '',
	 address TEXT NOT NULL DEFAULT '',
	 metrics JSONB NOT NULL DEFAULT '{}'::jsonb,
	 inventory JSONB NOT NULL DEFAULT '{}'::jsonb,
	 last_seen_at BIGINT NOT NULL DEFAULT 0,
	 created_by TEXT NOT NULL,
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
	`CREATE INDEX hosts_tenant_created_idx ON hosts(tenant_id, created_at, id)`,
	`CREATE TABLE host_enrollment_tokens (
	 id TEXT PRIMARY KEY,
	 tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
	 token_hash TEXT NOT NULL UNIQUE,
	 expires_at BIGINT NOT NULL,
	 used_at BIGINT NOT NULL DEFAULT 0,
	 created_by TEXT NOT NULL,
	 created_at BIGINT NOT NULL)`,
	`CREATE INDEX host_enrollment_tenant_idx ON host_enrollment_tokens(tenant_id, created_at, id)`,
	`CREATE TABLE host_agents (
	 host_id TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	 token_hash TEXT NOT NULL UNIQUE,
	 created_at BIGINT NOT NULL,
	 last_used_at BIGINT NOT NULL DEFAULT 0)`,
	`CREATE TABLE host_commands (
	 id TEXT PRIMARY KEY,
	 tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
	 host_id TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	 kind TEXT NOT NULL,
	 payload JSONB NOT NULL DEFAULT '{}'::jsonb,
	 status TEXT NOT NULL CHECK(status IN ('pending','running','succeeded','failed','expired')),
	 result JSONB,
	 error TEXT NOT NULL DEFAULT '',
	 created_by TEXT NOT NULL,
	 created_at BIGINT NOT NULL,
	 started_at BIGINT NOT NULL DEFAULT 0,
	 finished_at BIGINT NOT NULL DEFAULT 0,
	 expires_at BIGINT NOT NULL)`,
	`CREATE INDEX host_commands_host_status_idx ON host_commands(host_id, status, created_at, id)`,
	`CREATE INDEX host_commands_tenant_created_idx ON host_commands(tenant_id, created_at, id)`,
}, {
	// Kubernetes clusters (phase 3). The API server credential (Bearer token and
	// optional CA bundle) is sealed with AES-256-GCM and bound to the row id;
	// no plaintext credential is stored or returned. Operations are explicit
	// REST calls (list/restart/scale/logs), never arbitrary manifests.
	`CREATE TABLE k8s_clusters (
	 id TEXT PRIMARY KEY,
	 tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE RESTRICT,
	 name TEXT NOT NULL,
	 api_server TEXT NOT NULL,
	 credential_cipher BYTEA NOT NULL,
	 status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','disabled')),
	 last_check_at BIGINT NOT NULL DEFAULT 0,
	 last_check_ok INTEGER NOT NULL DEFAULT 0 CHECK(last_check_ok IN (0,1)),
	 last_check_detail TEXT NOT NULL DEFAULT '',
	 created_by TEXT NOT NULL,
	 created_at BIGINT NOT NULL,
	 updated_at BIGINT NOT NULL)`,
	`CREATE UNIQUE INDEX k8s_clusters_tenant_name_idx ON k8s_clusters(tenant_id, lower(name))`,
	`CREATE INDEX k8s_clusters_tenant_created_idx ON k8s_clusters(tenant_id, created_at, id)`,
}}

// Apply brings the schema to the latest version under a transaction-scoped
// lock. Unknown higher versions or gaps refuse to start.
func Apply(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = Lock(ctx, tx, "migrate"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
 version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		return fmt.Errorf("create migration ledger: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		return err
	}
	var version int64
	for rows.Next() {
		var found int64
		if err = rows.Scan(&found); err != nil {
			rows.Close()
			return err
		}
		if found != version+1 || found > int64(len(Migrations)) {
			rows.Close()
			return fmt.Errorf("unsupported schema migration version %d", found)
		}
		version = found
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for i := int(version); i < len(Migrations); i++ {
		for _, stmt := range Migrations[i] {
			if _, err = tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate version %d: %w", i+1, err)
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES($1,$2)`, i+1, time.Now().Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Namespacing by database and schema permits independent test/tenant schemas while
// every process targeting the same schema shares the same transaction-scoped lock.
// The "auth" segment is historical: the ledger once lived there, and changing the
// key would let old and new processes migrate concurrently during rolling deploys.
func Lock(ctx context.Context, tx *sql.Tx, operation string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(current_database() || ':' || current_schema() || ':aegisflow:auth:' || $1, 0))`, operation)
	return err
}
