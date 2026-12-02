import { useState } from 'react'
import { Link, useNavigate } from 'react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, DataTable, PageHeader, type Column } from '@/components/ui/DataTable'
import { StatusBadge } from '@/components/ui/Badge'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { k8sAPI, type K8sCluster } from '@/api/k8s'

function emptyForm() {
  return { name: '', apiServer: 'https://', token: '', caPem: '' }
}

/** Admin-only cluster registry: register, check and enter a cluster. */
export function K8sClustersPage() {
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [open, setOpen] = useState(false)
  const [form, setForm] = useState(emptyForm)
  const [error, setError] = useState('')
  const clusters = useQuery({
    queryKey: ['k8s-clusters'],
    queryFn: k8sAPI.listClusters,
    retry: false,
    refetchInterval: 30_000,
  })
  const check = useMutation({
    mutationFn: (clusterId: string) => k8sAPI.checkCluster(clusterId),
    onSuccess: () => {
      setError('')
      void queryClient.invalidateQueries({ queryKey: ['k8s-clusters'] })
    },
    onError: (cause) => setError(errorText(cause, '集群检查失败')),
  })
  const create = useMutation({
    mutationFn: () =>
      k8sAPI.createCluster({
        name: form.name.trim(),
        apiServer: form.apiServer.trim(),
        token: form.token.trim(),
        caPem: form.caPem.trim() || undefined,
      }),
    onSuccess: (cluster) => {
      setOpen(false)
      setForm(emptyForm())
      setError('')
      void queryClient.invalidateQueries({ queryKey: ['k8s-clusters'] })
      navigate(`/k8s/${cluster.id}`)
    },
    onError: (cause) => setError(errorText(cause, '注册集群失败')),
  })

  const columns: Column<K8sCluster>[] = [
    {
      key: 'name',
      header: '集群',
      render: (cluster) => (
        <Link to={`/k8s/${cluster.id}`} className="block hover:underline">
          <div className="font-medium">{cluster.name}</div>
          <div className="font-mono text-label-sm text-outline">{cluster.apiServer}</div>
        </Link>
      ),
    },
    {
      key: 'check',
      header: '连通性',
      render: (cluster) => (
        <StatusBadge tone={cluster.lastCheckOk ? 'success' : 'error'}>
          {cluster.lastCheckOk ? '可用' : '不可用'}
        </StatusBadge>
      ),
    },
    {
      key: 'detail',
      header: '最近检查',
      render: (cluster) => (
        <span className="text-on-surface-variant">
          {cluster.lastCheckAt ? fmtRel(cluster.lastCheckAt * 1000) : '未检查'}
          {!cluster.lastCheckOk && cluster.lastCheckDetail ? ` · ${cluster.lastCheckDetail}` : ''}
        </span>
      ),
    },
    {
      key: 'actions',
      header: '操作',
      render: (cluster) => (
        <div className="flex gap-space-sm">
          <Button
            variant="secondary"
            size="sm"
            disabled={check.isPending}
            onClick={() => check.mutate(cluster.id)}
          >
            检查
          </Button>
          <Button variant="ghost" size="sm" onClick={() => navigate(`/k8s/${cluster.id}`)}>
            进入
          </Button>
        </div>
      ),
    },
  ]

  return (
    <>
      <PageHeader
        title="Kubernetes 集群"
        subtitle="管理员注册的集群；平台只执行列表、扩缩容、滚动重启和 Pod 日志，不应用任意 manifest。"
        actions={<Button onClick={() => setOpen(true)}>注册集群</Button>}
      />
      {error && (
        <p role="alert" className="mb-space-md rounded bg-error/10 px-space-lg py-space-md text-body-sm text-error">
          {error}
        </p>
      )}
      {clusters.error ? (
        <p role="alert" className="py-space-lg text-body-md text-error">
          {errorText(clusters.error, '加载集群失败')}
        </p>
      ) : (
        <DataTable
          columns={columns}
          rows={clusters.data?.items ?? []}
          empty="还没有注册集群；点击右上角注册，连接凭据会加密保存。"
        />
      )}

      {open && (
        <div className="fixed inset-0 z-modal flex items-center justify-center bg-black/60" onClick={() => setOpen(false)}>
          <form
            role="dialog"
            aria-modal="true"
            aria-labelledby="register-cluster-title"
            className="w-[620px] max-w-[calc(100vw-2rem)] rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
            onClick={(event) => event.stopPropagation()}
            onSubmit={(event) => {
              event.preventDefault()
              create.mutate()
            }}
          >
            <h2 id="register-cluster-title" className="mb-space-md text-headline-md font-semibold">
              注册 Kubernetes 集群
            </h2>
            <p className="mb-space-lg text-body-sm text-on-surface-variant">
              需要 API Server 地址与具有只读/工作负载操作权限的 Bearer token。凭据以 AES-256-GCM
              加密保存，保存后不再显示；API Server 必须为 https，仅本机开发集群允许 http。
            </p>
            <label className="mb-space-md block text-body-sm">
              名称
              <input
                required
                maxLength={253}
                value={form.name}
                onChange={(event) => setForm({ ...form, name: event.target.value })}
                className="mt-space-xs w-full rounded border border-outline-variant bg-surface-container-lowest px-space-md py-space-sm"
              />
            </label>
            <label className="mb-space-md block text-body-sm">
              API Server
              <input
                required
                value={form.apiServer}
                onChange={(event) => setForm({ ...form, apiServer: event.target.value })}
                className="mt-space-xs w-full rounded border border-outline-variant bg-surface-container-lowest px-space-md py-space-sm font-mono"
              />
            </label>
            <label className="mb-space-md block text-body-sm">
              Bearer token
              <input
                required
                type="password"
                autoComplete="off"
                value={form.token}
                onChange={(event) => setForm({ ...form, token: event.target.value })}
                className="mt-space-xs w-full rounded border border-outline-variant bg-surface-container-lowest px-space-md py-space-sm font-mono"
              />
            </label>
            <label className="mb-space-md block text-body-sm">
              CA PEM（可选，自建集群使用）
              <textarea
                rows={4}
                value={form.caPem}
                onChange={(event) => setForm({ ...form, caPem: event.target.value })}
                className="mt-space-xs w-full rounded border border-outline-variant bg-surface-container-lowest px-space-md py-space-sm font-mono text-label-sm"
              />
            </label>
            <div className="mt-space-lg flex justify-end gap-space-md">
              <Button variant="secondary" onClick={() => setOpen(false)}>
                取消
              </Button>
              <Button type="submit" disabled={create.isPending}>
                {create.isPending ? '注册中...' : '注册'}
              </Button>
            </div>
          </form>
        </div>
      )}
    </>
  )
}
