import { useState } from 'react'
import { Link } from 'react-router'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Button,
  ConfirmDialog,
  DataTable,
  PageHeader,
  Pagination,
  Select,
  type Column,
} from '@/components/ui/DataTable'
import { StatusBadge } from '@/components/ui/Badge'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { platformAPI, type CreatedPlatformTenant, type PlatformTenant, type PlatformTenantStatus } from '@/api/platform'
import { useSession } from '@/stores/session'
import { NewPlatformTenantDialog } from './NewPlatformTenantDialog'
import {
  PAGE_SIZE,
  PLATFORM_TENANT_STATUS_TEXT,
  PLATFORM_TENANT_STATUS_TONE,
  TENANT_STATUS_FILTER_OPTIONS,
  platformActionError,
  suspendDisabledReason,
  tenantListQuery,
  tenantStatusAction,
} from './tenantConsole'

/**
 * 平台控制台 › 工作空间（租户）列表（批次 G2，仅平台管理员）。
 *
 * 服务端 `/api/v1/platform/tenants` 返回部署内全部租户与按租户统计的用户/项目数；
 * 页面提供状态筛选、服务端分页、刷新、新建租户（含首位管理员）、停用/激活
 * （停用自己所属租户被服务端拒绝且按钮禁用）与 `/t/<slug>` 登录入口链接。
 */
export function PlatformTenantsPage() {
  const queryClient = useQueryClient()
  const { user } = useSession()
  const [page, setPage] = useState(1)
  const [status, setStatus] = useState<'' | PlatformTenantStatus>('')
  const [creating, setCreating] = useState(false)
  const [pending, setPending] = useState<PlatformTenant | null>(null)
  const [busyID, setBusyID] = useState<string | null>(null)
  const [notice, setNotice] = useState('')
  const [actionError, setActionError] = useState('')
  const [refreshing, setRefreshing] = useState(false)

  const { data, isPending, error } = useQuery({
    queryKey: ['platform-tenants', status, page],
    queryFn: () => platformAPI.tenants(tenantListQuery(status, page)),
  })

  const refresh = async () => {
    setRefreshing(true)
    try {
      await queryClient.invalidateQueries({ queryKey: ['platform-tenants'] })
    } finally {
      setRefreshing(false)
    }
  }

  const changeFilter = (value: string) => {
    setStatus(value as '' | PlatformTenantStatus)
    setPage(1)
    setActionError('')
  }

  const created = async (result: CreatedPlatformTenant) => {
    setCreating(false)
    setActionError('')
    // 初始管理员账号信息展示一次；密码已在服务端哈希，响应中不存在，绝不回显。
    setNotice(
      `已创建工作空间「${result.tenant.name}」（${result.tenant.slug}）。初始管理员用户名 ${result.admin.username}，邮箱 ${result.admin.email}；密码不会再次显示。`,
    )
    setPage(1)
    await refresh()
  }

  const applyStatus = async () => {
    const tenant = pending
    if (!tenant) return
    const action = tenantStatusAction(tenant)
    setActionError('')
    setBusyID(tenant.id)
    try {
      const updated = await platformAPI.update(tenant.id, { status: action.next })
      setPending(null)
      setNotice(`工作空间「${updated.name}」（${updated.slug}）已${action.next === 'suspended' ? '停用' : '激活'}。`)
      await refresh()
    } catch (cause) {
      setPending(null)
      setActionError(platformActionError(cause, action.next === 'suspended' ? '停用' : '激活'))
    } finally {
      setBusyID(null)
    }
  }

  const columns: Column<PlatformTenant>[] = [
    {
      key: 'slug',
      header: '工作空间',
      render: (tenant) => (
        <div>
          <div className="font-mono text-body-md text-on-surface">{tenant.slug}</div>
          <div className="text-label-sm text-outline">{tenant.name}</div>
        </div>
      ),
    },
    {
      key: 'status',
      header: '状态',
      render: (tenant) => (
        <StatusBadge tone={PLATFORM_TENANT_STATUS_TONE[tenant.status]}>
          {PLATFORM_TENANT_STATUS_TEXT[tenant.status]}
        </StatusBadge>
      ),
    },
    {
      key: 'userCount',
      header: '用户数',
      align: 'right',
      render: (tenant) => <span className="font-mono">{tenant.userCount}</span>,
    },
    {
      key: 'projectCount',
      header: '项目数',
      align: 'right',
      render: (tenant) => <span className="font-mono">{tenant.projectCount}</span>,
    },
    {
      key: 'createdAt',
      header: '创建时间',
      render: (tenant) => (
        <span className="text-label-md text-on-surface-variant" title={new Date(tenant.createdAt * 1000).toISOString()}>
          {fmtRel(tenant.createdAt * 1000)}
        </span>
      ),
    },
    {
      key: 'actions',
      header: '操作',
      align: 'right',
      render: (tenant) => {
        const action = tenantStatusAction(tenant)
        const disabledReason = suspendDisabledReason(tenant, user?.tenant.id)
        const isSelf = disabledReason !== ''
        return (
          <div className="flex items-center justify-end gap-space-sm">
            <Link
              to={`/t/${encodeURIComponent(tenant.slug)}`}
              className="inline-flex items-center rounded border border-outline-variant px-space-lg py-1 text-body-sm text-on-surface-variant hover:text-on-surface hover:border-outline"
              title="打开该工作空间的登录入口深链"
            >
              登录入口
            </Link>
            <Button
              variant={action.danger ? 'danger' : 'secondary'}
              size="sm"
              disabled={busyID !== null || (action.next === 'suspended' && isSelf)}
              onClick={() => setPending(tenant)}
            >
              {busyID === tenant.id ? '处理中...' : action.label}
            </Button>
            {action.next === 'suspended' && isSelf && (
              <span className="text-label-sm text-outline" title={disabledReason}>
                当前空间
              </span>
            )}
          </div>
        )
      },
    },
  ]

  const action = pending ? tenantStatusAction(pending) : null

  return (
    <>
      <PageHeader
        title="平台控制台"
        subtitle="跨工作空间管理租户：新建、停用/激活与登录入口；仅平台管理员可用"
        actions={
          <>
            <Select
              aria-label="状态筛选"
              value={status}
              onChange={(event) => changeFilter(event.target.value)}
            >
              {TENANT_STATUS_FILTER_OPTIONS.map((option) => (
                <option key={option.value} value={option.value}>
                  {option.label}
                </option>
              ))}
            </Select>
            <Button variant="secondary" onClick={() => void refresh()} disabled={refreshing}>
              {refreshing ? '刷新中...' : '刷新'}
            </Button>
            <Button onClick={() => setCreating(true)}>新建租户</Button>
          </>
        }
      />
      {notice && (
        <p role="status" className="mb-space-md text-body-sm text-success bg-success/10 rounded px-space-lg py-space-md">
          {notice}
        </p>
      )}
      {actionError && (
        <p role="alert" className="mb-space-md text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
          {actionError}
        </p>
      )}
      {error ? (
        <p role="alert" className="text-body-md text-error py-space-lg">
          {errorText(error, '加载工作空间列表失败')}
        </p>
      ) : isPending ? (
        <p className="text-body-md text-outline py-space-lg">加载中...</p>
      ) : (
        <>
          <DataTable
            columns={columns}
            rows={data?.items ?? []}
            empty="还没有工作空间；点击右上角「新建租户」创建第一个"
          />
          <Pagination page={page} pageSize={PAGE_SIZE} total={data?.total ?? 0} onPage={setPage} />
        </>
      )}
      {creating && <NewPlatformTenantDialog onClose={() => setCreating(false)} onCreated={(result) => void created(result)} />}
      <ConfirmDialog
        open={pending !== null && action !== null}
        title={action?.confirmTitle ?? '确认操作'}
        danger={action?.danger}
        confirmText={action?.next === 'suspended' ? '确认停用' : '确认激活'}
        onConfirm={() => void applyStatus()}
        onCancel={() => setPending(null)}
      >
        {action?.confirmText}
      </ConfirmDialog>
    </>
  )
}
