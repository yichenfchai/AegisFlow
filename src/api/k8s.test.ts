import { beforeEach, describe, expect, it, vi } from 'vitest'
import { k8sAPI } from './k8s'
import { apiRequest } from '@/stores/session'

vi.mock('@/stores/session', () => ({ apiRequest: vi.fn() }))

const apiRequestMock = vi.mocked(apiRequest)

beforeEach(() => {
  apiRequestMock.mockReset()
})

const cluster = {
  id: 'cluster/1',
  name: 'dev',
  apiServer: 'https://k8s.example.com',
  status: 'active' as const,
  lastCheckAt: 1_790_000_000,
  lastCheckOk: true,
  lastCheckDetail: 'ok',
  createdAt: 1_790_000_000,
  updatedAt: 1_790_000_000,
}

describe('k8sAPI', () => {
  it('lists clusters', async () => {
    apiRequestMock.mockResolvedValueOnce({ items: [cluster] })
    await expect(k8sAPI.listClusters()).resolves.toEqual({ items: [cluster] })
    expect(apiRequestMock).toHaveBeenCalledWith('/k8s/clusters')
  })

  it('creates a cluster with credentials only in the body', async () => {
    apiRequestMock.mockResolvedValueOnce(cluster)
    await k8sAPI.createCluster({
      name: 'dev',
      apiServer: 'https://k8s.example.com',
      token: 'secret-token',
      caPem: '-----BEGIN CERTIFICATE-----',
    })
    expect(apiRequestMock).toHaveBeenCalledWith('/k8s/clusters', {
      method: 'POST',
      body: JSON.stringify({
        name: 'dev',
        apiServer: 'https://k8s.example.com',
        token: 'secret-token',
        caPem: '-----BEGIN CERTIFICATE-----',
      }),
    })
  })

  it('encodes cluster and namespace path segments', async () => {
    apiRequestMock.mockResolvedValueOnce({ items: [] })
    await k8sAPI.workloads('cluster/1', 'team/a', 'deployment')
    expect(apiRequestMock).toHaveBeenCalledWith(
      '/k8s/clusters/cluster%2F1/namespaces/team%2Fa/workloads?kind=deployment',
    )
  })

  it('scales through the fixed scale endpoint', async () => {
    apiRequestMock.mockResolvedValueOnce({ status: 'scaled' })
    await k8sAPI.scaleWorkload('c1', 'default', 'deployment', 'web', 3)
    expect(apiRequestMock).toHaveBeenCalledWith('/k8s/clusters/c1/namespaces/default/workloads/deployment/web/scale', {
      method: 'POST',
      body: JSON.stringify({ replicas: 3 }),
    })
  })

  it('restarts and reads bounded logs', async () => {
    apiRequestMock.mockResolvedValueOnce({ status: 'restarted' })
    await k8sAPI.restartWorkload('c1', 'default', 'statefulset', 'db')
    expect(apiRequestMock).toHaveBeenCalledWith(
      '/k8s/clusters/c1/namespaces/default/workloads/statefulset/db/restart',
      { method: 'POST' },
    )
    apiRequestMock.mockResolvedValueOnce({ pod: 'web-1', logs: 'line' })
    await expect(k8sAPI.podLogs('c1', 'default', 'web-1', 50)).resolves.toEqual({ pod: 'web-1', logs: 'line' })
    expect(apiRequestMock).toHaveBeenCalledWith(
      '/k8s/clusters/c1/namespaces/default/pods/web-1/logs?tailLines=50',
    )
  })
})
