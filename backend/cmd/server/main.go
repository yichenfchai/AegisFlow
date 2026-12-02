package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/redis/go-redis/v9"
	"github.com/yichenfchai/AegisFlow/backend/internal/ai"
	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
	"github.com/yichenfchai/AegisFlow/backend/internal/config"
	"github.com/yichenfchai/AegisFlow/backend/internal/deployments"
	"github.com/yichenfchai/AegisFlow/backend/internal/hosts"
	"github.com/yichenfchai/AegisFlow/backend/internal/httpapi"
	"github.com/yichenfchai/AegisFlow/backend/internal/k8s"
	"github.com/yichenfchai/AegisFlow/backend/internal/knowledge"
	"github.com/yichenfchai/AegisFlow/backend/internal/ldap"
	"github.com/yichenfchai/AegisFlow/backend/internal/metrics"
	"github.com/yichenfchai/AegisFlow/backend/internal/oidc"
	"github.com/yichenfchai/AegisFlow/backend/internal/platform"
	"github.com/yichenfchai/AegisFlow/backend/internal/policies"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/ratelimit"
	"github.com/yichenfchai/AegisFlow/backend/internal/repoauth"
	"github.com/yichenfchai/AegisFlow/backend/internal/reviews"
	"github.com/yichenfchai/AegisFlow/backend/internal/saml"
	"github.com/yichenfchai/AegisFlow/backend/internal/scans"
	"github.com/yichenfchai/AegisFlow/backend/internal/secrets"
	"github.com/yichenfchai/AegisFlow/backend/internal/securityevents"
)

// Build metadata is injected by the release pipeline (see RELEASING.md):
//
//	go build -trimpath -ldflags "-X main.version=1.2.3 -X main.commit=<sha> -X main.date=<RFC3339>"
//
// The defaults describe an unversioned development build, so a plain
// `go build`/`go run` never claims a released version. GET /version and the
// -version flag report exactly these three values (never secrets).
var (
	version = "0.0.0-dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Printf("aegisflow-server %s (commit %s, built %s)\n", version, commit, date)
		return
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	logger.Info("aegisflow server starting", "version", version, "commit", commit, "date", date)
	if err := run(logger); err != nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Outbound TLS (phase G3) is built once by config.Load and shared read-only
	// below by every outbound client: deployment probe/deploy, approval and
	// review webhooks, OIDC discovery/JWKS/token and LDAP LDAPS/StartTLS. A bad
	// CA bundle fails startup there; the explicit insecure override is loudly
	// warned here because it disables the only protection against a MITM.
	if cfg.TLS.CAFile != "" {
		logger.Info("outbound TLS trusts a custom CA bundle", "minVersion", cfg.TLS.MinVersion)
	}
	if cfg.TLS.InsecureSkipVerify {
		logger.Warn("outbound TLS certificate verification is disabled (AEGIS_TLS_INSECURE_SKIP_VERIFY); this is a debugging fallback and must not be used in production", "minVersion", cfg.TLS.MinVersion)
	}
	switch cfg.BuildSandbox {
	case config.BuildSandboxNone:
		// Not an error: the controlled execution environment is not enabled.
		// The warning keeps an operator from assuming isolation that does not exist.
		logger.Warn("build commands run as the service account without isolation", "sandbox", string(cfg.BuildSandbox))
	case config.BuildSandboxContainer:
		// Fail closed: an operator selecting the container sandbox must not get
		// a server that silently falls back to the service account.
		probeCtx, cancelProbe := context.WithTimeout(context.Background(), 15*time.Second)
		err = builds.ProbeContainerRuntime(probeCtx)
		cancelProbe()
		if err != nil {
			return err
		}
		logger.Info("build commands run in a one-shot container",
			"sandbox", string(cfg.BuildSandbox), "image", cfg.BuildImage,
			"cpus", cfg.BuildCPU, "memory", cfg.BuildMemory, "pids", cfg.BuildPids)
	case config.BuildSandboxUser:
		// The user sandbox can only honour its promise when the host can drop
		// privileges; anything else must stop the server at startup.
		if err = builds.ProbeUserSandbox(cfg.BuildUser); err != nil {
			return err
		}
		logger.Info("build commands run as a dedicated OS account",
			"sandbox", string(cfg.BuildSandbox), "user", cfg.BuildUser)
	}
	// Build-artifact storage is opt-in (batch H3) and its backend is selectable
	// since enhancement batch 5. The local directory was validated, created and
	// probed by config.Load; the s3 configuration was validated there too. Only
	// the presence, the backend and the per-build limits are logged: the host
	// path, the endpoint and the credentials are never echoed.
	if cfg.ArtifactsEnabled() {
		if cfg.ArtifactStorage == config.ArtifactStorageS3 {
			logger.Info("build artifact storage enabled", "backend", "s3", "bucket", cfg.ArtifactS3.Bucket,
				"pathStyle", cfg.ArtifactS3.PathStyle, "region", cfg.ArtifactS3.Region,
				"maxBytes", cfg.ArtifactMaxBytes, "maxFiles", cfg.ArtifactMaxFiles)
			if cfg.ArtifactS3.InsecureSkipVerify {
				logger.Warn("artifact storage TLS certificate verification is disabled (AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY); this is a testing fallback for a self-signed endpoint and must not be used in production")
			}
		} else {
			logger.Info("build artifact storage enabled", "backend", "local", "maxBytes", cfg.ArtifactMaxBytes, "maxFiles", cfg.ArtifactMaxFiles)
		}
	} else {
		logger.Info("build artifact storage disabled (AEGIS_ARTIFACT_DIR is unset)")
	}
	// Signed artifact distribution (batch "产物分发") is opt-in through its own
	// secret. Only the presence and the TTL are logged; the secret and the public
	// origin are never echoed.
	if len(cfg.ArtifactDownloadSecret) > 0 {
		logger.Info("signed artifact downloads enabled", "ttl", cfg.ArtifactDownloadTTL)
	} else {
		logger.Info("signed artifact downloads disabled (AEGIS_ARTIFACT_DOWNLOAD_SECRET is unset)")
	}
	// The per-project/branch build cache (batch 2) is opt-in through its own
	// root: unset keeps restore/save disabled (the pre-cache behavior), and a
	// configured root is only reported by its presence and limits, never by the
	// host path.
	if cfg.BuildCacheDir != "" {
		logger.Info("build cache enabled", "maxBytes", cfg.BuildCacheMaxBytes, "maxFiles", cfg.BuildCacheMaxFiles)
	} else {
		logger.Info("build cache disabled (AEGIS_BUILD_CACHE_DIR is unset)")
	}
	// Build concurrency is per replica and takes effect only while this replica
	// holds the worker lease; every replica logs the configured value so a
	// misconfiguration is visible even on stand-by instances.
	logger.Info("build workers configured", "workers", cfg.BuildWorkers)
	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return errors.New("invalid PostgreSQL connection configuration")
	}
	defer db.Close()
	db.SetMaxOpenConns(cfg.DBMaxOpen)
	db.SetMaxIdleConns(cfg.DBMaxIdle)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	redisOptions, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return errors.New("invalid Redis configuration")
	}
	redisOptions.DialTimeout = 3 * time.Second
	redisOptions.ReadTimeout = 2 * time.Second
	redisOptions.WriteTimeout = 2 * time.Second
	redisOptions.MaxRetries = 0
	cache := redis.NewClient(redisOptions)
	defer cache.Close()
	ready := func(ctx context.Context) error {
		if err := db.PingContext(ctx); err != nil {
			return errors.New("PostgreSQL unavailable")
		}
		if err := cache.Ping(ctx).Err(); err != nil {
			return errors.New("Redis unavailable")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = ready(ctx); err != nil {
		return err
	}
	service := auth.New(db, cfg.JWTSecret, cfg.AccessTTL, cfg.RefreshTTL)
	if err = service.Migrate(ctx); err != nil {
		return err
	}
	// Guarantee the deployment's default tenant before anything can reference
	// it: the first start after migration may rename the seeded slug to
	// AEGIS_DEFAULT_TENANT_SLUG, and a configured slug with no tenant fails
	// startup instead of leaving the deployment unable to log anyone in.
	defaultTenant, err := service.EnsureDefaultTenant(ctx, cfg.DefaultTenantSlug)
	if err != nil {
		return err
	}
	if cfg.BootstrapUsername != "" {
		// AEGIS_BOOTSTRAP_PLATFORM_ADMIN only applies when bootstrap actually
		// inserts the first account; an existing administrator keeps its stored
		// flag and is never promoted implicitly.
		if err = service.BootstrapWithPlatformAdmin(ctx, cfg.BootstrapUsername, cfg.BootstrapPassword, cfg.BootstrapPlatformAdmin); err != nil {
			return err
		}
	}
	// LDAP directory authentication (phase G) is opt-in and fail-closed: when
	// AEGIS_LDAP_URL is configured the client is built (and re-validated) before
	// the listener opens, but the directory is only contacted on a login attempt.
	// Without the URL the client stays nil and the feature has no effect at all.
	var directory *ldap.Client
	if cfg.LDAP.Enabled() {
		options := ldap.Options{
			URL:                  cfg.LDAP.URL,
			StartTLS:             cfg.LDAP.StartTLS,
			BindDN:               cfg.LDAP.BindDN,
			BindPassword:         cfg.LDAP.BindPassword,
			BaseDN:               cfg.LDAP.BaseDN,
			UserFilter:           cfg.LDAP.UserFilter,
			UsernameAttribute:    cfg.LDAP.UsernameAttribute,
			EmailAttribute:       cfg.LDAP.EmailAttribute,
			DisplayNameAttribute: cfg.LDAP.DisplayNameAttribute,
			Label:                cfg.LDAP.Label,
			Timeout:              cfg.LDAP.Timeout,
			TLSConfig:            cfg.TLS.ClientConfig,
			Logger:               logger,
		}
		// Only a deployment that enables group→role mapping reads the group
		// attribute at all; a role-less deployment keeps the phase-G search.
		if cfg.LDAP.RoleSyncEnabled() {
			options.GroupAttribute = cfg.LDAP.GroupAttribute
		}
		directory, err = ldap.New(options)
		if err != nil {
			return fmt.Errorf("LDAP directory authentication: %w", err)
		}
		service.WithLDAPDirectory(directory, cfg.LDAP.AutoProvision)
		if cfg.LDAP.RoleSyncEnabled() {
			if err = service.WithLDAPRoleMapping(auth.LDAPRoleMapping{
				AdminGroups:  cfg.LDAP.AdminGroups,
				ViewerGroups: cfg.LDAP.ViewerGroups,
			}); err != nil {
				return fmt.Errorf("LDAP group→role mapping: %w", err)
			}
		}
		logger.Info("LDAP directory authentication enabled",
			"startTLS", cfg.LDAP.StartTLS,
			"autoProvision", cfg.LDAP.AutoProvision,
			"roleSync", cfg.LDAP.RoleSyncEnabled(),
			"adminGroups", len(cfg.LDAP.AdminGroups),
			"viewerGroups", len(cfg.LDAP.ViewerGroups))
		if cfg.LDAP.SyncRoles && !cfg.LDAP.RoleSyncEnabled() {
			// Not fatal: the mapping is opt-in and an operator may stage the
			// switch before filling the lists. The warning keeps a silent no-op
			// from surprising them.
			logger.Warn("AEGIS_LDAP_SYNC_ROLES=true has no effect without AEGIS_LDAP_ADMIN_GROUPS or AEGIS_LDAP_VIEWER_GROUPS")
		}
	}
	registry := projects.New(db)
	// Project artifact globs are only accepted when artifact storage exists: a
	// project cannot promise files the deployment never stores. The same switch
	// enables the worker's collection and the download routes; with the s3 backend
	// the validated configuration alone enables it (no local directory needed).
	registry.WithArtifactPathsEnabled(cfg.ArtifactsEnabled())
	// Project cache globs follow the same rule: a project cannot promise a build
	// cache the deployment never stores.
	registry.WithCachePathsEnabled(cfg.BuildCacheDir != "")
	// Per-project automation policy (P5 batch C): gate rules stored in the
	// database, not the environment. The deployment service reads them through
	// the injected gate interface; the review environment gate above stays.
	policyStore := policies.New(db, registry)
	// The review center is the gate record for change reviews: creation follows
	// the project write overlay, decisions need a maintainer or a global admin.
	// Review notifications reuse the approval webhook channel: one receiver gets
	// both approval.* and review.* events. The inbound external-result endpoint
	// is authenticated by AEGIS_REVIEW_WEBHOOK_SECRET instead (HTTP layer).
	reviewCenter := reviews.New(db, registry, reviews.Options{
		WebhookURL:     cfg.ApprovalWebhookURL,
		WebhookSecret:  cfg.ApprovalWebhookSecret,
		WebhookTimeout: cfg.ApprovalWebhookTimeout,
		TLSConfig:      cfg.TLS.ClientConfig,
	})
	// Scan results and defense events are external evidence: the services only
	// store and serve rows, while the HTTP layer authenticates the signed ingest
	// webhook with AEGIS_INGEST_WEBHOOK_SECRET. Neither module runs a scanner or
	// a detection engine.
	scanRegistry := scans.New(db)
	defenseEvents := securityevents.New(db)
	// Knowledge documents are plain text/Markdown stored verbatim; the shared
	// AEGIS_SECRET_KEY seals the independent write-only secret store, which has
	// no read path for values (create/rotate answer 503 without the key).
	knowledgeBase := knowledge.New(db)
	hostRegistry := hosts.New(db)
	k8sRegistry := k8s.New(db, cfg.SecretKey)
	secretStore := secrets.New(db, secrets.Options{SecretKey: cfg.SecretKey})
	// Private repository credentials (batch H1): one encrypted https_token per
	// project, resolved in plaintext only by the build worker. The same
	// AEGIS_SECRET_KEY seals them; without it Set/Clear answer 503 while
	// metadata reads stay available.
	repoCredentials := repoauth.New(db, registry, repoauth.Options{SecretKey: cfg.SecretKey})
	// The AI provider is optional. A nil client leaves every diagnosis route
	// closed (503) and is the default for deployments that set no AEGIS_AI_*.
	aiClient := ai.New(ai.Config{
		BaseURL:       cfg.AI.BaseURL,
		APIKey:        cfg.AI.APIKey,
		Model:         cfg.AI.Model,
		Timeout:       cfg.AI.Timeout,
		MaxInputBytes: cfg.AI.MaxInputBytes,
	}, cfg.TLS.ClientConfig)
	if aiClient == nil {
		logger.Info("ai provider disabled", "reason", "AEGIS_AI_BASE_URL is not set")
	} else {
		logger.Info("ai provider enabled", "model", cfg.AI.Model)
	}
	pipeline := builds.New(db, registry).WithSandbox(builds.Sandbox{
		Mode:   builds.SandboxMode(cfg.BuildSandbox),
		Image:  cfg.BuildImage,
		CPU:    cfg.BuildCPU,
		Memory: cfg.BuildMemory,
		Pids:   cfg.BuildPids,
		User:   cfg.BuildUser,
	}).WithSource(cfg.BuildClone, cfg.BuildAllowLocalRepo).WithDiskLimit(cfg.BuildDisk).WithTimeout(cfg.BuildTimeout).
		WithWorkers(cfg.BuildWorkers).
		WithRepoCredentials(buildRepoCredentials{service: repoCredentials}).
		// An unset AEGIS_ARTIFACT_DOWNLOAD_SECRET keeps signed distribution off:
		// no URL in deploy payloads and the public endpoint answers 503.
		WithArtifactDistribution(cfg.ArtifactDownloadSecret, cfg.PublicBaseURL, cfg.ArtifactDownloadTTL).
		// An unset AEGIS_BUILD_CACHE_DIR keeps restore and save disabled.
		WithBuildCache(cfg.BuildCacheDir, cfg.BuildCacheMaxBytes, cfg.BuildCacheMaxFiles).
		WithAI(aiClient)
	// Artifact storage backend: the local directory keeps the pre-S3 behavior and
	// its unset directory disables collection/download; the s3 backend streams to
	// the configured bucket and needs no local directory. Both share the same
	// per-build limits.
	if cfg.ArtifactStorage == config.ArtifactStorageS3 {
		artifactStore, storeErr := builds.NewS3ArtifactStore(builds.S3ArtifactOptions{
			Endpoint:           cfg.ArtifactS3.Endpoint,
			Bucket:             cfg.ArtifactS3.Bucket,
			AccessKey:          cfg.ArtifactS3.AccessKey,
			SecretKey:          cfg.ArtifactS3.SecretKey,
			Region:             cfg.ArtifactS3.Region,
			PathStyle:          cfg.ArtifactS3.PathStyle,
			Prefix:             cfg.ArtifactS3.Prefix,
			InsecureSkipVerify: cfg.ArtifactS3.InsecureSkipVerify,
			TLSConfig:          cfg.TLS.ClientConfig,
		})
		if storeErr != nil {
			return storeErr
		}
		pipeline.WithArtifactStore(artifactStore, cfg.ArtifactMaxBytes, cfg.ArtifactMaxFiles)
	} else {
		pipeline.WithArtifacts(cfg.ArtifactDir, cfg.ArtifactMaxBytes, cfg.ArtifactMaxFiles)
	}
	// OIDC single sign-on is opt-in and fail-closed: when AEGIS_OIDC_ISSUER is
	// configured, discovery runs before the listener opens, so a misconfigured
	// or unreachable provider refuses startup instead of failing every login.
	// Without the issuer the service stays nil and the feature has no effect.
	var oidcService *oidc.Service
	if cfg.OIDC.Enabled() {
		oidcService, err = oidc.New(context.Background(), db, service, oidc.Options{
			Issuer:           cfg.OIDC.Issuer,
			ClientID:         cfg.OIDC.ClientID,
			ClientSecret:     cfg.OIDC.ClientSecret,
			RedirectURL:      cfg.OIDC.RedirectURL,
			Scopes:           cfg.OIDC.Scopes,
			AutoProvision:    cfg.OIDC.AutoProvision,
			Label:            cfg.OIDC.Label,
			DiscoveryTimeout: cfg.OIDC.DiscoveryTimeout,
			TLSConfig:        cfg.TLS.ClientConfig,
			Logger:           logger,
		})
		if err != nil {
			return fmt.Errorf("OIDC single sign-on: %w", err)
		}
		logger.Info("OIDC single sign-on enabled", "issuer", cfg.OIDC.Issuer, "autoProvision", cfg.OIDC.AutoProvision)
	}
	// SAML 2.0 single sign-on (enhancement batch 8) is opt-in and fail-closed:
	// when AEGIS_SAML_ENABLED=true the IdP metadata is fetched/read and the SP
	// certificate pair is loaded (or generated) before the listener opens, so a
	// broken metadata source refuses startup instead of failing every login.
	// Without the switch the service stays nil and the feature has no effect.
	var samlService *saml.Service
	if cfg.SAML.Enabled {
		samlService, err = saml.New(ctx, service, saml.Options{
			MetadataURL:    cfg.SAML.IDPMetadataURL,
			MetadataFile:   cfg.SAML.IDPMetadataFile,
			PublicBaseURL:  cfg.PublicBaseURL,
			EntityID:       cfg.SAML.EntityID,
			ACSPath:        cfg.SAML.ACSPath,
			TenantSlug:     cfg.SAML.TenantSlug,
			EmailAttribute: cfg.SAML.EmailAttribute,
			SPCertFile:     cfg.SAML.SPCertFile,
			SPKeyFile:      cfg.SAML.SPKeyFile,
			TLSConfig:      cfg.TLS.ClientConfig,
			Logger:         logger,
		})
		if err != nil {
			return fmt.Errorf("SAML single sign-on: %w", err)
		}
		if samlService.EphemeralSPCertificate() {
			// The SP metadata changes on every restart: an IdP that pins the SP
			// certificate must be updated, and pending IdP configurations that
			// imported the metadata become stale. A stable pair is strongly
			// recommended for production.
			logger.Warn("SAML SP certificate is generated at startup; the SP metadata changes on every restart, configure AEGIS_SAML_SP_CERT_FILE and AEGIS_SAML_SP_KEY_FILE for a stable deployment")
		}
		// The IdP metadata URL/file content and the SP private key are never
		// logged; only the public entity ID, the ACS path and the tenant are.
		logger.Info("SAML single sign-on enabled",
			"entityId", cfg.SAML.EntityID,
			"acsPath", cfg.SAML.ACSPath,
			"tenant", cfg.SAML.TenantSlug,
			"metadataFromFile", cfg.SAML.IDPMetadataFile != "",
			"ephemeralSPCertificate", samlService.EphemeralSPCertificate())
	}
	// Deployment-target secrets are sealed with AEGIS_SECRET_KEY; when it is
	// unset the registry still serves targets without credentials. The same
	// service owns the deploy-task store, the approval queue and the worker.
	deploymentsService := deployments.New(db, deployments.Options{
		SecretKey:              cfg.SecretKey,
		PreviousSecretKey:      cfg.PreviousSecretKey,
		Projects:               registry,
		CheckTimeout:           cfg.DeployCheckTimeout,
		DeployTimeout:          cfg.DeployTimeout,
		HealthCheckAttempts:    cfg.DeployHealthAttempts,
		HealthCheckInterval:    cfg.DeployHealthInterval,
		ApprovalEnvironments:   cfg.ApprovalEnvironments,
		ApprovalTTL:            cfg.ApprovalTTL,
		ApprovalWebhookURL:     cfg.ApprovalWebhookURL,
		ApprovalWebhookSecret:  cfg.ApprovalWebhookSecret,
		ApprovalWebhookTimeout: cfg.ApprovalWebhookTimeout,
		// The review gate is opt-in: an empty slice keeps deployment creation
		// unchanged, and its list is independent of the approval policy.
		RequireReviewEnvironments: cfg.RequireReviewEnvironments,
		// The per-project automation policy composes on top of the environment
		// gate; projects without a stored policy stay exactly as before.
		PolicyGate: policyStore,
		// The same outbound TLS configuration covers target probes/deploys and
		// the approval webhook, so a private CA is trusted consistently.
		TLSConfig: cfg.TLS.ClientConfig,
		// Signed artifact distribution (batch "产物分发"): the deployment worker
		// asks the build service for a short-lived download URL when the
		// deployment carries an artifact snapshot. The pipeline returns ok=false
		// while the feature is unconfigured, so the payload stays metadata-only.
		ArtifactLinks: pipeline,
	}).WithAI(aiClient)
	// Metrics are opt-in and live on their own listener: the public API origin
	// must not expose deployment-wide counters, and scraping needs no session.
	var monitoring *metrics.Registry
	if cfg.MetricsAddr != "" {
		monitoring = metrics.New()
	}
	// Register the termination signal before building the handler: streaming
	// handlers end their connections on this context, while server.Shutdown
	// alone would wait out its 10s drain whenever an SSE client is connected.
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	handler := httpapi.New(service, logger, ready, cfg.AllowedOrigins, httpapi.Options{CookieSecure: cfg.CookieSecure, Limiter: ratelimit.NewWithLimit(cache, cfg.RedisNamespace, cfg.LoginRateLimit), TrustedProxies: cfg.TrustedProxies, Projects: registry, Builds: pipeline, Deployments: deploymentsService, Reviews: reviewCenter, Scans: scanRegistry, SecurityEvents: defenseEvents, Knowledge: knowledgeBase, Hosts: hostRegistry, K8s: k8sRegistry, Secrets: secretStore, RepoCredentials: repoCredentials, Policies: policyStore, Platform: platform.New(db), OIDC: oidcService, SAML: samlService, ReviewWebhookSecret: cfg.ReviewWebhookSecret, IngestWebhookSecret: cfg.IngestWebhookSecret, DefaultTenantID: defaultTenant.ID, TenantBaseDomain: cfg.TenantBaseDomain, Metrics: monitoring, ShutdownContext: signalCtx, Build: httpapi.BuildInfo{Version: version, Commit: commit, Date: date}})
	server := &http.Server{Addr: cfg.Address, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	if monitoring != nil {
		mux := http.NewServeMux()
		mux.Handle("/metrics", monitoring.Handler(func(ctx context.Context) []metrics.Gauge {
			counts, err := pipeline.StatusCounts(ctx)
			if err != nil {
				logger.Error("metrics build gauges unavailable", "error", err)
				return nil
			}
			gauges := make([]metrics.Gauge, 0, len(counts))
			for status, count := range counts {
				gauges = append(gauges, metrics.Gauge{Name: metrics.MetricBuilds, Help: "Builds by status.", Labels: map[string]string{"status": status}, Value: float64(count)})
			}
			return gauges
		}))
		metricsServer := &http.Server{Addr: cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
		metricsListener, listenErr := net.Listen("tcp", cfg.MetricsAddr)
		if listenErr != nil {
			return listenErr
		}
		logger.Info("metrics listening", "address", metricsListener.Addr().String())
		go func() {
			if serveErr := metricsServer.Serve(metricsListener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				logger.Error("metrics server stopped", "error", serveErr)
			}
		}()
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = metricsServer.Shutdown(shutdownCtx)
		}()
	}
	// The worker finalizes its in-flight build as interrupted when this
	// context is cancelled by the shutdown path.
	workerCtx, stopWorker := context.WithCancel(signalCtx)
	defer stopWorker()
	// Only the replica holding the PostgreSQL worker lease recovers interrupted
	// builds and executes queued ones; the others stand by and take over when
	// the holder stops (see builds.RunWorker). The deployment worker uses a
	// separate lease key so both pipelines run on every replica independently.
	buildWorkerDone := make(chan struct{})
	go func() {
		defer close(buildWorkerDone)
		pipeline.RunWorker(workerCtx, logger)
	}()
	// A graceful stop must not exit the process before the build execution
	// goroutines have finalized their in-flight builds: a truncated finalize
	// would leave rows running until the next lease holder recovers them as
	// interrupted. RunWorker returns only after the executions stopped claiming
	// and settled (or its own grace elapsed), so wait for it with a bounded
	// budget independent of whether the stop came from a signal or an error.
	defer func() {
		stopWorker()
		select {
		case <-buildWorkerDone:
		case <-time.After(10 * time.Second):
			logger.Warn("build worker did not stop within the shutdown deadline")
		}
	}()
	go deploymentsService.RunWorker(workerCtx, logger)
	// The notifier is independent of the deployment lease: every replica may
	// claim distinct outbox rows, and a slow webhook must not delay executions.
	go deploymentsService.RunNotifier(workerCtx, logger)
	// Review events share the same approval webhook receiver, so the review
	// notifier is another independent outbox consumer on the same signal ctx.
	go reviewCenter.RunNotifier(workerCtx, logger)
	// Expired sessions and their refresh history are pruned hourly; replay
	// detection never needs history beyond the session deadline.
	cleanupCtx, stopCleanup := context.WithCancel(signalCtx)
	defer stopCleanup()
	go func() {
		run := func() {
			removed, err := service.CleanupExpired(cleanupCtx)
			switch {
			case err != nil && cleanupCtx.Err() == nil:
				logger.Error("session cleanup failed", "error", err)
			case removed > 0:
				logger.Info("expired sessions cleaned", "count", removed)
			}
			// Audit retention is opt-in: AEGIS_AUDIT_RETENTION=0 keeps every row.
			if cfg.AuditRetention <= 0 || cleanupCtx.Err() != nil {
				return
			}
			purged, purgeErr := service.PurgeAudit(cleanupCtx, time.Now().Add(-cfg.AuditRetention).Unix())
			switch {
			case purgeErr != nil && cleanupCtx.Err() == nil:
				logger.Error("audit retention cleanup failed", "error", purgeErr)
			case purged > 0:
				logger.Info("expired audit rows purged", "count", purged, "retention", cfg.AuditRetention.String())
			}
		}
		run()
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-cleanupCtx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
	result := make(chan error, 1)
	listener, err := net.Listen("tcp", cfg.Address)
	if err != nil {
		return err
	}
	// Log the bound address: with a :0 config port this is the only place the
	// real port is reported.
	go func() {
		logger.Info("server listening", "address", listener.Addr().String())
		result <- server.Serve(listener)
	}()
	select {
	case err = <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-signalCtx.Done():
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err = server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}

// buildRepoCredentials adapts the repository credential store to the build
// worker's provider interface (primitives only). The adapter lives in the
// entrypoint so internal/builds never imports the credential store, and the
// "no credential configured" result is distinguished from a load/decrypt
// failure: only the latter fails a build. The credential's kind and bound
// repository URL travel with it so the worker can fail closed when a project
// repoUrl changed after the credential was saved or when the stored kind does
// not match the build's repository transport.
type buildRepoCredentials struct {
	service *repoauth.Service
}

func (a buildRepoCredentials) ForBuild(ctx context.Context, projectID string) (builds.RepoCredential, bool, error) {
	credential, err := a.service.ForBuild(ctx, projectID)
	if errors.Is(err, repoauth.ErrNotFound) {
		return builds.RepoCredential{}, false, nil
	}
	if err != nil {
		return builds.RepoCredential{}, false, err
	}
	return builds.RepoCredential{
		Kind:       credential.Kind,
		Username:   credential.Username,
		Token:      credential.Token,
		PrivateKey: credential.PrivateKey,
		KnownHosts: credential.KnownHosts,
		RepoURL:    credential.RepoURL,
	}, true, nil
}
