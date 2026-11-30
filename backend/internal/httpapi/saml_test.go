package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"html"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	csaml "github.com/crewjam/saml"
	"github.com/crewjam/saml/logger"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/saml"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// ---------------------------------------------------------------------------
// Fake SAML identity provider
//
// The test IdP is built from the library's own IdentityProvider, so the SP
// parses a real metadata document, validates a real XML signature and every
// protocol message is produced by the same code a production IdP uses. The
// browser side of the test only follows redirects, parses the auto-post form and
// posts it back, exactly like a browser.
// ---------------------------------------------------------------------------

type fakeSAMLIdentity struct {
	nameID       string
	nameIDFormat string
	attributes   []csaml.Attribute
}

type fakeSAMLIdP struct {
	t      *testing.T
	server *httptest.Server
	idp    *csaml.IdentityProvider

	mu         sync.Mutex
	identity   fakeSAMLIdentity
	spMetadata *csaml.EntityDescriptor
	// mutateAssertion, when set, is applied to every assertion right before the
	// IdP signs it. It models an IdP sending a wrong audience/recipient or an
	// expired assertion.
	mutateAssertion func(*csaml.Assertion)
}

func newFakeSAMLIdP(t *testing.T) *fakeSAMLIdP {
	t.Helper()
	key, certificate := testSAMLKeyPair(t)
	fake := &fakeSAMLIdP{
		t: t,
		identity: fakeSAMLIdentity{
			nameID:       "linked@example.com",
			nameIDFormat: string(csaml.PersistentNameIDFormat),
			attributes:   []csaml.Attribute{emailAssertionAttribute("email", "linked@example.com")},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/metadata", func(w http.ResponseWriter, r *http.Request) {
		fake.idp.ServeMetadata(w, r)
	})
	mux.HandleFunc("/sso", func(w http.ResponseWriter, r *http.Request) {
		fake.idp.ServeSSO(w, r)
	})
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	base, err := url.Parse(fake.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	metadataURL := *base
	metadataURL.Path = "/metadata"
	ssoURL := *base
	ssoURL.Path = "/sso"
	fake.idp = &csaml.IdentityProvider{
		Key:                     key,
		Certificate:             certificate,
		Logger:                  logger.DefaultLogger,
		MetadataURL:             metadataURL,
		SSOURL:                  ssoURL,
		LoginURL:                ssoURL,
		SessionProvider:         fakeSAMLSessionProvider{idp: fake},
		ServiceProviderProvider: fakeSAMLServiceProvider{idp: fake},
		AssertionMaker:          fakeSAMLAssertionMaker{idp: fake},
	}
	return fake
}

func (f *fakeSAMLIdP) metadataURL() string { return f.server.URL + "/metadata" }

func (f *fakeSAMLIdP) registerSP(metadata *csaml.EntityDescriptor) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spMetadata = metadata
}

func (f *fakeSAMLIdP) setIdentity(identity fakeSAMLIdentity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identity = identity
}

func (f *fakeSAMLIdP) setAssertionMutation(mutate func(*csaml.Assertion)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutateAssertion = mutate
}

type fakeSAMLSessionProvider struct{ idp *fakeSAMLIdP }

// GetSession returns a pre-authenticated session: the test never renders an IdP
// login form, the identity configured by the test is the user who authenticated.
func (p fakeSAMLSessionProvider) GetSession(_ http.ResponseWriter, _ *http.Request, _ *csaml.IdpAuthnRequest) *csaml.Session {
	p.idp.mu.Lock()
	defer p.idp.mu.Unlock()
	now := time.Now()
	attributes := make([]csaml.Attribute, len(p.idp.identity.attributes))
	copy(attributes, p.idp.identity.attributes)
	return &csaml.Session{
		ID:               "fake-idp-session",
		CreateTime:       now,
		ExpireTime:       now.Add(time.Hour),
		Index:            "fake-idp-session-index",
		NameID:           p.idp.identity.nameID,
		NameIDFormat:     p.idp.identity.nameIDFormat,
		CustomAttributes: attributes,
	}
}

type fakeSAMLServiceProvider struct{ idp *fakeSAMLIdP }

func (p fakeSAMLServiceProvider) GetServiceProvider(_ *http.Request, serviceProviderID string) (*csaml.EntityDescriptor, error) {
	p.idp.mu.Lock()
	defer p.idp.mu.Unlock()
	if p.idp.spMetadata == nil || p.idp.spMetadata.EntityID != serviceProviderID {
		return nil, os.ErrNotExist
	}
	copied := *p.idp.spMetadata
	return &copied, nil
}

type fakeSAMLAssertionMaker struct{ idp *fakeSAMLIdP }

func (m fakeSAMLAssertionMaker) MakeAssertion(request *csaml.IdpAuthnRequest, session *csaml.Session) error {
	if err := (csaml.DefaultAssertionMaker{}).MakeAssertion(request, session); err != nil {
		return err
	}
	m.idp.mu.Lock()
	mutate := m.idp.mutateAssertion
	m.idp.mu.Unlock()
	if mutate != nil {
		mutate(request.Assertion)
	}
	return nil
}

func emailAssertionAttribute(name, value string) csaml.Attribute {
	return csaml.Attribute{Name: name, Values: []csaml.AttributeValue{{Type: "xs:string", Value: value}}}
}

// testSAMLKeyPair returns a self-signed RSA pair valid around now. The IdP
// certificate feeds the SP metadata trust and the assertion signature.
func testSAMLKeyPair(t *testing.T) (*rsa.PrivateKey, *x509.Certificate) {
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

// ---------------------------------------------------------------------------
// Application harness
// ---------------------------------------------------------------------------

type samlHarnessOptions struct {
	// tenantSlug overrides AEGIS_SAML_TENANT_SLUG; empty uses the seeded
	// default tenant.
	tenantSlug string
	// emailAttribute overrides AEGIS_SAML_EMAIL_ATTRIBUTE.
	emailAttribute string
	// withoutSAML builds the server with the feature unconfigured.
	withoutSAML bool
}

type samlHarness struct {
	handler http.Handler
	server  *httptest.Server
	baseURL string
	service *auth.Service
	db      *sql.DB
	idp     *fakeSAMLIdP
	saml    *saml.Service
}

func newSAMLHarness(t *testing.T, options samlHarnessOptions) *samlHarness {
	t.Helper()
	db := testutil.OpenPostgres(t)
	service := auth.New(db, strings.Repeat("k", 32), time.Minute, time.Hour)
	ctx := context.Background()
	if err := service.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.Bootstrap(ctx, "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	idp := newFakeSAMLIdP(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + listener.Addr().String()
	tenantSlug := options.tenantSlug
	if tenantSlug == "" {
		tenantSlug = tenants.DefaultSlug
	}
	emailAttribute := options.emailAttribute
	if emailAttribute == "" {
		emailAttribute = "email"
	}
	var samlService *saml.Service
	if !options.withoutSAML {
		samlService, err = saml.New(ctx, service, saml.Options{
			MetadataURL:    idp.metadataURL(),
			PublicBaseURL:  baseURL,
			ACSPath:        "/saml/acs",
			TenantSlug:     tenantSlug,
			EmailAttribute: emailAttribute,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	loggerSink := slog.New(slog.NewJSONHandler(io.Discard, nil))
	handler := New(service, loggerSink, db.PingContext, []string{"http://localhost:5173"}, Options{
		Limiter: newOIDCTestLimiter(),
		SAML:    samlService,
	})
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	harness := &samlHarness{handler: handler, server: server, baseURL: baseURL, service: service, db: db, idp: idp, saml: samlService}
	if samlService != nil {
		// Register the real SP metadata with the test IdP, exactly like an
		// operator configuring the IdP trust.
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/saml/metadata", nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("SP metadata status = %d %s", recorder.Code, recorder.Body.String())
		}
		var descriptor csaml.EntityDescriptor
		if err := xml.Unmarshal(recorder.Body.Bytes(), &descriptor); err != nil {
			t.Fatalf("parse SP metadata: %v\n%s", err, recorder.Body.String())
		}
		idp.registerSP(&descriptor)
	}
	return harness
}

// browser returns two clients that share one cookie jar: one follows redirects
// (the login redirect to the IdP) and one stops at the first response (the ACS
// redirect back into the app, whose Location the test asserts).
func (h *samlHarness) browser(t *testing.T) (follow, noRedirect *http.Client) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	follow = &http.Client{Jar: jar}
	noRedirect = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return follow, noRedirect
}

// samlPostedForm is the auto-post form the IdP returns: where the browser posts
// and the two form fields.
type samlPostedForm struct {
	Action       string
	SAMLResponse string
	RelayState   string
}

var (
	samlFormAction           = regexp.MustCompile(`action="([^"]+)"`)
	samlFormResponse         = regexp.MustCompile(`name="SAMLResponse" value="([^"]+)"`)
	samlFormRelayState       = regexp.MustCompile(`name="RelayState" value="([^"]*)"`)
	samlTrackingCookiePrefix = "aegis_saml_"
)

func parseSAMLForm(t *testing.T, body []byte) samlPostedForm {
	t.Helper()
	action := samlFormAction.FindSubmatch(body)
	response := samlFormResponse.FindSubmatch(body)
	relayState := samlFormRelayState.FindSubmatch(body)
	if action == nil || response == nil || relayState == nil {
		t.Fatalf("IdP did not return a SAML auto-post form: %s", body)
	}
	// The auto-post page is rendered by html/template, which escapes characters
	// such as "+" in attribute values as HTML entities. A browser decodes them
	// before posting; the test must do the same.
	return samlPostedForm{
		Action:       html.UnescapeString(string(action[1])),
		SAMLResponse: html.UnescapeString(string(response[1])),
		RelayState:   html.UnescapeString(string(relayState[1])),
	}
}

// runSAMLFlow drives the browser through GET /saml/login, the IdP SSO endpoint
// and back to the auto-post form. It leaves the ACS POST to the caller so a test
// can tamper with the form.
func (h *samlHarness) runSAMLFlow(t *testing.T, client *http.Client, redirectTo string) samlPostedForm {
	t.Helper()
	loginURL := h.baseURL + "/saml/login?redirect=" + url.QueryEscape(redirectTo)
	response, err := client.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("IdP SSO status = %d %s", response.StatusCode, body)
	}
	form := parseSAMLForm(t, body)
	if form.Action != h.baseURL+"/saml/acs" {
		t.Fatalf("IdP form action = %q, want %q", form.Action, h.baseURL+"/saml/acs")
	}
	return form
}

// startSAMLFlowOnly calls GET /saml/login and returns the new RelayState without
// visiting the IdP (used to forge a replay with a fresh request ID).
func (h *samlHarness) startSAMLFlowOnly(t *testing.T, client *http.Client) string {
	t.Helper()
	loginURL := h.baseURL + "/saml/login?redirect=%2Fbuilds"
	response, err := client.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	location, err := url.Parse(response.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	relayState := location.Query().Get("RelayState")
	if response.StatusCode != http.StatusFound || relayState == "" {
		t.Fatalf("login start status = %d location = %q", response.StatusCode, location)
	}
	return relayState
}

func (h *samlHarness) postToACS(t *testing.T, client *http.Client, form samlPostedForm) *http.Response {
	t.Helper()
	response, err := client.PostForm(h.baseURL+"/saml/acs", url.Values{
		"SAMLResponse": {form.SAMLResponse},
		"RelayState":   {form.RelayState},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return response
}

func assertSAMLSuccess(t *testing.T, response *http.Response, wantLocation string) *http.Cookie {
	t.Helper()
	if response.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("ACS status = %d %s", response.StatusCode, body)
	}
	if location := response.Header.Get("Location"); location != wantLocation {
		t.Fatalf("ACS redirect = %q, want %q", location, wantLocation)
	}
	var session *http.Cookie
	for _, cookie := range response.Cookies() {
		if cookie.Name == refreshCookieName {
			session = cookie
		}
	}
	if session == nil || session.Value == "" {
		t.Fatal("ACS did not set the refresh cookie")
	}
	if !session.HttpOnly || session.SameSite != http.SameSiteStrictMode || session.Path != refreshCookiePath || session.MaxAge != 0 {
		t.Fatalf("unsafe SAML refresh cookie: %+v", session)
	}
	// The one-time request-tracking cookie is deleted by the ACS (the parsed
	// response cookie may represent Max-Age=0 as an already-past Expires).
	trackingCleared := false
	for _, cookie := range response.Cookies() {
		if strings.HasPrefix(cookie.Name, samlTrackingCookiePrefix) && (cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now())) || cookie.Value == "") {
			trackingCleared = true
		}
	}
	if !trackingCleared {
		t.Fatalf("ACS did not delete the request-tracking cookie: %+v", response.Cookies())
	}
	return session
}

func assertSAMLError(t *testing.T, response *http.Response, wantCode string) {
	t.Helper()
	if response.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("ACS status = %d %s", response.StatusCode, body)
	}
	if location := response.Header.Get("Location"); location != "/login?saml_error="+wantCode {
		t.Fatalf("ACS redirect = %q, want saml_error=%s", location, wantCode)
	}
	// A failed login never sets a session cookie.
	for _, cookie := range response.Cookies() {
		if cookie.Name == refreshCookieName && cookie.Value != "" {
			t.Fatalf("failed SAML login set a refresh cookie: %+v", cookie)
		}
	}
}

// ---------------------------------------------------------------------------
// Unconfigured deployment
// ---------------------------------------------------------------------------

func TestSAMLUnconfiguredIsFullyDisabled(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{withoutSAML: true})
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/saml/metadata"},
		{http.MethodGet, "/saml/login"},
		{http.MethodPost, "/saml/acs"},
	} {
		recorder := request(h.handler, probe.method, probe.path, "", "")
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("%s %s when disabled = %d %s", probe.method, probe.path, recorder.Code, recorder.Body.String())
		}
	}
	recorder := request(h.handler, http.MethodGet, "/api/v1/public-config", "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("public-config status = %d", recorder.Code)
	}
	var payload struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Data) != 2 {
		t.Fatalf("public-config exposes %d fields, want exactly tenantBaseDomain and samlEnabled: %s", len(payload.Data), recorder.Body.String())
	}
	if string(payload.Data["samlEnabled"]) != "false" {
		t.Fatalf("samlEnabled = %s", payload.Data["samlEnabled"])
	}
	if string(payload.Data["tenantBaseDomain"]) != "null" {
		t.Fatalf("tenantBaseDomain = %s", payload.Data["tenantBaseDomain"])
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("public-config Cache-Control = %q", recorder.Header().Get("Cache-Control"))
	}
}

// ---------------------------------------------------------------------------
// Metadata and configuration probe
// ---------------------------------------------------------------------------

func TestSAMLMetadataAndPublicConfig(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{})

	recorder := request(h.handler, http.MethodGet, "/saml/metadata", "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("metadata status = %d %s", recorder.Code, recorder.Body.String())
	}
	if contentType := recorder.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/samlmetadata+xml") {
		t.Fatalf("metadata Content-Type = %q", contentType)
	}
	var descriptor csaml.EntityDescriptor
	if err := xml.Unmarshal(recorder.Body.Bytes(), &descriptor); err != nil {
		t.Fatalf("metadata is not a SAML EntityDescriptor: %v", err)
	}
	if descriptor.EntityID != h.baseURL+"/saml/metadata" {
		t.Fatalf("entityID = %q", descriptor.EntityID)
	}
	if len(descriptor.SPSSODescriptors) != 1 {
		t.Fatalf("SPSSODescriptors = %d", len(descriptor.SPSSODescriptors))
	}
	acs := descriptor.SPSSODescriptors[0].AssertionConsumerServices
	if len(acs) != 1 || acs[0].Binding != csaml.HTTPPostBinding || acs[0].Location != h.baseURL+"/saml/acs" {
		t.Fatalf("ACS endpoints = %+v", acs)
	}
	if len(descriptor.SPSSODescriptors[0].SingleLogoutServices) != 0 {
		t.Fatal("SP metadata advertises single logout although the SP does not implement it")
	}
	if !strings.Contains(recorder.Body.String(), "X509Certificate") {
		t.Fatal("SP metadata carries no certificate for the IdP to encrypt to")
	}
	// The document is rendered once and served for the life of the process; a
	// startup-relative validUntil (library default: startup+48h) would turn into
	// an expired document after two days of uptime.
	if strings.Contains(recorder.Body.String(), "validUntil") {
		t.Fatal("SP metadata carries a validUntil that expires while the process runs")
	}

	// The public probe advertises the feature without the IdP URL or tenant.
	probe := request(h.handler, http.MethodGet, "/api/v1/public-config", "", "")
	var payload struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(probe.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if string(payload.Data["samlEnabled"]) != "true" {
		t.Fatalf("samlEnabled = %s", payload.Data["samlEnabled"])
	}
	for _, leaked := range []string{h.idp.server.URL, h.baseURL + "/saml", "metadata"} {
		if strings.Contains(probe.Body.String(), leaked) {
			t.Fatalf("public-config leaks %q: %s", leaked, probe.Body.String())
		}
	}
}

// ---------------------------------------------------------------------------
// Happy path
// ---------------------------------------------------------------------------

func TestSAMLLoginEndToEnd(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{})
	member := linkedMember(t, h.service, h.db, "saml-user", "Linked@Example.com")
	h.idp.setIdentity(fakeSAMLIdentity{
		nameID:       "linked@example.com",
		nameIDFormat: string(csaml.PersistentNameIDFormat),
		attributes:   []csaml.Attribute{emailAssertionAttribute("email", "linked@example.COM")},
	})

	follow, noRedirect := h.browser(t)
	form := h.runSAMLFlow(t, follow, "/builds")
	session := assertSAMLSuccess(t, h.postToACS(t, noRedirect, form), "/builds")

	// The issued session is the same one a password login creates: the refresh
	// cookie rotates into an access token that /auth/me accepts.
	tokens := refreshWithCookie(t, h.handler, session)
	if tokens.User.ID != member.ID || tokens.User.Role != "member" || tokens.User.Tenant == nil || tokens.User.Tenant.Slug != tenants.DefaultSlug {
		t.Fatalf("SAML session user = %+v", tokens.User)
	}
	me := request(h.handler, http.MethodGet, "/api/v1/auth/me", "", tokens.AccessToken)
	if me.Code != http.StatusOK {
		t.Fatalf("auth/me after SAML login = %d %s", me.Code, me.Body.String())
	}
	var mePayload struct {
		Data auth.User `json:"data"`
	}
	if err := json.Unmarshal(me.Body.Bytes(), &mePayload); err != nil {
		t.Fatal(err)
	}
	if mePayload.Data.ID != member.ID {
		t.Fatalf("auth/me user = %+v", mePayload.Data)
	}

	if auditCount(t, h.db, `action=$1 AND actor_id=$2 AND result=$3 AND detail=$4`, auth.ActionLogin, member.ID, auth.ResultSuccess, "method=saml") != 1 {
		t.Fatal("missing method=saml success audit row")
	}
	if auditCount(t, h.db, `action=$1 AND actor_id=$2 AND result=$3`, auth.ActionLogin, member.ID, auth.ResultFailure) != 0 {
		t.Fatal("unexpected failure audit row on success")
	}
}

func TestSAMLCustomEmailAttribute(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{emailAttribute: "mail"})
	member := linkedMember(t, h.service, h.db, "mail-user", "mail@example.com")
	h.idp.setIdentity(fakeSAMLIdentity{
		nameID:       "idp-subject",
		nameIDFormat: string(csaml.PersistentNameIDFormat),
		attributes:   []csaml.Attribute{emailAssertionAttribute("mail", "mail@example.com")},
	})
	follow, noRedirect := h.browser(t)
	form := h.runSAMLFlow(t, follow, "/")
	session := assertSAMLSuccess(t, h.postToACS(t, noRedirect, form), "/")
	if tokens := refreshWithCookie(t, h.handler, session); tokens.User.ID != member.ID {
		t.Fatalf("custom attribute login user = %+v", tokens.User)
	}
}

// ---------------------------------------------------------------------------
// Failure matrix
// ---------------------------------------------------------------------------

func TestSAMLFailureMatrix(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{})
	linkedMember(t, h.service, h.db, "saml-linked", "linked@example.com")
	disabled := linkedMember(t, h.service, h.db, "saml-disabled", "disabled@example.com")
	if err := h.service.SetUserDisabled(context.Background(), auth.Actor{TenantID: tenants.DefaultID}, disabled.ID, true); err != nil {
		t.Fatal(err)
	}
	h.idp.setIdentity(fakeSAMLIdentity{
		nameID:       "linked@example.com",
		nameIDFormat: string(csaml.PersistentNameIDFormat),
		attributes:   []csaml.Attribute{emailAssertionAttribute("email", "linked@example.com")},
	})

	runFlow := func(t *testing.T) (*http.Client, samlPostedForm) {
		t.Helper()
		follow, noRedirect := h.browser(t)
		return noRedirect, h.runSAMLFlow(t, follow, "/")
	}

	t.Run("user not found", func(t *testing.T) {
		h.idp.setIdentity(fakeSAMLIdentity{
			nameID:       "stranger@example.com",
			nameIDFormat: string(csaml.PersistentNameIDFormat),
			attributes:   []csaml.Attribute{emailAssertionAttribute("email", "stranger@example.com")},
		})
		client, form := runFlow(t)
		assertSAMLError(t, h.postToACS(t, client, form), "user_not_found")
		if auditCount(t, h.db, `action=$1 AND result=$2 AND detail=$3`, auth.ActionLogin, auth.ResultFailure, "method=saml code=user_not_found") != 1 {
			t.Fatal("missing user_not_found failure audit row")
		}
		var users int
		if err := h.db.QueryRow(`SELECT COUNT(*) FROM auth_users WHERE lower(email)='stranger@example.com'`).Scan(&users); err != nil {
			t.Fatal(err)
		}
		if users != 0 {
			t.Fatal("SAML created an account; auto-provisioning must never happen")
		}
	})

	t.Run("disabled account", func(t *testing.T) {
		h.idp.setIdentity(fakeSAMLIdentity{
			nameID:       "disabled@example.com",
			nameIDFormat: string(csaml.PersistentNameIDFormat),
			attributes:   []csaml.Attribute{emailAssertionAttribute("email", "disabled@example.com")},
		})
		client, form := runFlow(t)
		assertSAMLError(t, h.postToACS(t, client, form), "user_disabled")
		if auditCount(t, h.db, `action=$1 AND actor_id=$2 AND result=$3 AND detail=$4`, auth.ActionLogin, disabled.ID, auth.ResultFailure, "method=saml code=user_disabled") != 1 {
			t.Fatal("missing user_disabled failure audit row")
		}
		var sessions int
		if err := h.db.QueryRow(`SELECT COUNT(*) FROM auth_sessions WHERE user_id=$1`, disabled.ID).Scan(&sessions); err != nil {
			t.Fatal(err)
		}
		if sessions != 0 {
			t.Fatalf("disabled account got %d session(s)", sessions)
		}
	})

	t.Run("email missing", func(t *testing.T) {
		h.idp.setIdentity(fakeSAMLIdentity{nameID: "opaque-subject-id", nameIDFormat: string(csaml.PersistentNameIDFormat)})
		client, form := runFlow(t)
		assertSAMLError(t, h.postToACS(t, client, form), "email_missing")
	})

	t.Run("tampered assertion", func(t *testing.T) {
		h.idp.setIdentity(fakeSAMLIdentity{
			nameID:       "linked@example.com",
			nameIDFormat: string(csaml.PersistentNameIDFormat),
			attributes:   []csaml.Attribute{emailAssertionAttribute("email", "linked@example.com")},
		})
		client, form := runFlow(t)
		raw, err := base64.StdEncoding.DecodeString(form.SAMLResponse)
		if err != nil {
			t.Fatal(err)
		}
		// The signed Response is tampered with at its first ID attribute (the
		// assertion itself is encrypted to the SP certificate by the IdP). Any
		// byte change inside the signed element must fail signature validation.
		document := string(raw)
		idIndex := strings.Index(document, `ID="`)
		if idIndex < 0 {
			t.Fatalf("signed response carries no ID attribute: %s", document)
		}
		insertAt := idIndex + len(`ID="`)
		tampered := document[:insertAt] + "x" + document[insertAt:]
		form.SAMLResponse = base64.StdEncoding.EncodeToString([]byte(tampered))
		assertSAMLError(t, h.postToACS(t, client, form), "assertion_invalid")
	})

	t.Run("wrong audience", func(t *testing.T) {
		h.idp.setAssertionMutation(func(assertion *csaml.Assertion) {
			assertion.Conditions.AudienceRestrictions[0].Audience.Value = "https://another-sp.example.com"
		})
		defer h.idp.setAssertionMutation(nil)
		client, form := runFlow(t)
		assertSAMLError(t, h.postToACS(t, client, form), "assertion_invalid")
	})

	t.Run("wrong recipient", func(t *testing.T) {
		h.idp.setAssertionMutation(func(assertion *csaml.Assertion) {
			assertion.Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient = "https://evil.example.com/saml/acs"
		})
		defer h.idp.setAssertionMutation(nil)
		client, form := runFlow(t)
		assertSAMLError(t, h.postToACS(t, client, form), "assertion_invalid")
	})

	t.Run("expired assertion", func(t *testing.T) {
		past := time.Now().Add(-5 * time.Minute)
		h.idp.setAssertionMutation(func(assertion *csaml.Assertion) {
			assertion.Conditions.NotOnOrAfter = past
			assertion.Subject.SubjectConfirmations[0].SubjectConfirmationData.NotOnOrAfter = past
		})
		defer h.idp.setAssertionMutation(nil)
		client, form := runFlow(t)
		assertSAMLError(t, h.postToACS(t, client, form), "assertion_invalid")
	})

	t.Run("replayed assertion", func(t *testing.T) {
		client, form := runFlow(t)
		assertSAMLSuccess(t, h.postToACS(t, client, form), "/")
		// A second flow gets a fresh RelayState/request ID; replaying the old
		// assertion with it must fail the InResponseTo check.
		follow2, noRedirect2 := h.browser(t)
		assertSAMLSuccess(t, h.postToACS(t, noRedirect2, h.runSAMLFlow(t, follow2, "/")), "/")
		freshRelayState := h.startSAMLFlowOnly(t, noRedirect2)
		replay := h.postToACS(t, noRedirect2, samlPostedForm{SAMLResponse: form.SAMLResponse, RelayState: freshRelayState})
		assertSAMLError(t, replay, "assertion_invalid")
	})

	t.Run("unknown RelayState", func(t *testing.T) {
		_, noRedirect := h.browser(t)
		response := h.postToACS(t, noRedirect, samlPostedForm{SAMLResponse: "unused", RelayState: "not-a-started-flow"})
		assertSAMLError(t, response, "state_expired")
	})

	t.Run("oversized body", func(t *testing.T) {
		_, noRedirect := h.browser(t)
		response, err := noRedirect.Post(h.baseURL+"/saml/acs", "application/x-www-form-urlencoded",
			strings.NewReader("SAMLResponse="+strings.Repeat("a", int(saml.MaxACSBodyBytes)+1024)))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		assertSAMLError(t, response, "assertion_invalid")
	})

	t.Run("open redirect target is discarded", func(t *testing.T) {
		follow, noRedirect := h.browser(t)
		recorder, err := follow.Get(h.baseURL + "/saml/login?redirect=" + url.QueryEscape("https://evil.example.com/steal"))
		if err != nil {
			t.Fatal(err)
		}
		defer recorder.Body.Close()
		body, err := io.ReadAll(recorder.Body)
		if err != nil {
			t.Fatal(err)
		}
		form := parseSAMLForm(t, body)
		assertSAMLSuccess(t, h.postToACS(t, noRedirect, form), "/")
	})

	// Failure audits never carry the email, the assertion or IdP text.
	rows, err := h.db.Query(`SELECT detail FROM auth_audit WHERE action=$1 AND result=$2`, auth.ActionLogin, auth.ResultFailure)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(detail, "method=saml code=") || strings.Contains(detail, "@") {
			t.Fatalf("unsafe SAML failure audit detail %q", detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestSAMLInvalidTenant(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{tenantSlug: "ghost"})
	h.idp.setIdentity(fakeSAMLIdentity{
		nameID:       "someone@example.com",
		nameIDFormat: string(csaml.PersistentNameIDFormat),
		attributes:   []csaml.Attribute{emailAssertionAttribute("email", "someone@example.com")},
	})
	follow, noRedirect := h.browser(t)
	form := h.runSAMLFlow(t, follow, "/")
	assertSAMLError(t, h.postToACS(t, noRedirect, form), "tenant_invalid")
}

// TestSAMLSuspendedTenantIsRejected proves a suspended (not merely missing)
// configured tenant fails the SAML login closed with tenant_invalid and never
// issues a session.
func TestSAMLSuspendedTenantIsRejected(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{})
	linkedMember(t, h.service, h.db, "suspended-saml", "suspended-saml@example.com")
	h.idp.setIdentity(fakeSAMLIdentity{
		nameID:       "suspended-saml@example.com",
		nameIDFormat: string(csaml.PersistentNameIDFormat),
		attributes:   []csaml.Attribute{emailAssertionAttribute("email", "suspended-saml@example.com")},
	})
	if _, err := h.db.Exec(`UPDATE tenants SET status='suspended' WHERE id=$1`, tenants.DefaultID); err != nil {
		t.Fatal(err)
	}
	follow, noRedirect := h.browser(t)
	form := h.runSAMLFlow(t, follow, "/")
	assertSAMLError(t, h.postToACS(t, noRedirect, form), "tenant_invalid")
}

// TestSAMLSameEmailInAnotherTenantIsNotMatched proves the account lookup is
// scoped to AEGIS_SAML_TENANT_SLUG: an identical email in a second workspace
// must neither authenticate that workspace's user nor expose its role.
func TestSAMLSameEmailInAnotherTenantIsNotMatched(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{})
	member := linkedMember(t, h.service, h.db, "saml-scoped", "shared@example.com")
	// A second tenant holds an admin account with the same email; the SAML
	// lookup must still resolve the configured tenant's member.
	const otherTenantID = "aaaaaaaa-0000-0000-0000-000000000123"
	insertHTTPTenant(t, h.db, otherTenantID, "otherspace")
	other, err := h.service.CreateUser(context.Background(), auth.Actor{TenantID: otherTenantID}, "other-admin", "a-strong-password", "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.db.Exec(`UPDATE auth_users SET email=$1 WHERE id=$2`, "shared@example.com", other.ID); err != nil {
		t.Fatal(err)
	}
	h.idp.setIdentity(fakeSAMLIdentity{
		nameID:       "shared@example.com",
		nameIDFormat: string(csaml.PersistentNameIDFormat),
		attributes:   []csaml.Attribute{emailAssertionAttribute("email", "shared@example.com")},
	})
	follow, noRedirect := h.browser(t)
	form := h.runSAMLFlow(t, follow, "/")
	session := assertSAMLSuccess(t, h.postToACS(t, noRedirect, form), "/")
	tokens := refreshWithCookie(t, h.handler, session)
	if tokens.User.ID != member.ID || tokens.User.Role != "member" ||
		tokens.User.Tenant == nil || tokens.User.Tenant.Slug != tenants.DefaultSlug {
		t.Fatalf("SAML login resolved a cross-tenant account: %+v", tokens.User)
	}
}

// ---------------------------------------------------------------------------
// Cross-site ACS navigation
// ---------------------------------------------------------------------------

// headerTransport injects the headers a browser sends when the IdP's page posts
// the assertion: Sec-Fetch-Site: cross-site and the IdP Origin. The ACS must
// accept exactly that request (the signed assertion is the authorization) while
// every other cross-site request stays denied.
type headerTransport struct {
	method, path string
	headers      map[string]string
}

func (t headerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == t.method && strings.HasSuffix(request.URL.Path, t.path) {
		for key, value := range t.headers {
			request.Header.Set(key, value)
		}
	}
	return http.DefaultTransport.RoundTrip(request)
}

func TestSAMLCrossSiteACSIsAccepted(t *testing.T) {
	h := newSAMLHarness(t, samlHarnessOptions{})
	linkedMember(t, h.service, h.db, "cross-site-saml", "cross-site-saml@example.com")
	h.idp.setIdentity(fakeSAMLIdentity{
		nameID:       "cross-site-saml@example.com",
		nameIDFormat: string(csaml.PersistentNameIDFormat),
		attributes:   []csaml.Attribute{emailAssertionAttribute("email", "cross-site-saml@example.com")},
	})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := headerTransport{
		method: http.MethodPost,
		path:   "/saml/acs",
		headers: map[string]string{
			"Sec-Fetch-Site": "cross-site",
			"Origin":         h.idp.server.URL,
		},
	}
	follow := &http.Client{Jar: jar, Transport: transport}
	noRedirect := &http.Client{
		Jar:       jar,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	form := h.runSAMLFlow(t, follow, "/builds")
	assertSAMLSuccess(t, h.postToACS(t, noRedirect, form), "/builds")

	// Every other cross-site request remains denied before any handler runs.
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/auth/me"},
		{http.MethodGet, "/api/v1/public-config"},
		{http.MethodPost, "/api/v1/auth/login"},
	} {
		crossSite := httptest.NewRequest(probe.method, probe.path, strings.NewReader("{}"))
		crossSite.Header.Set("Content-Type", "application/json")
		crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
		crossSite.Header.Set("Origin", h.idp.server.URL)
		recorder := httptest.NewRecorder()
		h.handler.ServeHTTP(recorder, crossSite)
		if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), "origin_denied") {
			t.Fatalf("cross-site %s %s = %d %s, want 403 origin_denied", probe.method, probe.path, recorder.Code, recorder.Body.String())
		}
	}
}
