/** Real account-management and administration APIs. */
import { apiRequest } from '@/stores/session'
import type { SessionUser } from '@/api/http'

export interface AccountUser extends SessionUser {
  disabled: boolean
  createdAt: number
}

export interface SessionInfo {
  id: string
  createdAt: number
  expiresAt: number
  remember: boolean
  current: boolean
}

export interface AuditEntry {
  id: string
  createdAt: number
  actorId: string
  actorUsername: string
  action: string
  objectType: string
  objectId: string
  result: 'success' | 'failure'
  detail: string
  requestId: string
}

export interface Page<T> {
  items: T[]
  total: number
  limit: number
  offset: number
}

/** Optional admin audit filters; all fields are AND-combined by the server. */
export interface AuditFilters {
  action?: string
  objectType?: string
  result?: 'success' | 'failure'
  actor?: string
  from?: string
  to?: string
}

/**
 * Builds the admin audit query string. Empty filters are omitted and limit/
 * offset are always present. Values are percent-encoded because actor names
 * and RFC3339 timestamps may contain reserved characters.
 */
export function auditQueryString(filters: AuditFilters, limit: number, offset: number): string {
  const parts = [`limit=${limit}`, `offset=${offset}`]
  const keys = ['action', 'objectType', 'result', 'actor', 'from', 'to'] as const
  for (const key of keys) {
    const value = filters[key]
    if (value) parts.push(`${key}=${encodeURIComponent(value)}`)
  }
  return parts.join('&')
}

export const accountAPI = {
  changePassword: (currentPassword: string, newPassword: string) =>
    apiRequest<{ changed: boolean }>('/auth/password', {
      method: 'POST',
      body: JSON.stringify({ currentPassword, newPassword }),
    }),
  sessions: () => apiRequest<SessionInfo[]>('/auth/sessions'),
  revokeSession: (id: string) =>
    apiRequest<{ revoked: boolean }>(`/auth/sessions/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  revokeOtherSessions: () => apiRequest<{ revoked: number }>('/auth/sessions', { method: 'DELETE' }),
}

export const adminAPI = {
  users: (limit = 20, offset = 0) =>
    apiRequest<Page<AccountUser>>(`/users?limit=${limit}&offset=${offset}`),
  createUser: (input: { username: string; password: string; displayName?: string; role: string }) =>
    apiRequest<AccountUser>('/users', { method: 'POST', body: JSON.stringify(input) }),
  updateUser: (id: string, patch: { role?: string; disabled?: boolean }) =>
    apiRequest<{ updated: boolean }>(`/users/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    }),
  resetPassword: (id: string, password: string) =>
    apiRequest<{ reset: boolean }>(`/users/${encodeURIComponent(id)}/password-reset`, {
      method: 'POST',
      body: JSON.stringify({ password }),
    }),
  audit: (filters: AuditFilters = {}, limit = 20, offset = 0) =>
    apiRequest<Page<AuditEntry>>(`/audit?${auditQueryString(filters, limit, offset)}`),
}

export const AUDIT_ACTION_TEXT: Record<string, string> = {
  'auth.login': '登录',
  'user.create': '创建用户',
  'user.password_change': '修改密码',
  'user.password_reset': '重置密码',
  'user.disable': '禁用账号',
  'user.enable': '启用账号',
  'user.role_change': '变更角色',
  'session.revoke': '撤销会话',
  'session.revoke_all': '撤销其他会话',
  'project.create': '创建项目',
  'project.update': '更新项目',
  'project.archive': '归档项目',
  'project.unarchive': '恢复项目',
  'project.member_add': '添加项目成员',
  'project.member_update': '变更成员角色',
  'project.member_remove': '移除项目成员',
  'project.repo_credential.set': '设置私有仓库凭据',
  'project.repo_credential.clear': '清除私有仓库凭据',
  'build.trigger': '触发构建',
  'build.cancel': '取消构建',
  'deployment.create': '创建部署',
  'deployment.cancel': '取消部署',
  'deployment.rollback': '回滚部署',
  'approval.request': '发起审批',
  'approval.approve': '批准审批',
  'approval.reject': '拒绝审批',
  'approval.expire': '审批过期',
  'build.retry': '重试构建',
  'deployment_target.create': '创建部署目标',
  'deployment_target.update': '更新部署目标',
  'deployment_target.remove': '删除部署目标',
  'deployment_target.check': '检查部署目标',
  'policy.update': '更新自动化策略',
}

export const AUDIT_OBJECT_TEXT: Record<string, string> = {
  user: '用户',
  session: '会话',
  project: '项目',
  deployment_target: '部署目标',
  build: '构建',
  deployment: '部署',
  approval: '审批',
  policy: '策略',
}
