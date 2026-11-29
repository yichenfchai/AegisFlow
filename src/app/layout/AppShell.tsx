import { Outlet } from 'react-router'
import { useEffect } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Sidebar } from './Sidebar'
import { TopBar } from './TopBar'
import { StatusBar } from './StatusBar'
import { CommandPalette, usePalette } from '@/app/CommandPalette'
import { useSession } from '@/stores/session'

export function AppShell() {
  const setOpen = usePalette((s) => s.setOpen)
  const queryClient = useQueryClient()

  useEffect(() => useSession.subscribe((state, previous) => {
    if (state.user?.id !== previous.user?.id) {
      // Synchronous subscription clears the previous account's data before its next render.
      void queryClient.cancelQueries()
      queryClient.clear()
    }
  }), [queryClient])

  return (
    <div className="min-h-screen bg-bg text-on-surface">
      <TopBar onOpenPalette={() => setOpen(true)} />
      <CommandPalette />
      <Sidebar />
      <main className="pt-12 pb-7 pl-[200px] min-h-screen">
        <div className="p-6 max-w-[1440px]">
          <div role="status" className="mb-space-lg rounded border border-surface-container-highest bg-surface-container px-space-lg py-space-md text-body-sm text-on-surface-variant">
            项目、构建、部署、审查、审批、账号、审计、部署目标与平台控制台使用真实服务；其余业务模块尚未接入，页面显示未实现声明。
            {' '}项目与构建写操作受角色限制（admin/member 可写，viewer 只读）；部署记录按项目可见性过滤，成员可对可写项目发起、取消与回滚部署；审查由成员在可写项目发起、维护者或管理员批准/拒绝；部署目标与审批仅管理员可用；平台控制台（跨工作空间租户管理）仅平台管理员可用。
          </div>
          <Outlet />
        </div>
      </main>
      <StatusBar />
    </div>
  )
}
