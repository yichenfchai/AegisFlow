/** Real build pipeline API. */
import { apiRequest } from '@/stores/session'
import type { Page } from '@/api/account'

export type BuildStatus = 'queued' | 'running' | 'succeeded' | 'failed' | 'cancelled' | 'interrupted'

/** 阶段状态：skipped 表示前序阶段失败/构建被停止，本阶段从未执行。 */
export type BuildStageStatus = 'queued' | 'running' | 'succeeded' | 'failed' | 'cancelled' | 'skipped'

/** 构建的一个阶段快照（名称与命令在触发时固化，状态随执行更新）。 */
export interface BuildStage {
  position: number
  name: string
  command: string
  status: BuildStageStatus
  /** Unix 秒；未开始/从未执行时缺省 */
  startedAt?: number
  /** Unix 秒；无终态时缺省 */
  finishedAt?: number
  /** 进程退出码；无进程退出状态（未启动、跳过、被取消/超时杀掉）时缺省 */
  exitCode?: number
}

export interface Build {
  id: string
  projectId: string
  buildNumber: number
  status: BuildStatus
  branch: string
  command: string
  /** Repository URL snapshot at trigger time; empty means the build ran without cloning. */
  repoUrl: string
  triggeredBy: string
  createdAt: number
  startedAt: number
  finishedAt: number
  /** 阶段快照，按 position 排序；仅详情/触发/重试响应包含，列表页省略 */
  stages?: BuildStage[]
}

export interface LogEvent {
  id: number
  buildId: string
  stream: 'stdout' | 'stderr' | 'system'
  message: string
  createdAt: number
}

export const buildsAPI = {
  builds: (limit = 20, offset = 0, projectId?: string) =>
    apiRequest<Page<Build>>(`/builds?limit=${limit}&offset=${offset}${projectId ? `&projectId=${encodeURIComponent(projectId)}` : ''}`),
  build: (id: string) => apiRequest<Build>(`/builds/${encodeURIComponent(id)}`),
  trigger: (projectId: string, branch?: string) =>
    apiRequest<Build>(`/projects/${encodeURIComponent(projectId)}/builds`, {
      method: 'POST',
      body: JSON.stringify(branch ? { branch } : {}),
    }),
  cancel: (id: string) =>
    apiRequest<Build>(`/builds/${encodeURIComponent(id)}/cancel`, { method: 'POST', body: '{}' }),
  /** 为终态构建再入队一次：沿用原分支，使用项目当前命令。 */
  retry: (id: string) =>
    apiRequest<Build>(`/builds/${encodeURIComponent(id)}/retry`, { method: 'POST', body: '{}' }),
  logs: (id: string, after = 0, limit = 200) =>
    apiRequest<{ items: LogEvent[] }>(`/builds/${encodeURIComponent(id)}/logs?after=${after}&limit=${limit}`),
}

export const BUILD_STATUS_TEXT: Record<BuildStatus, string> = {
  queued: '排队中',
  running: '运行中',
  succeeded: '成功',
  failed: '失败',
  cancelled: '已取消',
  interrupted: '已中断',
}

export const BUILD_STATUS_TONE: Record<BuildStatus, 'success' | 'error' | 'running' | 'pending'> = {
  queued: 'pending',
  running: 'running',
  succeeded: 'success',
  failed: 'error',
  cancelled: 'pending',
  interrupted: 'pending',
}

export const BUILD_STAGE_STATUS_TEXT: Record<BuildStageStatus, string> = {
  queued: '排队中',
  running: '运行中',
  succeeded: '成功',
  failed: '失败',
  cancelled: '已取消',
  skipped: '已跳过',
}

export const BUILD_STAGE_STATUS_TONE: Record<BuildStageStatus, 'success' | 'error' | 'running' | 'pending' | 'neutral'> = {
  queued: 'pending',
  running: 'running',
  succeeded: 'success',
  failed: 'error',
  cancelled: 'pending',
  skipped: 'neutral',
}
