import { create } from 'zustand'
import { publicConfigAPI } from '@/api/http'
import type { PublicConfig } from '@/api/http'
import { normalizeTenantBaseDomain } from '@/features/auth/tenantSubdomain'

/**
 * 公共部署配置（增强批次 7/8）：登录前（无会话）拉取一次，供登录页解析租户子域
 * 并决定是否渲染 SAML 单点登录入口。
 *
 * - 服务端只返回 `{tenantBaseDomain, samlEnabled}`：前者未配置时为 null（前端保持
 *   「无预填」的既有行为），后者仅在后端 SAML 服务提供者加载成功时为 true。
 * - 探针失败（网络错误、5xx、旧后端 404 或缺字段）一律降级为「null + 未启用」且
 *   不阻塞登录：子域预填与 SAML 入口都是可选的增强能力，不能影响密码/OIDC/LDAP
 *   登录。
 * - 同一页面生命周期内只请求一次：并发调用共享同一个 in-flight Promise；失败也
 *   缓存结果，避免每次渲染反复打后端。
 * - 不写入 localStorage/sessionStorage：启动时拉取即可，刷新页面重新拉取。
 */
const EMPTY_PUBLIC_CONFIG: PublicConfig = { tenantBaseDomain: null, samlEnabled: false }

/**
 * 把探针响应归一为可用配置：非字符串、非法 base domain、老后端缺字段都降级为
 * null（无预填）与 samlEnabled=false。后端已做校验，这里再校验一次以防错误配置/
 * 被篡改的响应。
 */
export function normalizePublicConfig(value: unknown): PublicConfig {
  if (typeof value !== 'object' || value === null) return EMPTY_PUBLIC_CONFIG
  const raw = value as { tenantBaseDomain?: unknown; samlEnabled?: unknown }
  const baseDomain = normalizeTenantBaseDomain(raw.tenantBaseDomain)
  return {
    tenantBaseDomain: baseDomain === '' ? null : baseDomain,
    // 只接受严格布尔 true：字符串/数字等异常响应一律视为未启用。
    samlEnabled: raw.samlEnabled === true,
  }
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
 * 拉取（或复用）公共配置。永不 reject：失败时返回
 * `{tenantBaseDomain: null, samlEnabled: false}`。应用启动时调用一次即可；
 * 登录页在需要子域预填/SAML 入口时调用同一函数会复用结果。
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
      // 可选能力：探针失败降级为无预填/未启用 SAML，不向用户报错、不阻塞登录。
    }
    usePublicConfig.setState({ config, loaded: true })
    return config
  })()
  return inflight
}
