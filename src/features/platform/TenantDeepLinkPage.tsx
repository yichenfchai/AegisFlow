import { useEffect, useState } from 'react'
import { Link, Navigate, useNavigate, useParams } from 'react-router'
import { Button } from '@/components/ui/DataTable'
import { errorText } from '@/api/errors'
import { errorMessage, useSession } from '@/stores/session'
import { useQueryClient } from '@tanstack/react-query'
import {
  TENANT_DEEP_LINK_MISMATCH_TEXT,
  TENANT_DEEP_LINK_MISMATCH_TITLE,
  tenantDeepLinkLoginPath,
  tenantDeepLinkOutcome,
} from './tenantDeepLink'

/**
 * 租户路径深链 `/t/:tenantSlug`（批次 G2，不做子域路由）。
 *
 * - 未登录：`/login?tenant=<slug>`（登录页已有预填与展开逻辑）；
 * - 已登录且租户匹配：首页；
 * - 已登录但租户不匹配：中文提示页 + 「重新登录」，**不自动退出**；
 * - 会话恢复中等待、恢复失败显示错误。
 */
export function TenantDeepLinkPage() {
  const { tenantSlug = '' } = useParams()
  const { status, user, restore } = useSession()
  const nav = useNavigate()
  const queryClient = useQueryClient()
  const [loggingOut, setLoggingOut] = useState(false)
  const [logoutError, setLogoutError] = useState('')

  useEffect(() => {
    void restore().catch(() => {
      // 恢复失败由 status=error 分支统一展示；不把网络错误误判为未登录。
    })
  }, [restore])

  const outcome = tenantDeepLinkOutcome({
    status,
    sessionTenantSlug: user?.tenant.slug,
    targetSlug: tenantSlug,
  })

  if (outcome === 'wait') {
    return (
      <div className="min-h-screen bg-bg text-on-surface flex items-center justify-center" role="status" aria-live="polite">
        正在恢复会话...
      </div>
    )
  }
  if (outcome === 'login') {
    return <Navigate to={tenantDeepLinkLoginPath(tenantSlug)} replace />
  }
  if (outcome === 'home') {
    return <Navigate to="/" replace />
  }
  if (outcome === 'error' || !user) {
    return (
      <section className="min-h-screen bg-bg text-on-surface flex flex-col items-center justify-center gap-space-lg p-space-xl" aria-labelledby="tenant-deep-link-error">
        <h1 id="tenant-deep-link-error" className="text-headline-md">无法确认登录状态</h1>
        <p role="alert" className="text-body-md text-error">
          {errorText(useSession.getState().error, '无法恢复会话，请稍后重试')}
        </p>
        <div className="flex items-center gap-space-md">
          <Button variant="secondary" onClick={() => void restore().catch(() => {})}>
            重试恢复会话
          </Button>
          <Link to={tenantDeepLinkLoginPath(tenantSlug)} className="text-body-md text-primary hover:underline">
            前往登录
          </Link>
        </div>
      </section>
    )
  }

  // 已登录但会话所属工作空间与链接不一致：解释原因，提供返回或重新登录；
  // 页面绝不自动退出当前会话。
  const relogin = async () => {
    if (loggingOut) return
    setLogoutError('')
    setLoggingOut(true)
    try {
      await useSession.getState().logout()
      void queryClient.cancelQueries()
      queryClient.clear()
      nav(tenantDeepLinkLoginPath(tenantSlug), { replace: true })
    } catch (cause) {
      setLogoutError(errorMessage(cause))
    } finally {
      setLoggingOut(false)
    }
  }

  return (
    <section
      className="min-h-screen bg-bg text-on-surface flex flex-col items-center justify-center gap-space-lg p-space-xl"
      aria-labelledby="tenant-deep-link-mismatch"
    >
      <div className="w-[560px] max-w-full rounded-lg border border-surface-container-highest bg-surface-container p-space-xl space-y-space-lg">
        <h1 id="tenant-deep-link-mismatch" className="text-headline-md font-semibold">
          {TENANT_DEEP_LINK_MISMATCH_TITLE}
        </h1>
        <p className="text-body-md text-on-surface-variant">{TENANT_DEEP_LINK_MISMATCH_TEXT}</p>
        <dl className="grid grid-cols-[auto_1fr] gap-x-space-lg gap-y-space-sm text-body-sm">
          <dt className="text-outline">当前工作空间</dt>
          <dd className="font-mono text-on-surface">
            {user.tenant.name}（{user.tenant.slug}）
          </dd>
          <dt className="text-outline">链接指向</dt>
          <dd className="font-mono text-on-surface">{tenantSlug || '（空）'}</dd>
        </dl>
        {logoutError && (
          <p role="alert" className="text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
            退出失败：{logoutError}。当前会话已保留，请重试。
          </p>
        )}
        <div className="flex items-center justify-end gap-space-md">
          <Link
            to="/"
            className="inline-flex items-center rounded border border-outline-variant px-space-xl py-1.5 text-body-md text-on-surface-variant hover:text-on-surface"
          >
            返回首页
          </Link>
          <Button variant="secondary" disabled={loggingOut} onClick={() => void relogin()}>
            {loggingOut ? '退出中...' : '重新登录'}
          </Button>
        </div>
      </div>
    </section>
  )
}
