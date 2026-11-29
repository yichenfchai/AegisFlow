/**
 * 平台控制台 API（批次 G2）：部署级租户管理，仅平台管理员可调用。
 *
 * 与服务端一致：非平台管理员（即使是租户 admin）调用会得到 403；未登录 401。
 * 停用某个租户会让该租户的登录/刷新/既有 access token 立即失效；调用者不能停用
 * 自己所属的租户（服务端 409，前端同时禁用按钮）。
 */
import { apiRequest } from '@/stores/session'
import type { Page } from '@/api/account'

export type PlatformTenantStatus = 'active' | 'suspended'

/** 平台控制台中的租户行；计数由服务端按租户统计。 */
export interface PlatformTenant {
  id: string
  slug: string
  name: string
  status: PlatformTenantStatus
  userCount: number
  projectCount: number
  /** Unix 秒 */
  createdAt: number
  /** Unix 秒 */
  updatedAt: number
}

export interface PlatformAdmin {
  id: string
  username: string
  /** 初始管理员邮箱；任何响应都不包含密码。 */
  email: string
}

export interface CreatedPlatformTenant {
  tenant: PlatformTenant
  admin: PlatformAdmin
}

export interface CreatePlatformTenantInput {
  slug: string
  name: string
  adminEmail: string
  /** 12-72 字节；只在请求体中出现，绝不回显。 */
  adminPassword: string
}

export interface UpdatePlatformTenantInput {
  name?: string
  status?: PlatformTenantStatus
}

export interface PlatformTenantQuery {
  limit?: number
  offset?: number
  status?: PlatformTenantStatus
}

/** 组装列表查询串：空状态筛选省略，limit/offset 总是显式提交。 */
export function platformTenantQueryString(query: PlatformTenantQuery): string {
  const parts = [`limit=${query.limit ?? 20}`, `offset=${query.offset ?? 0}`]
  if (query.status) parts.push(`status=${encodeURIComponent(query.status)}`)
  return parts.join('&')
}

export const platformAPI = {
  tenants: (query: PlatformTenantQuery = {}) =>
    apiRequest<Page<PlatformTenant>>(`/platform/tenants?${platformTenantQueryString(query)}`),
  create: (input: CreatePlatformTenantInput) =>
    apiRequest<CreatedPlatformTenant>('/platform/tenants', {
      method: 'POST',
      body: JSON.stringify(input),
    }),
  update: (id: string, patch: UpdatePlatformTenantInput) =>
    apiRequest<PlatformTenant>(`/platform/tenants/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    }),
}
