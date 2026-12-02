import { Link, useParams } from 'react-router'
import { useQuery } from '@tanstack/react-query'
import { DataTable, PageHeader, type Column } from '@/components/ui/DataTable'
import { StatusBadge } from '@/components/ui/Badge'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { hostsAPI, type HostCommand } from '@/api/hosts'
import { HostActions } from './HostActions'

function metricText(metrics: Record<string, unknown>): { label: string; value: string }[] {
  const labels: Record<string, string> = {
    cpuPercent: 'CPU',
    memoryUsedBytes: '已用内存',
    memoryTotalBytes: '总内存',
    diskUsedBytes: '已用磁盘',
    diskTotalBytes: '总磁盘',
    load1: '1 分钟负载',
    processCount: '进程数',
    uptimeSeconds: '运行时长',
  }
  return Object.entries(metrics)
    .filter(([key]) => labels[key])
    .map(([key, value]) => ({
      label: labels[key],
      value: typeof value === 'number' ? String(Math.round(value * 100) / 100) : '—',
    }))
}

/** Host detail (phase 1): read-only metrics and command history. */
export function HostDetailPage() {
  const { id = '' } = useParams<{ id: string }>()
  const host = useQuery({
    queryKey: ['host', id],
    queryFn: () => hostsAPI.get(id),
    enabled: id !== '',
    retry: false,
    refetchInterval: 10_000,
  })
  const commands = useQuery({
    queryKey: ['host-commands', id],
    queryFn: () => hostsAPI.commands(id),
    enabled: id !== '',
    retry: false,
  })

  if (host.error) {
    return (
      <>
        <PageHeader title="主机" />
        <p role="alert" className="py-space-lg text-body-md text-error">
          {errorText(host.error, '加载主机失败')}
        </p>
        <Link to="/hosts" className="text-body-sm text-primary hover:underline">
          返回主机列表
        </Link>
      </>
    )
  }
  if (!host.data) {
    return (
      <>
        <PageHeader title="主机" subtitle="加载中..." />
        <p className="py-space-lg text-body-md text-outline">加载中...</p>
      </>
    )
  }

  const data = host.data
  const columns: Column<HostCommand>[] = [
    { key: 'kind', header: '动作', render: (command) => <span className="font-mono text-label-md">{command.kind}</span> },
    {
      key: 'status',
      header: '状态',
      render: (command) => <StatusBadge tone={command.status === 'succeeded' ? 'success' : command.status === 'failed' ? 'error' : 'pending'}>{command.status}</StatusBadge>,
    },
    { key: 'error', header: '错误', render: (command) => command.error || '—' },
    { key: 'createdAt', header: '创建时间', render: (command) => fmtRel(command.createdAt * 1000) },
    {
      key: 'finishedAt',
      header: '完成时间',
      render: (command) => (command.finishedAt ? fmtRel(command.finishedAt * 1000) : '—'),
    },
  ]

  return (
    <>
      <PageHeader
        title={data.name}
        subtitle={`${data.os || '未知系统'}/${data.arch || '未知架构'} · Agent ${data.agentVersion || '—'} · ${data.address || data.hostname || '无地址'}`}
        actions={<StatusBadge tone={data.online ? 'success' : 'neutral'}>{data.online ? '在线' : data.lastSeenAt === 0 ? '待连接' : '离线'}</StatusBadge>}
      />
      <div className="mb-space-xl grid gap-space-md sm:grid-cols-2 lg:grid-cols-4">
        {metricText(data.metrics).map((metric) => (
          <div key={metric.label} className="rounded border border-surface-container-highest bg-surface-container p-space-lg">
            <div className="text-label-sm text-outline">{metric.label}</div>
            <div className="mt-space-xs font-mono text-body-lg">{metric.value}</div>
          </div>
        ))}
        <div className="rounded border border-surface-container-highest bg-surface-container p-space-lg">
          <div className="text-label-sm text-outline">最后心跳</div>
          <div className="mt-space-xs text-body-md">{data.lastSeenAt ? fmtRel(data.lastSeenAt * 1000) : '—'}</div>
        </div>
      </div>
      <HostActions hostId={id} online={data.online} />
      <h2 className="mb-space-md text-headline-md font-semibold">命令记录</h2>
      {commands.error ? (
        <p role="alert" className="py-space-lg text-body-md text-error">
          {errorText(commands.error, '加载命令记录失败')}
        </p>
      ) : (
        <DataTable columns={columns} rows={commands.data?.items ?? []} empty="还没有命令；在上方选择进程、服务或容器并刷新列表。" />
      )}
      <Link to="/hosts" className="mt-space-lg inline-block text-body-sm text-primary hover:underline">
        返回主机列表
      </Link>
    </>
  )
}
