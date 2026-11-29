import { describe, expect, it } from 'vitest'
import {
  TENANT_DEEP_LINK_MISMATCH_TEXT,
  TENANT_DEEP_LINK_MISMATCH_TITLE,
  deepLinkMatchesSession,
  tenantDeepLinkLoginPath,
  tenantDeepLinkOutcome,
  tenantLoginPath,
} from './tenantDeepLink'

describe('tenant deep-link /t/:tenantSlug logic', () => {
  it('waits while the session is being restored', () => {
    expect(tenantDeepLinkOutcome({ status: 'loading', targetSlug: 'acme' })).toBe('wait')
  })

  it('sends anonymous visitors to the login page with the workspace prefilled', () => {
    expect(tenantDeepLinkOutcome({ status: 'anonymous', targetSlug: 'acme' })).toBe('login')
    expect(tenantLoginPath('acme')).toBe('/login?tenant=acme')
    expect(tenantDeepLinkLoginPath('acme-team')).toBe('/login?tenant=acme-team')
    // Slugs are encoded so a malformed path cannot inject extra query parameters.
    expect(tenantDeepLinkLoginPath('a&b')).toBe('/login?tenant=a%26b')
  })

  it('redirects a matching authenticated session to the home page', () => {
    expect(tenantDeepLinkOutcome({ status: 'authenticated', sessionTenantSlug: 'acme', targetSlug: 'acme' })).toBe('home')
  })

  it('keeps a mismatching authenticated session and shows the mismatch page', () => {
    expect(tenantDeepLinkOutcome({ status: 'authenticated', sessionTenantSlug: 'default', targetSlug: 'acme' })).toBe('mismatch')
    expect(tenantDeepLinkOutcome({ status: 'authenticated', targetSlug: 'acme' })).toBe('mismatch')
    expect(TENANT_DEEP_LINK_MISMATCH_TITLE).toContain('不一致')
    expect(TENANT_DEEP_LINK_MISMATCH_TEXT).toContain('不会自动切换')
  })

  it('reports a session-restore failure instead of treating it as anonymous', () => {
    expect(tenantDeepLinkOutcome({ status: 'error', targetSlug: 'acme' })).toBe('error')
  })

  it('compares the session tenant slug with the link target', () => {
    const user = {
      id: 'u1',
      username: 'admin',
      displayName: 'Admin',
      role: 'admin' as const,
      isPlatformAdmin: false,
      tenant: { id: 't1', slug: 'default', name: 'Default' },
    }
    expect(deepLinkMatchesSession(user, 'default')).toBe(true)
    expect(deepLinkMatchesSession(user, 'acme')).toBe(false)
    expect(deepLinkMatchesSession(null, 'default')).toBe(false)
  })
})
