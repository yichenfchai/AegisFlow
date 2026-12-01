package config

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/tlstest"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlsutil"
)

// unsetEnv makes a variable genuinely absent, which is distinct from an
// explicitly empty value for AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	previous, present := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(key, previous)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func setup(t *testing.T) {
	t.Helper()
	for _, key := range []string{"AEGIS_HTTP_ADDR", "AEGIS_DATABASE_PATH", "AEGIS_BOOTSTRAP_USERNAME", "AEGIS_BOOTSTRAP_PASSWORD", "AEGIS_ACCESS_TTL", "AEGIS_REFRESH_TTL", "AEGIS_ALLOWED_ORIGINS", "AEGIS_COOKIE_SECURE", "AEGIS_BUILD_WORKERS", "AEGIS_BUILD_SANDBOX", "AEGIS_BUILD_IMAGE", "AEGIS_BUILD_CPU", "AEGIS_BUILD_MEMORY", "AEGIS_BUILD_PIDS", "AEGIS_BUILD_USER", "AEGIS_BUILD_DISK", "AEGIS_BUILD_CLONE", "AEGIS_BUILD_ALLOW_LOCAL_REPO", "AEGIS_ARTIFACT_DIR", "AEGIS_ARTIFACT_STORAGE", "AEGIS_ARTIFACT_S3_ENDPOINT", "AEGIS_ARTIFACT_S3_BUCKET", "AEGIS_ARTIFACT_S3_ACCESS_KEY", "AEGIS_ARTIFACT_S3_SECRET_KEY", "AEGIS_ARTIFACT_S3_REGION", "AEGIS_ARTIFACT_S3_PATH_STYLE", "AEGIS_ARTIFACT_S3_PREFIX", "AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY", "AEGIS_ARTIFACT_MAX_BYTES", "AEGIS_ARTIFACT_MAX_FILES", "AEGIS_ARTIFACT_RETENTION_DAYS", "AEGIS_ARTIFACT_DOWNLOAD_SECRET", "AEGIS_PUBLIC_BASE_URL", "AEGIS_ARTIFACT_DOWNLOAD_TTL", "AEGIS_BUILD_CACHE_DIR", "AEGIS_BUILD_CACHE_MAX_BYTES", "AEGIS_BUILD_CACHE_MAX_FILES", "AEGIS_AUDIT_RETENTION", "AEGIS_METRICS_ADDR", "AEGIS_SECRET_KEY", "AEGIS_SECRET_KEY_PREVIOUS", "AEGIS_DEPLOY_CHECK_TIMEOUT", "AEGIS_DEPLOY_TIMEOUT", "AEGIS_DEPLOY_HEALTH_ATTEMPTS", "AEGIS_DEPLOY_HEALTH_INTERVAL", "AEGIS_APPROVAL_TTL", "AEGIS_APPROVAL_WEBHOOK_URL", "AEGIS_APPROVAL_WEBHOOK_SECRET", "AEGIS_APPROVAL_WEBHOOK_TIMEOUT", "AEGIS_REVIEW_WEBHOOK_SECRET", "AEGIS_INGEST_WEBHOOK_SECRET", "AEGIS_DEFAULT_TENANT_SLUG", "AEGIS_TENANT_BASE_DOMAIN", "AEGIS_TLS_CA_FILE", "AEGIS_TLS_INSECURE_SKIP_VERIFY", "AEGIS_TLS_MIN_VERSION", "AEGIS_OIDC_ISSUER", "AEGIS_OIDC_CLIENT_ID", "AEGIS_OIDC_CLIENT_SECRET", "AEGIS_OIDC_REDIRECT_URL", "AEGIS_OIDC_SCOPES", "AEGIS_OIDC_AUTO_PROVISION", "AEGIS_OIDC_LABEL", "AEGIS_OIDC_DISCOVERY_TIMEOUT", "AEGIS_LDAP_URL", "AEGIS_LDAP_STARTTLS", "AEGIS_LDAP_BIND_DN", "AEGIS_LDAP_BIND_PASSWORD", "AEGIS_LDAP_BASE_DN", "AEGIS_LDAP_USER_FILTER", "AEGIS_LDAP_USERNAME_ATTRIBUTE", "AEGIS_LDAP_EMAIL_ATTRIBUTE", "AEGIS_LDAP_DISPLAY_NAME_ATTRIBUTE", "AEGIS_LDAP_GROUP_ATTRIBUTE", "AEGIS_LDAP_ADMIN_GROUPS", "AEGIS_LDAP_VIEWER_GROUPS", "AEGIS_LDAP_SYNC_ROLES", "AEGIS_LDAP_AUTO_PROVISION", "AEGIS_LDAP_LABEL", "AEGIS_LDAP_TIMEOUT", "AEGIS_SAML_ENABLED", "AEGIS_SAML_IDP_METADATA_URL", "AEGIS_SAML_IDP_METADATA_FILE", "AEGIS_SAML_ENTITY_ID", "AEGIS_SAML_ACS_PATH", "AEGIS_SAML_TENANT_SLUG", "AEGIS_SAML_EMAIL_ATTRIBUTE", "AEGIS_SAML_SP_CERT_FILE", "AEGIS_SAML_SP_KEY_FILE"} {
		t.Setenv(key, "")
	}
	for _, key := range []string{"AEGIS_AI_BASE_URL", "AEGIS_AI_MODEL", "AEGIS_AI_API_KEY", "AEGIS_AI_TIMEOUT", "AEGIS_AI_MAX_INPUT_BYTES"} {
		t.Setenv(key, "")
	}
	unsetEnv(t, "AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS")
	t.Setenv("AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS", "")
	// The sandbox mode has no default: tests opt into the developer mode
	// explicitly, exactly like every deployment now must.
	t.Setenv("AEGIS_BUILD_SANDBOX", "none")
	t.Setenv("AEGIS_JWT_SECRET", strings.Repeat("s", 32))
	t.Setenv("AEGIS_BOOTSTRAP_PLATFORM_ADMIN", "")
	t.Setenv("AEGIS_DATABASE_URL", "postgres://test:test@localhost:5432/aegis_test?sslmode=disable")
	t.Setenv("AEGIS_REDIS_URL", "redis://localhost:6379/0")
	for _, key := range []string{"AEGIS_DB_MAX_OPEN", "AEGIS_DB_MAX_IDLE", "AEGIS_TRUSTED_PROXIES", "AEGIS_REDIS_NAMESPACE", "AEGIS_LOGIN_RATE_LIMIT"} {
		t.Setenv(key, "")
	}
}
func TestLoad(t *testing.T) {
	setup(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.CookieSecure || c.AccessTTL != 15*time.Minute || c.Address != "127.0.0.1:8080" || c.LoginRateLimit != 10 {
		t.Fatalf("unexpected config: %+v", c)
	}
}
func TestCookieSecureConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    bool
		invalid bool
	}{
		{"", false, false}, {"false", false, false}, {"true", true, false},
		{"TRUE", false, true}, {"1", false, true}, {"yes", false, true}, {" false", false, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_COOKIE_SECURE", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.CookieSecure != tc.want) {
				t.Fatalf("secure=%v err=%v", c.CookieSecure, err)
			}
		})
	}
}
func TestBootstrapPlatformAdminConfig(t *testing.T) {
	// Default: off, so no deployment changes its bootstrap behavior implicitly.
	setup(t)
	if c, err := Load(); err != nil || c.BootstrapPlatformAdmin {
		t.Fatalf("default bootstrap platform admin = %v, %v", c.BootstrapPlatformAdmin, err)
	}
	// Explicit true is accepted together with the bootstrap credential pair.
	setup(t)
	t.Setenv("AEGIS_BOOTSTRAP_USERNAME", "admin")
	t.Setenv("AEGIS_BOOTSTRAP_PASSWORD", "a-strong-password")
	t.Setenv("AEGIS_BOOTSTRAP_PLATFORM_ADMIN", "true")
	if c, err := Load(); err != nil || !c.BootstrapPlatformAdmin {
		t.Fatalf("enabled bootstrap platform admin = %v, %v", c.BootstrapPlatformAdmin, err)
	}
	// Explicit false with credentials is the production default.
	setup(t)
	t.Setenv("AEGIS_BOOTSTRAP_USERNAME", "admin")
	t.Setenv("AEGIS_BOOTSTRAP_PASSWORD", "a-strong-password")
	t.Setenv("AEGIS_BOOTSTRAP_PLATFORM_ADMIN", "false")
	if c, err := Load(); err != nil || c.BootstrapPlatformAdmin {
		t.Fatalf("disabled bootstrap platform admin = %v, %v", c.BootstrapPlatformAdmin, err)
	}
	// A flag that can never take effect fails closed instead of being ignored.
	setup(t)
	t.Setenv("AEGIS_BOOTSTRAP_PLATFORM_ADMIN", "true")
	if _, err := Load(); err == nil {
		t.Fatal("platform-admin bootstrap flag without bootstrap credentials accepted")
	}
	// Only the documented boolean spellings are accepted.
	setup(t)
	t.Setenv("AEGIS_BOOTSTRAP_USERNAME", "admin")
	t.Setenv("AEGIS_BOOTSTRAP_PASSWORD", "a-strong-password")
	t.Setenv("AEGIS_BOOTSTRAP_PLATFORM_ADMIN", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("non-boolean bootstrap platform admin value accepted")
	}
}

func TestRejectUnsafeConfig(t *testing.T) {
	for _, tc := range []struct{ key, value string }{{"AEGIS_DATABASE_URL", ""}, {"AEGIS_DATABASE_URL", "sqlite://data/file.db"}, {"AEGIS_DATABASE_URL", "postgres://localhost"}, {"AEGIS_DATABASE_PATH", "data/old.db"}, {"AEGIS_REDIS_URL", ""}, {"AEGIS_REDIS_URL", "https://localhost"}, {"AEGIS_DB_MAX_OPEN", "0"}, {"AEGIS_DB_MAX_IDLE", "1001"}, {"AEGIS_DB_MAX_IDLE", "30"}, {"AEGIS_LOGIN_RATE_LIMIT", "0"}, {"AEGIS_LOGIN_RATE_LIMIT", "1001"}, {"AEGIS_LOGIN_RATE_LIMIT", "ten"}, {"AEGIS_TRUSTED_PROXIES", "any"}, {"AEGIS_JWT_SECRET", "short"}, {"AEGIS_ACCESS_TTL", "0s"}, {"AEGIS_ACCESS_TTL", "2h"}, {"AEGIS_REFRESH_TTL", "1m"}, {"AEGIS_BOOTSTRAP_USERNAME", "admin"}, {"AEGIS_ALLOWED_ORIGINS", "*"}, {"AEGIS_ALLOWED_ORIGINS", "https://example.com/path"}, {"AEGIS_HTTP_ADDR", "bad"}} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestBuildSandboxConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    BuildSandbox
		invalid bool
	}{
		{"", "", true}, // no implicit developer fallback
		{"none", BuildSandboxNone, false},
		{"user", "", true}, // AEGIS_BUILD_USER is required, covered below
		{"container", BuildSandboxContainer, false},
		{"docker", "", true},
		{"Container", "", true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_BUILD_SANDBOX", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.BuildSandbox != tc.want) {
				t.Fatalf("sandbox=%q err=%v", c.BuildSandbox, err)
			}
			if tc.want == BuildSandboxContainer {
				if c.BuildImage != "alpine:3.20" || c.BuildCPU != "2" || c.BuildMemory != "2g" || c.BuildPids != 512 {
					t.Fatalf("container defaults = image %q cpu %q memory %q pids %d", c.BuildImage, c.BuildCPU, c.BuildMemory, c.BuildPids)
				}
			}
		})
	}
}

// TestBuildSandboxRequiresExplicitMode pins the security default: a deployment
// that never chose a sandbox must not start rather than silently running
// tenant-supplied commands with the service identity.
func TestBuildSandboxRequiresExplicitMode(t *testing.T) {
	setup(t)
	unsetEnv(t, "AEGIS_BUILD_SANDBOX")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_BUILD_SANDBOX") {
		t.Fatalf("unset AEGIS_BUILD_SANDBOX accepted: err=%v", err)
	}
}

func TestAIConfig(t *testing.T) {
	setup(t)
	if c, err := Load(); err != nil || c.AI.Enabled() {
		t.Fatalf("default AI config = %+v, err=%v", c.AI, err)
	}

	setup(t)
	t.Setenv("AEGIS_AI_BASE_URL", "https://api.example.com/v1")
	t.Setenv("AEGIS_AI_MODEL", "test-model")
	c, err := Load()
	if err != nil || !c.AI.Enabled() || c.AI.Model != "test-model" || c.AI.Timeout != 30*time.Second || c.AI.MaxInputBytes != 65536 {
		t.Fatalf("AI config = %+v, err=%v", c.AI, err)
	}

	setup(t)
	t.Setenv("AEGIS_AI_BASE_URL", "http://127.0.0.1:11434/v1")
	t.Setenv("AEGIS_AI_MODEL", "llama3")
	if c, err := Load(); err != nil || !c.AI.Enabled() {
		t.Fatalf("loopback AI config = %+v, err=%v", c.AI, err)
	}

	for _, tc := range []struct{ name, base, model string }{
		{"plain http off loopback", "http://api.example.com/v1", "test-model"},
		{"missing model", "https://api.example.com/v1", ""},
		{"model without base", "", "test-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_AI_BASE_URL", tc.base)
			t.Setenv("AEGIS_AI_MODEL", tc.model)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestBuildUserSandboxConfig(t *testing.T) {
	t.Run("requires an account name", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_BUILD_SANDBOX", "user")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_BUILD_USER") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("accepts a dedicated account", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_BUILD_SANDBOX", "user")
		t.Setenv("AEGIS_BUILD_USER", "aegis-builder")
		c, err := Load()
		if err != nil || c.BuildSandbox != BuildSandboxUser || c.BuildUser != "aegis-builder" {
			t.Fatalf("sandbox=%q user=%q err=%v", c.BuildSandbox, c.BuildUser, err)
		}
	})
	t.Run("account only applies to user mode", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_BUILD_SANDBOX", "none")
		t.Setenv("AEGIS_BUILD_USER", "aegis-builder")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "only applies") {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestBuildWorkersConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int
		invalid bool
	}{
		{"", 1, false},    // default keeps the previous serial behavior
		{"1", 1, false},   // explicit serial
		{"3", 3, false},   // parallel
		{"16", 16, false}, // documented upper bound
		{"0", 0, true},
		{"-1", 0, true},
		{"17", 0, true},
		{"two", 0, true},
		{"1.5", 0, true},
		{" 3", 0, true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_BUILD_WORKERS", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid {
				t.Fatalf("workers=%d err=%v", c.BuildWorkers, err)
			}
			if !tc.invalid && c.BuildWorkers != tc.want {
				t.Fatalf("workers=%d, want %d", c.BuildWorkers, tc.want)
			}
			if tc.invalid && !strings.Contains(err.Error(), "AEGIS_BUILD_WORKERS") {
				t.Fatalf("error does not name the switch: %v", err)
			}
		})
	}
}

func TestBuildDiskConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int64
		invalid bool
	}{
		{"", 2 << 30, false},
		{"512m", 512 << 20, false},
		{"1g", 1 << 30, false},
		{"1t", 1 << 40, false},
		{"16m", 16 << 20, false},
		{"8m", 0, true},
		{"0g", 0, true},
		{"2gb", 0, true},
		{"2", 0, true},
		{"-1g", 0, true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_BUILD_DISK", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.BuildDisk != tc.want) {
				t.Fatalf("disk=%d err=%v", c.BuildDisk, err)
			}
		})
	}
}

func TestBuildCloneConfig(t *testing.T) {
	for _, tc := range []struct {
		name      string
		clone     string
		allow     string
		wantClone bool
		invalid   bool
	}{
		{"defaults", "", "", false, false},
		{"clone on", "true", "", true, false},
		{"local requires clone", "false", "true", false, true},
		{"local with clone", "true", "true", true, false},
		{"bad boolean", "yes", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_BUILD_CLONE", tc.clone)
			t.Setenv("AEGIS_BUILD_ALLOW_LOCAL_REPO", tc.allow)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.BuildClone != tc.wantClone) {
				t.Fatalf("clone=%v err=%v", c.BuildClone, err)
			}
		})
	}
}

func TestArtifactConfig(t *testing.T) {
	// Disabled by default: an unset root keeps collection and download off and
	// still reports the documented per-build limits.
	setup(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ArtifactDir != "" || c.ArtifactMaxBytes != 512<<20 || c.ArtifactMaxFiles != 1000 {
		t.Fatalf("artifact defaults = dir %q maxBytes %d maxFiles %d err=%v", c.ArtifactDir, c.ArtifactMaxBytes, c.ArtifactMaxFiles, err)
	}
	if c.ArtifactStorage != ArtifactStorageLocal || c.ArtifactsEnabled() || c.ArtifactS3 != (ArtifactS3{}) {
		t.Fatalf("artifact storage defaults = mode %q enabled %v s3 %+v", c.ArtifactStorage, c.ArtifactsEnabled(), c.ArtifactS3)
	}

	// A missing directory is created (including parents) and enabled; an
	// existing directory is accepted as-is.
	for _, tc := range []struct{ name, dir string }{
		{"created", filepath.Join("nested", "artifacts")},
		{"existing", ""},
	} {
		t.Run("directory "+tc.name, func(t *testing.T) {
			setup(t)
			base := t.TempDir()
			dir := tc.dir
			if dir == "" {
				dir = base
			} else {
				dir = filepath.Join(base, dir)
			}
			t.Setenv("AEGIS_ARTIFACT_DIR", dir)
			c, err := Load()
			if err != nil || c.ArtifactDir != dir {
				t.Fatalf("artifact dir = %q err=%v", c.ArtifactDir, err)
			}
			info, statErr := os.Stat(dir)
			if statErr != nil || !info.IsDir() {
				t.Fatalf("configured artifact dir was not created as a directory: %v", statErr)
			}
		})
	}

	// A path that is a regular file, or contains control characters, fails
	// startup. The error names the variable but never echoes the value.
	t.Run("path is a file", func(t *testing.T) {
		setup(t)
		base := t.TempDir()
		file := filepath.Join(base, "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AEGIS_ARTIFACT_DIR", file)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "AEGIS_ARTIFACT_DIR") {
			t.Fatalf("artifact dir pointing at a file error = %v", err)
		}
		if strings.Contains(err.Error(), file) {
			t.Fatalf("artifact dir error echoes the configured path: %v", err)
		}
	})
	t.Run("control characters", func(t *testing.T) {
		setup(t)
		// NUL cannot be passed through the process environment at all; another
		// control character exercises the same validation branch.
		t.Setenv("AEGIS_ARTIFACT_DIR", "artifacts\x01dir")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_ARTIFACT_DIR") {
			t.Fatalf("control-character artifact dir error = %v", err)
		}
	})

	// Per-build limits use the shared size parser (1MiB-10GiB) and a bounded
	// file count (1-10000).
	for _, tc := range []struct {
		value   string
		want    int64
		invalid bool
	}{
		{"", 512 << 20, false},
		{"1m", 1 << 20, false},
		{"10g", 10 << 30, false},
		{"16m", 16 << 20, false},
		{"512k", 0, true},
		{"11g", 0, true},
		{"0m", 0, true},
		{"2", 0, true},
	} {
		t.Run("maxBytes="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_ARTIFACT_MAX_BYTES", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.ArtifactMaxBytes != tc.want) {
				t.Fatalf("maxBytes=%d err=%v", c.ArtifactMaxBytes, err)
			}
		})
	}
	for _, tc := range []struct {
		value   string
		want    int
		invalid bool
	}{
		{"", 1000, false},
		{"1", 1, false},
		{"10000", 10000, false},
		{"0", 0, true},
		{"10001", 0, true},
		{"ten", 0, true},
	} {
		t.Run("maxFiles="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_ARTIFACT_MAX_FILES", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.ArtifactMaxFiles != tc.want) {
				t.Fatalf("maxFiles=%d err=%v", c.ArtifactMaxFiles, err)
			}
		})
	}
}

// setS3ArtifactEnv applies a complete, valid S3 artifact backend configuration
// on top of setup. Subtests override one variable at a time to exercise the
// validation matrix.
func setS3ArtifactEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AEGIS_ARTIFACT_STORAGE", ArtifactStorageS3)
	t.Setenv("AEGIS_ARTIFACT_S3_ENDPOINT", "https://minio.example.com:9000/")
	t.Setenv("AEGIS_ARTIFACT_S3_BUCKET", "aegis-artifacts")
	t.Setenv("AEGIS_ARTIFACT_S3_ACCESS_KEY", "aegis-access-key")
	t.Setenv("AEGIS_ARTIFACT_S3_SECRET_KEY", "aegis-secret-key-value")
}

// TestArtifactS3Config covers the enhancement-batch-5 artifact backend switch:
// local stays the default (zero behavior change), an invalid mode fails startup,
// s3 requires a valid endpoint/bucket/static credential pair and needs no local
// directory, and every S3-only variable is rejected in local mode instead of
// being silently ignored. The credential values are never echoed by an error.
func TestArtifactS3Config(t *testing.T) {
	// Local is the default backend; the feature stays off without a directory.
	setup(t)
	c, err := Load()
	if err != nil || c.ArtifactStorage != ArtifactStorageLocal || c.ArtifactsEnabled() {
		t.Fatalf("default backend = %q enabled=%v err=%v", c.ArtifactStorage, c.ArtifactsEnabled(), err)
	}
	// Explicit local is accepted and behaves exactly like the default.
	setup(t)
	t.Setenv("AEGIS_ARTIFACT_STORAGE", ArtifactStorageLocal)
	if c, err = Load(); err != nil || c.ArtifactStorage != ArtifactStorageLocal {
		t.Fatalf("explicit local backend = %q err=%v", c.ArtifactStorage, err)
	}
	// Only the two documented modes are accepted. The parser trims surrounding
	// whitespace first (see the " s3 " / " local " cases below), so an invalid
	// mode must fail with the mode error itself, not with a missing-required
	// variable error that would mask a regression in the mode parser.
	for _, mode := range []string{"s4", "S3", "minio", " s4 "} {
		setup(t)
		t.Setenv("AEGIS_ARTIFACT_STORAGE", mode)
		if _, err = Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_ARTIFACT_STORAGE must be local or s3") {
			t.Fatalf("storage mode %q error = %v", mode, err)
		}
	}
	// Surrounding whitespace is trimmed before matching, so " local " selects
	// the local backend.
	t.Run("local mode whitespace", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_ARTIFACT_STORAGE", " local ")
		c, err := Load()
		if err != nil || c.ArtifactStorage != ArtifactStorageLocal || c.ArtifactsEnabled() {
			t.Fatalf("trimmed local backend = %q enabled=%v err=%v", c.ArtifactStorage, c.ArtifactsEnabled(), err)
		}
	})
	// A complete s3 configuration needs no local directory, enables the feature
	// and applies the documented defaults. " s3 " (trimmed) selects s3 for real,
	// which is the case the previous invalid-mode list accidentally asserted.
	t.Run("s3 complete", func(t *testing.T) {
		setup(t)
		setS3ArtifactEnv(t)
		t.Setenv("AEGIS_ARTIFACT_STORAGE", " s3 ")
		c, err := Load()
		if err != nil {
			t.Fatalf("complete s3 config rejected: %v", err)
		}
		if c.ArtifactStorage != ArtifactStorageS3 || !c.ArtifactsEnabled() || c.ArtifactDir != "" {
			t.Fatalf("s3 feature state = backend %q enabled %v dir %q", c.ArtifactStorage, c.ArtifactsEnabled(), c.ArtifactDir)
		}
		want := ArtifactS3{
			Endpoint:  "https://minio.example.com:9000",
			Bucket:    "aegis-artifacts",
			AccessKey: "aegis-access-key",
			SecretKey: "aegis-secret-key-value",
			Region:    "us-east-1",
			PathStyle: true,
		}
		if c.ArtifactS3 != want {
			t.Fatalf("s3 config = %+v, want %+v", c.ArtifactS3, want)
		}
	})
	// Optional values are applied: region, virtual-hosted style, prefix (leading
	// and trailing slashes normalized away) and the insecure fallback.
	t.Run("s3 optional values", func(t *testing.T) {
		setup(t)
		setS3ArtifactEnv(t)
		t.Setenv("AEGIS_ARTIFACT_S3_ENDPOINT", "http://minio.internal:9000")
		t.Setenv("AEGIS_ARTIFACT_S3_REGION", "eu-central-1")
		t.Setenv("AEGIS_ARTIFACT_S3_PATH_STYLE", "false")
		t.Setenv("AEGIS_ARTIFACT_S3_PREFIX", "team/aegisflow/")
		t.Setenv("AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY", "true")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.ArtifactS3.Region != "eu-central-1" || c.ArtifactS3.PathStyle || c.ArtifactS3.Prefix != "team/aegisflow" || !c.ArtifactS3.InsecureSkipVerify || c.ArtifactS3.Endpoint != "http://minio.internal:9000" {
			t.Fatalf("s3 optional config = %+v", c.ArtifactS3)
		}
	})
	// Required values: each is mandatory in s3 mode.
	for _, tc := range []struct{ key, value, want string }{
		{"AEGIS_ARTIFACT_S3_ENDPOINT", "", "AEGIS_ARTIFACT_S3_ENDPOINT"},
		{"AEGIS_ARTIFACT_S3_BUCKET", "", "AEGIS_ARTIFACT_S3_BUCKET"},
		{"AEGIS_ARTIFACT_S3_ACCESS_KEY", "", "AEGIS_ARTIFACT_S3_ACCESS_KEY"},
		{"AEGIS_ARTIFACT_S3_SECRET_KEY", "", "AEGIS_ARTIFACT_S3_SECRET_KEY"},
	} {
		t.Run("required "+tc.key, func(t *testing.T) {
			setup(t)
			setS3ArtifactEnv(t)
			t.Setenv(tc.key, tc.value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s missing error = %v", tc.key, err)
			}
		})
	}
	// Endpoint shape: absolute http(s), no userinfo, query or fragment.
	for _, endpoint := range []string{
		"minio.internal:9000", "ftp://minio.internal", "https://user:pass@minio.internal",
		"https://minio.internal/?x=1", "https://minio.internal/#frag", "https://",
		"s3://my-bucket", "https://minio.internal/with space", "https://minio.internal/with control\x01",
	} {
		t.Run("endpoint "+endpoint, func(t *testing.T) {
			setup(t)
			setS3ArtifactEnv(t)
			t.Setenv("AEGIS_ARTIFACT_S3_ENDPOINT", endpoint)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_ARTIFACT_S3_ENDPOINT") {
				t.Fatalf("endpoint %q accepted: %v", endpoint, err)
			}
		})
	}
	// Bucket naming rules (3-63 chars, lowercase alnum/dot/hyphen, alnum ends, no
	// adjacent dots, no IPv4 form, no reserved prefix/suffix).
	validBuckets := []string{"aegis-artifacts", "abc", "a.b.c", "a1-b2-c3", strings.Repeat("a", 63)}
	for _, bucket := range validBuckets {
		t.Run("bucket valid "+bucket, func(t *testing.T) {
			setup(t)
			setS3ArtifactEnv(t)
			t.Setenv("AEGIS_ARTIFACT_S3_BUCKET", bucket)
			if _, err := Load(); err != nil {
				t.Fatalf("bucket %q rejected: %v", bucket, err)
			}
		})
	}
	for _, bucket := range []string{"ab", strings.Repeat("a", 64), "Aegis-Artifacts", "aegis_artifacts", "-aegis", "aegis-", "a..b", "192.168.1.1", "xn--bucket", "sthree-bucket", "amzn-s3-demo-bucket", "bucket-s3alias", "bucket--ol-s3"} {
		t.Run("bucket invalid "+bucket, func(t *testing.T) {
			setup(t)
			setS3ArtifactEnv(t)
			t.Setenv("AEGIS_ARTIFACT_S3_BUCKET", bucket)
			if _, err := Load(); err == nil {
				t.Fatalf("bucket %q accepted", bucket)
			}
		})
	}
	// Region, path style and TLS fallback flags use the documented shapes.
	for _, tc := range []struct{ key, value string }{
		{"AEGIS_ARTIFACT_S3_REGION", "US-EAST-1"},
		{"AEGIS_ARTIFACT_S3_REGION", "eu central 1"},
		{"AEGIS_ARTIFACT_S3_REGION", strings.Repeat("a", 65)},
		{"AEGIS_ARTIFACT_S3_PATH_STYLE", "yes"},
		{"AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY", "1"},
	} {
		t.Run("invalid "+tc.key+" "+tc.value, func(t *testing.T) {
			setup(t)
			setS3ArtifactEnv(t)
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%q accepted", tc.key, tc.value)
			}
		})
	}
	// Prefix: no traversal, no absolute form, no empty segments, bounded length.
	for _, prefix := range []string{"../escape", "/absolute", "a//b", "a/./b", "a/../b", "a\\b", strings.Repeat("p", 257), "p\x01"} {
		t.Run("prefix invalid "+prefix, func(t *testing.T) {
			setup(t)
			setS3ArtifactEnv(t)
			t.Setenv("AEGIS_ARTIFACT_S3_PREFIX", prefix)
			if _, err := Load(); err == nil {
				t.Fatalf("prefix %q accepted", prefix)
			}
		})
	}
	// S3 variables require the s3 mode: a typo in the switch must not silently
	// keep writing to the local directory.
	for _, key := range []string{"AEGIS_ARTIFACT_S3_ENDPOINT", "AEGIS_ARTIFACT_S3_BUCKET", "AEGIS_ARTIFACT_S3_ACCESS_KEY", "AEGIS_ARTIFACT_S3_SECRET_KEY", "AEGIS_ARTIFACT_S3_REGION", "AEGIS_ARTIFACT_S3_PATH_STYLE", "AEGIS_ARTIFACT_S3_PREFIX", "AEGIS_ARTIFACT_S3_INSECURE_SKIP_VERIFY"} {
		t.Run("local rejects "+key, func(t *testing.T) {
			setup(t)
			t.Setenv(key, "configured")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("%s accepted in local mode: %v", key, err)
			}
		})
	}
	// A local directory in s3 mode is rejected: the directory only belongs to the
	// local backend.
	t.Run("s3 rejects local dir", func(t *testing.T) {
		setup(t)
		setS3ArtifactEnv(t)
		t.Setenv("AEGIS_ARTIFACT_DIR", t.TempDir())
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_ARTIFACT_DIR") {
			t.Fatalf("local directory with s3 mode accepted: %v", err)
		}
	})
	// Credentials are never echoed by an error, even when another variable is the
	// failing one.
	t.Run("credentials never echoed", func(t *testing.T) {
		setup(t)
		setS3ArtifactEnv(t)
		t.Setenv("AEGIS_ARTIFACT_S3_ACCESS_KEY", "access-key-do-not-echo")
		t.Setenv("AEGIS_ARTIFACT_S3_SECRET_KEY", "secret-key-do-not-echo")
		t.Setenv("AEGIS_ARTIFACT_S3_BUCKET", "Bad_Bucket")
		_, err := Load()
		if err == nil {
			t.Fatal("invalid bucket accepted")
		}
		if strings.Contains(err.Error(), "access-key-do-not-echo") || strings.Contains(err.Error(), "secret-key-do-not-echo") {
			t.Fatalf("error echoes a credential: %v", err)
		}
	})
	// The shared outbound TLS configuration (AEGIS_TLS_CA_FILE) is built for the
	// S3 client as well: a bad bundle fails startup in s3 mode exactly like it
	// does for every other outbound client.
	t.Run("shared TLS CA", func(t *testing.T) {
		setup(t)
		setS3ArtifactEnv(t)
		ca := tlstest.NewCA(t)
		t.Setenv("AEGIS_TLS_CA_FILE", ca.File())
		c, err := Load()
		if err != nil {
			t.Fatalf("s3 config with a CA bundle rejected: %v", err)
		}
		if c.TLS.ClientConfig == nil || c.TLS.ClientConfig.RootCAs == nil {
			t.Fatalf("s3 TLS config = %+v", c.TLS)
		}
	})
	t.Run("invalid TLS CA", func(t *testing.T) {
		setup(t)
		setS3ArtifactEnv(t)
		bad := filepath.Join(t.TempDir(), "bad-ca.pem")
		if err := os.WriteFile(bad, []byte("not a pem bundle"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AEGIS_TLS_CA_FILE", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_TLS_CA_FILE") {
			t.Fatalf("invalid CA with s3 mode error = %v", err)
		}
	})
}

// TestArtifactStorageMaintenanceConfig covers the maintenance-command view
// (config.ArtifactStorage): local still requires an existing directory, s3
// returns the validated backend plus the shared TLS configuration, and the
// backend-specific refusals hold.
func TestArtifactStorageMaintenanceConfig(t *testing.T) {
	// Local: an existing directory is required, exactly like before batch 5.
	setup(t)
	local := t.TempDir()
	t.Setenv("AEGIS_ARTIFACT_DIR", local)
	t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", "7")
	storage, err := ArtifactStorage()
	if err != nil || storage.Mode != ArtifactStorageLocal || storage.LocalDir != local || storage.RetentionDays != 7 || storage.S3 != (ArtifactS3{}) {
		t.Fatalf("local ArtifactStorage = %+v err=%v", storage, err)
	}
	// Local: missing/unset directory and a regular file are refused.
	t.Setenv("AEGIS_ARTIFACT_DIR", "")
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("unset artifact dir accepted by ArtifactStorage")
	}
	t.Setenv("AEGIS_ARTIFACT_DIR", filepath.Join(t.TempDir(), "missing"))
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("missing artifact directory accepted by ArtifactStorage")
	}
	file := filepath.Join(t.TempDir(), "a-file")
	if err = os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AEGIS_ARTIFACT_DIR", file)
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("artifact dir naming a file accepted by ArtifactStorage")
	}
	// S3: no local directory needed; the validated backend and the shared TLS
	// configuration are returned (a custom CA is loaded exactly like for the
	// server, so an https endpoint with a private CA works from the CLI too).
	setup(t)
	setS3ArtifactEnv(t)
	t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", "30")
	ca := tlstest.NewCA(t)
	t.Setenv("AEGIS_TLS_CA_FILE", ca.File())
	storage, err = ArtifactStorage()
	if err != nil {
		t.Fatalf("s3 ArtifactStorage: %v", err)
	}
	if storage.Mode != ArtifactStorageS3 || storage.LocalDir != "" || storage.RetentionDays != 30 || storage.S3.Bucket != "aegis-artifacts" || storage.TLS.ClientConfig == nil {
		t.Fatalf("s3 ArtifactStorage = %+v", storage)
	}
	// S3: a local directory is rejected, and an invalid S3 variable fails.
	t.Setenv("AEGIS_ARTIFACT_DIR", t.TempDir())
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("local directory accepted with s3 maintenance config")
	}
	setup(t)
	setS3ArtifactEnv(t)
	t.Setenv("AEGIS_ARTIFACT_S3_BUCKET", "INVALID")
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("invalid s3 bucket accepted by ArtifactStorage")
	}
}

// TestBuildCacheConfig covers the batch-2 build-cache settings: the directory is// the master switch (unset disables restore/save and keeps the previous
// behavior), a configured missing directory is created 0700 and probed, a path
// that is a regular file or contains control characters fails startup without
// echoing the value, and the per-entry limits reuse the shared size/count
// parsers with their documented defaults and bounds.
func TestBuildCacheConfig(t *testing.T) {
	setup(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.BuildCacheDir != "" || c.BuildCacheMaxBytes != 1<<30 || c.BuildCacheMaxFiles != 10000 {
		t.Fatalf("build cache defaults = dir %q maxBytes %d maxFiles %d err=%v", c.BuildCacheDir, c.BuildCacheMaxBytes, c.BuildCacheMaxFiles, err)
	}

	for _, tc := range []struct{ name, dir string }{
		{"created", filepath.Join("nested", "cache")},
		{"existing", ""},
	} {
		t.Run("directory "+tc.name, func(t *testing.T) {
			setup(t)
			base := t.TempDir()
			dir := tc.dir
			if dir == "" {
				dir = base
			} else {
				dir = filepath.Join(base, dir)
			}
			t.Setenv("AEGIS_BUILD_CACHE_DIR", dir)
			c, err := Load()
			if err != nil || c.BuildCacheDir != dir {
				t.Fatalf("build cache dir = %q err=%v", c.BuildCacheDir, err)
			}
			if _, statErr := os.Stat(dir); statErr != nil {
				t.Fatalf("configured build cache dir was not created: %v", statErr)
			}
			if runtime.GOOS != "windows" {
				info, statErr := os.Stat(dir)
				if statErr != nil || info.Mode().Perm() != 0o700 {
					t.Fatalf("build cache dir mode = %v err=%v, want 0700", info.Mode().Perm(), statErr)
				}
			}
		})
	}

	t.Run("path is a file", func(t *testing.T) {
		setup(t)
		base := t.TempDir()
		file := filepath.Join(base, "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AEGIS_BUILD_CACHE_DIR", file)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "AEGIS_BUILD_CACHE_DIR") {
			t.Fatalf("build cache dir pointing at a file error = %v", err)
		}
		if strings.Contains(err.Error(), file) {
			t.Fatalf("build cache dir error echoes the configured path: %v", err)
		}
	})
	t.Run("control characters", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_BUILD_CACHE_DIR", "cache\x01dir")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AEGIS_BUILD_CACHE_DIR") {
			t.Fatalf("control-character build cache dir error = %v", err)
		}
	})

	for _, tc := range []struct {
		value   string
		want    int64
		invalid bool
	}{
		{"", 1 << 30, false},
		{"1m", 1 << 20, false},
		{"10g", 10 << 30, false},
		{"512m", 512 << 20, false},
		{"512k", 0, true},
		{"11g", 0, true},
		{"0m", 0, true},
		{"2", 0, true},
	} {
		t.Run("maxBytes="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_BUILD_CACHE_MAX_BYTES", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.BuildCacheMaxBytes != tc.want) {
				t.Fatalf("maxBytes=%d err=%v", c.BuildCacheMaxBytes, err)
			}
		})
	}
	for _, tc := range []struct {
		value   string
		want    int
		invalid bool
	}{
		{"", 10000, false},
		{"1", 1, false},
		{"100000", 100000, false},
		{"0", 0, true},
		{"100001", 0, true},
		{"ten", 0, true},
	} {
		t.Run("maxFiles="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_BUILD_CACHE_MAX_FILES", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.BuildCacheMaxFiles != tc.want) {
				t.Fatalf("maxFiles=%d err=%v", c.BuildCacheMaxFiles, err)
			}
		})
	}
}

func TestBuildContainerLimitConfig(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		invalid    bool
	}{
		{"AEGIS_BUILD_CPU", "1.5", false},
		{"AEGIS_BUILD_CPU", "0", true},
		{"AEGIS_BUILD_CPU", "65", true},
		{"AEGIS_BUILD_CPU", "two", true},
		{"AEGIS_BUILD_MEMORY", "512m", false},
		{"AEGIS_BUILD_MEMORY", "3g", false},
		{"AEGIS_BUILD_MEMORY", "0g", true},
		{"AEGIS_BUILD_MEMORY", "2gb", true},
		{"AEGIS_BUILD_MEMORY", "2048", true},
		{"AEGIS_BUILD_PIDS", "1024", false},
		{"AEGIS_BUILD_PIDS", "8", true},
		{"AEGIS_BUILD_PIDS", "40000", true},
		{"AEGIS_BUILD_IMAGE", "alpine:3.20", false},
		{"AEGIS_BUILD_IMAGE", " alpine:3.20", true},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_BUILD_SANDBOX", "container")
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); (err != nil) != tc.invalid {
				t.Fatalf("err=%v invalid=%v", err, tc.invalid)
			}
		})
	}
}

func TestAuditRetentionConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    time.Duration
		invalid bool
	}{
		{"", 0, false},
		{"0", 0, false},
		{"24h", 24 * time.Hour, false},
		{"2160h", 2160 * time.Hour, false},
		{"8760h", 8760 * time.Hour, false},
		{"23h", 0, true},
		{"8761h", 0, true},
		{"30d", 0, true},
		{"-24h", 0, true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_AUDIT_RETENTION", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.AuditRetention != tc.want) {
				t.Fatalf("retention=%v err=%v", c.AuditRetention, err)
			}
		})
	}
}

func TestMetricsAddrConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    string
		invalid bool
	}{
		{"", "", false},
		{"127.0.0.1:9090", "127.0.0.1:9090", false},
		{"localhost:0", "localhost:0", false},
		{"[::1]:9090", "[::1]:9090", false},
		{"9090", "", true},
		{"127.0.0.1", "", true},
		{"127.0.0.1:abc", "", true},
		{"127.0.0.1:70000", "", true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_METRICS_ADDR", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.MetricsAddr != tc.want) {
				t.Fatalf("metricsAddr=%q err=%v", c.MetricsAddr, err)
			}
		})
	}
}

func TestSecretKeyConfig(t *testing.T) {
	encode := func(size int) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, size)) }
	for _, tc := range []struct {
		name    string
		value   string
		wantLen int
		invalid bool
	}{
		{"unset disables secret storage", "", 0, false},
		{"valid 32-byte key", encode(32), 32, false},
		{"short key", encode(16), 0, true},
		{"long key", encode(33), 0, true},
		{"not base64", "!!!!", 0, true},
		{"base64 of non-32 bytes", base64.StdEncoding.EncodeToString([]byte("too-short")), 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_SECRET_KEY", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid {
				t.Fatalf("err=%v invalid=%v", err, tc.invalid)
			}
			if err != nil {
				if strings.Contains(err.Error(), tc.value) && tc.value != "" {
					t.Fatalf("error echoed the key: %v", err)
				}
				return
			}
			if len(c.SecretKey) != tc.wantLen {
				t.Fatalf("key length = %d, want %d", len(c.SecretKey), tc.wantLen)
			}
		})
	}
}

func TestPreviousSecretKeyConfig(t *testing.T) {
	encode := func(size int, fill byte) string {
		return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, size))
	}
	current, previous := encode(32, 1), encode(32, 2)
	for _, tc := range []struct {
		name     string
		current  string
		previous string
		wantPrev bool
		invalid  bool
	}{
		{"no keys", "", "", false, false},
		{"current only", current, "", false, false},
		{"rotation pair", current, previous, true, false},
		{"previous without current", "", previous, false, true},
		{"equal keys", current, current, false, true},
		{"previous not base64", current, "!!!!", false, true},
		{"previous of 16 bytes", current, encode(16, 3), false, true},
		{"previous of 33 bytes", current, encode(33, 3), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_SECRET_KEY", tc.current)
			t.Setenv("AEGIS_SECRET_KEY_PREVIOUS", tc.previous)
			c, err := Load()
			if (err != nil) != tc.invalid {
				t.Fatalf("err=%v invalid=%v", err, tc.invalid)
			}
			if err != nil {
				return
			}
			if got := len(c.PreviousSecretKey) == 32; got != tc.wantPrev {
				t.Fatalf("previous key set = %v, want %v", got, tc.wantPrev)
			}
		})
	}
}

func TestDeployCheckTimeoutConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    time.Duration
		invalid bool
	}{
		{"", 5 * time.Second, false},
		{"30s", 30 * time.Second, false},
		{"1m", time.Minute, false},
		{"2m", 0, true},
		{"0s", 0, true},
		{"500ms", 0, true},
		{"soon", 0, true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_DEPLOY_CHECK_TIMEOUT", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.DeployCheckTimeout != tc.want) {
				t.Fatalf("timeout=%v err=%v", c.DeployCheckTimeout, err)
			}
		})
	}
}

func TestDeployTimeoutConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    time.Duration
		invalid bool
	}{
		{"", 10 * time.Minute, false},
		{"30s", 30 * time.Second, false},
		{"1h", time.Hour, false},
		{"2h", 0, true},
		{"0s", 0, true},
		{"500ms", 0, true},
		{"soon", 0, true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_DEPLOY_TIMEOUT", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.DeployTimeout != tc.want) {
				t.Fatalf("timeout=%v err=%v", c.DeployTimeout, err)
			}
		})
	}
}

func TestDeployHealthConfig(t *testing.T) {
	for _, tc := range []struct {
		attempts  string
		interval  string
		wantCount int
		wantEvery time.Duration
		invalid   bool
	}{
		{"", "", 3, 2 * time.Second, false},
		{"0", "", 0, 2 * time.Second, false},
		{"1", "5s", 1, 5 * time.Second, false},
		{"20", "1m", 20, time.Minute, false},
		{"21", "", 0, 0, true},
		{"-1", "", 0, 0, true},
		{"many", "", 0, 0, true},
		{"3", "500ms", 0, 0, true},
		{"3", "2m", 0, 0, true},
		{"3", "soon", 0, 0, true},
	} {
		t.Run("attempts="+tc.attempts+"/interval="+tc.interval, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_DEPLOY_HEALTH_ATTEMPTS", tc.attempts)
			t.Setenv("AEGIS_DEPLOY_HEALTH_INTERVAL", tc.interval)
			c, err := Load()
			if (err != nil) != tc.invalid {
				t.Fatalf("err = %v, want invalid=%v", err, tc.invalid)
			}
			if tc.invalid {
				return
			}
			if c.DeployHealthAttempts != tc.wantCount || c.DeployHealthInterval != tc.wantEvery {
				t.Fatalf("attempts=%d interval=%v, want %d/%v", c.DeployHealthAttempts, c.DeployHealthInterval, tc.wantCount, tc.wantEvery)
			}
		})
	}
}

func TestApprovalConfig(t *testing.T) {
	t.Run("unset defaults to production", func(t *testing.T) {
		setup(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.ApprovalEnvironments, []string{"production"}) || c.ApprovalTTL != 24*time.Hour {
			t.Fatalf("approval defaults = %v ttl=%v", c.ApprovalEnvironments, c.ApprovalTTL)
		}
	})
	for _, tc := range []struct {
		name    string
		value   string
		want    []string
		invalid bool
	}{
		{"empty disables approvals", "", []string{}, false},
		{"comma only disables approvals", ",", []string{}, false},
		{"spaces and commas disable approvals", "  ,  ", []string{}, false},
		{"single staging", "staging", []string{"staging"}, false},
		{"trim and dedupe", " development , production ,production", []string{"development", "production"}, false},
		{"unknown environment", "qa", nil, true},
		{"wrong case", "Production", nil, true},
		{"one unknown among valid", "staging,qa", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid {
				t.Fatalf("environments=%v err=%v", c.ApprovalEnvironments, err)
			}
			if tc.invalid {
				return
			}
			if !slices.Equal(c.ApprovalEnvironments, tc.want) {
				t.Fatalf("environments=%v want=%v", c.ApprovalEnvironments, tc.want)
			}
			// P1-02: an explicitly set variable must never look unset. A nil
			// result makes deployments.New fall back to ["production"], so an
			// explicitly empty value must be a non-nil, zero-length slice.
			if c.ApprovalEnvironments == nil {
				t.Fatalf("explicit AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS=%q produced nil; want non-nil empty slice", tc.value)
			}
		})
	}
	for _, tc := range []struct {
		value   string
		want    time.Duration
		invalid bool
	}{
		{"", 24 * time.Hour, false},
		{"1h", time.Hour, false},
		{"168h", 168 * time.Hour, false},
		{"30m", 0, true},
		{"169h", 0, true},
		{"0s", 0, true},
		{"soon", 0, true},
	} {
		t.Run("ttl="+tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_APPROVAL_TTL", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid || (!tc.invalid && c.ApprovalTTL != tc.want) {
				t.Fatalf("ttl=%v err=%v", c.ApprovalTTL, err)
			}
		})
	}
}

func TestRequireReviewEnvironmentsConfig(t *testing.T) {
	// The review gate is opt-in: both an unset variable and an explicitly
	// empty value must leave it disabled, unlike the approval default.
	t.Run("unset disables the gate", func(t *testing.T) {
		setup(t)
		unsetEnv(t, "AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(c.RequireReviewEnvironments) != 0 {
			t.Fatalf("review environments = %v, want none", c.RequireReviewEnvironments)
		}
	})
	for _, tc := range []struct {
		name    string
		value   string
		want    []string
		invalid bool
	}{
		{"explicit empty disables the gate", "", []string{}, false},
		{"comma only disables the gate", ",", []string{}, false},
		{"spaces and commas disable the gate", "  ,  ", []string{}, false},
		{"single production", "production", []string{"production"}, false},
		{"all three", "production,staging,development", []string{"production", "staging", "development"}, false},
		{"trim and dedupe", " development , production ,production", []string{"development", "production"}, false},
		{"unknown environment", "qa", nil, true},
		{"wrong case", "Production", nil, true},
		{"one unknown among valid", "staging,qa", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS", tc.value)
			c, err := Load()
			if (err != nil) != tc.invalid {
				t.Fatalf("environments=%v err=%v", c.RequireReviewEnvironments, err)
			}
			if tc.invalid {
				return
			}
			if !slices.Equal(c.RequireReviewEnvironments, tc.want) {
				t.Fatalf("environments=%v want=%v", c.RequireReviewEnvironments, tc.want)
			}
			if c.RequireReviewEnvironments == nil {
				t.Fatalf("explicit AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS=%q produced nil; want non-nil empty slice", tc.value)
			}
		})
	}
	// The gate is independent of the approval policy: enabling one must not
	// change the other's parsed value.
	t.Run("independent of approval environments", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_DEPLOY_APPROVAL_ENVIRONMENTS", "")
		t.Setenv("AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS", "production")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(c.ApprovalEnvironments) != 0 || !slices.Equal(c.RequireReviewEnvironments, []string{"production"}) {
			t.Fatalf("approval=%v review=%v", c.ApprovalEnvironments, c.RequireReviewEnvironments)
		}
	})
}

func TestApprovalWebhookConfig(t *testing.T) {
	t.Run("https with signing secret", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_APPROVAL_WEBHOOK_URL", "https://hooks.example.com/aegis/approvals")
		t.Setenv("AEGIS_APPROVAL_WEBHOOK_SECRET", "0123456789abcdef")
		t.Setenv("AEGIS_APPROVAL_WEBHOOK_TIMEOUT", "7s")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.ApprovalWebhookURL != "https://hooks.example.com/aegis/approvals" ||
			string(c.ApprovalWebhookSecret) != "0123456789abcdef" || c.ApprovalWebhookTimeout != 7*time.Second {
			t.Fatalf("webhook config = %+v", c)
		}
	})
	t.Run("loopback http is allowed", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_APPROVAL_WEBHOOK_URL", "http://127.0.0.1:9099/hook")
		c, err := Load()
		if err != nil || c.ApprovalWebhookURL != "http://127.0.0.1:9099/hook" || c.ApprovalWebhookTimeout != 5*time.Second {
			t.Fatalf("loopback webhook = %+v err=%v", c, err)
		}
	})
	for _, tc := range []struct {
		name, url, secret, timeout string
	}{
		{"plain http remote", "http://hooks.example.com/aegis", "", ""},
		{"unsupported scheme", "ftp://hooks.example.com/aegis", "", ""},
		{"userinfo", "https://user:pass@hooks.example.com/aegis", "", ""},
		{"empty host", "https:///aegis", "", ""},
		{"fragment", "https://hooks.example.com/aegis#x", "", ""},
		{"secret without url", "", "0123456789abcdef", ""},
		{"short secret", "https://hooks.example.com/aegis", "short", ""},
		{"timeout too long", "https://hooks.example.com/aegis", "", "31s"},
		{"invalid timeout", "https://hooks.example.com/aegis", "", "soon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_APPROVAL_WEBHOOK_URL", tc.url)
			t.Setenv("AEGIS_APPROVAL_WEBHOOK_SECRET", tc.secret)
			t.Setenv("AEGIS_APPROVAL_WEBHOOK_TIMEOUT", tc.timeout)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

// TestReviewWebhookSecretConfig covers the inbound external-result signing key:
// unset keeps that endpoint closed (503) while everything else still loads; a
// configured value must be 16-256 bytes. It is independent of the outbound
// approval webhook configuration.
func TestReviewWebhookSecretConfig(t *testing.T) {
	t.Run("unset disables external results", func(t *testing.T) {
		setup(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(c.ReviewWebhookSecret) != 0 {
			t.Fatalf("review webhook secret = %q, want unset", c.ReviewWebhookSecret)
		}
	})
	t.Run("valid secret", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_REVIEW_WEBHOOK_SECRET", "0123456789abcdef")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if string(c.ReviewWebhookSecret) != "0123456789abcdef" {
			t.Fatalf("review webhook secret = %q", c.ReviewWebhookSecret)
		}
	})
	t.Run("maximum length", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_REVIEW_WEBHOOK_SECRET", strings.Repeat("k", 256))
		c, err := Load()
		if err != nil || len(c.ReviewWebhookSecret) != 256 {
			t.Fatalf("review webhook secret length = %d err=%v", len(c.ReviewWebhookSecret), err)
		}
	})
	for _, tc := range []struct{ name, secret string }{
		{"too short", "0123456789abcde"},
		{"too long", strings.Repeat("k", 257)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_REVIEW_WEBHOOK_SECRET", tc.secret)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

// TestIngestWebhookSecretConfig covers the scan/security-event signing key: it is
// independent from the review webhook secret, unset keeps the ingest endpoints
// closed (503) while everything else loads, and a configured value must be
// 16-256 bytes.
func TestIngestWebhookSecretConfig(t *testing.T) {
	t.Run("unset closes ingest", func(t *testing.T) {
		setup(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(c.IngestWebhookSecret) != 0 || len(c.ReviewWebhookSecret) != 0 {
			t.Fatalf("ingest secret = %q, review secret = %q, want both unset", c.IngestWebhookSecret, c.ReviewWebhookSecret)
		}
	})
	t.Run("valid secret", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_INGEST_WEBHOOK_SECRET", "0123456789abcdef")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if string(c.IngestWebhookSecret) != "0123456789abcdef" || len(c.ReviewWebhookSecret) != 0 {
			t.Fatalf("ingest secret = %q review secret = %q", c.IngestWebhookSecret, c.ReviewWebhookSecret)
		}
	})
	t.Run("maximum length", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_INGEST_WEBHOOK_SECRET", strings.Repeat("k", 256))
		c, err := Load()
		if err != nil || len(c.IngestWebhookSecret) != 256 {
			t.Fatalf("ingest secret length = %d err=%v", len(c.IngestWebhookSecret), err)
		}
	})
	for _, tc := range []struct{ name, secret string }{
		{"too short", "0123456789abcde"},
		{"too long", strings.Repeat("k", 257)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_INGEST_WEBHOOK_SECRET", tc.secret)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

// TestOIDCConfig covers the opt-in OIDC single sign-on configuration: unset
// issuer keeps the feature fully disabled (and any other OIDC variable then
// fails closed), while an enabled deployment gets validated URLs, scopes and
// the documented defaults.
func TestOIDCConfig(t *testing.T) {
	t.Run("unset disables the feature", func(t *testing.T) {
		setup(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.OIDC.Enabled() || c.OIDC.Issuer != "" || len(c.OIDC.Scopes) != 0 {
			t.Fatalf("disabled OIDC config = %+v", c.OIDC)
		}
	})
	t.Run("enabled defaults", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_OIDC_ISSUER", "https://idp.example.com/tenant/")
		t.Setenv("AEGIS_OIDC_CLIENT_ID", "aegisflow")
		t.Setenv("AEGIS_OIDC_REDIRECT_URL", "https://aegis.example.com/api/v1/auth/oidc/callback")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if !c.OIDC.Enabled() || c.OIDC.Issuer != "https://idp.example.com/tenant" {
			t.Fatalf("issuer = %q", c.OIDC.Issuer)
		}
		if c.OIDC.Label != "企业单点登录" || c.OIDC.AutoProvision || c.OIDC.DiscoveryTimeout != 5*time.Second {
			t.Fatalf("defaults = %+v", c.OIDC)
		}
		if !slices.Equal(c.OIDC.Scopes, []string{"openid", "profile", "email"}) {
			t.Fatalf("scopes = %v", c.OIDC.Scopes)
		}
	})
	t.Run("loopback http and explicit options", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_OIDC_ISSUER", "http://127.0.0.1:9099")
		t.Setenv("AEGIS_OIDC_CLIENT_ID", "aegisflow-e2e")
		t.Setenv("AEGIS_OIDC_CLIENT_SECRET", "test-client-secret")
		t.Setenv("AEGIS_OIDC_REDIRECT_URL", "http://localhost:5173/api/v1/auth/oidc/callback")
		t.Setenv("AEGIS_OIDC_SCOPES", "openid profile email groups")
		t.Setenv("AEGIS_OIDC_AUTO_PROVISION", "true")
		t.Setenv("AEGIS_OIDC_LABEL", "公司 SSO")
		t.Setenv("AEGIS_OIDC_DISCOVERY_TIMEOUT", "10s")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.OIDC.ClientSecret != "test-client-secret" || !c.OIDC.AutoProvision || c.OIDC.Label != "公司 SSO" || c.OIDC.DiscoveryTimeout != 10*time.Second {
			t.Fatalf("explicit options = %+v", c.OIDC)
		}
		if !slices.Contains(c.OIDC.Scopes, "groups") || len(c.OIDC.Scopes) != 4 {
			t.Fatalf("scopes = %v", c.OIDC.Scopes)
		}
	})
	t.Run("duplicate scopes are collapsed", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_OIDC_ISSUER", "https://idp.example.com")
		t.Setenv("AEGIS_OIDC_CLIENT_ID", "aegisflow")
		t.Setenv("AEGIS_OIDC_REDIRECT_URL", "https://aegis.example.com/api/v1/auth/oidc/callback")
		t.Setenv("AEGIS_OIDC_SCOPES", "openid openid profile")
		c, err := Load()
		if err != nil || !slices.Equal(c.OIDC.Scopes, []string{"openid", "profile"}) {
			t.Fatalf("scopes = %v err=%v", c.OIDC.Scopes, err)
		}
	})
	// Partial configuration without the issuer must fail closed instead of
	// silently starting a server the operator believes has SSO enabled.
	for _, tc := range []struct{ name, key, value string }{
		{"client id without issuer", "AEGIS_OIDC_CLIENT_ID", "aegisflow"},
		{"secret without issuer", "AEGIS_OIDC_CLIENT_SECRET", "secret"},
		{"redirect without issuer", "AEGIS_OIDC_REDIRECT_URL", "https://aegis.example.com/cb"},
		{"label without issuer", "AEGIS_OIDC_LABEL", "SSO"},
		{"scopes without issuer", "AEGIS_OIDC_SCOPES", "openid profile"},
		{"auto provision without issuer", "AEGIS_OIDC_AUTO_PROVISION", "true"},
		{"timeout without issuer", "AEGIS_OIDC_DISCOVERY_TIMEOUT", "5s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	// Enabled deployments with unsafe values must also fail startup.
	for _, tc := range []struct{ name, key, value string }{
		{"issuer plain http", "AEGIS_OIDC_ISSUER", "http://idp.example.com"},
		{"issuer userinfo", "AEGIS_OIDC_ISSUER", "https://user:pass@idp.example.com"},
		{"issuer fragment", "AEGIS_OIDC_ISSUER", "https://idp.example.com/#fragment"},
		{"issuer query", "AEGIS_OIDC_ISSUER", "https://idp.example.com?x=1"},
		{"issuer ftp", "AEGIS_OIDC_ISSUER", "ftp://idp.example.com"},
		{"scopes missing openid", "AEGIS_OIDC_SCOPES", "profile email"},
		{"invalid auto provision", "AEGIS_OIDC_AUTO_PROVISION", "yes"},
		{"discovery timeout too large", "AEGIS_OIDC_DISCOVERY_TIMEOUT", "31s"},
		{"client id too long", "AEGIS_OIDC_CLIENT_ID", strings.Repeat("a", 257)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_OIDC_ISSUER", "https://idp.example.com")
			t.Setenv("AEGIS_OIDC_CLIENT_ID", "aegisflow")
			t.Setenv("AEGIS_OIDC_REDIRECT_URL", "https://aegis.example.com/api/v1/auth/oidc/callback")
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	t.Run("redirect URL unsafe forms rejected", func(t *testing.T) {
		for _, redirect := range []string{
			"http://aegis.example.com/cb",
			"https://user:pass@aegis.example.com/cb",
			"https://aegis.example.com/cb#fragment",
			"https://aegis.example.com/cb?query=1",
			"relative/cb",
		} {
			setup(t)
			t.Setenv("AEGIS_OIDC_ISSUER", "https://idp.example.com")
			t.Setenv("AEGIS_OIDC_CLIENT_ID", "aegisflow")
			t.Setenv("AEGIS_OIDC_REDIRECT_URL", redirect)
			if _, err := Load(); err == nil {
				t.Fatalf("redirect %q accepted", redirect)
			}
		}
	})
}

// TestDefaultTenantSlugConfig pins the AEGIS_DEFAULT_TENANT_SLUG contract: the
// documented slug shape (1-32 lowercase letters, digits and inner hyphens) and
// the "default" fallback when the variable is unset.
func TestDefaultTenantSlugConfig(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    string
		invalid bool
	}{
		{"", "default", false},
		{"default", "default", false},
		{"acme", "acme", false},
		{"acme-corp", "acme-corp", false},
		{"a", "a", false},
		{"team-01", "team-01", false},
		{strings.Repeat("a", 32), strings.Repeat("a", 32), false},
		{"-acme", "", true},
		{"acme-", "", true},
		{"Acme", "", true},
		{"acme corp", "", true},
		{"acme_corp", "", true},
		{"中", "", true},
		{strings.Repeat("a", 33), "", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			setup(t)
			t.Setenv("AEGIS_DEFAULT_TENANT_SLUG", tc.value)
			c, err := Load()
			if tc.invalid {
				if err == nil {
					t.Fatalf("slug %q accepted", tc.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("slug %q rejected: %v", tc.value, err)
			}
			if c.DefaultTenantSlug != tc.want {
				t.Fatalf("DefaultTenantSlug = %q, want %q", c.DefaultTenantSlug, tc.want)
			}
		})
	}
}

// TestOutboundTLSDefaults pins the unconfigured behavior: system roots,
// certificate verification and TLS 1.2 as the floor, so an upgrade without any
// AEGIS_TLS_* variable changes no outbound request.
func TestOutboundTLSDefaults(t *testing.T) {
	setup(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TLS.CAFile != "" || c.TLS.InsecureSkipVerify || c.TLS.MinVersion != "1.2" {
		t.Fatalf("outbound TLS defaults = %+v", c.TLS)
	}
	if c.TLS.ClientConfig == nil {
		t.Fatal("ClientConfig is nil")
	}
	if c.TLS.ClientConfig.MinVersion != tls.VersionTLS12 || c.TLS.ClientConfig.InsecureSkipVerify || c.TLS.ClientConfig.RootCAs != nil {
		t.Fatalf("ClientConfig defaults = %+v", c.TLS.ClientConfig)
	}
}

// TestOutboundTLSCustomCA loads a real PEM CA bundle through AEGIS_TLS_CA_FILE:
// the built client config must trust it, and a bad file must fail startup.
func TestOutboundTLSCustomCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	setup(t)
	t.Setenv("AEGIS_TLS_CA_FILE", ca.File())
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TLS.CAFile != ca.File() || c.TLS.ClientConfig.RootCAs == nil {
		t.Fatalf("custom CA not applied: %+v", c.TLS)
	}
	leaf := tlstest.Leaf(t, ca.ServerCertificate(t, "idp.internal"))
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: c.TLS.ClientConfig.RootCAs, DNSName: "idp.internal"}); err != nil {
		t.Fatalf("configured CA does not verify the test certificate: %v", err)
	}
}

// TestOutboundTLSInvalidValues fails closed for every malformed AEGIS_TLS_*
// value: an unreadable/empty/non-PEM/oversized CA file, a bad boolean and an
// unsupported minimum version.
func TestOutboundTLSInvalidValues(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct{ name, key, value string }{
		{"missing CA file", "AEGIS_TLS_CA_FILE", filepath.Join(dir, "missing.pem")},
		{"empty CA file", "AEGIS_TLS_CA_FILE", write("empty.pem", "")},
		{"non-PEM CA file", "AEGIS_TLS_CA_FILE", write("garbage.pem", "not a pem bundle")},
		{"oversized CA file", "AEGIS_TLS_CA_FILE", write("oversized.pem", strings.Repeat("x", tlsutil.MaxCAFileBytes+1))},
		{"bad insecure flag", "AEGIS_TLS_INSECURE_SKIP_VERIFY", "yes"},
		{"insecure flag with spaces", "AEGIS_TLS_INSECURE_SKIP_VERIFY", " true"},
		{"unsupported min version", "AEGIS_TLS_MIN_VERSION", "1.1"},
		{"unsupported min version 1.0", "AEGIS_TLS_MIN_VERSION", "1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

// TestOutboundTLSInsecureAndMinVersion covers the explicitly enabled values on
// top of the secure defaults.
func TestOutboundTLSInsecureAndMinVersion(t *testing.T) {
	setup(t)
	t.Setenv("AEGIS_TLS_INSECURE_SKIP_VERIFY", "true")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.TLS.InsecureSkipVerify || !c.TLS.ClientConfig.InsecureSkipVerify {
		t.Fatalf("insecure flag not applied: %+v", c.TLS)
	}

	setup(t)
	t.Setenv("AEGIS_TLS_MIN_VERSION", "1.3")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TLS.MinVersion != "1.3" || c.TLS.ClientConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("min version not applied: %+v", c.TLS)
	}

	for _, value := range []string{"true", "false"} {
		setup(t)
		t.Setenv("AEGIS_TLS_INSECURE_SKIP_VERIFY", value)
		c, err := Load()
		if err != nil {
			t.Fatalf("boolean %q rejected: %v", value, err)
		}
		if c.TLS.InsecureSkipVerify != (value == "true") {
			t.Fatalf("boolean %q parsed as %v", value, c.TLS.InsecureSkipVerify)
		}
	}
}

func TestArtifactRetentionConfig(t *testing.T) {
	// Default: 0 keeps every artifact forever; the GC command refuses to run.
	setup(t)
	if c, err := Load(); err != nil || c.ArtifactRetentionDays != 0 {
		t.Fatalf("default artifact retention = %d, err=%v", c.ArtifactRetentionDays, err)
	}
	for _, value := range []string{"1", "30", "3650"} {
		setup(t)
		t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", value)
		c, err := Load()
		if err != nil {
			t.Fatalf("retention %q rejected: %v", value, err)
		}
		if got := c.ArtifactRetentionDays; got == 0 {
			t.Fatalf("retention %q parsed as %d", value, got)
		}
	}
	for _, value := range []string{"-1", "3651", "ten", "1.5", " 30"} {
		setup(t)
		t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", value)
		if _, err := Load(); err == nil {
			t.Fatalf("retention %q accepted", value)
		}
	}
	// ArtifactStorage is the maintenance-command view: it validates the same
	// variables without the server's unrelated secrets and requires the local
	// root to exist (a missing storage mount must not be mistaken for deleted
	// files). Backend-specific behaviour is covered by
	// TestArtifactStorageMaintenanceConfig.
	root := t.TempDir()
	t.Setenv("AEGIS_ARTIFACT_DIR", root)
	t.Setenv("AEGIS_ARTIFACT_RETENTION_DAYS", "7")
	storage, err := ArtifactStorage()
	if err != nil || storage.LocalDir != root || storage.RetentionDays != 7 {
		t.Fatalf("ArtifactStorage = %+v, %v", storage, err)
	}
	t.Setenv("AEGIS_ARTIFACT_DIR", "")
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("missing artifact dir accepted by ArtifactStorage")
	}
	missing := filepath.Join(t.TempDir(), "not-there")
	t.Setenv("AEGIS_ARTIFACT_DIR", missing)
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("missing artifact directory accepted by ArtifactStorage")
	}
	file := filepath.Join(t.TempDir(), "a-file")
	if err = os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AEGIS_ARTIFACT_DIR", file)
	if _, err = ArtifactStorage(); err == nil {
		t.Fatal("artifact dir naming a file accepted by ArtifactStorage")
	}
}

func TestArtifactDownloadConfig(t *testing.T) {
	// Default: the feature is off and every related variable is unused.
	setup(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ArtifactDownloadSecret) != 0 || c.PublicBaseURL != "" || c.ArtifactDownloadTTL != DefaultArtifactDownloadTTL {
		t.Fatalf("default distribution config = %+v", c)
	}
	// A complete configuration is accepted and normalizes only the trailing slash.
	setup(t)
	t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_SECRET", strings.Repeat("d", 32))
	t.Setenv("AEGIS_PUBLIC_BASE_URL", "https://aegis.example.com/")
	t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_TTL", "20m")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(c.ArtifactDownloadSecret) != strings.Repeat("d", 32) || c.PublicBaseURL != "https://aegis.example.com" || c.ArtifactDownloadTTL != 20*time.Minute {
		t.Fatalf("distribution config = %+v", c)
	}
	// A public origin or TTL without the secret is inert but accepted (the secret
	// is the master switch; compose/env files often carry the TTL by default).
	// Syntax is still validated so a typo cannot hide until enablement.
	setup(t)
	t.Setenv("AEGIS_PUBLIC_BASE_URL", "https://aegis.example.com")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ArtifactDownloadSecret) != 0 || c.PublicBaseURL != "https://aegis.example.com" || c.ArtifactDownloadTTL != DefaultArtifactDownloadTTL {
		t.Fatalf("origin without secret config = %+v", c)
	}
	setup(t)
	t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_TTL", "20m")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.ArtifactDownloadSecret) != 0 || c.ArtifactDownloadTTL != 20*time.Minute {
		t.Fatalf("TTL without secret config = %+v", c)
	}
	setup(t)
	t.Setenv("AEGIS_PUBLIC_BASE_URL", "ftp://aegis.example.com")
	if _, err := Load(); err == nil {
		t.Fatal("invalid origin accepted without secret")
	}
	setup(t)
	t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_TTL", "61m")
	if _, err := Load(); err == nil {
		t.Fatal("invalid TTL accepted without secret")
	}
	// The secret without the required origin fails closed.
	setup(t)
	t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_SECRET", strings.Repeat("s", 32))
	if _, err := Load(); err == nil {
		t.Fatal("secret without public base URL accepted")
	}
	// The secret must be 16-256 bytes and is never echoed in the error.
	for _, secret := range []string{strings.Repeat("s", 15), strings.Repeat("s", 257)} {
		setup(t)
		t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_SECRET", secret)
		t.Setenv("AEGIS_PUBLIC_BASE_URL", "https://aegis.example.com")
		_, err := Load()
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("secret length %d: err=%v", len(secret), err)
		}
	}
	// The origin must be an absolute http(s) URL without userinfo/query/fragment.
	for _, origin := range []string{
		"ftp://aegis.example.com", "aegis.example.com", "https://user:pass@aegis.example.com",
		"https://aegis.example.com/?token=1", "https://aegis.example.com/#frag",
		"//aegis.example.com", "http://", "https://aegis.example.com/with space",
	} {
		setup(t)
		t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_SECRET", strings.Repeat("s", 32))
		t.Setenv("AEGIS_PUBLIC_BASE_URL", origin)
		if _, err := Load(); err == nil {
			t.Fatalf("origin %q accepted", origin)
		}
	}
	// TTL range: 1m-60m.
	for _, value := range []string{"59s", "61m", "0s", "ten"} {
		setup(t)
		t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_SECRET", strings.Repeat("s", 32))
		t.Setenv("AEGIS_PUBLIC_BASE_URL", "https://aegis.example.com")
		t.Setenv("AEGIS_ARTIFACT_DOWNLOAD_TTL", value)
		if _, err := Load(); err == nil {
			t.Fatalf("TTL %q accepted", value)
		}
	}
}

// TestSAMLConfig pins the AEGIS_SAML_* contract (enhancement batch 8): the
// switch is the master control, enabled deployments require exactly one IdP
// metadata source, a public origin and a tenant slug, and every unsafe value
// fails startup with an error that never echoes a secret or file content.
func TestSAMLConfig(t *testing.T) {
	// enableSAML starts from a clean environment and enables the feature with
	// the minimal valid configuration; each case overrides what it exercises.
	enableSAML := func(t *testing.T) {
		t.Helper()
		setup(t)
		t.Setenv("AEGIS_SAML_ENABLED", "true")
		t.Setenv("AEGIS_PUBLIC_BASE_URL", "https://aegis.example.com")
		t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "https://idp.example.com/app/metadata")
		t.Setenv("AEGIS_SAML_TENANT_SLUG", "acme")
	}
	t.Run("unset disables the feature", func(t *testing.T) {
		setup(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.SAML.Enabled || c.SAML.ACSPath != "" || c.SAML.EntityID != "" {
			t.Fatalf("disabled SAML config = %+v", c.SAML)
		}
	})
	t.Run("enabled defaults", func(t *testing.T) {
		enableSAML(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		want := SAMLConfig{
			Enabled:        true,
			IDPMetadataURL: "https://idp.example.com/app/metadata",
			EntityID:       "https://aegis.example.com/saml/metadata",
			ACSPath:        "/saml/acs",
			TenantSlug:     "acme",
			EmailAttribute: "email",
		}
		if c.SAML != want {
			t.Fatalf("SAML config = %+v, want %+v", c.SAML, want)
		}
	})
	t.Run("metadata file and explicit options", func(t *testing.T) {
		enableSAML(t)
		t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "")
		t.Setenv("AEGIS_SAML_IDP_METADATA_FILE", "/etc/aegis/idp-metadata.xml")
		t.Setenv("AEGIS_SAML_ENTITY_ID", "urn:aegisflow:sp")
		t.Setenv("AEGIS_SAML_ACS_PATH", "/auth/saml/consume")
		t.Setenv("AEGIS_SAML_EMAIL_ATTRIBUTE", "mail")
		t.Setenv("AEGIS_SAML_SP_CERT_FILE", "/etc/aegis/sp.crt")
		t.Setenv("AEGIS_SAML_SP_KEY_FILE", "/etc/aegis/sp.key")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.SAML.IDPMetadataFile != "/etc/aegis/idp-metadata.xml" || c.SAML.IDPMetadataURL != "" ||
			c.SAML.EntityID != "urn:aegisflow:sp" || c.SAML.ACSPath != "/auth/saml/consume" ||
			c.SAML.EmailAttribute != "mail" ||
			c.SAML.SPCertFile != "/etc/aegis/sp.crt" || c.SAML.SPKeyFile != "/etc/aegis/sp.key" {
			t.Fatalf("explicit SAML config = %+v", c.SAML)
		}
	})
	t.Run("public origin with path prefix keeps its prefix", func(t *testing.T) {
		enableSAML(t)
		t.Setenv("AEGIS_PUBLIC_BASE_URL", "https://proxy.example.com/aegis/")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.PublicBaseURL != "https://proxy.example.com/aegis" || c.SAML.EntityID != "https://proxy.example.com/aegis/saml/metadata" {
			t.Fatalf("base %q entity %q", c.PublicBaseURL, c.SAML.EntityID)
		}
	})
	// Any SAML variable without the master switch fails closed instead of
	// silently starting a server whose operator believes SSO is enabled.
	for _, key := range []string{
		"AEGIS_SAML_IDP_METADATA_URL", "AEGIS_SAML_IDP_METADATA_FILE", "AEGIS_SAML_ENTITY_ID",
		"AEGIS_SAML_ACS_PATH", "AEGIS_SAML_TENANT_SLUG", "AEGIS_SAML_EMAIL_ATTRIBUTE",
		"AEGIS_SAML_SP_CERT_FILE", "AEGIS_SAML_SP_KEY_FILE",
	} {
		t.Run("partial configuration "+key, func(t *testing.T) {
			setup(t)
			t.Setenv(key, "x")
			if _, err := Load(); err == nil {
				t.Fatalf("%s accepted without AEGIS_SAML_ENABLED=true", key)
			}
		})
	}
	for _, tc := range []struct {
		name string
		set  func(*testing.T)
	}{
		{"missing metadata source", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "")
		}},
		{"metadata url and file together", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_IDP_METADATA_FILE", "/etc/aegis/idp.xml")
		}},
		{"missing public base URL", func(t *testing.T) {
			t.Setenv("AEGIS_PUBLIC_BASE_URL", "")
		}},
		{"plain http base URL", func(t *testing.T) {
			t.Setenv("AEGIS_PUBLIC_BASE_URL", "http://aegis.example.com")
		}},
		{"base URL with userinfo", func(t *testing.T) {
			t.Setenv("AEGIS_PUBLIC_BASE_URL", "https://user:pass@aegis.example.com")
		}},
		{"metadata plain http non-loopback", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "http://idp.example.com/metadata")
		}},
		{"metadata userinfo", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "https://user:pass@idp.example.com/metadata")
		}},
		{"metadata query", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "https://idp.example.com/metadata?token=1")
		}},
		{"metadata fragment", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "https://idp.example.com/metadata#frag")
		}},
		{"metadata ftp", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "ftp://idp.example.com/metadata")
		}},
		{"missing tenant slug", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_TENANT_SLUG", "")
		}},
		{"invalid tenant slug", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_TENANT_SLUG", "Acme Corp")
		}},
		{"relative ACS path", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_ACS_PATH", "saml/acs")
		}},
		{"root ACS path", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_ACS_PATH", "/")
		}},
		{"ACS path with query", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_ACS_PATH", "/saml/acs?x=1")
		}},
		{"ACS path collides with metadata", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_ACS_PATH", "/saml/metadata")
		}},
		{"ACS path under the API prefix", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_ACS_PATH", "/api/v1/saml/acs")
		}},
		{"ACS path on a reserved health probe", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_ACS_PATH", "/healthz")
		}},
		{"invalid entity ID", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_ENTITY_ID", "not a uri")
		}},
		{"certificate without key", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_SP_CERT_FILE", "/etc/aegis/sp.crt")
		}},
		{"key without certificate", func(t *testing.T) {
			t.Setenv("AEGIS_SAML_SP_KEY_FILE", "/etc/aegis/sp.key")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableSAML(t)
			tc.set(t)
			if _, err := Load(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	t.Run("loopback http endpoints are accepted for local tests", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_SAML_ENABLED", "true")
		t.Setenv("AEGIS_PUBLIC_BASE_URL", "http://127.0.0.1:8080")
		t.Setenv("AEGIS_SAML_IDP_METADATA_URL", "http://localhost:9099/metadata")
		t.Setenv("AEGIS_SAML_TENANT_SLUG", "default")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if !c.SAML.Enabled || c.SAML.EntityID != "http://127.0.0.1:8080/saml/metadata" {
			t.Fatalf("loopback SAML config = %+v", c.SAML)
		}
	})
	t.Run("invalid switch value", func(t *testing.T) {
		setup(t)
		t.Setenv("AEGIS_SAML_ENABLED", "yes")
		if _, err := Load(); err == nil {
			t.Fatal("non-boolean switch accepted")
		}
	})
}
