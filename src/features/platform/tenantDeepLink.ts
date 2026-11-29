/**
 * 租户路径深链 `/t/:tenantSlug` 的纯逻辑（批次 G2）。
 *
 * 语义（与鉴权契约一致）：
 * - 未登录：跳转 `/login?tenant=<slug>`（登录页已有预填并展开工作空间标识）；
 * - 已登录且当前会话租户 slug 匹配：跳转首页 `/`；
 * - 已登录但租户不匹配：显示中文提示页，提供「重新登录」按钮（退出后跳
 *   `/login?tenant=<slug>`），**不自动退出**，避免一次误点链接就销毁会话；
 * - 会话恢复中：等待；恢复失败：显示错误。
 *
 * 本模块不依赖 React 或 store，便于单测。
 */
import type { SessionUser } from '@/api/http'

export type TenantDeepLinkOutcome = 'wait' | 'login' | 'home' | 'mismatch' | 'error'

export interface TenantDeepLinkInput {
  /** 会话状态，来自 useSession().status。 */
  status: 'loading' | 'authenticated' | 'anonymous' | 'error'
  /** 已登录时的会话租户 slug；未登录/加载中为 undefined。 */
  sessionTenantSlug?: string
  /** 深链中的目标租户 slug（来自 URL 路径参数，可能非法）。 */
  targetSlug: string
}

/** 计算深链页面的动作。非法的目标 slug 按不匹配处理（页面仍给出重新登录入口）。 */
export function tenantDeepLinkOutcome(input: TenantDeepLinkInput): TenantDeepLinkOutcome {
  switch (input.status) {
    case 'loading':
      return 'wait'
    case 'error':
      return 'error'
    case 'anonymous':
      return 'login'
    case 'authenticated':
      return input.sessionTenantSlug !== undefined && input.sessionTenantSlug === input.targetSlug ? 'home' : 'mismatch'
    default:
      return 'error'
  }
}

/** 登录页地址：目标租户 slug 作为 `?tenant=` 预填参数。 */
export function tenantLoginPath(targetSlug: string): string {
  return `/login?tenant=${encodeURIComponent(targetSlug)}`
}

/** 深链未登录重定向：保留目标租户，登录成功后仍进入首页（深链只用于标识工作空间）。 */
export function tenantDeepLinkLoginPath(targetSlug: string): string {
  return tenantLoginPath(targetSlug)
}

/** 会话租户与链接不一致时的固定中文提示（页面与测试共用）。 */
export const TENANT_DEEP_LINK_MISMATCH_TITLE = '当前登录的工作空间与链接不一致'
export const TENANT_DEEP_LINK_MISMATCH_TEXT =
  '你已登录的工作空间与这个链接指向的工作空间不同。为避免误退出当前会话，页面不会自动切换；可以返回首页继续使用，或退出后使用该工作空间的账号重新登录。'

/** 深链目标与当前会话是否一致（供页面展示链接标识）。 */
export function deepLinkMatchesSession(user: SessionUser | null, targetSlug: string): boolean {
  return user !== null && user.tenant.slug === targetSlug
}
