/**
 * 登录页入口预填逻辑（增强批次 7）。
 *
 * 登录页有三个预填来源，优先级从高到低：
 * 1. URL `?tenant=<slug>`（既有 F3 行为；也是「切换工作空间」的目标参数），可编辑；
 * 2. 租户子域（`<slug>.<tenantBaseDomain>`，只读提示，避免用户误以为可以跨工作空间登录）；
 * 3. 无预填（单工作空间/本地 localhost 行为完全不变）。
 *
 * `?switch=1` 只影响提示文案（来自用户菜单的「切换工作空间」），不影响登录请求：
 * 切换 = 先退出当前会话，再用目标工作空间账号重新登录，服务端从不跨租户切换会话。
 *
 * 本模块是纯函数，不读取 DOM、不发起网络请求；密码永远由用户在表单里重新输入，
 * 这里也刻意不返回任何账号/口令字段。
 */
import { tenantSlugFromSearch } from './loginAttempt'
import { tenantFromHostname } from './tenantSubdomain'

/** 「切换工作空间」入口跳回登录页时显示的固定提示。 */
export const SWITCH_WORKSPACE_NOTICE = '已退出当前工作空间，请登录目标工作空间'
/** 子域决定工作空间时的只读提示。 */
export const SUBDOMAIN_TENANT_NOTICE = '当前工作空间由访问子域确定（只读）；如需切换，请登录后使用用户菜单中的「切换工作空间」。'
/** 由 `?switch=1` 标记「刚退出旧工作空间、等待登录目标工作空间」。 */
export const SWITCH_QUERY_PARAM = 'switch'

/** 预填来源：查询参数可编辑，子域只读，none 表示不预填（既有行为）。 */
export type LoginTenantSource = 'none' | 'query' | 'subdomain'

export interface LoginPrefill {
  /** 预填的工作空间标识；空串表示不预填、也不提交 tenantSlug。 */
  tenantSlug: string
  tenantSource: LoginTenantSource
  /** 子域来源时输入框只读，避免被误改成其他工作空间。 */
  tenantLocked: boolean
  /** URL 带 `switch=1`：显示「已退出当前工作空间」提示。 */
  switching: boolean
}

/** URL 是否带 `switch=1`（切换工作空间入口跳转的标记）。 */
export function isWorkspaceSwitchSearch(search: string): boolean {
  return new URLSearchParams(search).get(SWITCH_QUERY_PARAM) === '1'
}

/**
 * 计算登录表单的租户预填。`hostname` 通常是 `window.location.hostname`，
 * `tenantBaseDomain` 来自 public-config（null/非法表示未启用子域路由）。
 */
export function loginPrefill(input: {
  search: string
  hostname: string
  tenantBaseDomain: unknown
}): LoginPrefill {
  const switching = isWorkspaceSwitchSearch(input.search)
  const querySlug = tenantSlugFromSearch(input.search)
  if (querySlug !== '') {
    return { tenantSlug: querySlug, tenantSource: 'query', tenantLocked: false, switching }
  }
  const subdomainSlug = tenantFromHostname(input.hostname, input.tenantBaseDomain)
  if (subdomainSlug !== '') {
    return { tenantSlug: subdomainSlug, tenantSource: 'subdomain', tenantLocked: true, switching }
  }
  return { tenantSlug: '', tenantSource: 'none', tenantLocked: false, switching }
}
