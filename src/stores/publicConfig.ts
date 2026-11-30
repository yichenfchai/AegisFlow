import { create } from 'zustand'
import { publicConfigAPI } from '@/api/http'
import type { PublicConfig } from '@/api/http'

/**
 * 公共部署配置 store（增强批次 8）：登录前（无会话）拉取一次，供登录页决定
 * 是否渲染 SAML 单点登录入口。
 *
 * - 服务端只返回 `{tenantBaseDomain, samlEnabled}`；字段缺失或类型不对时一律
 *   降级为「未启用/无子域」，不向用户报错、不阻塞密码/OIDC/LDAP 登录。
 * - 同一页面生命周期内只请求一次：并发调用共享同一个 in-flight Promise；
 *   失败结果也缓存，避免每次渲染反复打后端。
 * - 不写入 localStorage/sessionStorage：刷新页面重新拉取即可。
 */
const EMPTY_PUBLIC_CONFIG: PublicConfig = { tenantBaseDomain: null, samlEnabled: false }

/**
 * 把探针响应归一为可用配置：非对象、缺字段、类型错误都降级为默认值。
 * 后端已做校验，这里再校验一次以防御代理/缓存篡改的响应。
 */
export function normalizePublicConfig(value: unknown): PublicConfig {
  if (typeof value !== 'object' || value === null) return EMPTY_PUBLIC_CONFIG
  const raw = value as { tenantBaseDomain?: unknown; samlEnabled?: unknown }
  const baseDomain =
    typeof raw.tenantBaseDomain === 'string' && raw.tenantBaseDomain.trim() !== ''
      ? raw.tenantBaseDomain.trim()
      : null
  return { tenantBaseDomain: baseDomain, samlEnabled: raw.samlEnabled === true }
}

interface PublicConfigState {
  config: PublicConfig
  loaded: boolean
}

export const usePublicConfig = create<PublicConfigState>(() => ({
  config: EMPTY_PUBLIC_CONFIG,
  loaded: false,
}))

let inflight: Promise<PublicConfig> | null = null

/**
 * 拉取（或复用）公共配置。永远不 reject：失败时返回默认配置，登录页保持
 * 未启用 SAML 的既有行为。应用启动时调用一次即可；登录页复用同一结果。
 */
export function loadPublicConfig(): Promise<PublicConfig> {
  if (inflight) return inflight
  const current = usePublicConfig.getState()
  if (current.loaded) return Promise.resolve(current.config)
  inflight = (async () => {
    let config = EMPTY_PUBLIC_CONFIG
    try {
      config = normalizePublicConfig(await publicConfigAPI.config())
    } catch {
      // 可选能力：探针失败降级为未启用，不向用户报错、不阻塞登录。
    }
    usePublicConfig.setState({ config, loaded: true })
    return config
  })()
  return inflight
}
