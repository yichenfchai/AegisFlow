// SAML 2.0 single sign-on account integration (enhancement batch 8). The
// internal/saml package verifies the signed assertion and owns the protocol;
// this file owns the local account side: verified-email lookup, session issuance
// through the same code path as a password login, and the failure audit. No
// assertion, attribute value or IdP error is ever written to the audit trail or
// a JSON response.
package auth

import (
	"context"
)

// samlFailureCodes is the fixed, documented set of ACS failure codes. Only
// these values may reach the audit detail or the login-page query string; the
// browser-facing set lives in internal/saml, and this copy keeps an unexpected
// caller from writing free-form text into the audit table.
var samlFailureCodes = map[string]bool{
	"state_expired":     true,
	"assertion_invalid": true,
	"email_missing":     true,
	"user_not_found":    true,
	"user_disabled":     true,
	"tenant_invalid":    true,
	"server_error":      true,
}

// LoginSAML issues the same revocable session and refresh cookie as a password
// login for an account whose identity was proven by the configured SAML IdP.
// The audit row reuses auth.login with detail "method=saml"; the account's
// stored role is authoritative and is never elevated by this path.
func (s *Service) LoginSAML(ctx context.Context, user User, requestID string) (*Tokens, error) {
	return s.loginVerifiedUser(ctx, user, requestID, "method=saml")
}

// RecordSAMLLoginFailure writes the failure half of the SAML audit trail. Only a
// fixed error code is stored: the assertion, its attributes and the IdP error
// stay out of the database and logs. tenantID is the tenant resolved for the
// login (empty when the failure happened before it was known); the auth service
// attributes a missing tenant to the deployment's default tenant. The caller
// (the ACS) already applied the shared login rate limiter, so failed assertions
// cannot grow the audit table without bound.
func (s *Service) RecordSAMLLoginFailure(ctx context.Context, tenantID, requestID, code string, user *User) error {
	if !samlFailureCodes[code] {
		code = "server_error"
	}
	actor := Actor{TenantID: tenantID, RequestID: requestID}
	objectID := ""
	if user != nil {
		actor.ID = user.ID
		actor.TenantID = user.TenantID
		actor.Username = user.Username
		objectID = user.ID
	}
	return s.writeAuditStandalone(ctx, actor, ActionLogin, "user", objectID, ResultFailure, "method=saml code="+code)
}
