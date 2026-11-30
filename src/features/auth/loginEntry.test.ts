import { describe, expect, it } from 'vitest'
import {
  SUBDOMAIN_TENANT_NOTICE,
  SWITCH_WORKSPACE_NOTICE,
  isWorkspaceSwitchSearch,
  loginPrefill,
} from './loginEntry'

/**
 * 登录页预填（增强批次 7）：?tenant= 可编辑且优先，子域只读，?switch=1 只影响
 * 提示；预填结果只有工作空间字段，绝不包含用户名/密码等凭据（密码必须由用户
 * 重新输入，切换工作空间也不自动登录）。
 */

const BASE = 'example.com'
const HOSTNAME = 'acme.example.com'

describe('loginPrefill', () => {
  it('keeps the existing behavior when no workspace can be resolved', () => {
    expect(loginPrefill({ search: '', hostname: 'localhost', tenantBaseDomain: null })).toEqual({
      tenantSlug: '',
      tenantSource: 'none',
      tenantLocked: false,
      switching: false,
    })
    // Unconfigured deployment: a tenant-looking localhost host still prefills nothing.
    expect(loginPrefill({ search: '', hostname: 'acme.localhost', tenantBaseDomain: null }).tenantSlug).toBe('')
  })

  it('prefills an editable workspace from ?tenant=<slug>', () => {
    expect(loginPrefill({ search: '?tenant=acme', hostname: 'localhost', tenantBaseDomain: null })).toEqual({
      tenantSlug: 'acme',
      tenantSource: 'query',
      tenantLocked: false,
      switching: false,
    })
    // A valid query parameter wins over the subdomain (workspace switch target).
    expect(
      loginPrefill({ search: '?tenant=other', hostname: HOSTNAME, tenantBaseDomain: BASE }),
    ).toEqual({ tenantSlug: 'other', tenantSource: 'query', tenantLocked: false, switching: false })
  })

  it('prefills a read-only workspace from the tenant subdomain', () => {
    const prefill = loginPrefill({ search: '', hostname: HOSTNAME, tenantBaseDomain: BASE })
    expect(prefill).toEqual({ tenantSlug: 'acme', tenantSource: 'subdomain', tenantLocked: true, switching: false })
    expect(SUBDOMAIN_TENANT_NOTICE).toContain('只读')
  })

  it('recognizes the workspace-switch marker and keeps the notice', () => {
    expect(isWorkspaceSwitchSearch('?switch=1')).toBe(true)
    expect(isWorkspaceSwitchSearch('?tenant=acme&switch=1')).toBe(true)
    expect(isWorkspaceSwitchSearch('?switch=0')).toBe(false)
    expect(isWorkspaceSwitchSearch('')).toBe(false)

    const prefill = loginPrefill({ search: '?tenant=acme&switch=1', hostname: 'localhost', tenantBaseDomain: null })
    expect(prefill.switching).toBe(true)
    expect(prefill.tenantSlug).toBe('acme')
    expect(SWITCH_WORKSPACE_NOTICE).toBe('已退出当前工作空间，请登录目标工作空间')
  })

  it('ignores an invalid ?tenant= and falls back to the subdomain', () => {
    expect(loginPrefill({ search: '?tenant=Not-A-Slug', hostname: HOSTNAME, tenantBaseDomain: BASE })).toEqual({
      tenantSlug: 'acme',
      tenantSource: 'subdomain',
      tenantLocked: true,
      switching: false,
    })
  })

  it('never carries credentials: only the workspace fields are prefilled', () => {
    const prefill = loginPrefill({ search: '?tenant=acme&switch=1', hostname: HOSTNAME, tenantBaseDomain: BASE })
    expect(Object.keys(prefill).sort()).toEqual(['switching', 'tenantLocked', 'tenantSlug', 'tenantSource'])
    expect(JSON.stringify(prefill)).not.toMatch(/password|username/i)
  })
})
