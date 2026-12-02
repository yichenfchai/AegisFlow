import { useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, DataTable, PageHeader, type Column } from '@/components/ui/DataTable'
import { Segmented, StatusBadge } from '@/components/ui/Badge'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { k8sAPI, type K8sPod, type K8sWorkload, type K8sWorkloadKind } from '@/api/k8s'

const KIND_OPTIONS: { value: K8sWorkloadKind; label: string }[] = [
  { value: 'deployment', label: 'Deployment' },
  { value: 'statefulset', label: 'StatefulSet' },
  { value: 'daemonset', label: 'DaemonSet' },
]

function workloadTone(workload: K8sWorkload): 'success' | 'pending' | 'neutral' {
  if (workload.available) return 'success'
  if (workload.readyReplicas > 0) return 'pending'
  return 'neutral'
}

export function K8sClusterDetailPage() {
  const { id = '' } = useParams<{ id: string }>()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [selectedNamespace, setSelectedNamespace] = useState('')
  const [kind, setKind] = useState<K8sWorkloadKind>('deployment')
  const [scaleTarget, setScaleTarget] = useState<K8sWorkload | null>(null)
  const [scaleValue, setScaleValue] = useState('1')
  const [logsTarget, setLogsTarget] = useState<K8sPod | null>(null)
  const [actionError, setActionError] = useState('')

  const cluster = useQuery({
    queryKey: ['k8s-cluster', id],
    queryFn: () => k8sAPI.getCluster(id),
    enabled: id !== '',
    retry: false,
  })
  const namespaces = useQuery({
    queryKey: ['k8s-namespaces', id],
    queryFn: () => k8sAPI.namespaces(id),
    enabled: id !== '',
    retry: false,
  })
  const namespaceOptions = namespaces.data?.items.map((item) => item.name) ?? []
  const namespace =
    selectedNamespace || (namespaceOptions.includes('default') ? 'default' : (namespaceOptions[0] ?? ''))

  const workloads = useQuery({
    queryKey: ['k8s-workloads', id, namespace, kind],
    queryFn: () => k8sAPI.workloads(id, namespace, kind),
    enabled: id !== '' && namespace !== '',
    retry: false,
    refetchInterval: 15_000,
  })
  const pods = useQuery({
    queryKey: ['k8s-pods', id, namespace],
    queryFn: () => k8sAPI.pods(id, namespace),
    enabled: id !== '' && namespace !== '',
    retry: false,
    refetchInterval: 15_000,
  })
  const logs = useQuery({
    queryKey: ['k8s-pod-logs', id, namespace, logsTarget?.name],
    queryFn: () => k8sAPI.podLogs(id, namespace, logsTarget!.name),
    enabled: id !== '' && namespace !== '' && logsTarget !== null,
    retry: false,
  })
  const check = useMutation({
    mutationFn: () => k8sAPI.checkCluster(id),
    onSuccess: () => {
      setActionError('')
      void queryClient.invalidateQueries({ queryKey: ['k8s-cluster', id] })
      void queryClient.invalidateQueries({ queryKey: ['k8s-clusters'] })
    },
    onError: (cause) => setActionError(errorText(cause, '集群检查失败')),
  })
  const remove = useMutation({
    mutationFn: () => k8sAPI.deleteCluster(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ['k8s-clusters'] })
      navigate('/k8s')
    },
    onError: (cause) => setActionError(errorText(cause, '删除集群失败')),
  })
  const restart = useMutation({
    mutationFn: (workload: K8sWorkload) =>
      k8sAPI.restartWorkload(id, namespace, workload.kind, workload.name),
    onSuccess: () => {
      setActionError('')
      void queryClient.invalidateQueries({ queryKey: ['k8s-workloads', id, namespace] })
    },
    onError: (cause) => setActionError(errorText(cause, '重启失败')),
  })
  const scale = useMutation({
    mutationFn: () => {
      if (!scaleTarget) throw new Error('missing target')
      if (scaleTarget.kind === 'daemonset') throw new Error('DaemonSet 不支持扩缩容')
      return k8sAPI.scaleWorkload(id, namespace, scaleTarget.kind, scaleTarget.name, Number(scaleValue))
    },
    onSuccess: () => {
      setScaleTarget(null)
      setActionError('')
      void queryClient.invalidateQueries({ queryKey: ['k8s-workloads', id, namespace] })
    },
    onError: (cause) => setActionError(errorText(cause, '扩缩容失败')),
  })

  if (cluster.error) {
    return (
      <>
        <PageHeader title="Kubernetes 集群" />
        <p role="alert" className="py-space-lg text-body-md text-error">
          {errorText(cluster.error, '加载集群失败')}
        </p>
        <Link to="/k8s" className="text-body-sm text-primary hover:underline">
          返回集群列表
        </Link>
      </>
    )
  }
  if (!cluster.data) {
    return <PageHeader title="Kubernetes 集群" subtitle="加载中..." />
  }

  const data = cluster.data
  const workloadRows = (workloads.data?.items ?? []).map((workload) => ({
    ...workload,
    id: `${workload.kind}/${workload.name}`,
  }))
  const workloadColumns: Column<(typeof workloadRows)[number]>[] = [
    {
      key: 'name',
      header: '工作负载',
      render: (workload) => (
        <div>
          <div className="font-medium">{workload.name}</div>
          <div className="font-mono text-label-sm text-outline">{workload.images.join(', ') || '—'}</div>
        </div>
      ),
    },
    {
      key: 'replicas',
      header: '副本',
      render: (workload) => (
        <span className="font-mono">
          {workload.readyReplicas}/{workload.desiredReplicas}
        </span>
      ),
    },
    {
      key: 'status',
      header: '状态',
      render: (workload) => (
        <StatusBadge tone={workloadTone(workload)}>{workload.available ? '可用' : '未就绪'}</StatusBadge>
      ),
    },
    {
      key: 'actions',
      header: '操作',
      render: (workload) => (
        <div className="flex flex-wrap gap-space-sm">
          <Button
            variant="secondary"
            size="sm"
            disabled={restart.isPending}
            onClick={() => {
              if (window.confirm(`确认滚动重启 ${workload.name}？`)) restart.mutate(workload)
            }}
          >
            滚动重启
          </Button>
          {workload.kind !== 'daemonset' && (
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                setScaleTarget(workload)
                setScaleValue(String(workload.desiredReplicas))
              }}
            >
              扩缩容
            </Button>
          )}
        </div>
      ),
    },
  ]

  const podRows = (pods.data?.items ?? []).map((pod) => ({ ...pod, id: pod.name }))
  const podColumns: Column<(typeof podRows)[number]>[] = [
    { key: 'name', header: 'Pod', render: (pod) => <span className="font-mono text-label-md">{pod.name}</span> },
    {
      key: 'phase',
      header: '阶段',
      render: (pod) => <StatusBadge tone={pod.phase === 'Running' ? 'success' : pod.phase === 'Pending' ? 'pending' : 'neutral'}>{pod.phase}</StatusBadge>,
    },
    { key: 'ready', header: '就绪', render: (pod) => (pod.ready ? '是' : '否') },
    { key: 'restarts', header: '重启', render: (pod) => <span className="font-mono">{pod.restarts}</span> },
    { key: 'node', header: '节点', render: (pod) => <span className="font-mono text-label-md">{pod.node || '—'}</span> },
    {
      key: 'logs',
      header: '日志',
      render: (pod) => (
        <Button variant="ghost" size="sm" onClick={() => setLogsTarget(pod)}>
          查看日志
        </Button>
      ),
    },
  ]

  return (
    <>
      <PageHeader
        title={data.name}
        subtitle={`${data.apiServer} · 最近检查 ${data.lastCheckAt ? fmtRel(data.lastCheckAt * 1000) : '—'} · ${data.lastCheckOk ? '可用' : '不可用'}`}
        actions={
          <div className="flex flex-wrap gap-space-md">
            <Button variant="secondary" onClick={() => check.mutate()} disabled={check.isPending}>
              检查连接
            </Button>
            <Button
              variant="danger"
              onClick={() => {
                if (window.confirm(`确认删除集群 ${data.name}？只删除登记，不影响集群本身。`)) remove.mutate()
              }}
              disabled={remove.isPending}
            >
              删除
            </Button>
          </div>
        }
      />
      <div className="mb-space-xl flex flex-wrap items-center gap-space-md">
        <label className="flex items-center gap-space-sm text-body-sm">
          Namespace
          <select
            value={namespace}
            onChange={(event) => setSelectedNamespace(event.target.value)}
            className="rounded border border-outline-variant bg-surface-container-lowest px-space-md py-space-sm"
          >
            {(namespaces.data?.items ?? []).map((item) => (
              <option key={item.name} value={item.name}>
                {item.name}
              </option>
            ))}
          </select>
        </label>
        <Segmented options={KIND_OPTIONS} value={kind} onChange={setKind} />
        {data.lastCheckDetail && !data.lastCheckOk && (
          <span className="text-body-sm text-error">{data.lastCheckDetail}</span>
        )}
      </div>
      {actionError && (
        <p role="alert" className="mb-space-md rounded bg-error/10 px-space-lg py-space-md text-body-sm text-error">
          {actionError}
        </p>
      )}
      {namespaces.error && (
        <p role="alert" className="mb-space-md rounded bg-error/10 px-space-lg py-space-md text-body-sm text-error">
          {errorText(namespaces.error, '加载 namespace 失败')}
        </p>
      )}
      <h2 className="mb-space-md text-headline-md font-semibold">工作负载</h2>
      {workloads.error ? (
        <p role="alert" className="mb-space-lg text-body-md text-error">
          {errorText(workloads.error, '加载工作负载失败')}
        </p>
      ) : (
        <DataTable columns={workloadColumns} rows={workloadRows} empty="当前 namespace 没有该类型工作负载。" />
      )}
      <h2 className="mb-space-md mt-space-xl text-headline-md font-semibold">Pod</h2>
      {pods.error ? (
        <p role="alert" className="text-body-md text-error">
          {errorText(pods.error, '加载 Pod 失败')}
        </p>
      ) : (
        <DataTable columns={podColumns} rows={podRows} empty="当前 namespace 没有 Pod。" />
      )}
      <Link to="/k8s" className="mt-space-lg inline-block text-body-sm text-primary hover:underline">
        返回集群列表
      </Link>

      {scaleTarget && (
        <div className="fixed inset-0 z-modal flex items-center justify-center bg-black/60" onClick={() => setScaleTarget(null)}>
          <form
            role="dialog"
            aria-modal="true"
            aria-labelledby="scale-workload-title"
            className="w-[420px] max-w-[calc(100vw-2rem)] rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
            onClick={(event) => event.stopPropagation()}
            onSubmit={(event) => {
              event.preventDefault()
              scale.mutate()
            }}
          >
            <h2 id="scale-workload-title" className="mb-space-md text-headline-md font-semibold">
              扩缩容 {scaleTarget.name}
            </h2>
            <label className="mb-space-md block text-body-sm">
              副本数（0–1000）
              <input
                type="number"
                min={0}
                max={1000}
                value={scaleValue}
                onChange={(event) => setScaleValue(event.target.value)}
                className="mt-space-xs w-full rounded border border-outline-variant bg-surface-container-lowest px-space-md py-space-sm font-mono"
              />
            </label>
            <div className="flex justify-end gap-space-md">
              <Button variant="secondary" onClick={() => setScaleTarget(null)}>
                取消
              </Button>
              <Button type="submit" disabled={scale.isPending}>
                {scale.isPending ? '提交中...' : '确认'}
              </Button>
            </div>
          </form>
        </div>
      )}

      {logsTarget && (
        <div className="fixed inset-0 z-modal flex items-center justify-center bg-black/60" onClick={() => setLogsTarget(null)}>
          <div
            role="dialog"
            aria-modal="true"
            aria-labelledby="pod-logs-title"
            className="flex max-h-[80vh] w-[900px] max-w-[calc(100vw-2rem)] flex-col rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
            onClick={(event) => event.stopPropagation()}
          >
            <h2 id="pod-logs-title" className="mb-space-md text-headline-md font-semibold">
              Pod 日志 · {logsTarget.name}
            </h2>
            {logs.error ? (
              <p role="alert" className="text-body-md text-error">
                {errorText(logs.error, '读取日志失败')}
              </p>
            ) : (
              <pre className="min-h-[160px] flex-1 overflow-auto whitespace-pre-wrap rounded border border-surface-container-highest bg-surface-container-lowest p-space-md font-mono text-label-md">
                {logs.isLoading ? '加载中...' : logs.data?.logs || '（无日志）'}
              </pre>
            )}
            <div className="mt-space-lg flex justify-end">
              <Button onClick={() => setLogsTarget(null)}>关闭</Button>
            </div>
          </div>
        </div>
      )}
    </>
  )
}
