import { afterEach, describe, expect, it, vi } from 'vitest'

/**
 * 公共配置 store（增强批次 7/8）：启动时无会话拉取；只接受合法的
 * tenantBaseDomain 与严格布尔 samlEnabled，网络/HTTP 失败与非法响应一律降级为
 * 「无预填 + 未启用 SAML」且不抛错、不阻塞登录；同一页面生命周期只请求一次。
 */

function jsonResponse(status: number, body: unknown) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  })
}

function stubFetch(implementation: (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>) {
  const mock = vi.fn(implementation)
  vi.stubGlobal('fetch', mock)
  return mock
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.resetModules()
})

describe('public config store', () => {
  it('loads and normalizes the base domain and SAML flag once per page lifetime', async () => {
    let requestedURL = ''
    const fetchMock = stubFetch(async (input) => {
      requestedURL = String(input)
      return jsonResponse(200, { data: { tenantBaseDomain: 'Example.COM', samlEnabled: true }, requestId: 'req-1' })
    })
    const { loadPublicConfig, usePublicConfig } = await import('./publicConfig')
    await expect(loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: 'example.com', samlEnabled: true })
    expect(usePublicConfig.getState().config).toEqual({ tenantBaseDomain: 'example.com', samlEnabled: true })
    expect(usePublicConfig.getState().loaded).toBe(true)
    expect(requestedURL).toBe('/api/v1/public-config')
    // A second call (another component, or the login page) reuses the cached result.
    await expect(loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: 'example.com', samlEnabled: true })
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('degrades to no prefill and disabled SAML when the probe fails', async () => {
    stubFetch(async () => {
      throw new TypeError('fetch failed')
    })
    const { loadPublicConfig, usePublicConfig } = await import('./publicConfig')
    // The failure never rejects: login must not be blocked by an optional probe.
    await expect(loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: null, samlEnabled: false })
    expect(usePublicConfig.getState().loaded).toBe(true)
  })

  it('degrades to no prefill for a non-2xx or malformed response', async () => {
    stubFetch(async () =>
      jsonResponse(200, { data: { tenantBaseDomain: 'https://example.com/path', samlEnabled: 'yes' }, requestId: 'req-2' }),
    )
    const invalidBody = await import('./publicConfig')
    // samlEnabled is strictly boolean: a string is not truthy permission.
    await expect(invalidBody.loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: null, samlEnabled: false })

    vi.resetModules()
    stubFetch(async () => jsonResponse(503, { error: { code: 'dependencies_unavailable', message: 'x' } }))
    const unavailable = await import('./publicConfig')
    await expect(unavailable.loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: null, samlEnabled: false })
  })

  it('normalizes unexpected shapes defensively', async () => {
    const { normalizePublicConfig } = await import('./publicConfig')
    expect(normalizePublicConfig(null)).toEqual({ tenantBaseDomain: null, samlEnabled: false })
    expect(normalizePublicConfig('nope')).toEqual({ tenantBaseDomain: null, samlEnabled: false })
    expect(normalizePublicConfig({ samlEnabled: true })).toEqual({ tenantBaseDomain: null, samlEnabled: true })
    expect(normalizePublicConfig({ tenantBaseDomain: '  ', samlEnabled: true })).toEqual({
      tenantBaseDomain: null,
      samlEnabled: true,
    })
    expect(normalizePublicConfig({ tenantBaseDomain: 42, samlEnabled: false })).toEqual({
      tenantBaseDomain: null,
      samlEnabled: false,
    })
    expect(normalizePublicConfig({ tenantBaseDomain: 'https://example.com/path', samlEnabled: true })).toEqual({
      tenantBaseDomain: null,
      samlEnabled: true,
    })
  })
})
