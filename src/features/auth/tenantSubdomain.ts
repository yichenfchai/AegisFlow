/**
 * 租户子域解析（增强批次 7）。
 *
 * 后端 `GET /api/v1/public-config` 只暴露 `tenantBaseDomain`（未配置为 null）。
 * 前端据此把浏览器 hostname 解析为工作空间标识：
 * - hostname 必须严格等于 `<slug>.<tenantBaseDomain>`；
 * - 只有**最左单标签**被当作租户 slug，且必须符合后端租户 slug 契约
 *   （`isValidTenantSlug`：1-32 个小写字母/数字/中间短横线）；
 * - `www`、空前缀、多级子域（`a.b.example.com`）、IP、端口、带点/非法字符一律
 *   不解析：宁可不预填，也不能把用户带进一个并非其目标的工作空间。
 *
 * 本模块是纯函数（不依赖 DOM / React / fetch），便于在 node 环境单测；
 * `window.location.hostname` 由调用方传入。
 */
import { isValidTenantSlug } from './loginAttempt'

/** 与后端 config 一致的 DNS 域名上限（RFC 1035）。 */
export const MAX_TENANT_BASE_DOMAIN_LENGTH = 253

const DNS_LABEL_PATTERN = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/

/**
 * 归一化后端下发的 tenantBaseDomain：trim + 小写，并校验为不含 scheme/端口/路径
 * 的普通 DNS 域名（至少两段，每段 1-63 个小写 ASCII 字母/数字/中间短横线，总长
 * ≤253 字节）。返回空串表示「不可用」，调用方按未配置处理。
 *
 * 后端已做同样校验，这里再校验一次是防御性的：即使后端被错误配置或响应被
 * 篡改，前端也不会用非法 base 去匹配 hostname。
 */
export function normalizeTenantBaseDomain(value: unknown): string {
  if (typeof value !== 'string') return ''
  const domain = value.trim().toLowerCase()
  if (domain === '' || domain.length > MAX_TENANT_BASE_DOMAIN_LENGTH) return ''
  if (domain.includes(':') || domain.includes('/') || domain.includes('?') || domain.includes('#')) return ''
  const labels = domain.split('.')
  if (labels.length < 2) return ''
  for (const label of labels) {
    if (!DNS_LABEL_PATTERN.test(label)) return ''
  }
  // A DNS top-level label is never all digits: reject numeric candidates
  // (including IP addresses) even when the per-label pattern accepts them.
  if (/^[0-9]+$/.test(labels[labels.length - 1])) return ''
  return domain
}

/**
 * 从浏览器 hostname 解析租户 slug。无法确定时返回空串（调用方不预填）。
 *
 * 精确定义：
 * - `acme.example.com` + base `example.com` ⇒ `acme`；
 * - `www.example.com` ⇒ 空（保留给站点本身，不当作租户）；
 * - `a.b.example.com` ⇒ 空（多级子域不猜测哪一段是租户）；
 * - `example.com`（正好等于 base）⇒ 空；
 * - 带端口/协议/路径、含大写/非法 slug 字符、base 非法 ⇒ 空。
 */
export function tenantFromHostname(hostname: string, tenantBaseDomain: unknown): string {
  const host = hostname.trim().toLowerCase()
  if (host === '' || host.includes(':') || host.includes('/') || host.includes('?')) return ''
  // A fully-qualified trailing dot is not what window.location.hostname returns;
  // rejecting it keeps matching unambiguous.
  if (host.startsWith('.') || host.endsWith('.')) return ''
  const base = normalizeTenantBaseDomain(tenantBaseDomain)
  if (base === '') return ''
  if (host === base) return ''
  const suffix = `.${base}`
  if (!host.endsWith(suffix)) return ''
  const label = host.slice(0, host.length - suffix.length)
  if (label === '' || label === 'www' || label.includes('.')) return ''
  return isValidTenantSlug(label) ? label : ''
}
