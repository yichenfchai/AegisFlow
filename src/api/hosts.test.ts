import { beforeEach, describe, expect, it, vi } from 'vitest'
import { hostsAPI, type Host } from './hosts'
import { apiRequest } from '@/stores/session'

vi.mock('@/stores/session', () => ({ apiRequest: vi.fn() }))

const apiRequestMock = vi.mocked(apiRequest)

beforeEach(() => {
  apiRequestMock.mockReset()
})

const host: Host = {
  id: 'host/1',
  name: 'edge-01',
  hostname: 'edge-01.local',
  os: 'linux',
  arch: 'amd64',
  agentVersion: '0.1.0',
  address: '10.0.0.10',
  online: true,
  lastSeenAt: 1_790_000_000,
  metrics: { cpuPercent: 12.5 },
  inventory: {},
  createdAt: 1_790_000_000,
  updatedAt: 1_790_000_000,
}

describe('hostsAPI', () => {
  it('lists hosts', async () => {
    apiRequestMock.mockResolvedValueOnce({ items: [host] })
    await expect(hostsAPI.list()).resolves.toEqual({ items: [host] })
    expect(apiRequestMock).toHaveBeenCalledWith('/hosts')
  })

  it('reads and encodes a host path', async () => {
    apiRequestMock.mockResolvedValueOnce(host)
    await expect(hostsAPI.get('host/1')).resolves.toEqual(host)
    expect(apiRequestMock).toHaveBeenCalledWith('/hosts/host%2F1')
  })

  it('mints an enrollment token with the documented ttl field', async () => {
    const token = { id: 'token-1', token: 'secret', expiresAt: 1_790_000_000 }
    apiRequestMock.mockResolvedValueOnce(token)
    await expect(hostsAPI.createEnrollmentToken()).resolves.toEqual(token)
    expect(apiRequestMock).toHaveBeenCalledWith('/hosts/enrollment-tokens', {
      method: 'POST',
      body: JSON.stringify({ ttlSeconds: 3600 }),
    })
  })

  it('queues a typed command on the encoded host id', async () => {
    const command = {
      id: 'cmd-1',
      kind: 'service.restart',
      payload: { name: 'nginx.service' },
      status: 'pending',
      createdAt: 1_790_000_000,
      startedAt: 0,
      finishedAt: 0,
      expiresAt: 1_790_000_300,
    }
    apiRequestMock.mockResolvedValueOnce(command)
    await hostsAPI.queueCommand('host/1', {
      kind: 'service.restart',
      payload: { name: 'nginx.service' },
    })
    expect(apiRequestMock).toHaveBeenCalledWith('/hosts/host%2F1/commands', {
      method: 'POST',
      body: JSON.stringify({ kind: 'service.restart', payload: { name: 'nginx.service' } }),
    })
  })
})
