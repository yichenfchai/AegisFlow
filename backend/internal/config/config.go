package config

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"

	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlsutil"
)

type Config struct {
	Address, DatabaseURL, RedisURL, RedisNamespace, JWTSecret, BootstrapUsername, BootstrapPassword string
	DBMaxOpen, DBMaxIdle, LoginRateLimit                                                            int
	TrustedProxies                                                                                  []string
	AllowedOrigins                                                                                  []string
	AccessTTL, RefreshTTL, BuildTimeout                                                             time.Duration
	CookieSecure                                                                                    bool
	// BootstrapPlatformAdmin grants the deployment-wide platform-administration
	// capability to the first administrator created by bootstrap
	// (AEGIS_BOOTSTRAP_PLATFORM_ADMIN, default false). It only applies when
	// bootstrap actually inserts the first account: an existing administrator is
	// never promoted implicitly. Requires the bootstrap username/password pair.
	BootstrapPlatformAdmin bool
	BuildSandbox           BuildSandbox
	BuildImage             string
	BuildCPU, BuildMemory  string
	BuildPids              int
	// BuildUser is the dedicated OS account for AEGIS_BUILD_SANDBOX=user.
	BuildUser string
	// BuildDisk caps the total size of one build workspace (cloned repo plus
	// generated files); the worker cancels the build when it is exceeded.
	BuildDisk int64
	// BuildClone enables cloning the project repository before running the
	// command; BuildAllowLocalRepo permits file:/// and absolute local paths.
	BuildClone          bool
	BuildAllowLocalRepo bool
	// ArtifactDir is the local build-artifact storage root (AEGIS_ARTIFACT_DIR).
	// In local mode (the default) it is validated, created and probed at startup;
	// empty disables artifact collection and download entirely, so an upgrade
	// changes no behavior. In s3 mode no local directory is needed and the
	// variable is rejected instead of being silently ignored (the directory is
	// only used by the local backend).
	ArtifactDir string
	// ArtifactStorage selects the build-artifact backend
	// (AEGIS_ARTIFACT_STORAGE): "local" (the default) stores files under
	// ArtifactDir, "s3" stores objects in an S3-compatible bucket. An unknown
	// value fails startup.
	ArtifactStorage string
	// ArtifactS3 is the validated S3-compatible backend configuration
	// (AEGIS_ARTIFACT_S3_*). It is only populated when ArtifactStorage is "s3". The
	// access key and secret key are read from the environment, live only in memory
	// and are never logged or echoed in an error.
	ArtifactS3 ArtifactS3
	// ArtifactMaxBytes caps the total bytes collected from one build (default
	// 512 MiB, 1 MiB-10 GiB).
	ArtifactMaxBytes int64
	// ArtifactMaxFiles caps the number of files collected from one build
	// (default 1000, 1-10000).
	ArtifactMaxFiles int
	// ArtifactRetentionDays is the artifact retention window in whole days
	// (AEGIS_ARTIFACT_RETENTION_DAYS, 0-3650). Zero (the default) keeps every
	// artifact forever; the server itself never deletes artifacts, cmd/artifact-gc
	// reads this value (with -retention-days as an override) and refuses to run
	// while it is zero.
	ArtifactRetentionDays int
	// ArtifactDownloadSecret enables the signed, session-less artifact download
	// URLs (AEGIS_ARTIFACT_DOWNLOAD_SECRET, 16-256 bytes). Empty (the default)
	// keeps the feature disabled: the public endpoint answers 503 and deployment
	// payloads carry artifact metadata without a download URL. The value is never
	// logged or echoed in a startup error.
	ArtifactDownloadSecret []byte
	// PublicBaseURL is the absolute public origin used to build the signed
	// download URLs (AEGIS_PUBLIC_BASE_URL, for example
	// https://aegis.example.com). Required when ArtifactDownloadSecret is set;
	// the URL has no userinfo, query or fragment and is never logged.
	PublicBaseURL string
	// ArtifactDownloadTTL bounds one signed download URL
	// (AEGIS_ARTIFACT_DOWNLOAD_TTL, default 15m, 1m-60m).
	ArtifactDownloadTTL time.Duration
	// BuildCacheDir is the per-project/branch build-cache storage root
	// (AEGIS_BUILD_CACHE_DIR). It is validated and created at startup; empty
	// (the default) disables cache restore/save entirely, so an upgrade changes
	// no behavior.
	BuildCacheDir string
	// BuildCacheMaxBytes caps one project/branch cache entry (default 1 GiB,
	// 1 MiB-10 GiB). A save that would exceed it is skipped with a warning.
	BuildCacheMaxBytes int64
	// BuildCacheMaxFiles caps the number of files in one project/branch cache
	// entry (default 10000, 1-100000). A save that would exceed it is skipped
	// with a warning.
	BuildCacheMaxFiles int
	// AuditRetention deletes audit rows older than this window; zero (the
	// default) keeps them forever.
	AuditRetention time.Duration
	// BuildWorkers is how many builds one replica executes concurrently while
	// it holds the deployment-wide build worker lease (AEGIS_BUILD_WORKERS,
	// default 1, range 1-16). The lease still allows only one replica to
	// execute builds at a time: the value is per-replica concurrency, and 1
	// keeps the previous serial behavior.
	BuildWorkers int
	// MetricsAddr enables the unauthenticated Prometheus endpoint on a separate
	// listener; empty (the default) disables it.
	MetricsAddr string
	// SecretKey seals deployment-target credentials at rest (AES-256-GCM).
	// Empty disables secret storage; targets without a secret still work.
	SecretKey []byte
	// PreviousSecretKey decrypts credentials sealed before a key rotation. It
	// never seals anything: new writes always use SecretKey. Empty disables
	// the fallback.
	PreviousSecretKey []byte
	// DeployCheckTimeout bounds one deployment-target connectivity probe.
	DeployCheckTimeout time.Duration
	// DeployTimeout bounds one deployment execution (default 10m, max 1h).
	DeployTimeout time.Duration
	// DeployHealthAttempts is how many health probes follow a 2xx deploy
	// response; 0 disables the post-deploy check (default 3, max 20).
	DeployHealthAttempts int
	// DeployHealthInterval spaces those probes (default 2s, 1s–1m).
	DeployHealthInterval time.Duration
	// ApprovalEnvironments lists target environments that require an approval
	// before execution. When the variable is unset the default is
	// ["production"]; an explicitly set empty value (including only
	// commas/whitespace) disables approvals and keeps the slice non-nil so
	// callers cannot confuse it with the unset default.
	ApprovalEnvironments []string
	// ApprovalTTL bounds how long a pending approval stays valid (default 24h).
	ApprovalTTL time.Duration
	// ApprovalWebhookURL enables approval notifications; empty disables them.
	// ApprovalWebhookSecret signs the JSON body with HMAC-SHA256 when set.
	ApprovalWebhookURL    string
	ApprovalWebhookSecret []byte
	// ApprovalWebhookTimeout bounds one webhook delivery (default 5s, max 30s).
	ApprovalWebhookTimeout time.Duration
	// ReviewWebhookSecret verifies the HMAC-SHA256 signature of inbound external
	// review-result deliveries (AEGIS_REVIEW_WEBHOOK_SECRET). Empty disables the
	// external-results endpoint (it answers 503), so a deployment that does not
	// integrate external tools keeps a closed inbound surface. The outbound
	// review-event notifications reuse ApprovalWebhookURL/Secret/Timeout: one
	// receiver channel carries both approval.* and review.* events.
	ReviewWebhookSecret []byte
	// IngestWebhookSecret verifies the HMAC-SHA256 signature of inbound scan and
	// security-event deliveries (AEGIS_INGEST_WEBHOOK_SECRET, P5 batch A). Empty
	// keeps both signed ingest endpoints closed (503) while their authenticated
	// read routes stay available; a configured value must be 16-256 bytes and is
	// never echoed in an error.
	IngestWebhookSecret []byte
	// OIDC is the optional OIDC single sign-on configuration (P5 batch D). The
	// zero value disables the feature completely: no route gains a working
	// authorization flow and the login page keeps its password-only behavior.
	OIDC OIDCConfig
	// LDAP is the optional directory authentication configuration (phase G).
	// AEGIS_LDAP_URL is the master switch: the zero value keeps the feature
	// completely disabled, so an upgrade without the variable changes nothing.
	LDAP LDAPConfig
	// AI is the optional OpenAI-compatible provider for build diagnosis and
	// deployment assessment. The zero value disables it completely.
	AI AIConfig
	// TLS is the deployment-wide outbound TLS configuration (phase G3). Every
	// outbound TLS client built by cmd/server (deployment probe/deploy,
	// approval/review webhooks, OIDC discovery/JWKS/token and LDAP
	// LDAPS/StartTLS) shares TLS.ClientConfig, which Load builds once. The zero
	// value of the AEGIS_TLS_* variables keeps the previous behavior: system
	// roots, certificate verification and the TLS 1.2 floor.
	TLS OutboundTLS
	// RequireReviewEnvironments lists target environments whose deployments
	// must reference an approved review. Empty (the default, including an
	// explicitly empty value or only commas/whitespace) disables the gate: the
	// review gate is opt-in so an upgrade keeps the previous deployment
	// behavior, and only the three documented environments are valid.
	RequireReviewEnvironments []string
	// DefaultTenantSlug is the deployment's default tenant slug
	// (AEGIS_DEFAULT_TENANT_SLUG). Startup renames the seeded tenant when the
	// configured slug differs and no other tenant exists, and fails when the
	// slug is still missing, so a misconfigured deployment never starts with an
	// unreachable default tenant.
	DefaultTenantSlug string
	// TenantBaseDomain is the optional DNS base domain for tenant subdomain
	// routing (AEGIS_TENANT_BASE_DOMAIN, for example example.com). Empty (the
	// default) keeps subdomain routing disabled: the public configuration probe
	// reports null and the browser never prefills a workspace from the host
	// name. A configured value is normalized to lowercase and validated as a
	// plain DNS domain (no scheme, port or path, at most 253 bytes). The value
	// is public by design: it is returned by GET /api/v1/public-config.
	TenantBaseDomain string
	// SAML is the optional SAML 2.0 service-provider configuration (enhancement
	// batch 8). The zero value disables the feature completely: no /saml/*
	// route is registered and the login page keeps its previous behavior.
	SAML SAMLConfig
}

// SAMLConfig is the SAML 2.0 service-provider configuration (enhancement batch
// 8). The deployment acts as a single-IdP SP: users are mapped by email to
// existing accounts of one tenant (AEGIS_SAML_TENANT_SLUG); there is no account
// auto-provisioning, no IdP-initiated login and no single logout.
//
// Enabled is the master switch (AEGIS_SAML_ENABLED, default false). When it is
// false every other AEGIS_SAML_* variable fails startup instead of being
// silently ignored; when it is true the IdP metadata source, the public origin,
// the tenant slug and the SP certificate pair are validated by Load and the
// metadata/certificate material is loaded once by cmd/server before the
// listener opens (a failure refuses to start).
type SAMLConfig struct {
	// Enabled is the AEGIS_SAML_ENABLED switch.
	Enabled bool
	// IDPMetadataURL and IDPMetadataFile are the two mutually exclusive
	// sources of the IdP metadata document. The URL must be http(s) (plain
	// http only for a loopback IdP) without userinfo, query or fragment; the
	// document is fetched once at startup with a bounded timeout and redirects
	// are only followed to http(s) locations. The file path is read once at
	// startup. Exactly one is required when SAML is enabled.
	IDPMetadataURL  string
	IDPMetadataFile string
	// EntityID is the SP entity ID (AEGIS_SAML_ENTITY_ID). It defaults to
	// "<publicBaseURL>/saml/metadata".
	EntityID string
	// ACSPath is the top-level assertion-consumer path (AEGIS_SAML_ACS_PATH,
	// default /saml/acs). It must start with "/" and cannot collide with the
	// fixed metadata or login paths.
	ACSPath string
	// TenantSlug is the workspace SAML users map into
	// (AEGIS_SAML_TENANT_SLUG). Startup validates only the slug format; the
	// tenant row is resolved on every login so a renamed/suspended tenant
	// fails closed without a restart.
	TenantSlug string
	// EmailAttribute names the signed assertion attribute that carries the
	// account email (AEGIS_SAML_EMAIL_ATTRIBUTE, default email). When the
	// attribute is absent the NameID is used if it is a valid email address.
	EmailAttribute string
	// SPCertFile and SPKeyFile optionally provide the SP signing/encryption
	// certificate and private key (PEM). Both are set or both are empty; an
	// empty pair makes the process generate a temporary self-signed pair at
	// startup, which changes the SP metadata on every restart.
	SPCertFile string
	SPKeyFile  string
}

// SAMLMetadataPath is the fixed SP metadata path (GET /saml/metadata).
const SAMLMetadataPath = "/saml/metadata"

// SAMLLoginPath is the fixed SP login path (GET /saml/login).
const SAMLLoginPath = "/saml/login"

// DefaultSAMLACSPath is the documented default of AEGIS_SAML_ACS_PATH.
const DefaultSAMLACSPath = "/saml/acs"

// DefaultSAMLEmailAttribute is the documented default attribute name.
const DefaultSAMLEmailAttribute = "email"

// OIDCConfig is the OIDC single sign-on configuration (P5 batch D). Issuer is
// the master switch: an empty issuer disables the feature entirely, and every
// other OIDC variable then fails startup instead of being silently ignored.
// The startup only validates syntax and URL safety; the actual provider
// discovery happens in cmd/server before the HTTP listener opens, and a
// failed discovery refuses to start.
type OIDCConfig struct {
	// Issuer is the exact OIDC issuer identifier (https, or loopback http for
	// local tests). It is the expected `iss` claim and the discovery base URL.
	Issuer string
	// ClientID and ClientSecret identify the registered OIDC client. An empty
	// ClientSecret selects the public-client PKCE flow (client_secret_post is
	// used only when a secret is configured).
	ClientID     string
	ClientSecret string
	// RedirectURL is the absolute callback URL registered with the provider
	// (GET /api/v1/auth/oidc/callback). It follows the same https/loopback
	// rule as the issuer and must not contain userinfo, query or fragment.
	RedirectURL string
	// Scopes is the authorization request scope list; it always contains
	// "openid" and defaults to openid profile email.
	Scopes []string
	// AutoProvision creates a member account on first login when the verified
	// email matches no local account. It never creates an admin.
	AutoProvision bool
	// Label is the login-page button text; never an empty string.
	Label string
	// DiscoveryTimeout bounds the startup discovery fetch and every provider
	// HTTP call (default 5s, at most 30s).
	DiscoveryTimeout time.Duration
}

// Enabled reports whether the OIDC feature is configured. The zero OIDCConfig
// is disabled, so a deployment that sets none of the AEGIS_OIDC_* variables
// keeps exactly the previous password-only surface.
func (c OIDCConfig) Enabled() bool { return c.Issuer != "" }

// AIConfig is the optional OpenAI-compatible provider used for build diagnosis
// and deployment risk assessment. BaseURL is the master switch: an empty value
// disables the feature completely, and every other AEGIS_AI_* variable then
// fails startup instead of being silently ignored.
type AIConfig struct {
	// BaseURL is the provider root (for example https://api.example.com/v1 or
	// http://127.0.0.1:11434/v1 for a local server). Plain http is accepted
	// only for a loopback host.
	BaseURL string
	// APIKey is optional: local servers usually need none, cloud gateways
	// usually do.
	APIKey string
	// Model is the exact model id sent in every request.
	Model string
	// Timeout bounds one completion (default 30s, 5s-2m).
	Timeout time.Duration
	// MaxInputBytes bounds the serialized prompt (default 64 KiB).
	MaxInputBytes int
}

// Enabled reports whether the AI provider is configured.
func (c AIConfig) Enabled() bool { return c.BaseURL != "" }

// LDAPConfig is the optional LDAP directory authentication configuration
// (phase G). URL is the master switch: an empty URL disables the feature
// completely, and every other AEGIS_LDAP_* variable then fails startup instead
// of being silently ignored. The directory is only a credential source: no
// directory data is persisted and no local password is written.
type LDAPConfig struct {
	// URL is the directory endpoint (ldap:// or ldaps://). It never contains
	// userinfo, query, fragment or a path; plain ldap:// is accepted only for a
	// loopback host or with StartTLS.
	URL string
	// StartTLS upgrades a plain ldap:// connection before the first bind. It is
	// rejected together with ldaps://, which is already encrypted.
	StartTLS bool
	// BindDN/BindPassword are the optional service account used to run the
	// search. Both are set or both are empty (anonymous search).
	BindDN       string
	BindPassword string
	// BaseDN is the search base. Required when the feature is enabled.
	BaseDN string
	// UserFilter is the search filter with exactly one {username} placeholder;
	// the placeholder is replaced with the RFC 4515-escaped login name.
	UserFilter string
	// UsernameAttribute, EmailAttribute and DisplayNameAttribute select the
	// attributes read from the single matching entry.
	UsernameAttribute    string
	EmailAttribute       string
	DisplayNameAttribute string
	// GroupAttribute is the multi-valued membership attribute read for group→
	// role mapping (default memberOf); it is only requested when RoleSyncEnabled
	// is true.
	GroupAttribute string
	// SyncRoles enables directory-group → tenant-role synchronization
	// (AEGIS_LDAP_SYNC_ROLES, default false) when at least one of AdminGroups /
	// ViewerGroups is configured.
	SyncRoles bool
	// AdminGroups and ViewerGroups are the trimmed group DNs from
	// AEGIS_LDAP_ADMIN_GROUPS / AEGIS_LDAP_VIEWER_GROUPS (default empty). Their
	// canonical forms are compared case-insensitively at login; no value is ever
	// logged. A DN may not appear in both lists.
	AdminGroups  []string
	ViewerGroups []string
	// AutoProvision creates a member account on first login when the directory
	// identity matches no local account. It never creates an admin and requires
	// a valid directory email.
	AutoProvision bool
	// Label is the login-page entry text; never an empty string.
	Label string
	// Timeout bounds one directory authentication: connect, optional StartTLS,
	// service bind, search and the user bind share the same deadline (default
	// 5s, at most 30s).
	Timeout time.Duration
}

// Enabled reports whether LDAP directory authentication is configured. The
// zero LDAPConfig is disabled, so a deployment that sets none of the
// AEGIS_LDAP_* variables keeps exactly the previous password-only surface.
func (c LDAPConfig) Enabled() bool { return c.URL != "" }

// RoleSyncEnabled reports whether directory groups may change local tenant
// roles. Both switches are required: AEGIS_LDAP_SYNC_ROLES=true and at least
// one configured admin/viewer group list. Otherwise login keeps the previous
// behavior of leaving the local role untouched, even if group DNs are present
// in the directory entry.
func (c LDAPConfig) RoleSyncEnabled() bool {
	return c.SyncRoles && (len(c.AdminGroups) > 0 || len(c.ViewerGroups) > 0)
}

// OutboundTLS is the validated deployment-wide outbound TLS configuration
// (phase G3). It is parsed once by Load: a bad CA file, an invalid minimum
// version or a non-boolean insecure flag fails startup instead of surfacing on
// the first outbound request. ClientConfig is immutable after Load and is
// shared read-only by every outbound TLS client; callers that need a
// per-connection server name clone it before setting ServerName.
type OutboundTLS struct {
	// CAFile is the PEM CA bundle path (AEGIS_TLS_CA_FILE). Empty keeps the
	// operating system root pool.
	CAFile string
	// InsecureSkipVerify disables certificate verification when explicitly
	// enabled (AEGIS_TLS_INSECURE_SKIP_VERIFY=true). It is a debugging fallback
	// for a private self-signed endpoint, never a production default: cmd/server
	// logs a warning at startup when it is on.
	InsecureSkipVerify bool
	// MinVersion is the normalized minimum protocol version: "1.2" (default)
	// or "1.3". TLS 1.0/1.1 can never be selected.
	MinVersion string
	// ClientConfig is the reusable *tls.Config built by Load. It is never nil
	// after a successful Load, even when no AEGIS_TLS_* variable is set.
	ClientConfig *tls.Config
}

// Artifact storage backends (AEGIS_ARTIFACT_STORAGE). Local is the default and
// preserves the pre-S3 behavior; S3 selects an S3-compatible object store.
const (
	ArtifactStorageLocal = "local"
	ArtifactStorageS3    = "s3"
)

// ArtifactS3 is the S3-compatible build-artifact backend configuration. The zero
// value means "not configured": local storage is the default and the fields are
// only populated when AEGIS_ARTIFACT_STORAGE=s3. Endpoint must be an http(s) URL
// without userinfo, query or fragment; Bucket follows the S3 naming rules and is
// 3-63 characters; AccessKey/SecretKey are a required static pair (the ambient
// AWS credential chain is deliberately not consulted: a forgotten variable must
// fail startup instead of silently uploading with an instance role). Region
// defaults to us-east-1. PathStyle defaults to true because S3-compatible stores
// (MinIO, Ceph RGW, ...) usually need path-style addressing; AWS S3 may set it to
// false for virtual-hosted style. Prefix is an optional object-key prefix
// without traversal, a leading slash or empty segments. InsecureSkipVerify
// disables TLS certificate verification for the endpoint and exists only as a
// testing/self-signed-internal fallback; cmd/server warns at startup when it is
// on.
type ArtifactS3 struct {
	Endpoint           string
	Bucket             string
	AccessKey          string
	SecretKey          string
	Region             string
	PathStyle          bool
	Prefix             string
	InsecureSkipVerify bool
}

// ArtifactsEnabled reports whether build-artifact collection and download are
// configured. Local storage needs AEGIS_ARTIFACT_DIR (its master switch); S3
// storage is enabled by its validated configuration and needs no local
// directory, so a deployment that only sets the S3 variables still enables the
// feature.
func (c Config) ArtifactsEnabled() bool {
	return c.ArtifactStorage == ArtifactStorageS3 || c.ArtifactDir != ""
}

// BuildSandbox is how build commands are executed. It mirrors the options in
// the build execution design (maintained locally, not committed): "none" runs
// commands as the service account, "user" a dedicated OS account and
// "container" a one-shot container per build.
type BuildSandbox string

const (
	BuildSandboxNone      BuildSandbox = "none"
	BuildSandboxUser      BuildSandbox = "user"
	BuildSandboxContainer BuildSandbox = "container"
)

// Load fails closed: credentials have no built-in defaults. Durations use Go syntax.
func Load() (Config, error) {
	c := Config{Address: env("AEGIS_HTTP_ADDR", "127.0.0.1:8080"), DatabaseURL: os.Getenv("AEGIS_DATABASE_URL"), RedisURL: os.Getenv("AEGIS_REDIS_URL"), RedisNamespace: env("AEGIS_REDIS_NAMESPACE", "aegisflow"), JWTSecret: os.Getenv("AEGIS_JWT_SECRET"), BootstrapUsername: os.Getenv("AEGIS_BOOTSTRAP_USERNAME"), BootstrapPassword: os.Getenv("AEGIS_BOOTSTRAP_PASSWORD")}
	if os.Getenv("AEGIS_DATABASE_PATH") != "" {
		return c, errors.New("AEGIS_DATABASE_PATH is obsolete; configure PostgreSQL with AEGIS_DATABASE_URL")
	}
	dbURL, parseErr := validateDatabaseURL(c.DatabaseURL)
	if parseErr != nil {
		return c, parseErr
	}
	c.DatabaseURL = dbURL
	if _, err := redis.ParseURL(c.RedisURL); err != nil {
		return c, errors.New("AEGIS_REDIS_URL must be a valid redis:// or rediss:// URL")
	}
	if strings.TrimSpace(c.RedisNamespace) != c.RedisNamespace || len(c.RedisNamespace) == 0 || len(c.RedisNamespace) > 64 {
		return c, errors.New("AEGIS_REDIS_NAMESPACE must contain 1-64 non-whitespace bytes")
	}
	var poolErr error
	c.DBMaxOpen, poolErr = positiveInt("AEGIS_DB_MAX_OPEN", "20")
	if poolErr != nil {
		return c, poolErr
	}
	c.DBMaxIdle, poolErr = positiveInt("AEGIS_DB_MAX_IDLE", "5")
	if poolErr != nil {
		return c, poolErr
	}
	if c.DBMaxIdle > c.DBMaxOpen {
		return c, errors.New("AEGIS_DB_MAX_IDLE must not exceed AEGIS_DB_MAX_OPEN")
	}
	// Login quota per client address and minute. The default stays at the
	// production value; test environments with several accounts on one
	// address raise it explicitly instead of bypassing the shared limiter.
	c.LoginRateLimit, poolErr = positiveInt("AEGIS_LOGIN_RATE_LIMIT", "10")
	if poolErr != nil {
		return c, poolErr
	}
	for _, cidr := range strings.Split(os.Getenv("AEGIS_TRUSTED_PROXIES"), ",") {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return c, errors.New("AEGIS_TRUSTED_PROXIES must contain CIDRs")
		}
		c.TrustedProxies = append(c.TrustedProxies, cidr)
	}
	if len(c.JWTSecret) < 32 {
		return c, errors.New("AEGIS_JWT_SECRET must contain at least 32 bytes")
	}
	// The default tenant exists in every deployment; phase F1 never creates a
	// second one. The slug is validated here so a bad value fails startup rather
	// than surfacing during the tenant lookup below.
	c.DefaultTenantSlug = env("AEGIS_DEFAULT_TENANT_SLUG", tenants.DefaultSlug)
	if !tenants.ValidSlug(c.DefaultTenantSlug) {
		return c, errors.New("AEGIS_DEFAULT_TENANT_SLUG must be 1-32 lowercase ASCII letters, digits and inner hyphens, and must not start or end with a hyphen")
	}
	// Tenant subdomain routing is opt-in through the public base domain. It is
	// not a secret (it is distributed to browsers through /api/v1/public-config),
	// but an unusable value must fail startup instead of silently leaving every
	// tenant host unresolved.
	if loadErr := loadTenantBaseDomain(&c); loadErr != nil {
		return c, loadErr
	}
	if _, _, err := net.SplitHostPort(c.Address); err != nil {
		return c, fmt.Errorf("AEGIS_HTTP_ADDR: %w", err)
	}
	if (c.BootstrapUsername == "") != (c.BootstrapPassword == "") {
		return c, errors.New("both bootstrap username and password must be configured together")
	}
	// The platform-administrator capability is an opt-in of the bootstrap path
	// only. A flag without bootstrap credentials could never take effect (and
	// would silently leave the deployment without a platform administrator), so
	// it fails closed instead of being ignored.
	platformAdmin, parseErr := parseBool("AEGIS_BOOTSTRAP_PLATFORM_ADMIN", false)
	if parseErr != nil {
		return c, parseErr
	}
	c.BootstrapPlatformAdmin = platformAdmin
	if c.BootstrapPlatformAdmin && c.BootstrapUsername == "" {
		return c, errors.New("AEGIS_BOOTSTRAP_PLATFORM_ADMIN=true requires AEGIS_BOOTSTRAP_USERNAME and AEGIS_BOOTSTRAP_PASSWORD")
	}
	// Deliberately accept only the explicit boolean spellings, not proxy headers
	// or a guessed environment. Local HTTP defaults false; production must set true.
	switch value := os.Getenv("AEGIS_COOKIE_SECURE"); value {
	case "", "false":
		c.CookieSecure = false
	case "true":
		c.CookieSecure = true
	default:
		return c, errors.New("AEGIS_COOKIE_SECURE must be true or false")
	}
	var err error
	c.AccessTTL, err = duration("AEGIS_ACCESS_TTL", "15m")
	if err != nil {
		return c, err
	}
	c.RefreshTTL, err = duration("AEGIS_REFRESH_TTL", "720h")
	if err != nil {
		return c, err
	}
	if c.AccessTTL > time.Hour || c.RefreshTTL <= c.AccessTTL {
		return c, errors.New("access TTL must be <= 1h and refresh TTL must exceed access TTL")
	}
	// Build execution bound; the worker kills processes past it.
	c.BuildTimeout, err = duration("AEGIS_BUILD_TIMEOUT", "10m")
	if err != nil {
		return c, err
	}
	if c.BuildTimeout > 24*time.Hour {
		return c, errors.New("AEGIS_BUILD_TIMEOUT must be at most 24h")
	}
	// Build worker concurrency: how many builds a lease-holding replica runs at
	// the same time. The deployment-wide advisory lease is unchanged (one
	// executing replica), so the value is a per-replica resource budget rather
	// than a second worker; the default 1 preserves the previous serial
	// behavior. The upper bound keeps one replica from starting an unbounded
	// number of sandboxes/processes and database sessions.
	c.BuildWorkers, err = intInRange("AEGIS_BUILD_WORKERS", "1", 1, 16)
	if err != nil {
		return c, err
	}
	// Audit retention is opt-in deletion: unset or "0" keeps every row forever,
	// because an audit trail should not lose evidence unless the operator asks.
	if raw := strings.TrimSpace(os.Getenv("AEGIS_AUDIT_RETENTION")); raw == "" || raw == "0" {
		c.AuditRetention = 0
	} else {
		c.AuditRetention, err = duration("AEGIS_AUDIT_RETENTION", raw)
		if err != nil {
			return c, err
		}
		if c.AuditRetention < 24*time.Hour || c.AuditRetention > 8760*time.Hour {
			return c, errors.New("AEGIS_AUDIT_RETENTION must be 0 (keep forever) or between 24h and 8760h")
		}
	}
	// Metrics listen on their own address so the public API origin never exposes
	// deployment-wide counters; the endpoint itself has no user authentication,
	// so bind loopback or protect it at the proxy.
	c.MetricsAddr = strings.TrimSpace(os.Getenv("AEGIS_METRICS_ADDR"))
	if c.MetricsAddr != "" {
		_, port, splitErr := net.SplitHostPort(c.MetricsAddr)
		if splitErr != nil {
			return c, errors.New("AEGIS_METRICS_ADDR must be host:port, for example 127.0.0.1:9090")
		}
		numericPort, convErr := strconv.Atoi(port)
		if convErr != nil || numericPort < 0 || numericPort > 65535 {
			return c, errors.New("AEGIS_METRICS_ADDR must use a numeric port between 0 and 65535")
		}
	}
	// Deployment-target credential sealing. The key is never echoed in an
	// error; an unset variable is a valid, secret-storage-disabled start.
	if rawKey := strings.TrimSpace(os.Getenv("AEGIS_SECRET_KEY")); rawKey != "" {
		key, decodeErr := base64.StdEncoding.DecodeString(rawKey)
		if decodeErr != nil || len(key) != 32 {
			return c, errors.New("AEGIS_SECRET_KEY must be base64 of exactly 32 bytes")
		}
		c.SecretKey = key
	}
	// A rotation keeps the retiring key available for decryption only. It must
	// be a different key: equal values mean the primary was not rotated and
	// only hide that mistake.
	if rawPrevious := strings.TrimSpace(os.Getenv("AEGIS_SECRET_KEY_PREVIOUS")); rawPrevious != "" {
		previous, decodeErr := base64.StdEncoding.DecodeString(rawPrevious)
		if decodeErr != nil || len(previous) != 32 {
			return c, errors.New("AEGIS_SECRET_KEY_PREVIOUS must be base64 of exactly 32 bytes")
		}
		if len(c.SecretKey) == 0 {
			return c, errors.New("AEGIS_SECRET_KEY_PREVIOUS requires AEGIS_SECRET_KEY")
		}
		if bytes.Equal(previous, c.SecretKey) {
			return c, errors.New("AEGIS_SECRET_KEY_PREVIOUS must differ from AEGIS_SECRET_KEY")
		}
		c.PreviousSecretKey = previous
	}
	c.DeployCheckTimeout, err = duration("AEGIS_DEPLOY_CHECK_TIMEOUT", "5s")
	if err != nil {
		return c, err
	}
	if c.DeployCheckTimeout > time.Minute {
		return c, errors.New("AEGIS_DEPLOY_CHECK_TIMEOUT must be at most 1m")
	}
	// Deployment execution bound; the worker aborts the HTTP request past it.
	c.DeployTimeout, err = duration("AEGIS_DEPLOY_TIMEOUT", "10m")
	if err != nil {
		return c, err
	}
	if c.DeployTimeout > time.Hour {
		return c, errors.New("AEGIS_DEPLOY_TIMEOUT must be at most 1h")
	}
	// Post-deploy health verification. A 2xx from the deploy endpoint only
	// proves the request was accepted, so by default the worker re-probes the
	// target's health path; 0 disables that second opinion.
	c.DeployHealthAttempts, err = intInRange("AEGIS_DEPLOY_HEALTH_ATTEMPTS", "3", 0, 20)
	if err != nil {
		return c, err
	}
	c.DeployHealthInterval, err = duration("AEGIS_DEPLOY_HEALTH_INTERVAL", "2s")
	if err != nil {
		return c, err
	}
	if c.DeployHealthInterval > time.Minute {
		return c, errors.New("AEGIS_DEPLOY_HEALTH_INTERVAL must be at most 1m")
	}
	// Deployment approvals. Presence of the variable is authoritative: an
	// explicitly empty value disables approvals, while an unset variable uses
	// the production default. Only the three documented environments are valid.
	// The result is always non-nil: deployments.New treats nil as "unset,
	// default to production", so returning nil for an explicit empty value
	// would silently re-enable approvals.
	rawEnvironments, present := os.LookupEnv("AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS")
	if !present {
		rawEnvironments = "production"
	}
	c.ApprovalEnvironments = []string{}
	for _, entry := range strings.Split(rawEnvironments, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		switch entry {
		case "development", "staging", "production":
		default:
			return c, errors.New("AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS must contain only development, staging or production")
		}
		if !slices.Contains(c.ApprovalEnvironments, entry) {
			c.ApprovalEnvironments = append(c.ApprovalEnvironments, entry)
		}
	}
	// Deployment review gate (P5-A E2). Unlike the approval default there is no
	// environment fallback: an unset or explicitly empty value keeps the gate
	// disabled, and only the three documented environments are accepted. The
	// slice is always non-nil, so an empty value can never be mistaken for an
	// unset default by a future caller.
	c.RequireReviewEnvironments = []string{}
	for _, entry := range strings.Split(os.Getenv("AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS"), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		switch entry {
		case "development", "staging", "production":
		default:
			return c, errors.New("AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS must contain only development, staging or production")
		}
		if !slices.Contains(c.RequireReviewEnvironments, entry) {
			c.RequireReviewEnvironments = append(c.RequireReviewEnvironments, entry)
		}
	}
	c.ApprovalTTL, err = duration("AEGIS_APPROVAL_TTL", "24h")
	if err != nil {
		return c, err
	}
	if c.ApprovalTTL < time.Hour || c.ApprovalTTL > 168*time.Hour {
		return c, errors.New("AEGIS_APPROVAL_TTL must be between 1h and 168h")
	}
	// Approval notifications are opt-in. A configured URL must be HTTPS, or
	// HTTP only for a loopback receiver used by local integrations/tests; the
	// URL is never logged. The signing secret is optional but, when present,
	// must be long enough to make HMAC-SHA256 meaningful.
	c.ApprovalWebhookURL = strings.TrimSpace(os.Getenv("AEGIS_APPROVAL_WEBHOOK_URL"))
	if c.ApprovalWebhookURL != "" {
		if len(c.ApprovalWebhookURL) > 2048 {
			return c, errors.New("AEGIS_APPROVAL_WEBHOOK_URL must be at most 2048 bytes")
		}
		webhookURL, parseErr := url.Parse(c.ApprovalWebhookURL)
		if parseErr != nil || (webhookURL.Scheme != "http" && webhookURL.Scheme != "https") ||
			webhookURL.Host == "" || webhookURL.User != nil || webhookURL.Fragment != "" {
			return c, errors.New("AEGIS_APPROVAL_WEBHOOK_URL must be an http(s) URL without userinfo or fragment")
		}
		if webhookURL.Scheme == "http" && !isLoopbackHost(webhookURL.Hostname()) {
			return c, errors.New("AEGIS_APPROVAL_WEBHOOK_URL must use https unless the host is loopback")
		}
		if raw := os.Getenv("AEGIS_APPROVAL_WEBHOOK_SECRET"); raw != "" {
			if len(raw) < 16 || len(raw) > 256 {
				return c, errors.New("AEGIS_APPROVAL_WEBHOOK_SECRET must contain 16-256 bytes")
			}
			c.ApprovalWebhookSecret = []byte(raw)
		}
		c.ApprovalWebhookTimeout, err = duration("AEGIS_APPROVAL_WEBHOOK_TIMEOUT", "5s")
		if err != nil {
			return c, err
		}
		if c.ApprovalWebhookTimeout > 30*time.Second {
			return c, errors.New("AEGIS_APPROVAL_WEBHOOK_TIMEOUT must be at most 30s")
		}
	} else if os.Getenv("AEGIS_APPROVAL_WEBHOOK_SECRET") != "" {
		return c, errors.New("AEGIS_APPROVAL_WEBHOOK_SECRET requires AEGIS_APPROVAL_WEBHOOK_URL")
	}
	// The inbound external-result webhook is separate from the outbound approval
	// channel: its secret authenticates third-party requests, so an unset value
	// simply leaves that endpoint closed (503) instead of disabling anything
	// else. A configured value must be long enough for HMAC-SHA256 to be
	// meaningful; it is never echoed in an error.
	if raw := os.Getenv("AEGIS_REVIEW_WEBHOOK_SECRET"); raw != "" {
		if len(raw) < 16 || len(raw) > 256 {
			return c, errors.New("AEGIS_REVIEW_WEBHOOK_SECRET must contain 16-256 bytes")
		}
		c.ReviewWebhookSecret = []byte(raw)
	}
	// The scan/security-event ingest webhook shares the exact signature scheme
	// of the external-result endpoint but keeps its own secret: a tool that may
	// report scan results does not automatically gain access to review evidence.
	// An unset value leaves both ingest endpoints closed (503), never affects the
	// read routes, and is not an error.
	if raw := os.Getenv("AEGIS_INGEST_WEBHOOK_SECRET"); raw != "" {
		if len(raw) < 16 || len(raw) > 256 {
			return c, errors.New("AEGIS_INGEST_WEBHOOK_SECRET must contain 16-256 bytes")
		}
		c.IngestWebhookSecret = []byte(raw)
	}
	// OIDC single sign-on (P5 batch D) is opt-in: an unset issuer disables the
	// feature completely, including route effects. Setting any other OIDC
	// variable without the issuer is a configuration mistake and fails closed.
	if err = loadOIDC(&c); err != nil {
		return c, err
	}
	// LDAP directory authentication (phase G) is opt-in the same way: an unset
	// URL disables it completely, and any other AEGIS_LDAP_* variable without
	// the URL fails closed.
	if err = loadLDAP(&c); err != nil {
		return c, err
	}
	// Outbound TLS (phase G3) applies to every outbound client, so it is built
	// once here: a private CA bundle, an invalid minimum version or a malformed
	// insecure flag refuses startup before the listener opens.
	if err = loadTLS(&c); err != nil {
		return c, err
	}
	for _, origin := range strings.Split(env("AEGIS_ALLOWED_ORIGINS", "http://localhost:5173"), ",") {
		origin = strings.TrimSpace(origin)
		u, e := url.Parse(origin)
		if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return c, fmt.Errorf("invalid CORS origin %q", origin)
		}
		c.AllowedOrigins = append(c.AllowedOrigins, origin)
	}
	// Build isolation switch (build execution design, local-only). "container"
	// runs each build in a one-shot container; "user" drops each build to a
	// dedicated OS account (Linux, service must start as root); "none" is the
	// developer path that runs commands as the service account. There is
	// deliberately no default: "none" executes tenant-supplied commands with the
	// service identity (same uid, same files, same network), so the mode must be
	// an explicit operator decision instead of an implicit fallback.
	switch value := BuildSandbox(os.Getenv("AEGIS_BUILD_SANDBOX")); value {
	case "":
		return c, errors.New("AEGIS_BUILD_SANDBOX must be set explicitly to container (recommended for any shared deployment), user or none (development only); none runs tenant build commands as the service account")
	case BuildSandboxNone:
		c.BuildSandbox = BuildSandboxNone
	case BuildSandboxContainer:
		c.BuildSandbox = BuildSandboxContainer
		c.BuildImage = env("AEGIS_BUILD_IMAGE", "alpine:3.20")
		if c.BuildImage != strings.TrimSpace(c.BuildImage) || c.BuildImage == "" || strings.ContainsAny(c.BuildImage, " \t\r\n") {
			return c, errors.New("AEGIS_BUILD_IMAGE must be a non-empty container image reference without whitespace")
		}
		c.BuildCPU = env("AEGIS_BUILD_CPU", "2")
		if !validCPU(c.BuildCPU) {
			return c, errors.New("AEGIS_BUILD_CPU must be a number of cores greater than 0 and at most 64, e.g. 2 or 1.5")
		}
		c.BuildMemory = env("AEGIS_BUILD_MEMORY", "2g")
		if !validMemory(c.BuildMemory) {
			return c, errors.New("AEGIS_BUILD_MEMORY must be a Docker memory limit such as 512m or 2g")
		}
		c.BuildPids, poolErr = intInRange("AEGIS_BUILD_PIDS", "512", 16, 32768)
		if poolErr != nil {
			return c, poolErr
		}
	case BuildSandboxUser:
		c.BuildSandbox = BuildSandboxUser
		c.BuildUser = strings.TrimSpace(os.Getenv("AEGIS_BUILD_USER"))
		if c.BuildUser == "" || strings.ContainsAny(c.BuildUser, " \t\r\n") {
			return c, errors.New("AEGIS_BUILD_SANDBOX=user requires AEGIS_BUILD_USER naming a dedicated OS account")
		}
	default:
		return c, fmt.Errorf("AEGIS_BUILD_SANDBOX must be none, user or container, got %q", value)
	}
	if c.BuildSandbox != BuildSandboxUser && os.Getenv("AEGIS_BUILD_USER") != "" {
		return c, errors.New("AEGIS_BUILD_USER only applies to AEGIS_BUILD_SANDBOX=user")
	}
	// Workspace cap shared by every sandbox mode: a build must not fill the host
	// disk even when the command itself is unprivileged.
	c.BuildDisk, err = parseBytes("AEGIS_BUILD_DISK", "2g")
	if err != nil {
		return c, err
	}
	if c.BuildDisk < 16<<20 || c.BuildDisk > 1<<40 {
		return c, errors.New("AEGIS_BUILD_DISK must be between 16MiB and 1TiB")
	}
	c.BuildClone, err = parseBool("AEGIS_BUILD_CLONE", false)
	if err != nil {
		return c, err
	}
	c.BuildAllowLocalRepo, err = parseBool("AEGIS_BUILD_ALLOW_LOCAL_REPO", false)
	if err != nil {
		return c, err
	}
	if c.BuildAllowLocalRepo && !c.BuildClone {
		return c, errors.New("AEGIS_BUILD_ALLOW_LOCAL_REPO requires AEGIS_BUILD_CLONE=true")
	}
	// Build artifacts (batch H3) are opt-in through their storage root: an unset
	// directory disables collection and download instead of storing nothing
	// silently. A configured root must already be usable because discovering a
	// bad mount only on the first successful build would lose the artifacts of
	// that build.
	if err = loadArtifacts(&c); err != nil {
		return c, err
	}
	// The artifact retention window (batch "产物 GC") is only read by the
	// maintenance command; the server keeps every artifact unless the operator
	// runs cmd/artifact-gc with -apply. It is validated here so cmd/server and a
	// future schedule share exactly one rule.
	if err = loadArtifactRetention(&c); err != nil {
		return c, err
	}
	// Signed artifact distribution (batch "产物分发") is opt-in through its own
	// secret: without it the existing authenticated download is unchanged and the
	// public endpoint stays closed (503).
	if err = loadArtifactDownloads(&c); err != nil {
		return c, err
	}
	// The build cache (batch "构建缓存") is opt-in through its storage root for
	// the same reason: an unset directory disables restore/save entirely, and a
	// configured root is created and probed at startup so a bad mount fails here
	// instead of silently degrading every build's cache.
	if err = loadBuildCache(&c); err != nil {
		return c, err
	}
	// SAML 2.0 single sign-on (enhancement batch 8) is opt-in through its own
	// switch. It is parsed after the artifact-download block because both reuse
	// the already validated AEGIS_PUBLIC_BASE_URL. The IdP metadata and the SP
	// certificate pair are loaded by cmd/server before the listener opens.
	if err = loadSAML(&c); err != nil {
		return c, err
	}
	// The AI provider is opt-in through AEGIS_AI_BASE_URL. It has no default
	// endpoint: enabling model calls must be an explicit deployment decision.
	if err = loadAI(&c); err != nil {
		return c, err
	}
	return c, nil
}

// DatabaseURL validates and returns the shared PostgreSQL connection
// configuration. Operational commands (cmd/tenant) use it instead of the full
// server configuration: they need the same connection settings and validation,
// but none of the HTTP/auth/build variables. Nothing new has to be configured
// for them beyond the existing AEGIS_DATABASE_URL.
func DatabaseURL() (string, error) {
	if os.Getenv("AEGIS_DATABASE_PATH") != "" {
		return "", errors.New("AEGIS_DATABASE_PATH is obsolete; configure PostgreSQL with AEGIS_DATABASE_URL")
	}
	return validateDatabaseURL(os.Getenv("AEGIS_DATABASE_URL"))
}

// validateDatabaseURL enforces the documented PostgreSQL URL shape for every
// caller (server start and operational commands), so a malformed value fails the
// same way everywhere.
func validateDatabaseURL(raw string) (string, error) {
	dbURL, parseErr := url.Parse(raw)
	if parseErr != nil || (dbURL.Scheme != "postgres" && dbURL.Scheme != "postgresql") || dbURL.Host == "" || dbURL.Path == "" || dbURL.Path == "/" {
		return "", errors.New("AEGIS_DATABASE_URL must be a PostgreSQL URL with host and database name")
	}
	return raw, nil
}

// validCPU accepts a positive decimal core count; Docker's --cpus takes the
// same shape, so rejecting anything else here keeps a bad value from reaching
// the runtime.
func validCPU(value string) bool {
	n, err := strconv.ParseFloat(value, 64)
	return err == nil && n > 0 && n <= 64
}

// validMemory accepts Docker's byte-suffix form (m/g), which is what the
// defaults and documentation use.
func validMemory(value string) bool {
	if len(value) < 2 {
		return false
	}
	suffix := value[len(value)-1]
	if suffix != 'm' && suffix != 'g' {
		return false
	}
	n, err := strconv.Atoi(value[:len(value)-1])
	return err == nil && n > 0
}

func intInRange(key, fallback string, min, max int) (int, error) {
	n, err := strconv.Atoi(env(key, fallback))
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be between %d and %d", key, min, max)
	}
	return n, nil
}
func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
func positiveInt(key, fallback string) (int, error) {
	n, err := strconv.Atoi(env(key, fallback))
	if err != nil || n < 1 || n > 1000 {
		return 0, fmt.Errorf("%s must be between 1 and 1000", key)
	}
	return n, nil
}
func duration(key, fallback string) (time.Duration, error) {
	d, err := time.ParseDuration(env(key, fallback))
	if err != nil || d < time.Second {
		return 0, fmt.Errorf("%s must be a duration of at least one second", key)
	}
	return d, nil
}

// maxTenantBaseDomainLength is the DNS name length limit (RFC 1035).
const maxTenantBaseDomainLength = 253

// loadTenantBaseDomain parses the optional tenant subdomain base domain. An
// unset or empty value disables subdomain routing (the public probe reports
// null); a configured value is trimmed, lowercased and validated so a typo
// fails startup instead of silently leaving every tenant host unresolved. The
// normalized value is public by design (GET /api/v1/public-config), so no
// deployment-specific secret may be encoded in it.
func loadTenantBaseDomain(c *Config) error {
	raw := strings.TrimSpace(os.Getenv("AEGIS_TENANT_BASE_DOMAIN"))
	if raw == "" {
		c.TenantBaseDomain = ""
		return nil
	}
	domain, err := normalizeTenantBaseDomain(raw)
	if err != nil {
		return err
	}
	c.TenantBaseDomain = domain
	return nil
}

// normalizeTenantBaseDomain lowercases and validates one candidate base domain.
// A plain DNS domain has at least two labels; each label is 1-63 lowercase
// ASCII letters, digits and inner hyphens. Schemes, ports, paths, IP addresses
// and trailing dots are rejected because the browser resolves tenants by the
// exact ".{baseDomain}" host suffix.
func normalizeTenantBaseDomain(raw string) (string, error) {
	invalid := errors.New("AEGIS_TENANT_BASE_DOMAIN must be a plain DNS domain of at most 253 bytes without scheme, port or path, for example example.com")
	domain := strings.ToLower(strings.TrimSpace(raw))
	if domain == "" || len(domain) > maxTenantBaseDomainLength || net.ParseIP(domain) != nil {
		return "", invalid
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return "", invalid
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", invalid
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
				continue
			}
			return "", invalid
		}
	}
	// A DNS top-level label is never all digits; rejecting that shape keeps
	// numeric candidates (including IP addresses) out even when net.ParseIP
	// would not recognize them (for example 999.1.2.3).
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return "", invalid
	}
	return domain, nil
}

// isLoopbackHost reports whether host is a literal loopback address or the
// localhost name. It is deliberately conservative: only an explicit loopback
// receiver may use plain HTTP for webhook delivery.
func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parseBytes accepts the byte-suffix form used across the build settings
// (512m, 2g, 1t). The fallback is only used when the variable is unset.
func parseBytes(key, fallback string) (int64, error) {
	value := strings.ToLower(strings.TrimSpace(env(key, fallback)))
	if len(value) < 2 {
		return 0, fmt.Errorf("%s must be a size such as 512m, 2g or 1t", key)
	}
	var multiplier int64
	switch value[len(value)-1] {
	case 'k':
		multiplier = 1 << 10
	case 'm':
		multiplier = 1 << 20
	case 'g':
		multiplier = 1 << 30
	case 't':
		multiplier = 1 << 40
	default:
		return 0, fmt.Errorf("%s must be a size such as 512m, 2g or 1t", key)
	}
	n, err := strconv.ParseInt(value[:len(value)-1], 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/multiplier {
		return 0, fmt.Errorf("%s must be a positive whole-number size such as 512m, 2g or 1t", key)
	}
	return n * multiplier, nil
}

// loadArtifacts parses the optional build-artifact storage settings. The backend
// is selected by AEGIS_ARTIFACT_STORAGE (local by default, s3 opt-in):
//
//   - local mode keeps the pre-S3 behavior exactly: AEGIS_ARTIFACT_DIR is the
//     master switch, an unset directory disables collection and download, and a
//     configured directory is created (0700) and probed for writability now, so
//     a bad mount fails startup with a generic message that never echoes the
//     path (a host path may contain deployment-specific detail);
//   - s3 mode needs no local directory (the directory is only used by the local
//     backend) and requires a valid endpoint, bucket and static credential pair;
//     an AEGIS_ARTIFACT_DIR set in this mode fails closed instead of being
//     silently ignored, so switching backends cannot leave writes on a local
//     disk;
//   - S3 variables without AEGIS_ARTIFACT_STORAGE=s3 also fail closed, so a typo
//     in the mode cannot silently keep storing files locally.
//
// The per-build limits are validated in both modes (even while the feature is
// disabled) so a later enable cannot start with a silently ignored value.
func loadArtifacts(c *Config) error {
	mode, err := artifactStorageMode()
	if err != nil {
		return err
	}
	c.ArtifactStorage = mode
	if mode == ArtifactStorageS3 {
		if strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_DIR")) != "" {
			return errors.New("AEGIS_ARTIFACT_DIR only applies to AEGIS_ARTIFACT_STORAGE=local; the s3 backend needs no local directory")
		}
		s3Config, s3Err := loadArtifactS3()
		if s3Err != nil {
			return s3Err
		}
		c.ArtifactDir = ""
		c.ArtifactS3 = s3Config
	} else {
		if err = rejectArtifactS3Variables(); err != nil {
			return err
		}
		root := strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_DIR"))
		if root == "" {
			c.ArtifactDir = ""
		} else {
			if len(root) > 4096 || !utf8.ValidString(root) || strings.IndexFunc(root, unicode.IsControl) >= 0 {
				return errors.New("AEGIS_ARTIFACT_DIR must be a directory path of at most 4096 UTF-8 bytes without control characters")
			}
			if err = ensureStorageDir(root); err != nil {
				return errors.New("AEGIS_ARTIFACT_DIR must name a directory the service can create and write")
			}
			c.ArtifactDir = root
		}
		c.ArtifactS3 = ArtifactS3{}
	}
	maxBytes, err := parseBytes("AEGIS_ARTIFACT_MAX_BYTES", "512m")
	if err != nil {
		return err
	}
	if maxBytes < 1<<20 || maxBytes > 10<<30 {
		return errors.New("AEGIS_ARTIFACT_MAX_BYTES must be between 1MiB and 10GiB")
	}
	c.ArtifactMaxBytes = maxBytes
	c.ArtifactMaxFiles, err = intInRange("AEGIS_ARTIFACT_MAX_FILES", "1000", 1, 10000)
	if err != nil {
		return err
	}
	return nil
}

// artifactStorageMode parses AEGIS_ARTIFACT_STORAGE: unset means local (the
// pre-S3 behavior), and only the two documented values are accepted so a typo
// cannot silently fall back to the previous backend.
func artifactStorageMode() (string, error) {
	switch mode := strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_STORAGE")); mode {
	case "":
		return ArtifactStorageLocal, nil
	case ArtifactStorageLocal, ArtifactStorageS3:
		return mode, nil
	default:
		return "", errors.New("AEGIS_ARTIFACT_STORAGE must be local or s3")
	}
}

// artifactS3VariableKeys lists every S3 backend variable. They are only read in
// s3 mode; setting one in local mode is a configuration mistake that fails
// startup instead of being silently ignored (the same fail-closed rule OIDC and
// LDAP use for their optional variables).
var artifactS3VariableKeys = []string{
	"AEGIS_ARTIFACT_S3_ENDPOINT",
	"AEGIS_ARTIFACT_S3_BUCKET",
	"AEGIS_ARTIFACT_S3_ACCESS_KEY",
	"AEGIS_ARTIFACT_S3_SECRET_KEY",
	"AEGIS_ARTIFACT_S3_REGION",
	"AEGIS_ARTIFACT_S3_PATH_STYLE",
	"AEGIS_ARTIFACT_S3_PREFIX",
	"AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY",
}

// rejectArtifactS3Variables fails when an S3 variable is set while the local
// backend is selected. The error names the variable but never echoes its value
// (the credential variables may hold secrets).
func rejectArtifactS3Variables() error {
	for _, key := range artifactS3VariableKeys {
		if os.Getenv(key) != "" {
			return fmt.Errorf("%s requires AEGIS_ARTIFACT_STORAGE=s3; the local artifact backend is selected", key)
		}
	}
	return nil
}

// loadArtifactS3 parses and validates the S3-compatible backend configuration.
// Every error names the variable and never echoes a configured value: the
// access key and secret key are credential material, and even the endpoint or
// prefix are configuration detail the operator already knows.
func loadArtifactS3() (ArtifactS3, error) {
	var s3Config ArtifactS3
	endpoint, err := validateS3ArtifactEndpoint(strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_S3_ENDPOINT")))
	if err != nil {
		return s3Config, err
	}
	s3Config.Endpoint = endpoint
	bucket := strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_S3_BUCKET"))
	if !validS3BucketName(bucket) {
		return s3Config, errors.New("AEGIS_ARTIFACT_S3_BUCKET must be a valid S3 bucket name of 3-63 lowercase letters, digits, dots and hyphens; it must begin and end with a letter or digit, must not contain two adjacent dots, an IP-address form or a reserved prefix/suffix")
	}
	s3Config.Bucket = bucket
	accessKey := os.Getenv("AEGIS_ARTIFACT_S3_ACCESS_KEY")
	if !validS3Credential(accessKey) {
		return s3Config, errors.New("AEGIS_ARTIFACT_S3_ACCESS_KEY is required when AEGIS_ARTIFACT_STORAGE=s3 and must be a single line of at most 512 bytes")
	}
	secretKey := os.Getenv("AEGIS_ARTIFACT_S3_SECRET_KEY")
	if !validS3Credential(secretKey) {
		return s3Config, errors.New("AEGIS_ARTIFACT_S3_SECRET_KEY is required when AEGIS_ARTIFACT_STORAGE=s3 and must be a single line of at most 512 bytes")
	}
	s3Config.AccessKey = accessKey
	s3Config.SecretKey = secretKey
	region := strings.TrimSpace(env("AEGIS_ARTIFACT_S3_REGION", "us-east-1"))
	if !validS3Region(region) {
		return s3Config, errors.New("AEGIS_ARTIFACT_S3_REGION must be 1-64 lowercase letters, digits or hyphens")
	}
	s3Config.Region = region
	pathStyle, err := parseBool("AEGIS_ARTIFACT_S3_PATH_STYLE", true)
	if err != nil {
		return s3Config, err
	}
	s3Config.PathStyle = pathStyle
	prefix, err := normalizeS3ArtifactPrefix(strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_S3_PREFIX")))
	if err != nil {
		return s3Config, err
	}
	s3Config.Prefix = prefix
	s3Config.InsecureSkipVerify, err = parseBool("AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY", false)
	if err != nil {
		return s3Config, err
	}
	return s3Config, nil
}

// validateS3ArtifactEndpoint accepts an absolute http(s) URL without userinfo,
// query or fragment. Plain HTTP is allowed (an internal MinIO/Ceph endpoint is a
// normal deployment) but the credentials and artifact bytes then travel
// unencrypted, which the deployment documentation warns about. The trailing
// slash is normalized away so the SDK never builds a double-slash path.
func validateS3ArtifactEndpoint(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("AEGIS_ARTIFACT_S3_ENDPOINT is required when AEGIS_ARTIFACT_STORAGE=s3")
	}
	if len(raw) > 2048 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(raw, " \t") {
		return "", errors.New("AEGIS_ARTIFACT_S3_ENDPOINT must be a single-line absolute URL of at most 2048 bytes")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return "", errors.New("AEGIS_ARTIFACT_S3_ENDPOINT must be an absolute http(s) URL without userinfo, query or fragment")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("AEGIS_ARTIFACT_S3_ENDPOINT must be an http(s) URL")
	}
	return strings.TrimRight(raw, "/"), nil
}

// validS3BucketName enforces the AWS general-purpose bucket naming rules that
// matter for a pre-created bucket: 3-63 bytes, lowercase letters/digits/dots/
// hyphens, an alphanumeric first and last character, no two adjacent dots, no
// IPv4-address form and none of the reserved prefixes/suffixes AWS refuses.
func validS3BucketName(name string) bool {
	if len(name) < 3 || len(name) > 63 {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '.':
		default:
			return false
		}
	}
	if !isASCIIAlnum(name[0]) || !isASCIIAlnum(name[len(name)-1]) {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	if isIPv4Address(name) {
		return false
	}
	for _, reserved := range []string{"xn--", "sthree-", "amzn-s3-demo-"} {
		if strings.HasPrefix(name, reserved) {
			return false
		}
	}
	for _, reserved := range []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3", "--table-s3"} {
		if strings.HasSuffix(name, reserved) {
			return false
		}
	}
	return true
}

// isASCIIAlnum reports whether b is an ASCII letter or digit.
func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// isIPv4Address reports whether name is four dot-separated decimal octets (the
// shape AWS refuses as a bucket name).
func isIPv4Address(name string) bool {
	parts := strings.Split(name, ".")
	if len(parts) != 4 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 3 {
			return false
		}
		value := 0
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
			value = value*10 + int(part[i]-'0')
		}
		if value > 255 {
			return false
		}
	}
	return true
}

// validS3Credential accepts a non-empty single-line credential of at most 512
// bytes. The value is never echoed by any error.
func validS3Credential(value string) bool {
	return len(value) >= 1 && len(value) <= 512 && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

// validS3Region accepts the AWS region shape (lowercase letters, digits and
// hyphens, at most 64 bytes).
func validS3Region(region string) bool {
	if len(region) < 1 || len(region) > 64 {
		return false
	}
	for i := 0; i < len(region); i++ {
		ch := region[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			continue
		}
		return false
	}
	return true
}

// normalizeS3ArtifactPrefix validates the optional object-key prefix: no
// control characters, no backslash, no leading/trailing or doubled separators,
// no "." or ".." segment (an object prefix must never look like a path escape)
// and at most 256 bytes. The returned value has no leading or trailing slash.
func normalizeS3ArtifactPrefix(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) > 256 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", errors.New("AEGIS_ARTIFACT_S3_PREFIX must be at most 256 UTF-8 bytes without control characters")
	}
	if strings.Contains(raw, "\\") {
		return "", errors.New("AEGIS_ARTIFACT_S3_PREFIX must use / as the object key separator")
	}
	if strings.HasPrefix(raw, "/") {
		return "", errors.New("AEGIS_ARTIFACT_S3_PREFIX must be a relative object key prefix")
	}
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return "", nil
	}
	for _, segment := range strings.Split(trimmed, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", errors.New("AEGIS_ARTIFACT_S3_PREFIX must not contain empty, . or .. path segments")
		}
	}
	return trimmed, nil
}

// MaxArtifactRetentionDays is the documented upper bound of
// AEGIS_ARTIFACT_RETENTION_DAYS (ten years). It is shared with cmd/artifact-gc
// so the CLI and the server validate the same range.
const MaxArtifactRetentionDays = 3650

// artifactRetentionDays parses AEGIS_ARTIFACT_RETENTION_DAYS (0-3650, default
// 0). Zero is a valid configuration that disables automatic deletion; the GC
// command refuses to run in that mode instead of deleting everything.
func artifactRetentionDays() (int, error) {
	days, err := intInRange("AEGIS_ARTIFACT_RETENTION_DAYS", "0", 0, MaxArtifactRetentionDays)
	if err != nil {
		return 0, fmt.Errorf("AEGIS_ARTIFACT_RETENTION_DAYS must be an integer between 0 and %d", MaxArtifactRetentionDays)
	}
	return days, nil
}

// loadArtifactRetention parses the optional artifact retention window. The
// server never acts on it; it fails startup on an invalid value so a scheduled
// GC command never has to interpret two different validation rules.
func loadArtifactRetention(c *Config) error {
	days, err := artifactRetentionDays()
	if err != nil {
		return err
	}
	c.ArtifactRetentionDays = days
	return nil
}

// ArtifactStorageConfig is the validated build-artifact storage configuration a
// maintenance command needs (cmd/artifact-gc): the selected backend, its
// settings and the retention window. TLS carries the deployment-wide outbound
// TLS configuration the S3 client must use (only meaningful for an https
// endpoint with a private CA); local storage leaves it zero.
type ArtifactStorageConfig struct {
	// Mode is ArtifactStorageLocal or ArtifactStorageS3.
	Mode string
	// LocalDir is the existing local storage root; only set in local mode.
	LocalDir string
	// S3 is the validated S3-compatible configuration; only set in s3 mode.
	S3 ArtifactS3
	// RetentionDays is the configured artifact retention window (0 = forever).
	RetentionDays int
	// TLS is the outbound TLS configuration for the S3 client (AEGIS_TLS_*).
	TLS OutboundTLS
}

// ArtifactStorage returns the artifact storage backend and retention window for
// maintenance commands (cmd/artifact-gc). It validates the same variables as
// Load without requiring the server's unrelated secrets (JWT, Redis, ...). The
// local root must already exist and be a directory: a GC pass with the storage
// mount missing must not treat every stored file as already gone and delete the
// rows that point at it. The s3 backend needs the same validated endpoint,
// bucket and credentials as the server, plus the shared outbound TLS
// configuration for a private CA.
func ArtifactStorage() (ArtifactStorageConfig, error) {
	var storage ArtifactStorageConfig
	mode, err := artifactStorageMode()
	if err != nil {
		return storage, err
	}
	storage.Mode = mode
	days, err := artifactRetentionDays()
	if err != nil {
		return storage, err
	}
	storage.RetentionDays = days
	if mode == ArtifactStorageS3 {
		if strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_DIR")) != "" {
			return storage, errors.New("AEGIS_ARTIFACT_DIR only applies to AEGIS_ARTIFACT_STORAGE=local; the s3 backend needs no local directory")
		}
		s3Config, s3Err := loadArtifactS3()
		if s3Err != nil {
			return storage, s3Err
		}
		storage.S3 = s3Config
		// The maintenance command does not load the whole server configuration;
		// it still needs the shared AEGIS_TLS_* client settings to reach an https
		// endpoint whose certificate is signed by a private CA.
		var tlsConfig Config
		if err = loadTLS(&tlsConfig); err != nil {
			return storage, err
		}
		storage.TLS = tlsConfig.TLS
		return storage, nil
	}
	if err = rejectArtifactS3Variables(); err != nil {
		return storage, err
	}
	raw := strings.TrimSpace(os.Getenv("AEGIS_ARTIFACT_DIR"))
	if raw == "" {
		return storage, errors.New("AEGIS_ARTIFACT_DIR is required for artifact maintenance when AEGIS_ARTIFACT_STORAGE=local")
	}
	if len(raw) > 4096 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return storage, errors.New("AEGIS_ARTIFACT_DIR must be a directory path of at most 4096 UTF-8 bytes without control characters")
	}
	info, statErr := os.Stat(raw)
	if statErr != nil || !info.IsDir() {
		return storage, errors.New("AEGIS_ARTIFACT_DIR must name an existing directory")
	}
	storage.LocalDir = raw
	return storage, nil
}

// DefaultArtifactDownloadTTL is the documented default lifetime of a signed
// artifact download URL (AEGIS_ARTIFACT_DOWNLOAD_TTL).
const DefaultArtifactDownloadTTL = 15 * time.Minute

// loadArtifactDownloads parses the optional signed artifact-distribution
// settings. The secret is the master switch: unset (the default) keeps the
// public endpoint closed and deployment payloads URL-free, so an upgrade
// without the variables changes no behavior. The origin and TTL are still
// syntax-checked when present (a typo should not surface only on the day the
// secret is enabled), but they are inert without the secret; only the secret
// requires the origin, and no error ever echoes the secret or the configured
// origin.
func loadArtifactDownloads(c *Config) error {
	secret := os.Getenv("AEGIS_ARTIFACT_DOWNLOAD_SECRET")
	rawBaseURL := strings.TrimSpace(os.Getenv("AEGIS_PUBLIC_BASE_URL"))
	var err error
	c.ArtifactDownloadTTL = DefaultArtifactDownloadTTL
	if ttl := os.Getenv("AEGIS_ARTIFACT_DOWNLOAD_TTL"); ttl != "" {
		c.ArtifactDownloadTTL, err = duration("AEGIS_ARTIFACT_DOWNLOAD_TTL", ttl)
		if err != nil {
			return err
		}
	}
	if c.ArtifactDownloadTTL < time.Minute || c.ArtifactDownloadTTL > time.Hour {
		return errors.New("AEGIS_ARTIFACT_DOWNLOAD_TTL must be between 1m and 60m")
	}
	if rawBaseURL != "" {
		if len(rawBaseURL) > 2048 || !utf8.ValidString(rawBaseURL) || strings.IndexFunc(rawBaseURL, unicode.IsControl) >= 0 || strings.ContainsAny(rawBaseURL, " \t") {
			return errors.New("AEGIS_PUBLIC_BASE_URL must be a single-line absolute URL of at most 2048 bytes")
		}
		parsed, parseErr := url.Parse(rawBaseURL)
		if parseErr != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
			parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
			return errors.New("AEGIS_PUBLIC_BASE_URL must be an absolute http(s) URL without userinfo, query or fragment")
		}
		// Normalize only the trailing slash so joining the fixed download path never
		// produces a double slash regardless of how the operator spelled the origin.
		c.PublicBaseURL = strings.TrimRight(rawBaseURL, "/")
	}
	if secret == "" {
		return nil
	}
	if len(secret) < 16 || len(secret) > 256 {
		return errors.New("AEGIS_ARTIFACT_DOWNLOAD_SECRET must contain 16-256 bytes")
	}
	if c.PublicBaseURL == "" {
		return errors.New("AEGIS_PUBLIC_BASE_URL is required when AEGIS_ARTIFACT_DOWNLOAD_SECRET is set")
	}
	c.ArtifactDownloadSecret = []byte(secret)
	return nil
}

// ensureStorageDir creates a service-owned storage root with an explicit
// owner-only mode, verifies it is a directory and proves it is writable with a
// short-lived probe file. It is shared by the artifact and build-cache roots and
// is called once at startup; the returned error is deliberately bare (the caller
// names the variable) so the path is never echoed.
func ensureStorageDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}
	// Tighten an existing directory to 0700: artifacts and build caches are
	// service-owned and must not be readable by other host accounts.
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".aegis-storage-probe-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

// loadBuildCache parses the optional build-cache settings. Like the artifact
// root, the directory is the master switch: unset disables restore and save
// without changing any build behavior. A configured root is created (0700) and
// probed for writability now, so a bad mount fails startup with a message that
// names the variable but never echoes the path. The per-entry limits are
// validated even while the feature is disabled so a later enable cannot start
// with a silently ignored value.
func loadBuildCache(c *Config) error {
	root := strings.TrimSpace(os.Getenv("AEGIS_BUILD_CACHE_DIR"))
	if root == "" {
		c.BuildCacheDir = ""
	} else {
		if len(root) > 4096 || !utf8.ValidString(root) || strings.IndexFunc(root, unicode.IsControl) >= 0 {
			return errors.New("AEGIS_BUILD_CACHE_DIR must be a directory path of at most 4096 UTF-8 bytes without control characters")
		}
		if err := ensureStorageDir(root); err != nil {
			return errors.New("AEGIS_BUILD_CACHE_DIR must name a directory the service can create and write")
		}
		c.BuildCacheDir = root
	}
	maxBytes, err := parseBytes("AEGIS_BUILD_CACHE_MAX_BYTES", "1g")
	if err != nil {
		return err
	}
	if maxBytes < 1<<20 || maxBytes > 10<<30 {
		return errors.New("AEGIS_BUILD_CACHE_MAX_BYTES must be between 1MiB and 10GiB")
	}
	c.BuildCacheMaxBytes = maxBytes
	c.BuildCacheMaxFiles, err = intInRange("AEGIS_BUILD_CACHE_MAX_FILES", "10000", 1, 100000)
	if err != nil {
		return err
	}
	return nil
}

// parseBool accepts only the explicit boolean spellings; an empty value falls
// back to the default so an unset variable never guesses.
func parseBool(key string, fallback bool) (bool, error) {
	switch value := os.Getenv(key); value {
	case "":
		return fallback, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true or false", key)
	}
}

// loadOIDC parses and validates the optional OIDC single sign-on settings. It
// never reaches the network: provider discovery is a startup step in cmd/server
// because only that layer can fail the process before the listener opens.
func loadOIDC(c *Config) error {
	rawIssuer := strings.TrimSpace(os.Getenv("AEGIS_OIDC_ISSUER"))
	if rawIssuer == "" {
		// Fail closed on partial configuration instead of silently starting a
		// server whose operator believes SSO is enabled.
		for _, key := range []string{"AEGIS_OIDC_CLIENT_ID", "AEGIS_OIDC_CLIENT_SECRET", "AEGIS_OIDC_REDIRECT_URL", "AEGIS_OIDC_SCOPES", "AEGIS_OIDC_AUTO_PROVISION", "AEGIS_OIDC_LABEL", "AEGIS_OIDC_DISCOVERY_TIMEOUT"} {
			if os.Getenv(key) != "" {
				return fmt.Errorf("%s requires AEGIS_OIDC_ISSUER; OIDC single sign-on is disabled when the issuer is unset", key)
			}
		}
		return nil
	}
	// A trailing slash would produce "<issuer>//.well-known/...", so normalize
	// before the syntax check; discovery later requires an exact issuer match.
	issuer, err := validateOIDCEndpoint(strings.TrimRight(rawIssuer, "/"), "AEGIS_OIDC_ISSUER")
	if err != nil {
		return err
	}
	c.OIDC.Issuer = issuer
	clientID := strings.TrimSpace(os.Getenv("AEGIS_OIDC_CLIENT_ID"))
	if !validOIDCText(clientID, 1, 256) {
		return errors.New("AEGIS_OIDC_CLIENT_ID must be a non-empty single line of at most 256 bytes when OIDC is enabled")
	}
	c.OIDC.ClientID = clientID
	// Optional client secret: present selects a confidential client
	// (client_secret_post); absent keeps the public-client PKCE flow.
	if secret := os.Getenv("AEGIS_OIDC_CLIENT_SECRET"); secret != "" {
		if len(secret) > 512 || strings.IndexFunc(secret, unicode.IsControl) >= 0 {
			return errors.New("AEGIS_OIDC_CLIENT_SECRET must be a single line of at most 512 bytes")
		}
		c.OIDC.ClientSecret = secret
	}
	redirect, err := validateOIDCEndpoint(strings.TrimSpace(os.Getenv("AEGIS_OIDC_REDIRECT_URL")), "AEGIS_OIDC_REDIRECT_URL")
	if err != nil {
		return err
	}
	c.OIDC.RedirectURL = redirect
	scopes := strings.Fields(os.Getenv("AEGIS_OIDC_SCOPES"))
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	for _, scope := range scopes {
		if !validOIDCScope(scope) {
			return errors.New("AEGIS_OIDC_SCOPES must contain space-separated scopes of 1-64 printable ASCII bytes")
		}
		if !slices.Contains(c.OIDC.Scopes, scope) {
			c.OIDC.Scopes = append(c.OIDC.Scopes, scope)
		}
	}
	if !slices.Contains(c.OIDC.Scopes, "openid") {
		return errors.New("AEGIS_OIDC_SCOPES must include the openid scope")
	}
	c.OIDC.AutoProvision, err = parseBool("AEGIS_OIDC_AUTO_PROVISION", false)
	if err != nil {
		return err
	}
	c.OIDC.Label = strings.TrimSpace(env("AEGIS_OIDC_LABEL", "企业单点登录"))
	if !validOIDCText(c.OIDC.Label, 1, 128) {
		return errors.New("AEGIS_OIDC_LABEL must be a non-empty single line of at most 128 bytes")
	}
	c.OIDC.DiscoveryTimeout, err = duration("AEGIS_OIDC_DISCOVERY_TIMEOUT", "5s")
	if err != nil {
		return err
	}
	if c.OIDC.DiscoveryTimeout > 30*time.Second {
		return errors.New("AEGIS_OIDC_DISCOVERY_TIMEOUT must be at most 30s")
	}
	return nil
}

// loadTLS parses and builds the outbound TLS configuration (phase G3). It reads
// the CA bundle during startup so a missing, empty, oversized or invalid file
// fails the process before any listener or worker exists; the error never
// contains file contents. The built *tls.Config is stored for injection into
// every outbound client and is not mutated afterwards.
func loadTLS(c *Config) error {
	caFile := strings.TrimSpace(os.Getenv("AEGIS_TLS_CA_FILE"))
	if caFile != "" && (len(caFile) > 4096 || !utf8.ValidString(caFile) || strings.ContainsFunc(caFile, unicode.IsControl)) {
		return errors.New("AEGIS_TLS_CA_FILE must be a file path of at most 4096 UTF-8 bytes without control characters")
	}
	insecure, err := parseBool("AEGIS_TLS_INSECURE_SKIP_VERIFY", false)
	if err != nil {
		return err
	}
	minVersion := strings.TrimSpace(os.Getenv("AEGIS_TLS_MIN_VERSION"))
	switch minVersion {
	case "":
		minVersion = tlsutil.Version12
	case tlsutil.Version12, tlsutil.Version13:
	default:
		return errors.New("AEGIS_TLS_MIN_VERSION must be 1.2 or 1.3")
	}
	clientConfig, err := tlsutil.Build(caFile, insecure, minVersion)
	if err != nil {
		// All other inputs are validated above, so this is the CA bundle. The
		// wrapped error names the variable, never the file contents.
		return fmt.Errorf("AEGIS_TLS_CA_FILE: %w", err)
	}
	c.TLS = OutboundTLS{
		CAFile:             caFile,
		InsecureSkipVerify: insecure,
		MinVersion:         minVersion,
		ClientConfig:       clientConfig,
	}
	return nil
}

// validateOIDCEndpoint accepts an absolute http(s) URL without userinfo, query
// or fragment. Plain HTTP is only allowed for loopback hosts, so local test
// providers work without weakening a production configuration. The issuer and
// redirect URL use exactly the same rule.
func validateOIDCEndpoint(raw, key string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%s is required when OIDC single sign-on is enabled", key)
	}
	if len(raw) > 2048 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(raw, " \t") {
		return "", fmt.Errorf("%s must be a single-line absolute URL of at most 2048 bytes", key)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return "", fmt.Errorf("%s must be an absolute http(s) URL without userinfo, query or fragment", key)
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return "", fmt.Errorf("%s must use https unless the host is loopback", key)
		}
	default:
		return "", fmt.Errorf("%s must be an http(s) URL", key)
	}
	return raw, nil
}

// validOIDCText accepts a non-empty UTF-8 single line inside the byte bounds.
func validOIDCText(value string, min, max int) bool {
	return utf8.ValidString(value) && len(value) >= min && len(value) <= max && strings.IndexFunc(value, unicode.IsControl) < 0
}

// validOIDCScope accepts the RFC 6749 scope-token shape: printable ASCII
// without spaces, quotes or backslashes.
func validOIDCScope(scope string) bool {
	if len(scope) < 1 || len(scope) > 64 {
		return false
	}
	for i := 0; i < len(scope); i++ {
		ch := scope[i]
		if ch < 0x21 || ch > 0x7e || ch == '"' || ch == '\\' {
			return false
		}
	}
	return true
}

// samlKeys lists every AEGIS_SAML_* variable other than the master switch, in
// the order errors name them. A variable present without AEGIS_SAML_ENABLED=true
// fails startup instead of being silently ignored.
var samlKeys = []string{
	"AEGIS_SAML_IDP_METADATA_URL",
	"AEGIS_SAML_IDP_METADATA_FILE",
	"AEGIS_SAML_ENTITY_ID",
	"AEGIS_SAML_ACS_PATH",
	"AEGIS_SAML_TENANT_SLUG",
	"AEGIS_SAML_EMAIL_ATTRIBUTE",
	"AEGIS_SAML_SP_CERT_FILE",
	"AEGIS_SAML_SP_KEY_FILE",
}

// loadSAML parses and validates the optional SAML 2.0 service-provider
// settings. Like OIDC/LDAP it is fail-closed: an unset switch disables the
// feature entirely and any other SAML variable then fails startup. It performs
// only syntax/URL-shape checks and never touches the network or the database:
// the IdP metadata and the SP certificate pair are loaded by cmd/server before
// the HTTP listener opens, and the configured tenant is resolved on every login
// (a startup-time tenant lookup would make the configuration depend on a
// migrated database just to validate an environment variable).
func loadSAML(c *Config) error {
	enabled, err := parseBool("AEGIS_SAML_ENABLED", false)
	if err != nil {
		return err
	}
	if !enabled {
		for _, key := range samlKeys {
			if os.Getenv(key) != "" {
				return fmt.Errorf("%s requires AEGIS_SAML_ENABLED=true; SAML single sign-on is disabled when the switch is unset", key)
			}
		}
		return nil
	}
	c.SAML.Enabled = true
	rawURL := strings.TrimSpace(os.Getenv("AEGIS_SAML_IDP_METADATA_URL"))
	rawFile := strings.TrimSpace(os.Getenv("AEGIS_SAML_IDP_METADATA_FILE"))
	switch {
	case rawURL == "" && rawFile == "":
		return errors.New("SAML single sign-on requires AEGIS_SAML_IDP_METADATA_URL or AEGIS_SAML_IDP_METADATA_FILE")
	case rawURL != "" && rawFile != "":
		return errors.New("AEGIS_SAML_IDP_METADATA_URL and AEGIS_SAML_IDP_METADATA_FILE are mutually exclusive")
	}
	if rawURL != "" {
		metadataURL, err := validateSAMLMetadataURL(rawURL)
		if err != nil {
			return err
		}
		c.SAML.IDPMetadataURL = metadataURL
	}
	if rawFile != "" {
		if err := validateSAMLFilePath("AEGIS_SAML_IDP_METADATA_FILE", rawFile); err != nil {
			return err
		}
		c.SAML.IDPMetadataFile = rawFile
	}
	// The public origin is required to build the SP entityID, metadata URL and
	// ACS URL. A plain-HTTP origin would carry signed assertions unencrypted, so
	// only a loopback development origin may use it.
	if c.PublicBaseURL == "" {
		return errors.New("AEGIS_PUBLIC_BASE_URL is required when AEGIS_SAML_ENABLED=true")
	}
	base, err := url.Parse(c.PublicBaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return errors.New("AEGIS_PUBLIC_BASE_URL must be an absolute http(s) URL when SAML is enabled")
	}
	if base.Scheme == "http" && !isLoopbackHost(base.Hostname()) {
		return errors.New("AEGIS_PUBLIC_BASE_URL must use https when AEGIS_SAML_ENABLED=true unless the host is loopback")
	}
	entityID := strings.TrimSpace(os.Getenv("AEGIS_SAML_ENTITY_ID"))
	if entityID == "" {
		entityID = c.PublicBaseURL + SAMLMetadataPath
	}
	if err := validateSAMLEntityID(entityID); err != nil {
		return err
	}
	c.SAML.EntityID = entityID
	acsPath := strings.TrimSpace(os.Getenv("AEGIS_SAML_ACS_PATH"))
	if acsPath == "" {
		acsPath = DefaultSAMLACSPath
	}
	if err := validateSAMLPath(acsPath); err != nil {
		return err
	}
	if acsPath == SAMLMetadataPath || acsPath == SAMLLoginPath {
		return errors.New("AEGIS_SAML_ACS_PATH must differ from the fixed " + SAMLMetadataPath + " and " + SAMLLoginPath + " paths")
	}
	// The ACS is mounted on the top-level router next to the fixed health probes.
	// A path under /api would duplicate an existing POST route (Gin panics at
	// startup on a duplicate method+path) and the probes are reserved by the
	// deployment; refuse both at configuration time so a typo is a clear startup
	// error instead of a router panic.
	if acsPath == "/api" || strings.HasPrefix(acsPath, "/api/") || acsPath == "/healthz" || acsPath == "/readyz" {
		return errors.New("AEGIS_SAML_ACS_PATH must not use the reserved /api, /healthz or /readyz paths")
	}
	c.SAML.ACSPath = acsPath
	tenantSlug := strings.TrimSpace(os.Getenv("AEGIS_SAML_TENANT_SLUG"))
	if tenantSlug == "" {
		return errors.New("AEGIS_SAML_TENANT_SLUG is required when AEGIS_SAML_ENABLED=true")
	}
	if !tenants.ValidSlug(tenantSlug) {
		return errors.New("AEGIS_SAML_TENANT_SLUG must be 1-32 lowercase ASCII letters, digits and inner hyphens")
	}
	c.SAML.TenantSlug = tenantSlug
	emailAttribute := strings.TrimSpace(env("AEGIS_SAML_EMAIL_ATTRIBUTE", DefaultSAMLEmailAttribute))
	if !validSAMLText(emailAttribute, 1, 128) {
		return errors.New("AEGIS_SAML_EMAIL_ATTRIBUTE must be a non-empty single line of at most 128 bytes")
	}
	c.SAML.EmailAttribute = emailAttribute
	certFile := strings.TrimSpace(os.Getenv("AEGIS_SAML_SP_CERT_FILE"))
	keyFile := strings.TrimSpace(os.Getenv("AEGIS_SAML_SP_KEY_FILE"))
	if (certFile == "") != (keyFile == "") {
		return errors.New("AEGIS_SAML_SP_CERT_FILE and AEGIS_SAML_SP_KEY_FILE must be configured together")
	}
	if certFile != "" {
		if err := validateSAMLFilePath("AEGIS_SAML_SP_CERT_FILE", certFile); err != nil {
			return err
		}
		if err := validateSAMLFilePath("AEGIS_SAML_SP_KEY_FILE", keyFile); err != nil {
			return err
		}
		c.SAML.SPCertFile = certFile
		c.SAML.SPKeyFile = keyFile
	}
	return nil
}

// validateSAMLMetadataURL accepts an absolute http(s) metadata URL without
// userinfo, query or fragment. Plain HTTP is allowed only for a loopback IdP so
// local test providers work without weakening a production configuration: an
// attacker who can rewrite the metadata document can substitute their own
// signing certificate and forge assertions.
func validateSAMLMetadataURL(raw string) (string, error) {
	if len(raw) > 2048 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(raw, " \t") {
		return "", errors.New("AEGIS_SAML_IDP_METADATA_URL must be a single-line absolute URL of at most 2048 bytes without whitespace")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return "", errors.New("AEGIS_SAML_IDP_METADATA_URL must be an absolute http(s) URL without userinfo, query or fragment")
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return "", errors.New("AEGIS_SAML_IDP_METADATA_URL must use https unless the host is loopback")
		}
	default:
		return "", errors.New("AEGIS_SAML_IDP_METADATA_URL must be an http(s) URL")
	}
	return raw, nil
}

// validateSAMLEntityID accepts the SP entity ID: a single-line absolute URI
// (https://... or a urn: identifier). It is echoed into metadata and signature
// references, so whitespace and control characters are rejected.
func validateSAMLEntityID(raw string) error {
	if len(raw) > 1024 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(raw, " \t") {
		return errors.New("AEGIS_SAML_ENTITY_ID must be a single-line absolute URI of at most 1024 bytes")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" {
		return errors.New("AEGIS_SAML_ENTITY_ID must be an absolute URI, for example https://aegis.example.com/saml/metadata")
	}
	return nil
}

// validateSAMLPath accepts a top-level absolute request path (the configured
// ACS path). It must not contain a query, fragment, backslash, dot segment or
// control character, and it cannot be the bare root.
func validateSAMLPath(raw string) error {
	if len(raw) > 256 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(raw, " \t?#\\") {
		return errors.New("AEGIS_SAML_ACS_PATH must be a single-line path of at most 256 bytes without whitespace, query, fragment or backslash")
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || raw == "/" || path.Clean(raw) != raw {
		return errors.New("AEGIS_SAML_ACS_PATH must be an absolute, clean path such as /saml/acs")
	}
	return nil
}

// validateSAMLFilePath bounds one optional SAML file path. The file itself is
// opened by cmd/server at startup; the path is never echoed in an error.
func validateSAMLFilePath(key, raw string) error {
	if len(raw) > 4096 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return fmt.Errorf("%s must be a file path of at most 4096 UTF-8 bytes without control characters", key)
	}
	return nil
}

// validSAMLText accepts a non-empty UTF-8 single line inside the byte bounds.
func validSAMLText(value string, min, max int) bool {
	return utf8.ValidString(value) && len(value) >= min && len(value) <= max && strings.IndexFunc(value, unicode.IsControl) < 0
}
