// Package saml implements the SAML 2.0 service-provider login flow of
// enhancement batch 8: a single configured identity provider (IdP), SP-initiated
// authentication with the HTTP-Redirect binding, one assertion-consumer service
// and mapping of the signed assertion email to an existing tenant account.
//
// The package owns the protocol (crewjam/saml) and the local account side; it
// does not depend on Gin. The HTTP layer owns cookies, redirects and the shared
// login rate limiter. There is deliberately no account auto-provisioning, no
// IdP-initiated login, no single logout and no multiple-IdP support: an
// assertion only ever authenticates an already provisioned account of the
// configured tenant, and the stored role always wins.
package saml

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
)

// DefaultStateTTL bounds how long one pending authentication request stays
// valid: the lifetime of the request-tracking cookie and of the token inside
// it. It is also the maximum time a user may spend at the IdP before the
// response is refused (restart the login).
const DefaultStateTTL = 10 * time.Minute

// MetadataPath and LoginPath are the fixed SP endpoints. ACSPath is
// configurable (AEGIS_SAML_ACS_PATH).
const (
	MetadataPath = "/saml/metadata"
	LoginPath    = "/saml/login"
)

const (
	// MaxACSBodyBytes bounds the assertion-consumer request body. A legitimate
	// SAMLResponse is well below it; a larger body is refused before the
	// library parses it.
	MaxACSBodyBytes int64 = 1 << 20
	// maxMetadataBytes bounds the fetched IdP metadata document. It is far
	// below the library's federation-sized default because this deployment
	// trusts exactly one IdP (an aggregate metadata still works: the library
	// selects the single entity that has an IDPSSODescriptor).
	maxMetadataBytes int64 = 1 << 20
	// maxRedirects bounds the metadata fetch redirect chain. Every hop must
	// stay on http(s): a redirect to another scheme is refused.
	maxRedirects = 5
	// metadataFetchTimeout bounds the startup metadata fetch.
	metadataFetchTimeout = 10 * time.Second
	// maxEntityDescriptorValidity is how long an ephemeral SP certificate is
	// valid. It only exists to keep the process running; a production
	// deployment should provide AEGIS_SAML_SP_CERT_FILE/KEY_FILE.
	ephemeralCertValidity = 365 * 24 * time.Hour
)

// ErrorCode is the fixed set of browser-facing ACS failure codes. The login
// page maps them to Chinese text; no assertion, IdP error or internal detail
// ever leaves the server.
type ErrorCode string

const (
	// CodeStateExpired means the RelayState is missing, expired or belongs to
	// another browser: the flow must be restarted from GET /saml/login.
	CodeStateExpired ErrorCode = "state_expired"
	// CodeAssertionInvalid covers every rejected assertion: signature,
	// audience, destination/recipient, time conditions, InResponseTo, replay.
	CodeAssertionInvalid ErrorCode = "assertion_invalid"
	// CodeEmailMissing means the assertion carried no usable account email.
	CodeEmailMissing ErrorCode = "email_missing"
	// CodeUserNotFound means the verified email matches no account of the
	// configured tenant.
	CodeUserNotFound ErrorCode = "user_not_found"
	// CodeUserDisabled means the linked account (or its tenant) may not sign in.
	CodeUserDisabled ErrorCode = "user_disabled"
	// CodeTenantInvalid means AEGIS_SAML_TENANT_SLUG no longer resolves to an
	// active tenant. The tenant state itself is never disclosed.
	CodeTenantInvalid ErrorCode = "tenant_invalid"
	// CodeServerError is every other failure.
	CodeServerError ErrorCode = "server_error"
)

// LoginError carries the stable browser-facing failure code together with an
// internal cause. Error() exposes only the code so a cause can be logged
// without ever reaching the browser.
type LoginError struct {
	Code  ErrorCode
	cause error
}

func (e *LoginError) Error() string { return string(e.Code) }
func (e *LoginError) Unwrap() error { return e.cause }

func fail(code ErrorCode, cause error) error { return &LoginError{Code: code, cause: cause} }

// CodeOf extracts the browser-facing code of a failed login. Unknown failures
// map to server_error so an internal error can never leak details.
func CodeOf(err error) ErrorCode {
	var loginErr *LoginError
	if errors.As(err, &loginErr) {
		return loginErr.Code
	}
	return CodeServerError
}

// ValidErrorCode reports whether code belongs to the documented failure set.
func ValidErrorCode(code ErrorCode) bool {
	switch code {
	case CodeStateExpired, CodeAssertionInvalid, CodeEmailMissing,
		CodeUserNotFound, CodeUserDisabled, CodeTenantInvalid, CodeServerError:
		return true
	}
	return false
}

// Accounts is the local account surface the flow needs; *auth.Service
// implements it. Keeping it an interface mirrors the project rule that business
// modules do not depend on the concrete transport wiring.
type Accounts interface {
	FindUserByEmail(ctx context.Context, tenantID, email string) (*auth.User, error)
	TenantBySlug(ctx context.Context, slug string) (*tenants.Tenant, error)
	LoginSAML(ctx context.Context, user auth.User, requestID string) (*auth.Tokens, error)
	RecordSAMLLoginFailure(ctx context.Context, tenantID, requestID, code string, user *auth.User) error
}

// Options is the validated deployment configuration plus test seams. Every
// field except HTTPClient/Logger/Now comes from the AEGIS_SAML_* variables that
// config.Load already validated.
type Options struct {
	// MetadataURL and MetadataFile are the two mutually exclusive IdP metadata
	// sources. New fetches/reads the document once so a broken source fails
	// startup instead of every login.
	MetadataURL  string
	MetadataFile string
	// PublicBaseURL is the absolute public origin of this deployment (no
	// trailing slash). The SP entityID defaults to it plus MetadataPath.
	PublicBaseURL string
	// EntityID is the SP entity ID.
	EntityID string
	// ACSPath is the absolute assertion-consumer path (default /saml/acs).
	ACSPath string
	// TenantSlug selects the workspace SAML users map into.
	TenantSlug string
	// EmailAttribute names the signed assertion attribute carrying the email.
	EmailAttribute string
	// SPCertFile and SPKeyFile optionally provide the SP certificate/key pair;
	// an empty pair generates a temporary self-signed pair at startup.
	SPCertFile string
	SPKeyFile  string
	// TLSConfig is the deployment-wide outbound TLS configuration
	// (AEGIS_TLS_CA_FILE / AEGIS_TLS_MIN_VERSION / explicit insecure override)
	// used for the metadata fetch. Nil keeps Go's defaults.
	TLSConfig *tls.Config
	// HTTPClient overrides the metadata HTTP client (tests).
	HTTPClient *http.Client
	// Logger receives sanitized operational logs; nil uses slog.Default().
	Logger *slog.Logger
	// StateTTL bounds one pending login request; zero uses DefaultStateTTL.
	StateTTL time.Duration
}

// Service is one configured SAML service provider. A nil *Service means SAML
// is not configured.
type Service struct {
	sp              saml.ServiceProvider
	tracker         samlsp.CookieRequestTracker
	accounts        Accounts
	tenantSlug      string
	emailAttribute  string
	entityID        string
	acsPath         string
	metadataXML     []byte
	ephemeralSPCert bool
	logger          *slog.Logger
}

// New builds the SP from the validated configuration: it loads the IdP metadata
// and the SP certificate pair once (a broken file/URL or an unusable metadata
// document refuses startup), then builds the authentication-request tracker.
// Startup does not touch the database: the tenant row is resolved on every
// login so a renamed or suspended tenant fails closed without a restart.
func New(ctx context.Context, accounts Accounts, options Options) (*Service, error) {
	if accounts == nil {
		return nil, errors.New("SAML account service is required")
	}
	if options.PublicBaseURL == "" {
		return nil, errors.New("SAML public base URL is required")
	}
	base, err := url.Parse(options.PublicBaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, errors.New("SAML public base URL must be an absolute http(s) URL")
	}
	if base.Scheme == "http" && !isLoopbackHost(base.Hostname()) {
		return nil, errors.New("SAML public base URL must use https unless the host is loopback")
	}
	if options.TenantSlug == "" || !tenants.ValidSlug(options.TenantSlug) {
		return nil, errors.New("SAML tenant slug must be a valid tenant slug")
	}
	stateTTL := options.StateTTL
	if stateTTL <= 0 {
		stateTTL = DefaultStateTTL
	}
	acsPath := options.ACSPath
	if acsPath == "" {
		acsPath = "/saml/acs"
	}
	entityID := options.EntityID
	if entityID == "" {
		entityID = strings.TrimRight(options.PublicBaseURL, "/") + MetadataPath
	}
	metadata, err := loadIDPMetadata(ctx, options)
	if err != nil {
		return nil, err
	}
	if err = validateIDPMetadata(metadata); err != nil {
		return nil, err
	}
	key, certificate, ephemeral, err := loadSPKeyPair(options, entityID)
	if err != nil {
		return nil, err
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	sp := saml.ServiceProvider{
		EntityID:    entityID,
		Key:         key,
		Certificate: certificate,
		// The SP metadata document is rendered once at startup and served for the
		// life of the process (and imported into the IdP by an operator or
		// refreshed from /saml/metadata periodically). The library default would
		// stamp validUntil = startup + 48h, so after two days of uptime the served
		// document would already be expired and a metadata-refreshing IdP would
		// reject it. The document is fixed by the configured SP key pair instead,
		// so omit the optional validity window entirely.
		MetadataOmitValidUntil: true,
		MetadataURL:            *joinBaseURL(base, MetadataPath),
		AcsURL:                 *joinBaseURL(base, acsPath),
		IDPMetadata:            metadata,
		AllowIDPInitiated:      false,
		// Only the HTTP-POST response binding is served; advertising the
		// artifact binding would promise a back-channel endpoint that does not
		// exist.
		AssertionConsumerServiceBindings: []string{saml.HTTPPostBinding},
		// A per-process replay cache refuses an assertion ID that was already
		// accepted. The request-tracking cookie plus InResponseTo already make a
		// replay fail; this is defense in depth for the IdP-initiated gap the SP
		// does not otherwise have.
		ReplayCache: samlsp.NewMemoryReplayCache(4096),
	}
	tracker := samlsp.CookieRequestTracker{
		ServiceProvider: &sp,
		NamePrefix:      "aegis_saml_",
		Codec: samlsp.DefaultTrackedRequestCodec(samlsp.Options{
			URL:                  *base,
			Key:                  key,
			TrackedRequestMaxAge: stateTTL,
		}),
		MaxAge: stateTTL,
	}
	rawMetadata, err := xml.MarshalIndent(sp.Metadata(), "", "  ")
	if err != nil {
		return nil, fmt.Errorf("render SP metadata: %w", err)
	}
	service := &Service{
		sp:              sp,
		tracker:         tracker,
		accounts:        accounts,
		tenantSlug:      options.TenantSlug,
		emailAttribute:  options.EmailAttribute,
		entityID:        entityID,
		acsPath:         acsPath,
		metadataXML:     append([]byte(xml.Header), rawMetadata...),
		ephemeralSPCert: ephemeral,
		logger:          logger,
	}
	return service, nil
}

// Metadata returns the SP metadata document served at /saml/metadata.
func (s *Service) Metadata() []byte { return s.metadataXML }

// MetadataPath returns the fixed SP metadata path.
func (s *Service) MetadataPath() string { return MetadataPath }

// LoginPath returns the fixed SP login path.
func (s *Service) LoginPath() string { return LoginPath }

// ACSPath returns the configured assertion-consumer path.
func (s *Service) ACSPath() string { return s.acsPath }

// EntityID returns the SP entity ID advertised in the metadata.
func (s *Service) EntityID() string { return s.entityID }

// ACSUrl returns the absolute assertion-consumer URL sent to the IdP.
func (s *Service) ACSUrl() string { return s.sp.AcsURL.String() }

// EphemeralSPCertificate reports whether the SP certificate pair was generated
// at startup (and therefore changes on every restart).
func (s *Service) EphemeralSPCertificate() bool { return s.ephemeralSPCert }

// BeginLogin creates a SAML AuthnRequest and returns the IdP redirect URL. The
// redirect target is validated here (only a site-relative path is accepted) and
// stored in the request-tracking cookie together with the AuthnRequest ID: the
// ACS never trusts a RelayState-supplied destination.
func (s *Service) BeginLogin(w http.ResponseWriter, r *http.Request, redirectTo string) (string, error) {
	location := s.sp.GetSSOBindingLocation(saml.HTTPRedirectBinding)
	if location == "" {
		return "", errors.New("IdP metadata has no HTTP-Redirect SingleSignOnService")
	}
	// The tracked request stores r.URL.String(); the handler accepts
	// ?redirect=<site-relative path>, which SafeRedirect has already bounded.
	// Rewrite it to the canonical value so a malformed/oversized query is never
	// persisted inside the tracking cookie.
	tracked := r.Clone(r.Context())
	trackedURL := *r.URL
	trackedURL.Path = LoginPath
	trackedURL.RawQuery = url.Values{"redirect": {SafeRedirect(redirectTo)}}.Encode()
	tracked.URL = &trackedURL
	authnRequest, err := s.sp.MakeAuthenticationRequest(location, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
	if err != nil {
		return "", err
	}
	relayState, err := s.tracker.TrackRequest(w, tracked, authnRequest.ID)
	if err != nil {
		return "", err
	}
	redirectURL, err := authnRequest.Redirect(relayState, &s.sp)
	if err != nil {
		return "", err
	}
	// saml-bindings-2.0-os §3.4.5.1 asks responses carrying SAML messages not
	// to be cached; the global middleware already sets no-store, this keeps the
	// Pragma half of the requirement.
	w.Header().Set("Pragma", "no-cache")
	return redirectURL.String(), nil
}

// Complete validates one assertion-consumer POST and issues the same session a
// password login would. requestID links the audit row to the request log.
//
// The returned error is always a *LoginError whose code may be shown to the
// browser; the cause stays in the process log. Every failure is audited with
// the fixed code only (never the assertion, email or IdP text).
func (s *Service) Complete(ctx context.Context, w http.ResponseWriter, r *http.Request, requestID string) (tokens *auth.Tokens, redirectTo string, err error) {
	var user *auth.User
	var tenantID string
	defer func() {
		if err == nil {
			return
		}
		s.recordFailure(ctx, tenantID, requestID, CodeOf(err), user)
	}()
	relayState := r.Form.Get("RelayState")
	if relayState == "" || len(relayState) > saml.MaxRelayStateLength {
		return nil, "", fail(CodeStateExpired, errors.New("SAML RelayState is missing or too long"))
	}
	// The request ID must belong to a login flow this browser started: the
	// tracking cookie is the only source of accepted InResponseTo values, which
	// is what makes an unsolicited (IdP-initiated) response fail.
	trackedRequest, err := s.tracker.GetTrackedRequest(r, relayState)
	if err != nil {
		return nil, "", fail(CodeStateExpired, fmt.Errorf("SAML login state unavailable: %w", err))
	}
	possibleRequestIDs := make([]string, 0, 1)
	for _, tracked := range s.tracker.GetTrackedRequests(r) {
		if tracked.SAMLRequestID != "" {
			possibleRequestIDs = append(possibleRequestIDs, tracked.SAMLRequestID)
		}
	}
	assertion, parseErr := s.sp.ParseResponse(r, possibleRequestIDs)
	// The state is single-use on every path after the validation attempt: the
	// browser must restart the login to retry, and a replayed assertion has no
	// accepted InResponseTo left.
	if stopErr := s.tracker.StopTrackingRequest(w, r, relayState); stopErr != nil {
		s.logger.WarnContext(ctx, "SAML request tracker cookie could not be cleared", "requestId", requestID)
	}
	if parseErr != nil {
		// Log only a fixed failure category derived from the library's sentinel
		// errors: the raw PrivateErr is diagnostic but some parse errors embed
		// fragments of the posted XML (base64/XML decode failures), which must not
		// reach the logs. Operators still get the failed check without the
		// document.
		s.logger.WarnContext(ctx, "SAML assertion rejected", "requestId", requestID, "category", validationCategory(parseErr))
		return nil, "", fail(CodeAssertionInvalid, parseErr)
	}
	redirectTo = redirectFromTrackedURI(trackedRequest.URI)
	tenant, err := s.accounts.TenantBySlug(ctx, s.tenantSlug)
	if err != nil {
		if errors.Is(err, tenants.ErrNotFound) || errors.Is(err, tenants.ErrInvalidSlug) {
			return nil, "", fail(CodeTenantInvalid, fmt.Errorf("SAML tenant %q is unavailable: %w", s.tenantSlug, err))
		}
		return nil, "", fail(CodeServerError, fmt.Errorf("resolve SAML tenant: %w", err))
	}
	tenantID = tenant.ID
	if tenant.Status != tenants.StatusActive {
		return nil, "", fail(CodeTenantInvalid, errors.New("SAML tenant is not active"))
	}
	email, extractErr := ExtractEmail(assertion, s.emailAttribute)
	if extractErr != nil {
		return nil, "", fail(CodeEmailMissing, extractErr)
	}
	normalizedEmail, err := auth.NormalizeEmail(email)
	if err != nil {
		return nil, "", fail(CodeEmailMissing, err)
	}
	user, err = s.accounts.FindUserByEmail(ctx, tenant.ID, normalizedEmail)
	if err != nil {
		if errors.Is(err, auth.ErrNotFound) {
			return nil, "", fail(CodeUserNotFound, errors.New("no local account is linked to the SAML email"))
		}
		return nil, "", fail(CodeServerError, fmt.Errorf("find SAML account: %w", err))
	}
	if user.Disabled {
		return nil, "", fail(CodeUserDisabled, errors.New("linked account is disabled"))
	}
	tokens, err = s.accounts.LoginSAML(ctx, *user, requestID)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrAccountDisabled):
			return nil, "", fail(CodeUserDisabled, err)
		case errors.Is(err, auth.ErrUnauthorized), errors.Is(err, auth.ErrNotFound):
			// The account or its tenant changed between resolution and session
			// creation; restart the login rather than disclose which.
			return nil, "", fail(CodeUserNotFound, err)
		default:
			return nil, "", fail(CodeServerError, err)
		}
	}
	return tokens, redirectTo, nil
}

// validationCategory maps a library validation error to a fixed,
// low-cardinality operator category. The library's InvalidResponseError hides
// the cause in PrivateErr; that cause is useful for diagnostics but some
// parse/decode errors embed fragments of the posted XML, so only the matched
// category is logged (never the raw error text).
func validationCategory(err error) string {
	var invalid *saml.InvalidResponseError
	if errors.As(err, &invalid) && invalid.PrivateErr != nil {
		err = invalid.PrivateErr
	}
	var badStatus saml.ErrBadStatus
	switch {
	case errors.As(err, &badStatus):
		return "status_not_success"
	case errors.Is(err, saml.ErrAssertionReplayed):
		return "assertion_replayed"
	case errors.Is(err, saml.ErrRequestIDMismatch):
		return "request_id_mismatch"
	case errors.Is(err, saml.ErrInvalidSignature):
		return "signature_invalid"
	case errors.Is(err, saml.ErrUntrustedCertificate), errors.Is(err, saml.ErrInvalidCertificate):
		return "certificate_untrusted"
	case errors.Is(err, saml.ErrCertificateNotValidNow):
		return "certificate_expired"
	case errors.Is(err, saml.ErrAudienceMismatch):
		return "audience_mismatch"
	case errors.Is(err, saml.ErrDestinationMismatch):
		return "destination_mismatch"
	case errors.Is(err, saml.ErrIssuerMismatch):
		return "issuer_mismatch"
	case errors.Is(err, saml.ErrExpired):
		return "expired"
	case errors.Is(err, saml.ErrNotYetValid):
		return "not_yet_valid"
	case errors.Is(err, saml.ErrDecryptionFailed):
		return "decryption_failed"
	case errors.Is(err, saml.ErrMalformedMessage), errors.Is(err, saml.ErrMissingElement):
		return "malformed_message"
	case errors.Is(err, saml.ErrRelayStateTooLong):
		return "relay_state_too_long"
	case errors.Is(err, saml.ErrUnsupported):
		return "unsupported"
	default:
		return "unclassified"
	}
}

// recordFailure writes the audited failure row with a detached, bounded context
// so a cancelled browser request still leaves evidence. Only the fixed code is
// stored; the cause stays in the process logs.
func (s *Service) recordFailure(ctx context.Context, tenantID, requestID string, code ErrorCode, user *auth.User) {
	if !ValidErrorCode(code) {
		code = CodeServerError
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := s.accounts.RecordSAMLLoginFailure(auditCtx, tenantID, requestID, string(code), user); err != nil {
		s.logger.ErrorContext(auditCtx, "SAML login failure audit unavailable", "requestId", requestID, "code", string(code), "error", err)
	}
}

// ExtractEmail returns the account email carried by a verified assertion. The
// configured attribute is matched by its exact Name (SAML core §2.7.3.1
// forbids identifying an attribute by FriendlyName); when it is absent the
// Subject NameID is used if it is a valid email address. The caller still
// normalizes/validates the result, so a non-address attribute value is refused
// as email_missing instead of being trusted.
func ExtractEmail(assertion *saml.Assertion, attributeName string) (string, error) {
	if assertion == nil {
		return "", errors.New("assertion is nil")
	}
	for _, statement := range assertion.AttributeStatements {
		for _, attribute := range statement.Attributes {
			if attribute.Name != attributeName {
				continue
			}
			for _, value := range attribute.Values {
				if email := strings.TrimSpace(value.Value); email != "" {
					return email, nil
				}
			}
		}
	}
	// Fallback: an IdP may deliver the email as the NameID (emailAddress
	// format) instead of an attribute.
	if assertion.Subject != nil && assertion.Subject.NameID != nil {
		nameID := strings.TrimSpace(assertion.Subject.NameID.Value)
		if strings.Contains(nameID, "@") {
			return nameID, nil
		}
	}
	return "", fmt.Errorf("assertion carries no %q attribute and no email NameID", attributeName)
}

// SafeRedirect accepts only a same-origin relative path. Everything else falls
// back to "/": absolute URLs, scheme-relative "//host" forms, backslashes
// (browsers resolve "/\host" like "//host"), control characters, encoded
// scheme-relative paths and malformed values.
func SafeRedirect(raw string) string {
	if raw == "" || len(raw) > 2048 || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "/"
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "\\") {
		return "/"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil || !strings.HasPrefix(parsed.Path, "/") {
		return "/"
	}
	decoded, err := url.PathUnescape(parsed.Path)
	if err != nil || strings.HasPrefix(decoded, "//") || strings.Contains(decoded, "\\") {
		return "/"
	}
	return raw
}

// redirectFromTrackedURI extracts the validated post-login path from the
// tracked login URL. The value was validated by SafeRedirect at start time and
// is re-sanitized defensively here.
func redirectFromTrackedURI(uri string) string {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "/"
	}
	return SafeRedirect(parsed.Query().Get("redirect"))
}

// joinBaseURL appends an absolute request path to the public base origin,
// keeping any reverse-proxy path prefix of the origin.
func joinBaseURL(base *url.URL, requestPath string) *url.URL {
	joined := *base
	joined.Path = strings.TrimRight(base.Path, "/") + requestPath
	joined.RawQuery = ""
	joined.Fragment = ""
	return &joined
}

// isLoopbackHost reports whether host is a literal loopback address or the
// localhost name. Plain HTTP is accepted only for such a host (local tests);
// production must use HTTPS so the signed assertion and the session cookie are
// never carried in the clear.
func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateMetadataFetchURL applies one policy to the configured IdP metadata URL
// and to every redirect hop: http(s) only, and plain http only for a loopback
// host. Reusing the initial policy on each hop prevents an https metadata URL
// from being downgraded (or redirected into an arbitrary plain-HTTP host) by the
// remote server.
func validateMetadataFetchURL(parsed *url.URL) error {
	if parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("SAML metadata URL must be an absolute http(s) URL")
	}
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return errors.New("SAML metadata URL must use https unless the host is loopback")
	}
	return nil
}

// loadIDPMetadata reads the configured metadata source once. Only an http(s)
// URL is accepted and every redirect hop is checked the same way; the document
// size is bounded.
func loadIDPMetadata(ctx context.Context, options Options) (*saml.EntityDescriptor, error) {
	var raw []byte
	switch {
	case options.MetadataURL != "" && options.MetadataFile != "":
		return nil, errors.New("SAML metadata URL and file are mutually exclusive")
	case options.MetadataURL != "":
		parsed, err := url.Parse(options.MetadataURL)
		if err != nil {
			return nil, errors.New("SAML metadata URL must be an absolute http(s) URL")
		}
		if err = validateMetadataFetchURL(parsed); err != nil {
			return nil, err
		}
		client := options.HTTPClient
		if client == nil {
			client = &http.Client{
				Timeout: metadataFetchTimeout,
				Transport: &http.Transport{
					Proxy:           http.ProxyFromEnvironment,
					TLSClientConfig: options.TLSConfig,
				},
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					if len(via) >= maxRedirects {
						return errors.New("too many metadata redirects")
					}
					return validateMetadataFetchURL(req.URL)
				},
			}
		}
		fetchCtx, cancel := context.WithTimeout(ctx, metadataFetchTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, parsed.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("SAML metadata request: %w", err)
		}
		response, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("SAML metadata fetch failed: %w", err)
		}
		defer response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode > 299 {
			return nil, fmt.Errorf("SAML metadata fetch failed: HTTP %d", response.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(response.Body, maxMetadataBytes+1))
		if err != nil {
			return nil, fmt.Errorf("SAML metadata fetch failed: %w", err)
		}
		if int64(len(raw)) > maxMetadataBytes {
			return nil, fmt.Errorf("SAML metadata is larger than %d bytes", maxMetadataBytes)
		}
	case options.MetadataFile != "":
		info, err := os.Stat(options.MetadataFile)
		if err != nil || info.IsDir() {
			return nil, errors.New("AEGIS_SAML_IDP_METADATA_FILE must name a readable file")
		}
		if info.Size() > maxMetadataBytes {
			return nil, fmt.Errorf("SAML metadata is larger than %d bytes", maxMetadataBytes)
		}
		raw, err = os.ReadFile(options.MetadataFile)
		if err != nil {
			return nil, errors.New("AEGIS_SAML_IDP_METADATA_FILE must name a readable file")
		}
	default:
		return nil, errors.New("SAML metadata URL or file is required")
	}
	metadata, err := samlsp.ParseMetadata(raw)
	if err != nil {
		return nil, fmt.Errorf("SAML metadata is invalid: %w", err)
	}
	return metadata, nil
}

// validateIDPMetadata refuses a metadata document this deployment cannot use:
// exactly one IdP entity with an entity ID, an HTTP-Redirect SingleSignOnService
// (the SP only redirects the browser) and at least one signing certificate.
func validateIDPMetadata(metadata *saml.EntityDescriptor) error {
	if metadata == nil {
		return errors.New("SAML metadata is empty")
	}
	if metadata.EntityID == "" {
		return errors.New("SAML metadata has no entity ID")
	}
	redirectLocation := ""
	hasSigningCertificate := false
	for _, descriptor := range metadata.IDPSSODescriptors {
		for _, service := range descriptor.SingleSignOnServices {
			if service.Binding == saml.HTTPRedirectBinding && redirectLocation == "" {
				redirectLocation = service.Location
			}
		}
		for _, keyDescriptor := range descriptor.KeyDescriptors {
			if keyDescriptor.Use != "" && keyDescriptor.Use != "signing" {
				continue
			}
			for _, certificate := range keyDescriptor.KeyInfo.X509Data.X509Certificates {
				data := strings.TrimSpace(certificate.Data)
				if data == "" {
					continue
				}
				raw, err := base64.StdEncoding.DecodeString(data)
				if err != nil {
					continue
				}
				parsed, err := x509.ParseCertificate(raw)
				if err == nil && parsed.PublicKey != nil {
					hasSigningCertificate = true
				}
			}
		}
	}
	if redirectLocation == "" {
		return errors.New("SAML metadata has no HTTP-Redirect SingleSignOnService")
	}
	parsed, err := url.Parse(redirectLocation)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("SAML metadata SingleSignOnService location must be an absolute http(s) URL")
	}
	// The browser is redirected to this location with the AuthnRequest; plain
	// HTTP would expose the request and the tracking cookie on the network, so
	// apply the same non-loopback HTTPS rule as the metadata URL itself.
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return errors.New("SAML metadata SingleSignOnService location must use https unless the host is loopback")
	}
	if !hasSigningCertificate {
		return errors.New("SAML metadata has no usable signing certificate")
	}
	return nil
}

// loadSPKeyPair loads AEGIS_SAML_SP_CERT_FILE/AEGIS_SAML_SP_KEY_FILE or
// generates a temporary self-signed pair. The generated pair is reported so the
// entrypoint can warn that the SP metadata changes on restart.
func loadSPKeyPair(options Options, entityID string) (crypto.Signer, *x509.Certificate, bool, error) {
	if options.SPCertFile == "" && options.SPKeyFile == "" {
		key, certificate, err := generateSPKeyPair(entityID, time.Now())
		if err != nil {
			return nil, nil, false, err
		}
		return key, certificate, true, nil
	}
	if options.SPCertFile == "" || options.SPKeyFile == "" {
		return nil, nil, false, errors.New("SAML SP certificate and key must be configured together")
	}
	certPEM, err := os.ReadFile(options.SPCertFile)
	if err != nil {
		return nil, nil, false, errors.New("AEGIS_SAML_SP_CERT_FILE must name a readable PEM file")
	}
	keyPEM, err := os.ReadFile(options.SPKeyFile)
	if err != nil {
		return nil, nil, false, errors.New("AEGIS_SAML_SP_KEY_FILE must name a readable PEM file")
	}
	certificateBlock, _ := pem.Decode(certPEM)
	if certificateBlock == nil || certificateBlock.Type != "CERTIFICATE" {
		return nil, nil, false, errors.New("AEGIS_SAML_SP_CERT_FILE must contain a PEM certificate")
	}
	certificate, err := x509.ParseCertificate(certificateBlock.Bytes)
	if err != nil {
		return nil, nil, false, errors.New("AEGIS_SAML_SP_CERT_FILE contains an invalid certificate")
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, false, errors.New("AEGIS_SAML_SP_KEY_FILE must contain a PEM private key")
	}
	key, err := parsePrivateKey(keyBlock)
	if err != nil {
		return nil, nil, false, errors.New("AEGIS_SAML_SP_KEY_FILE contains an unsupported private key")
	}
	if !publicKeysEqual(certificate.PublicKey, key.Public()) {
		return nil, nil, false, errors.New("SAML SP certificate and private key do not match")
	}
	now := time.Now()
	if now.Before(certificate.NotBefore) || now.After(certificate.NotAfter) {
		return nil, nil, false, errors.New("SAML SP certificate is not valid at startup")
	}
	return key, certificate, false, nil
}

// parsePrivateKey accepts the PKCS#1, PKCS#8 and SEC 1 PEM encodings produced
// by common certificate tools.
func parsePrivateKey(block *pem.Block) (crypto.Signer, error) {
	switch block.Type {
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		return x509.ParseECPrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		signer, ok := parsed.(crypto.Signer)
		if !ok {
			return nil, errors.New("unsupported private key type")
		}
		return signer, nil
	default:
		return nil, fmt.Errorf("unsupported private key PEM type %q", block.Type)
	}
}

// publicKeysEqual compares the certificate and private key public parts.
func publicKeysEqual(a, b crypto.PublicKey) bool {
	type equaler interface{ Equal(crypto.PublicKey) bool }
	if first, ok := a.(equaler); ok {
		return first.Equal(b)
	}
	return false
}

// generateSPKeyPair creates the temporary self-signed RSA key pair used when no
// certificate files are configured. RSA stays the interoperable choice for XML
// encryption (some IdPs encrypt assertions to the SP certificate).
func generateSPKeyPair(entityID string, now time.Time) (*rsa.PrivateKey, *x509.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Errorf("generate SAML SP key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("generate SAML SP certificate serial: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "AegisFlow SAML SP", Organization: []string{"AegisFlow"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(ephemeralCertValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		BasicConstraintsValid: true,
	}
	if parsed, parseErr := url.Parse(entityID); parseErr == nil && parsed.Host != "" {
		template.Subject.CommonName = parsed.Hostname()
		template.DNSNames = []string{parsed.Hostname()}
	}
	rawCertificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("generate SAML SP certificate: %w", err)
	}
	certificate, err := x509.ParseCertificate(rawCertificate)
	if err != nil {
		return nil, nil, fmt.Errorf("parse generated SAML SP certificate: %w", err)
	}
	return key, certificate, nil
}
