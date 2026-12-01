import { useState } from 'react'
import { Link } from 'react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, DataTable, PageHeader, type Column } from '@/components/ui/DataTable'
import { StatusBadge } from '@/components/ui/Badge'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { hostsAPI, type Host, type HostEnrollmentToken } from '@/api/hosts'

function metricNumber(metrics: Record<string, unknown>, key: string): number | null {
  const value = metrics[key]
  return typeof value === 'number' && Number.isFinite(value) ? value : null
}

function formatBytes(value: number | null): string {
  if (value === null) return '—'
  if (value < 1024) return `${value} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let size = value / 1024
  let index = 0
  while (size >= 1024 && index < units.length - 1) {
    size /= 1024
    index++
  }
  return `${size.toFixed(size >= 10 ? 0 : 1)} ${units[index]}`
}

function hostResources(host: Host): string {
  const cpu = metricNumber(host.metrics, 'cpuPercent')
  const used = metricNumber(host.metrics, 'memoryUsedBytes')
  const total = metricNumber(host.metrics, 'memoryTotalBytes')
  const parts: string[] = []
  if (cpu !== null) parts.push(`CPU ${cpu.toFixed(0)}%`)
  if (used !== null && total !== null) parts.push(`内存 ${formatBytes(used)} / ${formatBytes(total)}`)
  return parts.join(' · ') || '—'
}

/** Host inventory (phase 1): read-only hosts and one-time agent enrollment. */
export function HostsPage() {
  const queryClient = useQueryClient()
  const [token, setToken] = useState<HostEnrollmentToken | null>(null)
  const [error, setError] = useState('')
  const [copied, setCopied] = useState(false)
  const hosts = useQuery({
    queryKey: ['hosts'],
    queryFn: hostsAPI.list,
    refetchInterval: 10_000,
  })
  const mint = useMutation({
    mutationFn: () => hostsAPI.createEnrollmentToken(),
    onSuccess: (created) => {
      setToken(created)
      setError('')
      setCopied(false)
      void queryClient.invalidateQueries({ queryKey: ['hosts'] })
    },
    onError: (cause) => setError(errorText(cause, '创建注册令牌失败')),
  })

  const columns: Column<Host>[] = [
    {
      key: 'name',
      header: '主机',
      render: (host) => (
        <Link to={`/hosts/${host.id}`} className="block hover:underline">
          <div className="font-medium">{host.name}</div>
          <div className="font-mono text-label-sm text-outline">{host.hostname || host.address || '—'}</div>
        </Link>
      ),
    },
    {
      key: 'status',
      header: '状态',
      render: (host) => (
        <StatusBadge tone={host.online ? 'success' : 'neutral'}>
          {host.online ? '在线' : host.lastSeenAt === 0 ? '待连接' : '离线'}
        </StatusBadge>
      ),
    },
    {
      key: 'system',
      header: '系统',
      render: (host) => (
        <span className="font-mono text-label-md text-on-surface-variant">
          {host.os || '—'}/{host.arch || '—'}
        </span>
      ),
    },
    {
      key: 'agent',
      header: 'Agent',
      render: (host) => <span className="font-mono text-label-md">{host.agentVersion || '—'}</span>,
    },
    { key: 'resources', header: '资源', render: hostResources },
    {
      key: 'lastSeen',
      header: '最后心跳',
      render: (host) => (host.lastSeenAt ? fmtRel(host.lastSeenAt * 1000) : '—'),
    },
  ]

  const online = (hosts.data?.items ?? []).filter((host) => host.online).length
  const total = hosts.data?.items.length ?? 0

  return (
    <>
      <PageHeader
        title="主机"
        subtitle={`通过 Agent 纳管的主机；当前 ${online}/${total} 在线。Agent 只出站连接，不需要开放 SSH 端口。`}
        actions={
          <Button onClick={() => mint.mutate()} disabled={mint.isPending}>
            {mint.isPending ? '生成中...' : '注册主机'}
          </Button>
        }
      />
      {error && (
        <p role="alert" className="mb-space-md rounded bg-error/10 px-space-lg py-space-md text-body-sm text-error">
          {error}
        </p>
      )}
      {hosts.error ? (
        <p role="alert" className="py-space-lg text-body-md text-error">
          {errorText(hosts.error, '加载主机失败')}
        </p>
      ) : hosts.isLoading ? (
        <p className="py-space-lg text-body-md text-outline">加载中...</p>
      ) : (
        <DataTable columns={columns} rows={hosts.data?.items ?? []} empty="还没有主机；点击右上角生成注册令牌，在目标主机上运行 Agent。" />
      )}
      {token && (
        <div className="fixed inset-0 z-modal flex items-center justify-center bg-black/60" onClick={() => setToken(null)}>
          <div
            role="dialog"
            aria-modal="true"
            aria-labelledby="host-token-title"
            className="w-[560px] max-w-[calc(100vw-2rem)] rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
            onClick={(event) => event.stopPropagation()}
          >
            <h2 id="host-token-title" className="mb-space-md text-headline-md font-semibold">
              主机注册令牌
            </h2>
            <p className="mb-space-lg text-body-sm text-on-surface-variant">
              令牌只显示这一次，有效期到 {new Date(token.expiresAt * 1000).toLocaleString()}。在目标主机上运行：
            </p>
            <code className="block break-all rounded border border-surface-container-highest bg-surface-container-lowest p-space-md font-mono text-label-md">
              aegis-agent -server &lt;AegisFlow 地址&gt; -enroll-token {token.token}
            </code>
            <div className="mt-space-lg flex justify-end gap-space-md">
              <Button
                variant="secondary"
                onClick={() => {
                  void navigator.clipboard?.writeText(
                    `aegis-agent -server <AegisFlow 地址> -enroll-token ${token.token}`,
                  )
                  setCopied(true)
                }}
              >
                {copied ? '已复制' : '复制命令'}
              </Button>
              <Button onClick={() => setToken(null)}>关闭</Button>
            </div>
          </div>
        </div>
      )}
    </>
  )
}
