import { afterEach, describe, expect, it, vi } from 'vitest'
import { SAML_LOGIN_LABEL, samlErrorMessage, samlLoginURL } from './saml'

/**
 * SAML 单点登录的登录页逻辑：同源入口链接（站内相对 redirect 白名单）与
 * ?saml_error= 固定错误码的中文映射；未知码绝不回显原始文本。
 */

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('SAML login entry', () => {
  it('uses the fixed label required by the login page', () => {
    expect(SAML_LOGIN_LABEL).toBe('使用 SAML 单点登录')
  })

  it('links to the same-origin SP endpoint with a site-relative redirect', () => {
    vi.stubGlobal('window', { location: { origin: 'http://localhost:5173' } })
    const prefix = '/saml/login?redirect='
    expect(samlLoginURL(null)).toBe(prefix + encodeURIComponent('/'))
    expect(samlLoginURL('/')).toBe(prefix + '%2F')
    expect(samlLoginURL('/builds?tab=logs')).toBe(prefix + encodeURIComponent('/builds?tab=logs'))
    // Open-redirect forms collapse to "/".
    expect(samlLoginURL('https://evil.example/steal')).toBe(prefix + '%2F')
    expect(samlLoginURL('//evil.example/steal')).toBe(prefix + '%2F')
    expect(samlLoginURL('/\\evil.example')).toBe(prefix + '%2F')
    expect(samlLoginURL('/login')).toBe(prefix + '%2F')
  })
})

describe('saml_error mapping', () => {
  it('maps every ACS failure code to Chinese text', () => {
    expect(samlErrorMessage('state_expired')).toBe('单点登录状态已过期，请重试')
    expect(samlErrorMessage('assertion_invalid')).toBe('单点登录响应校验失败，请重试或联系管理员')
    expect(samlErrorMessage('email_missing')).toBe('单点登录响应未包含可用邮箱，请联系管理员')
    expect(samlErrorMessage('user_not_found')).toBe('账号未开通，请联系管理员')
    expect(samlErrorMessage('user_disabled')).toBe('账号已被禁用，请联系管理员')
    expect(samlErrorMessage('tenant_invalid')).toBe('工作空间不可用，请联系管理员')
    expect(samlErrorMessage('server_error')).toBe('单点登录暂时不可用，请稍后重试或使用密码登录')
  })

  it('never echoes an unknown code and tolerates a missing one', () => {
    expect(samlErrorMessage('upstream secret detail')).toBe('单点登录失败，请重试或联系管理员')
    expect(samlErrorMessage(null)).toBeNull()
    expect(samlErrorMessage(undefined)).toBeNull()
    expect(samlErrorMessage('')).toBeNull()
  })
})
