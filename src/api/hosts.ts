/** Real Agent-managed host inventory; every endpoint is admin-only. */
import { apiRequest } from '@/stores/session'

export interface Host {
  id: string
  name: string
  hostname: string
  os: string
  arch: string
  agentVersion: string
  address: string
  online: boolean
  lastSeenAt: number
  metrics: Record<string, unknown>
  inventory: Record<string, unknown>
  createdAt: number
  updatedAt: number
}

export interface HostEnrollmentToken {
  id: string
  token: string
  expiresAt: number
}

export interface HostCommand {
  id: string
  kind: string
  payload: Record<string, unknown>
  status: 'pending' | 'running' | 'succeeded' | 'failed' | 'expired'
  result?: Record<string, unknown>
  error?: string
  createdAt: number
  startedAt: number
  finishedAt: number
  expiresAt: number
}

export type HostCommandKind =
  | 'service.list'
  | 'service.start'
  | 'service.stop'
  | 'service.restart'
  | 'process.list'
  | 'process.kill'
  | 'container.list'
  | 'container.start'
  | 'container.stop'
  | 'container.restart'
  | 'container.logs'

export interface HostCommandInput {
  kind: HostCommandKind
  payload?: Record<string, unknown>
  ttlSeconds?: number
}

export interface HostService {
  name: string
  displayName?: string
  load?: string
  state?: string
  subState?: string
  description?: string
}

export interface HostProcess {
  pid: number
  name: string
  state?: string
  memoryBytes?: number
}

export interface HostContainer {
  id: string
  name: string
  image: string
  state: string
  status: string
}

export const hostsAPI = {
  list: () => apiRequest<{ items: Host[] }>('/hosts'),
  get: (hostId: string) => apiRequest<Host>(`/hosts/${encodeURIComponent(hostId)}`),
  commands: (hostId: string) =>
    apiRequest<{ items: HostCommand[] }>(`/hosts/${encodeURIComponent(hostId)}/commands`),
  queueCommand: (hostId: string, input: HostCommandInput) =>
    apiRequest<HostCommand>(`/hosts/${encodeURIComponent(hostId)}/commands`, {
      method: 'POST',
      body: JSON.stringify(input),
    }),
  createEnrollmentToken: (ttlSeconds = 3600) =>
    apiRequest<HostEnrollmentToken>('/hosts/enrollment-tokens', {
      method: 'POST',
      body: JSON.stringify({ ttlSeconds }),
    }),
}
