import { describe, expect, it } from 'vitest'
import { ApiError } from '@/api/errors'
import {
  PAGE_SIZE,
  PLATFORM_TENANT_STATUS_TEXT,
  PLATFORM_TENANT_STATUS_TONE,
  normalizeCreateTenantInput,
  platformActionError,
  suspendDisabledReason,
  tenantListQuery,
  tenantStatusAction,
  validateCreateTenantInput,
} from './tenantConsole'

const activeTenant = { id: 'tenant_other_0000000000000001', slug: 'acme', name: 'Acme', status: 'active' as const }
const suspendedTenant = { ...activeTenant, status: 'suspended' as const }

describe('platform tenant console pure logic', () => {
  it('maps status text and badge tones', () => {
    expect(PLATFORM_TENANT_STATUS_TEXT).toEqual({ active: '启用', suspended: '已停用' })
    expect(PLATFORM_TENANT_STATUS_TONE.active).toBe('success')
    expect(PLATFORM_TENANT_STATUS_TONE.suspended).toBe('pending')
  })

  it('builds suspend/activate actions with confirmation copy', () => {
    const suspend = tenantStatusAction(activeTenant)
    expect(suspend.next).toBe('suspended')
    expect(suspend.label).toBe('停用')
    expect(suspend.danger).toBe(true)
    expect(suspend.confirmTitle).toContain('acme')
    expect(suspend.confirmText).toContain('登录')

    const activate = tenantStatusAction(suspendedTenant)
    expect(activate.next).toBe('active')
    expect(activate.label).toBe('激活')
    expect(activate.danger).toBe(false)
  })

  it('disables suspending the tenant the caller belongs to', () => {
    expect(suspendDisabledReason(activeTenant, activeTenant.id)).toContain('不能停用当前登录所属的工作空间')
    expect(suspendDisabledReason(activeTenant, 'tenant_default_0000000000000001')).toBe('')
    // An already suspended tenant has no suspend action left to disable.
    expect(suspendDisabledReason(suspendedTenant, suspendedTenant.id)).toBe('')
    expect(suspendDisabledReason(activeTenant, undefined)).toBe('')
  })

  it('validates the create-tenant form like the server', () => {
    const valid = { slug: 'acme', name: 'Acme', adminEmail: 'ops@acme.test', adminPassword: 'acme-strong-password' }
    expect(validateCreateTenantInput(valid)).toBe('')
    expect(validateCreateTenantInput({ ...valid, slug: 'Acme' })).toContain('工作空间标识')
    expect(validateCreateTenantInput({ ...valid, slug: '-acme' })).toContain('工作空间标识')
    expect(validateCreateTenantInput({ ...valid, name: '   ' })).toContain('名称')
    expect(validateCreateTenantInput({ ...valid, name: 'x'.repeat(65) })).toContain('名称')
    expect(validateCreateTenantInput({ ...valid, adminEmail: 'ops' })).toContain('邮箱')
    expect(validateCreateTenantInput({ ...valid, adminPassword: 'short' })).toContain('12-72')
    // Byte length, not character count: 10 multi-byte characters exceed nothing,
    // but the documented limit is bytes and ASCII bounds are checked explicitly.
    expect(validateCreateTenantInput({ ...valid, adminPassword: 'abcdefghijkl' })).toBe('')
  })

  it('normalizes the create form before submitting', () => {
    expect(
      normalizeCreateTenantInput({ slug: ' acme ', name: ' Acme ', adminEmail: ' ops@acme.test ', adminPassword: ' pw ' }),
    ).toEqual({ slug: 'acme', name: 'Acme', adminEmail: 'ops@acme.test', adminPassword: ' pw ' })
  })

  it('maps platform errors to Chinese with actionable detail', () => {
    expect(platformActionError(new ApiError(400, 'validation_failed', 'validation'), '创建')).toContain('不合法')
    expect(platformActionError(new ApiError(403, 'forbidden', 'forbidden'), '停用')).toContain('平台管理员权限')
    expect(platformActionError(new ApiError(404, 'not_found', 'not found'), '激活')).toContain('不存在')
    expect(
      platformActionError(new ApiError(409, 'self_suspend_forbidden', 'cannot suspend the tenant the calling platform administrator belongs to'), '停用'),
    ).toBe('不能停用当前登录所属的工作空间')
    expect(platformActionError(new ApiError(409, 'conflict', 'tenant slug already exists'), '创建')).toContain('已被占用')
    expect(platformActionError(new ApiError(401, 'unauthorized', 'unauthorized'), '创建')).toContain('重新登录')
    expect(platformActionError(new Error('boom'), '创建')).toContain('创建失败')
  })

  it('builds the list query with an optional status filter and pagination', () => {
    expect(PAGE_SIZE).toBe(12)
    expect(tenantListQuery('', 1)).toEqual({ status: undefined, limit: 12, offset: 0 })
    expect(tenantListQuery('suspended', 3)).toEqual({ status: 'suspended', limit: 12, offset: 24 })
  })
})
