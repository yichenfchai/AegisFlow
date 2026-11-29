/**
 * 平台控制台纯逻辑（批次 G2）：状态文案、操作可用性、表单本地校验与中文错误
 * 映射。页面只做渲染与请求编排，规则集中在这里以便 node 环境下单测，不依赖
 * React / DOM / fetch。
 */
import { ApiError } from '@/api/errors'
import type {
  CreatePlatformTenantInput,
  PlatformTenant,
  PlatformTenantStatus,
  PlatformTenantQuery,
} from '@/api/platform'
import { isValidTenantSlug } from '@/features/auth/loginAttempt'

export const PLATFORM_TENANT_STATUS_TEXT: Record<PlatformTenantStatus, string> = {
  active: '启用',
  suspended: '已停用',
}

export const PLATFORM_TENANT_STATUS_TONE: Record<PlatformTenantStatus, 'success' | 'pending'> = {
  active: 'success',
  suspended: 'pending',
}

/** 列表状态筛选选项：空值表示全部租户。 */
export const TENANT_STATUS_FILTER_OPTIONS: { value: '' | PlatformTenantStatus; label: string }[] = [
  { value: '', label: '全部状态' },
  { value: 'active', label: '启用' },
  { value: 'suspended', label: '已停用' },
]

export const PAGE_SIZE = 12

export interface TenantStatusAction {
  /** 点击后要切换到的目标状态。 */
  next: PlatformTenantStatus
  /** 按钮文案。 */
  label: string
  /** 二次确认标题。 */
  confirmTitle: string
  /** 二次确认正文。 */
  confirmText: string
  /** 危险操作（停用）用红色按钮。 */
  danger: boolean
}

/** 行操作：启用中的租户可停用，已停用的租户可激活。 */
export function tenantStatusAction(tenant: Pick<PlatformTenant, 'slug' | 'status'>): TenantStatusAction {
  if (tenant.status === 'active') {
    return {
      next: 'suspended',
      label: '停用',
      confirmTitle: `停用工作空间「${tenant.slug}」`,
      confirmText: '停用后该工作空间的所有登录、刷新与既有访问令牌立即失效，用户将无法继续使用；可以稍后重新激活。',
      danger: true,
    }
  }
  return {
    next: 'active',
    label: '激活',
    confirmTitle: `激活工作空间「${tenant.slug}」`,
    confirmText: '激活后该工作空间可以重新登录；此前被拒绝/撤销的会话不会恢复。',
    danger: false,
  }
}

/**
 * 停用自身所属租户会撤销调用者自己的会话并可能让部署失去平台管理入口，因此
 * 服务端返回 409、前端禁用按钮。返回空字符串表示允许操作。
 */
export function suspendDisabledReason(
  tenant: Pick<PlatformTenant, 'id' | 'status'>,
  currentTenantID: string | undefined,
): string {
  if (tenant.status !== 'active') return ''
  if (currentTenantID && tenant.id === currentTenantID) {
    return '不能停用当前登录所属的工作空间（会撤销本次登录并可能失去平台管理入口）'
  }
  return ''
}

/**
 * 创建租户表单的本地校验；返回中文错误，空字符串表示通过。规则与服务端一致：
 * slug 1-32 小写字母/数字/中间短横线；name 1-64 字节；邮箱含 @；密码 12-72 字节。
 */
export function validateCreateTenantInput(input: CreatePlatformTenantInput): string {
  if (!isValidTenantSlug(input.slug.trim())) {
    return '工作空间标识只能包含小写字母、数字和短横线（1-32 个字符，且不能以短横线开头或结尾）'
  }
  const name = input.name.trim()
  if (name === '' || new TextEncoder().encode(name).length > 64) {
    return '名称不能为空，且最多 64 字节'
  }
  const email = input.adminEmail.trim()
  if (!/^[^@\s]+@[^@\s]+$/.test(email) || email.length > 320) {
    return '管理员邮箱格式不正确'
  }
  const passwordBytes = new TextEncoder().encode(input.adminPassword).length
  if (passwordBytes < 12 || passwordBytes > 72) {
    return '管理员密码长度必须为 12-72 字节'
  }
  return ''
}

/** 表单提交前归一化：去掉 slug/name/email 的首尾空白，密码原样提交。 */
export function normalizeCreateTenantInput(input: CreatePlatformTenantInput): CreatePlatformTenantInput {
  return {
    slug: input.slug.trim(),
    name: input.name.trim(),
    adminEmail: input.adminEmail.trim(),
    adminPassword: input.adminPassword,
  }
}

/** 列表过滤参数：状态为空时不提交该参数（服务端返回全部租户）。 */
export function tenantListQuery(
  status: '' | PlatformTenantStatus,
  page: number,
  pageSize: number = PAGE_SIZE,
): PlatformTenantQuery {
  return { status: status || undefined, limit: pageSize, offset: (page - 1) * pageSize }
}

/**
 * 平台接口错误 → 用户可见中文。后端 message 是英文内部说明，绝不直接展示；
 * 400/403/409/404 各自给出可操作提示，其他错误交给统一文案。
 */
export function platformActionError(cause: unknown, action: string): string {
  if (cause instanceof ApiError) {
    if (cause.status === 400) return `${action}失败：提交的内容不合法，请检查工作空间标识、名称、邮箱与密码规则`
    if (cause.status === 403) return `${action}失败：当前账号没有平台管理员权限`
    if (cause.status === 404) return `${action}失败：工作空间不存在或已被移除，请刷新列表`
    if (cause.status === 409) {
      if (cause.code === 'self_suspend_forbidden') return '不能停用当前登录所属的工作空间'
      return `${action}失败：工作空间标识已被占用或状态冲突，请刷新后重试`
    }
    if (cause.status === 401) return '登录状态已失效，请重新登录'
  }
  return `${action}失败，请稍后重试`
}
