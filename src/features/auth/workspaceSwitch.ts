/**
 * 「切换工作空间」纯逻辑（增强批次 7）。
 *
 * 语义：切换**不是**服务端会话语义，也不做跨租户 impersonation——它只是
 * 「退出当前会话 → 打开登录页并预填目标工作空间」的显式两步操作：
 * 1. 调用既有 `useSession().logout()`，由服务端撤销整个会话并清 Cookie；
 * 2. 跳转 `/login?tenant=<当前工作空间 slug>&switch=1`，由登录页预填并提示
 *    「已退出当前工作空间，请登录目标工作空间」。
 *
 * 目标 slug 取**当前会话**的工作空间（用户自己输入目标工作空间，或由管理员在
 * 目标工作空间为其开通账号）；不属于目标工作空间时仍走既有登录错误，不会新增
 * 账号/工作空间枚举面。平台管理员的跨租户入口仍是既有 `/t/{slug}` 深链与平台
 * 控制台，不在本流程内。
 *
 * 本模块不依赖 React/store，便于单测；登出失败时不导航，保留当前会话状态，
 * 与既有「退出登录」失败语义（会话保留、可重试）一致。
 */
import { isValidTenantSlug, normalizeTenantSlug } from './loginAttempt'
import { SWITCH_QUERY_PARAM } from './loginEntry'

/** 确认对话框标题/正文与失败提示的固定文案。 */
export const SWITCH_WORKSPACE_TITLE = '切换工作空间'
export const SWITCH_WORKSPACE_CONFIRM_TEXT =
  '切换工作空间会先退出当前工作空间并撤销本机会话，然后回到登录页。请使用目标工作空间的账号重新登录；服务端不会保留跨工作空间的会话。'
export const SWITCH_WORKSPACE_CONFIRM_BUTTON = '确认切换'

/**
 * 切换入口的登录页地址。slug 非法/为空时仍返回登录页（只带 switch=1），
 * 不把任意文本放进 URL；合法 slug 经 URL 编码。
 */
export function workspaceSwitchPath(tenantSlug: string): string {
  const slug = normalizeTenantSlug(tenantSlug)
  if (isValidTenantSlug(slug)) {
    return `/login?tenant=${encodeURIComponent(slug)}&${SWITCH_QUERY_PARAM}=1`
  }
  return `/login?${SWITCH_QUERY_PARAM}=1`
}

export interface WorkspaceSwitchDeps {
  /** 当前会话的工作空间 slug（来自服务端 user.tenant.slug）。 */
  tenantSlug: string
  /** 既有登出：撤销服务端会话并清理本地会话状态。 */
  logout: () => Promise<void>
  /** 清空查询缓存等内存数据；必须在登出成功后执行。 */
  clearClientState: () => void
  /** 跳转登录页（replace，避免后退回到已登出的受保护页面）。 */
  navigate: (to: string) => void
}

/**
 * 执行一次切换。顺序固定为 logout → clearClientState → navigate：
 * - 登出失败时抛出错误，不清理缓存、不导航（会话保留，调用方展示可重试提示）；
 * - 导航目标由 workspaceSwitchPath 生成，调用方无需拼接参数。
 */
export async function runWorkspaceSwitch(deps: WorkspaceSwitchDeps): Promise<string> {
  await deps.logout()
  deps.clearClientState()
  const target = workspaceSwitchPath(deps.tenantSlug)
  deps.navigate(target)
  return target
}
