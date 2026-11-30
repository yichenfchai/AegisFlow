package saml

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	csaml "github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
)

// stubAccounts satisfies Accounts without touching a database. The SAML
// service constructor never calls it; the login tests of internal/httpapi use
// the real auth service.
type stubAccounts struct{}

func (stubAccounts) FindUserByEmail(context.Context, string, string) (*auth.User, error) {
	return nil, auth.ErrNotFound
}
func (stubAccounts) TenantBySlug(context.Context, string) (*tenants.Tenant, error) {
	return nil, tenants.ErrNotFound
}
func (stubAccounts) LoginSAML(context.Context, auth.User, string) (*auth.Tokens, error) {
	return nil, auth.ErrUnauthorized
}
func (stubAccounts) RecordSAMLLoginFailure(context.Context, string, string, string, *auth.User) error {
	return nil
}

// testIDPKeyPair returns a self-signed IdP signing pair valid around now.
func testIDPKeyPair(t *testing.T) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "AegisFlow Test IdP"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return key, certificate
}

// testIDPMetadata builds a real IdP metadata document through the library's
// IdentityProvider so the SP parses exactly what an IdP would publish.
func testIDPMetadata(t *testing.T, ssoBinding string) []byte {
	t.Helper()
	key, certificate := testIDPKeyPair(t)
	idp := &csaml.IdentityProvider{
		Key:         key,
		Certificate: certificate,
		MetadataURL: url.URL{Scheme: "http", Host: "127.0.0.1:9099", Path: "/metadata"},
		SSOURL:      url.URL{Scheme: "http", Host: "127.0.0.1:9099", Path: "/sso"},
	}
	recorder := httptest.NewRecorder()
	idp.ServeMetadata(recorder, httptest.NewRequest(http.MethodGet, "/metadata", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("test IdP metadata status = %d", recorder.Code)
	}
	raw := recorder.Body.Bytes()
	if ssoBinding == "" || ssoBinding == csaml.HTTPRedirectBinding {
		return raw
	}
	// The library always advertises both bindings; rewrite the redirect one to
	// the requested binding for the negative validation cases.
	return []byte(strings.ReplaceAll(string(raw), csaml.HTTPRedirectBinding, ssoBinding))
}

func baseServiceOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		PublicBaseURL:  "https://aegis.example.com",
		ACSPath:        "/saml/acs",
		TenantSlug:     "acme",
		EmailAttribute: "email",
	}
}

func newTestService(t *testing.T, options Options) *Service {
	t.Helper()
	service, err := New(context.Background(), stubAccounts{}, options)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestNewBuildsUsableMetadata(t *testing.T) {
	metadataFile := filepath.Join(t.TempDir(), "idp.xml")
	if err := os.WriteFile(metadataFile, testIDPMetadata(t, ""), 0o600); err != nil {
		t.Fatal(err)
	}
	options := baseServiceOptions(t)
	options.MetadataFile = metadataFile
	options.EntityID = "https://aegis.example.com/saml/metadata"
	service := newTestService(t, options)

	if service.ACSPath() != "/saml/acs" || service.EntityID() != options.EntityID {
		t.Fatalf("paths = %q %q", service.ACSPath(), service.EntityID())
	}
	if !service.EphemeralSPCertificate() {
		t.Fatal("expected an ephemeral SP certificate without configured files")
	}
	document := string(service.Metadata())
	for _, want := range []string{
		`entityID="https://aegis.example.com/saml/metadata"`,
		`Location="https://aegis.example.com/saml/acs"`,
		csaml.HTTPPostBinding,
		"X509Certificate",
	} {
		if !strings.Contains(document, want) {
			t.Fatalf("SP metadata misses %q: %s", want, document)
		}
	}
	// The metadata must be stable for the life of the process: it is rendered
	// once at construction.
	if string(service.Metadata()) != document {
		t.Fatal("SP metadata changed between reads")
	}
	// No validUntil window: the document is fixed at startup and served for as
	// long as the process runs, so a startup-relative expiry (the library default
	// is startup+48h) would make long-running deployments serve expired metadata.
	if strings.Contains(document, "validUntil") {
		t.Fatalf("SP metadata carries a validUntil that expires while the process runs: %s", document)
	}
	// The service never advertises a single-logout endpoint it does not serve.
	if strings.Contains(document, "SingleLogoutService") {
		t.Fatalf("SP metadata advertises SLO: %s", document)
	}
}

func TestNewFetchesMetadataOverHTTP(t *testing.T) {
	metadata := testIDPMetadata(t, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/samlmetadata+xml")
		_, _ = w.Write(metadata)
	}))
	defer server.Close()
	options := baseServiceOptions(t)
	// Plain HTTP is only accepted for a loopback host; httptest is loopback.
	options.MetadataURL = server.URL + "/metadata"
	options.EntityID = "https://aegis.example.com/saml/metadata"
	newTestService(t, options)
}

func TestNewMetadataFailuresFailStartup(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"non-2xx status", "/missing"},
		{"redirect to a non-http(s) scheme", "/redirect-ftp"},
		{"redirect to plain http on a non-loopback host", "/redirect-internal-http"},
		{"invalid metadata document", "/invalid"},
		{"empty metadata", "/empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/redirect-ftp":
					http.Redirect(w, r, "ftp://example.com/metadata", http.StatusFound)
				case "/redirect-internal-http":
					// The initial fetch is https in production; a redirect must
					// not downgrade it to plain HTTP on an arbitrary host.
					http.Redirect(w, r, "http://idp.example.com/metadata", http.StatusFound)
				case "/invalid":
					_, _ = w.Write([]byte("not xml"))
				case "/empty":
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			options := baseServiceOptions(t)
			options.MetadataURL = server.URL + tc.url
			if _, err := New(context.Background(), stubAccounts{}, options); err == nil {
				t.Fatal("metadata failure accepted at startup")
			}
		})
	}
	// A file that does not exist must fail startup too.
	options := baseServiceOptions(t)
	options.MetadataFile = filepath.Join(t.TempDir(), "missing.xml")
	if _, err := New(context.Background(), stubAccounts{}, options); err == nil {
		t.Fatal("missing metadata file accepted")
	}
}

func TestValidateIDPMetadataRejectsUnusableDocuments(t *testing.T) {
	redirect := testIDPMetadata(t, "")
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "no entity id",
			raw: `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata">
				<IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"/></EntityDescriptor>`,
		},
		{
			name: "no IDP descriptor",
			raw:  `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example.com"/>`,
		},
		{
			name: "no redirect binding",
			raw:  strings.ReplaceAll(string(redirect), csaml.HTTPRedirectBinding, csaml.HTTPPostBinding),
		},
		{
			name: "no signing certificate",
			raw: strings.NewReplacer(
				"<KeyDescriptor", "<IgnoredKeyDescriptor",
				"</KeyDescriptor>", "</IgnoredKeyDescriptor>",
			).Replace(string(redirect)),
		},
		{
			name: "plain http non-loopback SSO location",
			raw:  strings.ReplaceAll(string(redirect), "http://127.0.0.1:9099", "http://idp.example.com"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata, err := samlsp.ParseMetadata([]byte(tc.raw))
			if err != nil {
				// Some malformed documents are already refused by the parser;
				// that is an acceptable startup failure as well.
				return
			}
			if err := validateIDPMetadata(metadata); err == nil {
				t.Fatal("unusable metadata accepted")
			}
		})
	}
}

func TestValidationCategoryIsFixedAndDoesNotLeakDetails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"invalid signature", fmt.Errorf("validate: %w", csaml.ErrInvalidSignature), "signature_invalid"},
		{"expired assertion", &csaml.InvalidResponseError{PrivateErr: fmt.Errorf("assertion: %w", csaml.ErrExpired)}, "expired"},
		{"inresponse to mismatch", csaml.ErrRequestIDMismatch, "request_id_mismatch"},
		{"replayed assertion", csaml.ErrAssertionReplayed, "assertion_replayed"},
		{"non-success status", csaml.ErrBadStatus{Status: "urn:oasis:names:tc:SAML:2.0:status:Requester"}, "status_not_success"},
		{"unclassified failure", errors.New("Authentication failed"), "unclassified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validationCategory(tc.err); got != tc.want {
				t.Fatalf("validationCategory(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
	// Some library parse errors embed fragments of the posted XML in PrivateErr;
	// only a fixed category may be derived from them.
	raw := `invalid xml: <samlp:Response ID="secret-assertion-id">assertion data</samlp:Response>`
	category := validationCategory(&csaml.InvalidResponseError{PrivateErr: errors.New(raw)})
	if category != "unclassified" {
		t.Fatalf("validationCategory(malformed) = %q", category)
	}
	if strings.Contains(category, "<") || strings.Contains(category, "assertion data") {
		t.Fatalf("validation category leaks library details: %q", category)
	}
}

func TestSPCertificateFiles(t *testing.T) {
	metadataFile := filepath.Join(t.TempDir(), "idp.xml")
	if err := os.WriteFile(metadataFile, testIDPMetadata(t, ""), 0o600); err != nil {
		t.Fatal(err)
	}
	key, certificate, err := generateSPKeyPair("https://aegis.example.com/saml/metadata", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	dir := t.TempDir()
	certFile := filepath.Join(dir, "sp.crt")
	keyFile := filepath.Join(dir, "sp.key")
	if err = os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	options := baseServiceOptions(t)
	options.MetadataFile = metadataFile
	options.SPCertFile = certFile
	options.SPKeyFile = keyFile
	service := newTestService(t, options)
	if service.EphemeralSPCertificate() {
		t.Fatal("configured SP certificate reported as ephemeral")
	}
	if !strings.Contains(string(service.Metadata()), "X509Certificate") {
		t.Fatal("SP metadata misses the configured certificate")
	}

	// A mismatched key is refused instead of serving metadata the IdP cannot
	// use.
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(otherKey)}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = New(context.Background(), stubAccounts{}, options); err == nil {
		t.Fatal("mismatched SP certificate/key accepted")
	}
	// A missing file is refused.
	options.SPKeyFile = filepath.Join(dir, "missing.key")
	if _, err = New(context.Background(), stubAccounts{}, options); err == nil {
		t.Fatal("missing SP key accepted")
	}
}

func TestSafeRedirect(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", "/"},
		{"/", "/"},
		{"/builds", "/builds"},
		{"/builds?tab=logs", "/builds?tab=logs"},
		{"https://evil.example/steal", "/"},
		{"//evil.example/steal", "/"},
		{"/\\evil.example", "/"},
		{"/%2F%2Fevil.example", "/"},
		{"javascript:alert(1)", "/"},
		{"builds", "/"},
		{"/builds\n/evil", "/"},
		{"/" + strings.Repeat("a", 2048), "/"},
	} {
		if got := SafeRedirect(tc.raw); got != tc.want {
			t.Fatalf("SafeRedirect(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestRedirectFromTrackedURI(t *testing.T) {
	for _, tc := range []struct{ uri, want string }{
		{"/saml/login?redirect=%2Fbuilds", "/builds"},
		{"/saml/login?redirect=%2Fbuilds%3Ftab%3Dlogs", "/builds?tab=logs"},
		{"/saml/login", "/"},
		{"/saml/login?redirect=https%3A%2F%2Fevil.example", "/"},
		{"not a url", "/"},
	} {
		if got := redirectFromTrackedURI(tc.uri); got != tc.want {
			t.Fatalf("redirectFromTrackedURI(%q) = %q, want %q", tc.uri, got, tc.want)
		}
	}
}

func TestExtractEmail(t *testing.T) {
	assertionWith := func(attributes []csaml.Attribute, nameID string) *csaml.Assertion {
		assertion := &csaml.Assertion{}
		if len(attributes) > 0 {
			assertion.AttributeStatements = []csaml.AttributeStatement{{Attributes: attributes}}
		}
		if nameID != "" {
			assertion.Subject = &csaml.Subject{NameID: &csaml.NameID{Value: nameID}}
		}
		return assertion
	}
	emailAttribute := func(name, value string) csaml.Attribute {
		return csaml.Attribute{Name: name, Values: []csaml.AttributeValue{{Type: "xs:string", Value: value}}}
	}
	cases := []struct {
		name       string
		assertion  *csaml.Assertion
		attribute  string
		wantEmail  string
		wantFailed bool
	}{
		{"configured attribute", assertionWith([]csaml.Attribute{emailAttribute("email", " User@Example.com ")}, ""), "email", "User@Example.com", false},
		{"friendly name is not the identity", assertionWith([]csaml.Attribute{{FriendlyName: "email", Name: "urn:oid:1", Values: []csaml.AttributeValue{{Value: "oops@example.com"}}}}, ""), "email", "", true},
		{"multiple attributes", assertionWith([]csaml.Attribute{emailAttribute("mail", "other@example.com"), emailAttribute("email", "win@example.com")}, ""), "email", "win@example.com", false},
		{"NameID fallback", assertionWith(nil, "nameid@example.com"), "email", "nameid@example.com", false},
		{"NameID not an email", assertionWith(nil, "some-opaque-id"), "email", "", true},
		{"empty attribute value falls back", assertionWith([]csaml.Attribute{emailAttribute("email", "  ")}, "fallback@example.com"), "email", "fallback@example.com", false},
		{"nil assertion", nil, "email", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			email, err := ExtractEmail(tc.assertion, tc.attribute)
			if tc.wantFailed {
				if err == nil {
					t.Fatalf("ExtractEmail() = %q, want an error", email)
				}
				return
			}
			if err != nil || email != tc.wantEmail {
				t.Fatalf("ExtractEmail() = %q, %v; want %q", email, err, tc.wantEmail)
			}
		})
	}
}

func TestBeginLoginRedirectsToIdPWithTrackedCookie(t *testing.T) {
	metadata := testIDPMetadata(t, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(metadata)
	}))
	defer server.Close()
	options := baseServiceOptions(t)
	// An https public origin is the production shape: the tracking cookie must
	// then be SameSite=None; Secure so the browser sends it with the IdP's
	// cross-site POST.
	options.MetadataURL = server.URL + "/metadata"
	service := newTestService(t, options)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/saml/login?redirect=%2Fbuilds", nil)
	location, err := service.BeginLogin(recorder, request, "/builds")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("SAMLRequest") == "" || parsed.Query().Get("RelayState") == "" {
		t.Fatalf("IdP redirect misses SAMLRequest/RelayState: %s", location)
	}
	var trackingCookie *http.Cookie
	for _, cookie := range recorder.Result().Cookies() {
		if strings.HasPrefix(cookie.Name, "aegis_saml_") {
			trackingCookie = cookie
		}
	}
	if trackingCookie == nil {
		t.Fatal("login start did not set a request-tracking cookie")
	}
	if !trackingCookie.HttpOnly || !trackingCookie.Secure || trackingCookie.SameSite != http.SameSiteNoneMode {
		t.Fatalf("unsafe tracking cookie: %+v", trackingCookie)
	}
	if trackingCookie.Path != "/saml/acs" {
		t.Fatalf("tracking cookie path = %q", trackingCookie.Path)
	}
}

func TestInvalidOptionsRejected(t *testing.T) {
	metadataFile := filepath.Join(t.TempDir(), "idp.xml")
	if err := os.WriteFile(metadataFile, testIDPMetadata(t, ""), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := func() Options {
		options := baseServiceOptions(t)
		options.MetadataFile = metadataFile
		return options
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Options)
	}{
		{"missing accounts", nil}, // handled separately below
		{"missing public base URL", func(o *Options) { o.PublicBaseURL = "" }},
		{"relative public base URL", func(o *Options) { o.PublicBaseURL = "aegis.example.com" }},
		{"missing tenant", func(o *Options) { o.TenantSlug = "" }},
		{"invalid tenant", func(o *Options) { o.TenantSlug = "Acme" }},
	} {
		if tc.mutate == nil {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			options := valid()
			tc.mutate(&options)
			if _, err := New(context.Background(), stubAccounts{}, options); err == nil {
				t.Fatal("invalid options accepted")
			}
		})
	}
	if _, err := New(context.Background(), nil, valid()); err == nil {
		t.Fatal("nil accounts accepted")
	}
	// A plain-HTTP public origin would carry assertions unencrypted; the config
	// layer refuses it, and the constructor refuses it defensively too.
	options := valid()
	options.PublicBaseURL = "http://aegis.example.com"
	if _, err := New(context.Background(), stubAccounts{}, options); err == nil {
		t.Fatal("plain http public origin accepted")
	}
	// A non-loopback plain-http metadata URL is refused by config; the
	// constructor validates the URL shape as well.
	options = valid()
	options.MetadataFile = ""
	options.MetadataURL = "http://idp.example.com/metadata"
	if _, err := New(context.Background(), stubAccounts{}, options); err == nil {
		t.Fatal("plain http non-loopback metadata URL accepted")
	}
}

// TestTLSConfigAppliedToMetadataFetch proves the deployment-wide outbound TLS
// configuration reaches the metadata client: a private CA must be trusted, and
// an invalid certificate must fail startup rather than be ignored.
func TestTLSConfigAppliedToMetadataFetch(t *testing.T) {
	metadata := testIDPMetadata(t, "")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(metadata)
	}))
	defer server.Close()
	options := baseServiceOptions(t)
	options.MetadataURL = server.URL + "/metadata"
	if _, err := New(context.Background(), stubAccounts{}, options); err == nil {
		t.Fatal("untrusted TLS certificate accepted")
	}
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	options.TLSConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	newTestService(t, options)
}
