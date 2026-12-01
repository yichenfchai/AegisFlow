/** Real build pipeline API. */
import { apiBlobRequest, apiRequest } from '@/stores/session'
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
  /** 已生成的 AI 诊断；未请求过时缺省 */
  aiDiagnosis?: BuildDiagnosis
}

/** AI 诊断引用的日志行：seq 一定对应本构建的真实日志事件。 */
export interface BuildDiagnosisAnchor {
  seq: number
  reason: string
}

/** 构建失败的 AI 诊断。只是建议，不改变构建状态。 */
export interface BuildDiagnosis {
  summary: string
  likelyCause: string
  confidence: 'low' | 'medium' | 'high'
  suggestions: string[]
  anchors: BuildDiagnosisAnchor[]
  model?: string
  promptVersion?: string
  createdAt?: number
}

export interface LogEvent {
  id: number
  buildId: string
  stream: 'stdout' | 'stderr' | 'system'
  message: string
  createdAt: number
}

/**
 * 构建产物（批次 H3）：成功构建在最后一个阶段成功后、标记 succeeded 之前，
 * 按项目 artifactPaths 从构建工作区复制到服务端产物存储的文件。`path` 是相对
 * 工作区的 '/' 分隔路径（clone 时为 repo/ 下），`sha256` 是存储字节的摘要，
 * `downloadUrl` 是需带 Bearer 的下载路径（token 不放进 URL）。
 */
export interface BuildArtifact {
  id: string
  name: string
  path: string
  size: number
  sha256: string
  createdAt: number
  downloadUrl: string
}

/** Blob 下载结果：文件名由产物名做安全化处理，供浏览器落盘。 */
export interface BuildArtifactDownload {
  blob: Blob
  filename: string
}

/**
 * 下载时使用的本地文件名：去掉路径分隔符与控制字符等文件系统不接受或可能
 * 造成歧义的字符，Unicode 双向/格式控制符（Cf，如 U+202E、U+2066–U+2069）
 * 也替换为 '_'，避免保存对话框里的文件名视觉重排；空名回退为 artifact，
 * 并限制长度。服务端 Content-Disposition 也做同样的 ASCII 安全化，但浏览器
 * 保存以这里的 download 属性为准。
 */
export function artifactDownloadFilename(name: string): string {
  const forbidden = '\\/:*?"<>|'
  let cleaned = ''
  for (const char of name) {
    const code = char.codePointAt(0) ?? 0
    const control = code < 0x20 || (code >= 0x7f && code <= 0x9f)
    // Cf covers the bidi overrides/isolates and other invisible format
    // characters; they are unsafe in a user-facing save name even though the
    // rest of the original (non-ASCII) name is kept.
    const format = /^\p{Cf}$/u.test(char)
    cleaned += forbidden.includes(char) || control || format ? '_' : char
  }
  cleaned = cleaned.trim()
  if (cleaned === '' || cleaned === '.' || cleaned === '..') return 'artifact'
  return cleaned.slice(0, 100)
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
  /** 构建产物列表（成功构建可见；不可见项目/租户 404）。 */
  artifacts: (id: string) =>
    apiRequest<{ items: BuildArtifact[] }>(`/builds/${encodeURIComponent(id)}/artifacts`),
  /** 读取已缓存的 AI 诊断；未生成过时为 404。 */
  diagnosis: (id: string) =>
    apiRequest<BuildDiagnosis>(`/builds/${encodeURIComponent(id)}/diagnosis`),
  /** 生成或刷新 AI 诊断；只能用于失败/取消/中断的构建。 */
  diagnose: (id: string, refresh = false) =>
    apiRequest<BuildDiagnosis>(`/builds/${encodeURIComponent(id)}/diagnosis`, {
      method: 'POST',
      body: JSON.stringify(refresh ? { refresh: true } : {}),
    }),
  /**
   * 带 Authorization 的产物下载：fetch 成 Blob 后再由浏览器保存，token 永不进入
   * URL（与审计 CSV 导出同一范式）。失败时仍归一为带中文文案的 ApiError。
   */
  downloadArtifact: async (buildId: string, artifact: BuildArtifact): Promise<BuildArtifactDownload> => {
    const { blob } = await apiBlobRequest(
      `/builds/${encodeURIComponent(buildId)}/artifacts/${encodeURIComponent(artifact.id)}`,
      { headers: { Accept: 'application/octet-stream' } },
    )
    return { blob, filename: artifactDownloadFilename(artifact.name) }
  },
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
