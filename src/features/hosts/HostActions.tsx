import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button } from '@/components/ui/DataTable'
import { Segmented, StatusBadge } from '@/components/ui/Badge'
import { errorText } from '@/api/errors'
import {
  hostsAPI,
  type HostCommand,
  type HostCommandInput,
  type HostCommandKind,
} from '@/api/hosts'

type Tab = 'process' | 'service' | 'container'

const LIST_KINDS: Record<Tab, HostCommandKind> = {
  process: 'process.list',
  service: 'service.list',
  container: 'container.list',
}

const TAB_OPTIONS: { value: Tab; label: string }[] = [
  { value: 'process', label: '进程' },
  { value: 'service', label: '服务' },
  { value: 'container', label: '容器' },
]

interface ServiceRow {
  name: string
  displayName?: string
  state?: string
  subState?: string
  description?: string
}

interface ProcessRow {
  pid: number
  name: string
  state?: string
  memoryBytes?: number
}

interface ContainerRow {
  id: string
  name: string
  image: string
  state: string
  status: string
}

function resultArray<T>(command: HostCommand | undefined, key: string): T[] {
  if (!command?.result) return []
  const value = command.result[key]
  return Array.isArray(value) ? (value as T[]) : []
}

function terminal(command: HostCommand | undefined): boolean {
  return command?.status === 'succeeded' || command?.status === 'failed' || command?.status === 'expired'
}

function formatBytes(value?: number): string {
  if (value === undefined || !Number.isFinite(value)) return '—'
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

function commandStatusTone(status: HostCommand['status']): 'success' | 'error' | 'pending' | 'neutral' {
  if (status === 'succeeded') return 'success'
  if (status === 'failed') return 'error'
  if (status === 'pending' || status === 'running') return 'pending'
  return 'neutral'
}

/**
 * Phase 2 host controls: queue an allowlisted list/action command, poll the
 * command history until it reaches a terminal state, then render the bounded
 * result. Every button maps to a typed payload; no free-form shell is offered.
 */
export function HostActions({ hostId, online }: { hostId: string; online: boolean }) {
  const queryClient = useQueryClient()
  const [tab, setTab] = useState<Tab>('process')
  const [waitingId, setWaitingId] = useState('')
  const [logsCommandId, setLogsCommandId] = useState('')
  const [queueError, setQueueError] = useState('')

  const commands = useQuery({
    queryKey: ['host-commands', hostId],
    queryFn: () => hostsAPI.commands(hostId),
    enabled: hostId !== '',
    retry: false,
    refetchInterval: (query) => {
      if (!waitingId) return false
      const command = query.state.data?.items.find((item) => item.id === waitingId)
      return terminal(command) ? false : 1000
    },
  })

  const queue = useMutation({
    mutationFn: (input: HostCommandInput) => hostsAPI.queueCommand(hostId, input),
    onMutate: () => {
      setQueueError('')
      setLogsCommandId('')
    },
    onSuccess: (command) => {
      setWaitingId(command.id)
      void queryClient.invalidateQueries({ queryKey: ['host-commands', hostId] })
    },
    onError: (cause) => setQueueError(errorText(cause, '下发命令失败')),
  })

  const items = commands.data?.items ?? []
  const waitingCommand = waitingId ? items.find((command) => command.id === waitingId) : undefined
  const logsCommand = logsCommandId ? items.find((command) => command.id === logsCommandId) : undefined
  const latestList = items.find((command) => command.kind === LIST_KINDS[tab] && command.status === 'succeeded')
  const latestFailure = items.find((command) => command.kind === LIST_KINDS[tab] && command.status === 'failed')
  const services = resultArray<ServiceRow>(latestList, 'services')
  const processes = resultArray<ProcessRow>(latestList, 'processes')
  const containers = resultArray<ContainerRow>(latestList, 'containers')
  const busy = queue.isPending || (waitingCommand !== undefined && !terminal(waitingCommand))

  const run = (kind: HostCommandKind, payload: Record<string, unknown> = {}) => {
    queue.mutate({ kind, payload })
  }
  const refresh = () => run(LIST_KINDS[tab])
  const logsFor = (id: string) => {
    queue.mutate(
      { kind: 'container.logs', payload: { id, tail: 200 } },
      { onSuccess: (command) => setLogsCommandId(command.id) },
    )
  }
  const logsText = logsCommand?.status === 'succeeded' && typeof logsCommand.result?.logs === 'string' ? logsCommand.result.logs : ''
  const logsTitle = logsCommand ? `容器日志 · ${String(logsCommand.payload.id ?? '')}` : ''

  return (
    <section className="mb-space-xl">
      <div className="mb-space-md flex flex-wrap items-center justify-between gap-space-md">
        <h2 className="text-headline-md font-semibold">运行控制</h2>
        <div className="flex items-center gap-space-md">
          <Segmented options={TAB_OPTIONS} value={tab} onChange={setTab} />
          <Button variant="secondary" size="sm" onClick={refresh} disabled={busy}>
            刷新列表
          </Button>
        </div>
      </div>
      <p className="mb-space-md text-body-sm text-on-surface-variant">
        命令通过下一次 Agent 心跳下发；服务/容器动作会改变主机状态，请确认后执行。所有操作写审计。
      </p>
      {queueError && (
        <p role="alert" className="mb-space-md rounded bg-error/10 px-space-lg py-space-md text-body-sm text-error">
          {queueError}
        </p>
      )}
      {latestFailure && (
        <p role="alert" className="mb-space-md rounded bg-error/10 px-space-lg py-space-md text-body-sm text-error">
          {latestFailure.error || '命令执行失败'}
        </p>
      )}
      {waitingCommand && (
        <p className="mb-space-md text-body-sm text-on-surface-variant">
          命令 {waitingCommand.kind} · <StatusBadge tone={commandStatusTone(waitingCommand.status)}>{waitingCommand.status}</StatusBadge>
        </p>
      )}

      {tab === 'process' &&
        (processes.length === 0 ? (
          <Empty hint="点击「刷新列表」读取主机进程。" />
        ) : (
          <ActionTable headers={['PID', '进程', '状态', '内存', '操作']}>
            {processes.slice(0, 100).map((process) => (
              <tr key={process.pid} className="border-b border-surface-container-highest/50 last:border-0">
                <Cell mono>{process.pid}</Cell>
                <Cell>{process.name || '—'}</Cell>
                <Cell>{process.state || '—'}</Cell>
                <Cell mono>{formatBytes(process.memoryBytes)}</Cell>
                <Cell>
                  <Button
                    variant="danger"
                    size="sm"
                    disabled={busy || process.pid <= 1}
                    onClick={() => {
                      if (window.confirm(`确认终止进程 ${process.pid}（${process.name}）？`)) {
                        run('process.kill', { pid: process.pid })
                      }
                    }}
                  >
                    终止
                  </Button>
                </Cell>
              </tr>
            ))}
          </ActionTable>
        ))}

      {tab === 'service' &&
        (services.length === 0 ? (
          <Empty hint="点击「刷新列表」读取 systemd / Windows 服务。" />
        ) : (
          <ActionTable headers={['服务', '状态', '描述', '操作']}>
            {services.slice(0, 200).map((service) => (
              <tr key={service.name} className="border-b border-surface-container-highest/50 last:border-0">
                <Cell mono>{service.displayName || service.name}</Cell>
                <Cell>{service.state || service.subState || '—'}</Cell>
                <Cell>{service.description || '—'}</Cell>
                <Cell>
                  <div className="flex flex-wrap gap-space-sm">
                    {(['service.start', 'service.stop', 'service.restart'] as const).map((kind) => (
                      <Button
                        key={kind}
                        variant="secondary"
                        size="sm"
                        disabled={busy}
                        onClick={() => {
                          if (kind === 'service.stop' && !window.confirm(`确认停止服务 ${service.name}？`)) return
                          if (kind === 'service.restart' && !window.confirm(`确认重启服务 ${service.name}？`)) return
                          run(kind, { name: service.name })
                        }}
                      >
                        {kind === 'service.start' ? '启动' : kind === 'service.stop' ? '停止' : '重启'}
                      </Button>
                    ))}
                  </div>
                </Cell>
              </tr>
            ))}
          </ActionTable>
        ))}

      {tab === 'container' &&
        (containers.length === 0 ? (
          <Empty hint="点击「刷新列表」读取 Docker 容器；主机需安装 docker CLI。" />
        ) : (
          <ActionTable headers={['容器', '镜像', '状态', '操作']}>
            {containers.slice(0, 200).map((container) => (
              <tr key={container.id} className="border-b border-surface-container-highest/50 last:border-0">
                <Cell mono>
                  <div>{container.name || container.id.slice(0, 12)}</div>
                  <div className="text-label-sm text-outline">{container.id.slice(0, 12)}</div>
                </Cell>
                <Cell>{container.image || '—'}</Cell>
                <Cell>{container.state || container.status || '—'}</Cell>
                <Cell>
                  <div className="flex flex-wrap gap-space-sm">
                    {(['container.start', 'container.stop', 'container.restart'] as const).map((kind) => (
                      <Button
                        key={kind}
                        variant="secondary"
                        size="sm"
                        disabled={busy}
                        onClick={() => {
                          if (kind === 'container.stop' && !window.confirm(`确认停止容器 ${container.name}？`)) return
                          run(kind, { id: container.id })
                        }}
                      >
                        {kind === 'container.start' ? '启动' : kind === 'container.stop' ? '停止' : '重启'}
                      </Button>
                    ))}
                    <Button variant="ghost" size="sm" disabled={busy} onClick={() => logsFor(container.id)}>
                      日志
                    </Button>
                  </div>
                </Cell>
              </tr>
            ))}
          </ActionTable>
        ))}

      {!online && (
        <p className="mt-space-md text-body-sm text-warning">主机当前离线；命令会保留到过期，Agent 恢复心跳后领取。</p>
      )}

      {logsCommand?.status === 'succeeded' && (
        <div className="fixed inset-0 z-modal flex items-center justify-center bg-black/60" onClick={() => setLogsCommandId('')}>
          <div
            role="dialog"
            aria-modal="true"
            aria-labelledby="container-logs-title"
            className="flex max-h-[80vh] w-[900px] max-w-[calc(100vw-2rem)] flex-col rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
            onClick={(event) => event.stopPropagation()}
          >
            <h2 id="container-logs-title" className="mb-space-md text-headline-md font-semibold">
              {logsTitle}
            </h2>
            <pre className="min-h-[120px] flex-1 overflow-auto whitespace-pre-wrap rounded border border-surface-container-highest bg-surface-container-lowest p-space-md font-mono text-label-md">
              {logsText || '（无日志）'}
            </pre>
            <div className="mt-space-lg flex justify-end">
              <Button onClick={() => setLogsCommandId('')}>关闭</Button>
            </div>
          </div>
        </div>
      )}
    </section>
  )
}

function Empty({ hint }: { hint: string }) {
  return <p className="rounded border border-dashed border-surface-container-highest px-space-lg py-10 text-center text-body-md text-outline">{hint}</p>
}

function ActionTable({ headers, children }: { headers: string[]; children: React.ReactNode }) {
  return (
    <div className="overflow-hidden rounded-lg border border-surface-container-highest bg-surface-container">
      <table className="w-full text-left">
        <thead>
          <tr className="border-b border-surface-container-highest">
            {headers.map((header) => (
              <th key={header} className="px-space-xl py-space-md text-label-md font-normal text-outline">
                {header}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  )
}

function Cell({ children, mono = false }: { children: React.ReactNode; mono?: boolean }) {
  return <td className={`px-space-xl py-space-lg text-body-md text-on-surface ${mono ? 'font-mono text-label-md' : ''}`}>{children}</td>
}
