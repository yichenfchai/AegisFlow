import { describe, expect, it } from 'vitest'
import { MAX_TENANT_BASE_DOMAIN_LENGTH, normalizeTenantBaseDomain, tenantFromHostname } from './tenantSubdomain'

/**
 * 租户子域解析（增强批次 7）：只有 `<slug>.<tenantBaseDomain>` 的最左单标签被
 * 当作工作空间；www、多级子域、端口、非法 slug、等于 base 的 hostname 与未配置
 * base domain 都必须返回空串（不预填），保证不把用户带进错误的工作空间。
 */

describe('normalizeTenantBaseDomain', () => {
  it('accepts and normalizes a plain DNS domain', () => {
    expect(normalizeTenantBaseDomain('example.com')).toBe('example.com')
    expect(normalizeTenantBaseDomain(' Example.COM ')).toBe('example.com')
    expect(normalizeTenantBaseDomain('aegis.example.com')).toBe('aegis.example.com')
    expect(normalizeTenantBaseDomain('acme-corp.example.com')).toBe('acme-corp.example.com')
  })

  it('rejects values that cannot be a browser host suffix', () => {
    for (const value of [
      '',
      null,
      undefined,
      42,
      'localhost',
      '127.0.0.1',
      '999.1.2.3',
      'example.com.',
      'https://example.com',
      'example.com:8443',
      'example.com/path',
      'example.com?x=1',
      'example.com#frag',
      '-example.com',
      'example-.com',
      'example..com',
      'exa mple.com',
      'exa_mple.com',
      'münchen.example',
      'a'.repeat(64) + '.com',
      'a'.repeat(MAX_TENANT_BASE_DOMAIN_LENGTH + 1),
    ]) {
      expect(normalizeTenantBaseDomain(value)).toBe('')
    }
  })
})

describe('tenantFromHostname', () => {
  it('resolves the single leftmost label directly under the base domain', () => {
    expect(tenantFromHostname('acme.example.com', 'example.com')).toBe('acme')
    expect(tenantFromHostname('ACME.Example.COM', 'example.com')).toBe('acme')
    expect(tenantFromHostname('acme-corp-2.example.com', 'example.com')).toBe('acme-corp-2')
    expect(tenantFromHostname('acme.aegis.example.com', 'aegis.example.com')).toBe('acme')
    expect(tenantFromHostname('ab.example.com', 'Example.COM')).toBe('ab')
  })

  it('never prefills www, the bare base domain or multi-level host names', () => {
    expect(tenantFromHostname('www.example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('a.b.example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('www.a.example.com', 'example.com')).toBe('')
  })

  it('requires a configured, usable base domain', () => {
    expect(tenantFromHostname('acme.example.com', null)).toBe('')
    expect(tenantFromHostname('acme.example.com', '')).toBe('')
    expect(tenantFromHostname('acme.example.com', 'localhost')).toBe('')
    expect(tenantFromHostname('acme.example.com', 'https://example.com')).toBe('')
    expect(tenantFromHostname('acme.example.com', 'example.com:443')).toBe('')
  })

  it('rejects ports, protocols, trailing dots and unrelated hosts', () => {
    expect(tenantFromHostname('acme.example.com:443', 'example.com')).toBe('')
    expect(tenantFromHostname('acme.example.com.', 'example.com')).toBe('')
    expect(tenantFromHostname('https://acme.example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('acme.example.com.evil.com', 'example.com')).toBe('')
    expect(tenantFromHostname('acme.other.com', 'example.com')).toBe('')
    expect(tenantFromHostname('evil-example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('localhost', 'example.com')).toBe('')
    expect(tenantFromHostname('', 'example.com')).toBe('')
  })

  it('rejects labels that are not valid tenant slugs', () => {
    expect(tenantFromHostname('acme_corp.example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('acme corp.example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('-acme.example.com', 'example.com')).toBe('')
    expect(tenantFromHostname('a'.repeat(33) + '.example.com', 'example.com')).toBe('')
  })
})
