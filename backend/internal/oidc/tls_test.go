package oidc

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/tlstest"
	"github.com/yichenfchai/AegisFlow/backend/internal/tlsutil"
)

const tlsTestClientID = "aegisflow-tls-test"

// tlsTestProvider is a minimal real OIDC provider served over HTTPS with a
// certificate signed by a throwaway CA: discovery, JWKS and token endpoints.
// The token endpoint verifies the PKCE S256 challenge like a real provider, so
// the test would fail if the server sent a wrong verifier.
type tlsTestProvider struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	kid    string

	mu        sync.Mutex
	code      string
	challenge string
	nonce     string
}

func newTLSTestProvider(t *testing.T, ca *tlstest.CA) *tlsTestProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	provider := &tlsTestProvider{key: key, kid: "tls-kid-1"}
	provider.server = ca.NewTLSServer(t, http.HandlerFunc(provider.serveHTTP))
	return provider
}

func (p *tlsTestProvider) issuer() string { return p.server.URL }

// issueCode registers one authorization code bound to a fresh PKCE verifier and
// nonce, returning the material a real authorization flow would hand the client.
func (p *tlsTestProvider) issueCode(t *testing.T) (code, verifier, nonce string) {
	t.Helper()
	token, err := RandomToken(16)
	if err != nil {
		t.Fatal(err)
	}
	codeVerifier, err := RandomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	codeNonce, err := RandomToken(16)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.code, p.challenge, p.nonce = token, PKCEChallenge(codeVerifier), codeNonce
	p.mu.Unlock()
	return token, codeVerifier, codeNonce
}

func (p *tlsTestProvider) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		writeTLSJSON(w, map[string]any{
			"issuer":                 p.server.URL,
			"authorization_endpoint": p.server.URL + "/authorize",
			"token_endpoint":         p.server.URL + "/token",
			"jwks_uri":               p.server.URL + "/jwks",
		})
	case "/jwks":
		writeTLSJSON(w, map[string]any{"keys": []any{map[string]any{
			"kty": "RSA",
			"kid": p.kid,
			"use": "sig",
			"alg": "RS256",
			"n":   base64.RawURLEncoding.EncodeToString(p.key.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(p.key.E)).Bytes()),
		}}})
	case "/token":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		code, challenge, nonce := p.code, p.challenge, p.nonce
		p.mu.Unlock()
		if r.PostFormValue("code") != code || r.PostFormValue("code_verifier") == "" ||
			PKCEChallenge(r.PostFormValue("code_verifier")) != challenge {
			http.Error(w, "invalid_grant", http.StatusBadRequest)
			return
		}
		now := time.Now()
		claims := map[string]any{
			"iss":                p.server.URL,
			"aud":                tlsTestClientID,
			"sub":                "tls-external-subject",
			"email":              "tls-user@example.com",
			"email_verified":     true,
			"preferred_username": "tls-user",
			"name":               "TLS User",
			"nonce":              nonce,
			"iat":                now.Unix(),
			"exp":                now.Add(5 * time.Minute).Unix(),
		}
		writeTLSJSON(w, map[string]any{"id_token": signTLSTestIDToken(claims, p.key, p.kid), "token_type": "Bearer"})
	default:
		http.NotFound(w, r)
	}
}

func writeTLSJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

// signTLSTestIDToken signs a minimal RS256 id_token. The verification test relies
// on the production verifier, so only the JOSE envelope is built here.
func signTLSTestIDToken(claims map[string]any, key *rsa.PrivateKey, kid string) string {
	headerJSON, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	claimsJSON, _ := json.Marshal(claims)
	unsigned := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return ""
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// tlsProviderOptions builds the validated production-like options against the
// test provider; the caller overrides TLSConfig to exercise each trust case.
func tlsProviderOptions(idp *tlsTestProvider) Options {
	return Options{
		Issuer:           idp.issuer(),
		ClientID:         tlsTestClientID,
		RedirectURL:      "https://aegis.example.com/api/v1/auth/oidc/callback",
		Scopes:           []string{"openid", "profile", "email"},
		DiscoveryTimeout: 5 * time.Second,
	}
}

// TestProviderTLSWithCustomCA covers the full protocol path over HTTPS: startup
// discovery, the token exchange and JWKS-backed id_token verification all use
// the shared custom-CA TLS configuration.
func TestProviderTLSWithCustomCA(t *testing.T) {
	ca := tlstest.NewCA(t)
	idp := newTLSTestProvider(t, ca)
	tlsConfig, err := tlsutil.Build(ca.File(), false, tlsutil.Version12)
	if err != nil {
		t.Fatalf("build custom-CA TLS config: %v", err)
	}
	options := tlsProviderOptions(idp)
	options.TLSConfig = tlsConfig
	provider, err := newProvider(context.Background(), options)
	if err != nil {
		t.Fatalf("discovery over TLS with the configured CA failed: %v", err)
	}
	if got := provider.AuthorizationURL("state-value", "nonce-value", "challenge-value"); !strings.HasPrefix(got, idp.issuer()+"/authorize?") {
		t.Fatalf("authorization URL = %q", got)
	}
	code, verifier, nonce := idp.issueCode(t)
	rawIDToken, err := provider.ExchangeCode(context.Background(), code, verifier)
	if err != nil {
		t.Fatalf("token exchange over TLS failed: %v", err)
	}
	identity, err := provider.VerifyIDToken(context.Background(), rawIDToken, nonce)
	if err != nil {
		t.Fatalf("id_token verification through the TLS JWKS endpoint failed: %v", err)
	}
	if identity.Email != "tls-user@example.com" || identity.PreferredUsername != "tls-user" || identity.Name != "TLS User" {
		t.Fatalf("identity = %+v", identity)
	}
}

// TestProviderTLSWithoutCAFails proves the secure default: without the private
// CA a TLS provider endpoint is rejected, so startup discovery refuses to start
// instead of silently trusting it.
func TestProviderTLSWithoutCAFails(t *testing.T) {
	ca := tlstest.NewCA(t)
	idp := newTLSTestProvider(t, ca)
	options := tlsProviderOptions(idp)
	if _, err := newProvider(context.Background(), options); err == nil {
		t.Fatal("discovery against an untrusted TLS provider succeeded")
	}
}

// TestProviderTLSInsecureSkipVerify proves the explicit debug override reaches
// the same provider; production should configure the CA bundle instead.
func TestProviderTLSInsecureSkipVerify(t *testing.T) {
	ca := tlstest.NewCA(t)
	idp := newTLSTestProvider(t, ca)
	insecure, err := tlsutil.Build("", true, tlsutil.Version12)
	if err != nil {
		t.Fatal(err)
	}
	options := tlsProviderOptions(idp)
	options.TLSConfig = insecure
	provider, err := newProvider(context.Background(), options)
	if err != nil {
		t.Fatalf("discovery with insecure skip verify failed: %v", err)
	}
	code, verifier, nonce := idp.issueCode(t)
	rawIDToken, err := provider.ExchangeCode(context.Background(), code, verifier)
	if err != nil {
		t.Fatalf("token exchange with insecure skip verify failed: %v", err)
	}
	if _, err = provider.VerifyIDToken(context.Background(), rawIDToken, nonce); err != nil {
		t.Fatalf("id_token verification with insecure skip verify failed: %v", err)
	}
}
