import {
  ApiError,
  NETWORK_ERROR_TEXT,
  TIMEOUT_ERROR_TEXT,
  apiErrorText,
} from './errors'

export { ApiError } from './errors'

/**
 * 当前会话所属的租户（工作空间）元数据。`id` 只在服务端使用；界面展示 `name`
 * 并在 title/提示里使用 `slug`，登录歧义时把 `slug` 作为 tenantSlug 提交。
 */
export interface TenantInfo {
  id: string
  slug: string
  name: string
}
export interface SessionUser {
  id: string
  username: string
  displayName: string
  role: 'admin' | 'member' | 'viewer'
  /**
   * 部署级平台管理员能力（批次 G2）：与租户内角色正交，由服务端每次请求从数据库
   * 读取（JWT 不携带），因此提升/解除后立即生效。仅用于显示「平台控制台」入口与
   * 通过路由守卫；真正的授权仍由服务端 `/api/v1/platform/*` 校验。
   */
  isPlatformAdmin: boolean
  tenant: TenantInfo
}
export interface AuthSession {
  user: SessionUser
  accessToken: string
  expiresIn: number
}
// A relative URL keeps refresh cookies on the application's origin, including in development.
const baseURL = (import.meta.env.VITE_API_BASE_URL ?? '/api/v1').replace(/\/$/, '')
/** 单次请求上限；超时与网络故障都归一为客户端 ApiError，文案由 errors.ts 统一提供。 */
const REQUEST_TIMEOUT_MS = 15_000

/** name 判定的结构化检查：DOMException 不是 Error 子类，浏览器里只能按 name 识别。 */
function isNamedError(cause: unknown, name: string): boolean {
  return (
    typeof cause === 'object' &&
    cause !== null &&
    'name' in cause &&
    (cause as { name: unknown }).name === name
  )
}

/** Retry-After 只接受非负整数秒；HTTP-date 等形式忽略，退回通用限流文案。 */
function parseRetryAfter(value: string | null): number | undefined {
  if (!value) return undefined
  const seconds = Number.parseInt(value, 10)
  return Number.isFinite(seconds) && seconds >= 0 ? seconds : undefined
}

/**
 * 统一发起 fetch：超时、主动取消与网络故障都归一为客户端 ApiError，文案由
 * errors.ts 提供。JSON 与 Blob 两类请求共用同一套网络错误语义。
 */
async function fetchApi(path: string, init: RequestInit, headers: Headers): Promise<Response> {
  const timeoutSignal = init.signal ? undefined : AbortSignal.timeout(REQUEST_TIMEOUT_MS)
  try {
    return await fetch(`${baseURL}${path}`, {
      ...init,
      headers,
      credentials: 'include',
      signal: init.signal ?? timeoutSignal,
    })
  } catch (cause) {
    // 后端英文错误 message 不进入任何展示路径；这里只区分超时、主动取消与网络故障。
    if (isNamedError(cause, 'TimeoutError') || timeoutSignal?.aborted) {
      throw new ApiError(0, 'timeout', TIMEOUT_ERROR_TEXT)
    }
    if (init.signal?.aborted || isNamedError(cause, 'AbortError')) {
      throw new ApiError(0, 'request_aborted', apiErrorText('request_aborted'))
    }
    throw new ApiError(0, 'network_error', NETWORK_ERROR_TEXT)
  }
}

interface ErrorPayload {
  error?: { code: string; message: string }
  requestId?: string
}

/** 把已解析的错误封套归一为 ApiError；只信任 code 与 requestId。 */
function apiErrorFromPayload(response: Response, payload: ErrorPayload): ApiError {
  const code = payload.error?.code ?? 'request_failed'
  const retryAfter =
    response.status === 429 ? parseRetryAfter(response.headers.get('Retry-After')) : undefined
  return new ApiError(response.status, code, apiErrorText(code, retryAfter), payload.requestId, retryAfter)
}

/**
 * 把失败响应归一为 ApiError。非 JSON 错误体（代理/网关页）退回通用
 * request_failed 文案，绝不渲染响应正文。
 */
async function errorFromResponse(response: Response): Promise<ApiError> {
  let payload: ErrorPayload = {}
  try {
    payload = await response.json()
  } catch {
    // A non-JSON error body (proxy/page) still maps to the shared fallback text.
  }
  return apiErrorFromPayload(response, payload)
}

export async function httpRequest<T>(path: string, init: RequestInit = {}, token?: string): Promise<T> {
  const headers = new Headers(init.headers)
  headers.set('Accept', 'application/json')
  if (init.body !== undefined) headers.set('Content-Type', 'application/json')
  if (token) headers.set('Authorization', `Bearer ${token}`)
  const response = await fetchApi(path, init, headers)
  let payload: { data?: T; error?: { code: string; message: string }; requestId?: string }
  try {
    payload = await response.json()
  } catch {
    throw new ApiError(response.status, 'invalid_response', apiErrorText('invalid_response'))
  }
  if (!response.ok) {
    throw apiErrorFromPayload(response, payload)
  }
  if (!('data' in payload)) {
    throw new ApiError(response.status, 'invalid_response', apiErrorText('invalid_response'), payload.requestId)
  }
  return payload.data as T
}

/** Blob 下载结果：响应头用于读取 X-Audit-Truncated 这类元信息。 */
export interface BlobPayload {
  blob: Blob
  headers: Headers
}

/**
 * 下载型请求（例如审计 CSV 导出）：成功时返回 Blob 与响应头，失败时与
 * httpRequest 一样把统一 JSON 错误封套归一为 ApiError。鉴权 token 由会话层注入。
 */
export async function httpBlobRequest(
  path: string,
  init: RequestInit = {},
  token?: string,
): Promise<BlobPayload> {
  const headers = new Headers(init.headers)
  // CSV export is the default blob consumer; binary endpoints (build
  // artifacts) pass their own Accept so this helper stays generic.
  if (!headers.has('Accept')) headers.set('Accept', 'text/csv')
  if (token) headers.set('Authorization', `Bearer ${token}`)
  const response = await fetchApi(path, init, headers)
  if (!response.ok) {
    throw await errorFromResponse(response)
  }
  return { blob: await response.blob(), headers: response.headers }
}
export const authAPI = {
  // tenantSlug is only sent when the caller resolved a workspace; the backend
  // rejects an empty string, and omitting it keeps the single-tenant login
  // contract (the identifier must then be unique across tenants).
  login: (username: string, password: string, remember: boolean, tenantSlug?: string) =>
    httpRequest<AuthSession>('/auth/login', {
      method: 'POST',
      body: JSON.stringify(tenantSlug ? { username, password, remember, tenantSlug } : { username, password, remember }),
    }),
  refresh: () => httpRequest<AuthSession>('/auth/refresh', { method: 'POST', body: '{}' }),
  logout: () => httpRequest<{ loggedOut: boolean }>('/auth/logout', { method: 'POST', body: '{}' }),
  me: (token: string) => httpRequest<SessionUser>('/auth/me', {}, token),
}

/**
 * 公共配置探针（增强批次 7/8，无会话）：登录页在登录前据此解析租户子域，
 * 并决定是否渲染 SAML 单点登录入口。
 * 响应包含 `{tenantBaseDomain, samlEnabled}`：tenantBaseDomain 未配置
 * `AEGIS_TENANT_BASE_DOMAIN` 时为 null；samlEnabled 表示部署级 SAML 2.0 单点
 * 登录是否已在后端启动时加载成功（未启用时为 false）。租户列表、IdP 地址、
 * 来源白名单与其他部署配置一律不下发。
 */
export interface PublicConfig {
  tenantBaseDomain: string | null
  samlEnabled: boolean
}

export const publicConfigAPI = {
  config: () => httpRequest<PublicConfig>('/public-config'),
}

/**
 * OIDC 单点登录可用性探针（公开、GET）。未配置时后端返回
 * `{enabled:false,label:''}`，不会泄露 issuer/client id；登录页据此决定是否
 * 渲染 SSO 入口，未启用时页面保持纯密码登录，不显示任何 SSO 占位。
 */
export interface OIDCConfig {
  enabled: boolean
  label: string
}

export const oidcAPI = {
  config: () => httpRequest<OIDCConfig>('/auth/oidc/config'),
}

/**
 * LDAP 目录认证可用性探针与登录（阶段 G）。
 *
 * 未配置 `AEGIS_LDAP_URL` 时后端返回 `{enabled:false,label:''}`，不泄露目录地址、
 * BaseDN 或过滤器；登录页据此决定是否渲染目录入口，未启用时保持纯密码登录。
 * 登录只复用 Cookie 之外没有任何本地凭证：服务端校验目录口令后签发与密码登录
 * 相同的 refresh Cookie。
 */
export interface LDAPConfig {
  enabled: boolean
  label: string
}

export const ldapAPI = {
  config: () => httpRequest<LDAPConfig>('/auth/ldap/config'),
  // tenantSlug 只在用户显式填写时提交；空串会被后端严格 JSON 校验拒绝，
  // 省略该字段才保持「跨租户唯一标识」的既有契约。
  login: (username: string, password: string, tenantSlug?: string) =>
    httpRequest<AuthSession>('/auth/ldap/login', {
      method: 'POST',
      body: JSON.stringify(tenantSlug ? { username, password, tenantSlug } : { username, password }),
    }),
}
