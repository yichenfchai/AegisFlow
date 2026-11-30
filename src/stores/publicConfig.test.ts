import { afterEach, describe, expect, it, vi } from 'vitest'

/**
 * 公共配置 store（增强批次 7）：启动时无会话拉取；只接受合法的 tenantBaseDomain，
 * 网络/HTTP 失败与非法响应一律降级为「无预填」且不抛错、不阻塞登录；同一页面
 * 生命周期只请求一次。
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
  it('loads and normalizes the base domain once per page lifetime', async () => {
    const fetchMock = stubFetch(async () =>
      jsonResponse(200, { data: { tenantBaseDomain: 'Example.COM' }, requestId: 'req-1' }),
    )
    const { loadPublicConfig, usePublicConfig } = await import('./publicConfig')
    await expect(loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: 'example.com' })
    expect(usePublicConfig.getState().config).toEqual({ tenantBaseDomain: 'example.com' })
    expect(usePublicConfig.getState().loaded).toBe(true)
    // A second call (another component, or the login page) reuses the cached result.
    await expect(loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: 'example.com' })
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('degrades to no prefill when the probe fails', async () => {
    stubFetch(async () => {
      throw new TypeError('fetch failed')
    })
    const { loadPublicConfig, usePublicConfig } = await import('./publicConfig')
    // The failure never rejects: login must not be blocked by an optional probe.
    await expect(loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: null })
    expect(usePublicConfig.getState().loaded).toBe(true)
  })

  it('degrades to no prefill for a non-2xx or malformed response', async () => {
    stubFetch(async () =>
      jsonResponse(200, { data: { tenantBaseDomain: 'https://example.com/path' }, requestId: 'req-2' }),
    )
    const invalidBody = await import('./publicConfig')
    await expect(invalidBody.loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: null })

    vi.resetModules()
    stubFetch(async () => jsonResponse(503, { error: { code: 'dependencies_unavailable', message: 'x' } }))
    const unavailable = await import('./publicConfig')
    await expect(unavailable.loadPublicConfig()).resolves.toEqual({ tenantBaseDomain: null })
  })
})
