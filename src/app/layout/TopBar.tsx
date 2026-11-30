import { Icon } from '@/components/ui/Icon'
import { ConfirmDialog } from '@/components/ui/DataTable'
import { errorMessage, useSession } from '@/stores/session'
import { useEffect, useRef, useState } from 'react'
import { Link, useNavigate } from 'react-router'
import { useQueryClient } from '@tanstack/react-query'
import {
  SWITCH_WORKSPACE_CONFIRM_BUTTON,
  SWITCH_WORKSPACE_CONFIRM_TEXT,
  SWITCH_WORKSPACE_TITLE,
  runWorkspaceSwitch,
} from '@/features/auth/workspaceSwitch'

const ROLE_TEXT: Record<string, string> = { admin: '管理员', member: '成员', viewer: '只读用户' }

export function TopBar({ onOpenPalette }: { onOpenPalette?: () => void }) {
  const { user, logout } = useSession()
  const nav = useNavigate()
  const queryClient = useQueryClient()
  const [loggingOut, setLoggingOut] = useState(false)
  const [logoutError, setLogoutError] = useState<string | null>(null)
  // 失败重试按钮需要知道刚才失败的是普通退出还是切换工作空间。
  const [retryAction, setRetryAction] = useState<'logout' | 'switch'>('logout')
  const [menuOpen, setMenuOpen] = useState(false)
  const [confirmingLogout, setConfirmingLogout] = useState(false)
  const [confirmingSwitch, setConfirmingSwitch] = useState(false)
  const menuRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    if (!menuOpen) return
    const onPointerDown = (event: MouseEvent) => {
      if (menuRef.current && !menuRef.current.contains(event.target as Node)) setMenuOpen(false)
    }
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setMenuOpen(false)
    }
    document.addEventListener('mousedown', onPointerDown)
    document.addEventListener('keydown', onKeyDown)
    return () => {
      document.removeEventListener('mousedown', onPointerDown)
      document.removeEventListener('keydown', onKeyDown)
    }
  }, [menuOpen])

  const clearClientState = () => {
    void queryClient.cancelQueries()
    queryClient.clear()
  }

  const handleLogout = async () => {
    if (loggingOut) return
    setLoggingOut(true)
    setLogoutError(null)
    setRetryAction('logout')
    try {
      await logout()
      clearClientState()
      nav('/login', { replace: true })
    } catch (cause) {
      setLogoutError(errorMessage(cause))
    } finally {
      setLoggingOut(false)
    }
  }

  // 切换工作空间 = 既有登出（撤销服务端会话、清 Cookie、清本地状态）+ 跳转登录页
  // 并预填当前工作空间。服务端没有跨租户会话切换语义，因此不自动登录。
  const handleWorkspaceSwitch = async () => {
    if (loggingOut) return
    setLoggingOut(true)
    setLogoutError(null)
    setRetryAction('switch')
    try {
      await runWorkspaceSwitch({
        tenantSlug: user?.tenant.slug ?? '',
        logout,
        clearClientState,
        navigate: (to) => nav(to, { replace: true }),
      })
    } catch (cause) {
      setLogoutError(errorMessage(cause))
    } finally {
      setLoggingOut(false)
    }
  }

  const requestLogout = () => {
    setMenuOpen(false)
    setLogoutError(null)
    setConfirmingLogout(true)
  }
  const confirmLogout = () => {
    setConfirmingLogout(false)
    void handleLogout()
  }
  const requestSwitch = () => {
    setMenuOpen(false)
    setLogoutError(null)
    setConfirmingSwitch(true)
  }
  const confirmSwitch = () => {
    setConfirmingSwitch(false)
    void handleWorkspaceSwitch()
  }
  const retryFailedAction = () => {
    void (retryAction === 'switch' ? handleWorkspaceSwitch() : handleLogout())
  }

  return (
    <>
      <header className="fixed top-0 left-0 right-0 h-12 z-50 bg-surface border-b border-surface-container-highest flex items-center px-space-lg gap-space-lg">
      <div className="flex items-baseline gap-space-sm">
        <span className="text-headline-md font-semibold text-on-surface tracking-tight">
          AegisFlow
        </span>
      </div>

      <div className="flex-1" />

      <button
        onClick={onOpenPalette}
        className="flex items-center gap-space-md bg-surface-container rounded px-space-md py-1 text-body-sm text-outline hover:text-on-surface-variant border border-surface-container-highest"
      >
        <Icon name="search" size={14} />
        搜索资源...
        <span className="font-mono text-label-sm border border-outline-variant rounded px-1">
          ⌘K
        </span>
      </button>

      {logoutError && (
        <div role="alert" className="absolute top-14 right-space-lg max-w-lg rounded border border-error/40 bg-surface p-space-lg text-body-sm text-error shadow-lg">
          <p>{retryAction === 'switch' ? '切换失败' : '退出失败'}：{logoutError}。会话已保留，请重试。</p>
          <button type="button" disabled={loggingOut} onClick={retryFailedAction} className="mt-space-sm underline disabled:opacity-50">
            {loggingOut ? '正在退出...' : retryAction === 'switch' ? '重试切换' : '重试退出'}
          </button>
        </div>
      )}
      <div className="relative flex items-center gap-space-md" ref={menuRef}>
        <div className="text-right leading-tight min-w-0 max-w-[200px]">
          <div className="text-body-sm text-on-surface font-medium truncate">{user?.displayName ?? user?.username}</div>
          {/* 当前工作空间（租户）：显示名称，slug 放在 title；窄屏只保留名称。 */}
          {user?.tenant && (
            <div className="text-label-sm text-outline truncate" title={user.tenant.slug} data-testid="current-tenant">
              {user.tenant.name}
              <span className="hidden sm:inline">{user?.role ? ` · ${ROLE_TEXT[user.role] ?? user.role}` : ''}</span>
            </div>
          )}
          {!user?.tenant && (
            <div className="text-label-sm text-outline">{user?.role ? ROLE_TEXT[user.role] ?? user.role : ''}</div>
          )}
        </div>
        <button
          type="button"
          onClick={() => setMenuOpen((open) => !open)}
          disabled={loggingOut}
          aria-label="打开用户菜单"
          aria-haspopup="menu"
          aria-expanded={menuOpen}
          title="用户菜单"
          className="w-7 h-7 rounded-full bg-primary-container flex items-center justify-center hover:brightness-110 disabled:opacity-50"
        >
          <Icon name="person" size={16} className="text-on-primary-container" />
        </button>
        {menuOpen && (
          <div
            role="menu"
            aria-label="用户菜单"
            className="absolute right-0 top-full mt-space-sm w-[200px] rounded-lg border border-surface-container-highest bg-surface-container p-space-xs shadow-lg"
          >
            <div className="px-space-md py-space-sm border-b border-surface-container-highest mb-space-xs">
              <div className="text-body-sm text-on-surface font-medium truncate">{user?.displayName ?? user?.username}</div>
              <div className="text-label-sm text-outline truncate">{user?.username}</div>
              {user?.tenant && (
                <div className="text-label-sm text-outline truncate" title={user.tenant.slug}>
                  工作空间：{user.tenant.name}（{user.tenant.slug}）
                </div>
              )}
            </div>
            <Link
              role="menuitem"
              to="/account"
              onClick={() => setMenuOpen(false)}
              className="flex items-center gap-space-sm px-space-md py-space-sm rounded text-body-sm text-on-surface-variant hover:bg-surface-container-high hover:text-on-surface"
            >
              <Icon name="shield_lock" size={14} />
              账号安全
            </Link>
            {user?.isPlatformAdmin && (
              <Link
                role="menuitem"
                to="/platform/tenants"
                onClick={() => setMenuOpen(false)}
                className="flex items-center gap-space-sm px-space-md py-space-sm rounded text-body-sm text-on-surface-variant hover:bg-surface-container-high hover:text-on-surface"
              >
                <Icon name="apartment" size={14} />
                平台控制台
              </Link>
            )}
            {user?.tenant && (
              // 切换工作空间：确认后调用既有登出（撤销会话）并跳转登录页预填当前
              // 工作空间；用户再用目标工作空间的账号重新登录，绝不自动登录/保留旧会话。
              <button
                type="button"
                role="menuitem"
                onClick={requestSwitch}
                disabled={loggingOut}
                className="w-full flex items-center gap-space-sm px-space-md py-space-sm rounded text-body-sm text-on-surface-variant hover:bg-surface-container-high hover:text-on-surface disabled:opacity-50"
              >
                <Icon name="alt_route" size={14} />
                切换工作空间
              </button>
            )}
            <button
              type="button"
              role="menuitem"
              onClick={requestLogout}
              className="w-full flex items-center gap-space-sm px-space-md py-space-sm rounded text-body-sm text-error hover:bg-error/10"
            >
              <Icon name="logout" size={14} />
              退出登录
            </button>
          </div>
        )}
      </div>
      </header>
      <ConfirmDialog
        open={confirmingLogout}
        title="退出登录"
        danger
        confirmText="确认退出"
        onConfirm={confirmLogout}
        onCancel={() => setConfirmingLogout(false)}
      >
        退出后当前浏览器的会话将被撤销，需要重新登录。
      </ConfirmDialog>
      <ConfirmDialog
        open={confirmingSwitch}
        title={SWITCH_WORKSPACE_TITLE}
        confirmText={SWITCH_WORKSPACE_CONFIRM_BUTTON}
        onConfirm={confirmSwitch}
        onCancel={() => setConfirmingSwitch(false)}
      >
        {SWITCH_WORKSPACE_CONFIRM_TEXT}
      </ConfirmDialog>
    </>
  )
}
