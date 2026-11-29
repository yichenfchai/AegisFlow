import { beforeEach, describe, expect, it, vi } from 'vitest'

/**
 * 平台控制台 API 客户端测试：只验证请求路径/方法/请求体与查询串，不依赖真实
 * 网络；真正的响应类型由后端 OpenAPI 契约与集成测试保证。
 */

const { apiRequestMock } = vi.hoisted(() => ({ apiRequestMock: vi.fn() }))
vi.mock('@/stores/session', () => ({ apiRequest: apiRequestMock }))

import { platformAPI, platformTenantQueryString } from './platform'

beforeEach(() => {
  apiRequestMock.mockReset()
  apiRequestMock.mockResolvedValue({})
})

describe('platformTenantQueryString', () => {
  it('always submits limit/offset and omits an empty status filter', () => {
    expect(platformTenantQueryString({})).toBe('limit=20&offset=0')
    expect(platformTenantQueryString({ status: '', page: 1 } as never)).toBe('limit=20&offset=0')
  })

  it('includes the status filter and pagination', () => {
    expect(platformTenantQueryString({ limit: 12, offset: 24, status: 'suspended' })).toBe(
      'limit=12&offset=24&status=suspended',
    )
  })
})

describe('platformAPI', () => {
  it('lists tenants through the platform endpoint', async () => {
    await platformAPI.tenants({ limit: 12, offset: 0, status: 'active' })
    expect(apiRequestMock).toHaveBeenCalledWith('/platform/tenants?limit=12&offset=0&status=active')
  })

  it('creates a tenant with exactly the documented fields', async () => {
    await platformAPI.create({
      slug: 'acme',
      name: 'Acme',
      adminEmail: 'ops@acme.test',
      adminPassword: 'acme-strong-password',
    })
    expect(apiRequestMock).toHaveBeenCalledWith('/platform/tenants', {
      method: 'POST',
      body: JSON.stringify({
        slug: 'acme',
        name: 'Acme',
        adminEmail: 'ops@acme.test',
        adminPassword: 'acme-strong-password',
      }),
    })
  })

  it('patches name and/or status by tenant id with URL encoding', async () => {
    await platformAPI.update('tenant_other/id', { status: 'suspended' })
    expect(apiRequestMock).toHaveBeenCalledWith('/platform/tenants/tenant_other%2Fid', {
      method: 'PATCH',
      body: JSON.stringify({ status: 'suspended' }),
    })
  })
})
