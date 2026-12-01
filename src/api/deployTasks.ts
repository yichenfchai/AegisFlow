/** Real deployment-task and approval APIs; project-scoped reads and writes. */
import { apiBlobRequest, apiRequest } from '@/stores/session'
import type { Page } from '@/api/account'
import { artifactDownloadFilename, type BuildArtifactDownload } from '@/api/builds'

export type DeploymentStatus =
  | 'queued'
  | 'awaiting_approval'
  | 'running'
  | 'succeeded'
  | 'failed'
  | 'cancelled'
  | 'interrupted'
  | 'rejected'

export type DeploymentEnvironment = 'development' | 'staging' | 'production'
export type ApprovalStatus = 'pending' | 'approved' | 'rejected' | 'expired'

/**
 * 部署关联的构建产物快照（批次 H4）。元数据在创建部署时从 build_artifacts
 * 复制到部署行，之后产物行被删除也不改写历史记录；此时 `id` 为空串，其余快照
 * 字段仍可读（详情页提示“历史产物记录已清理”，无法下载）。
 */
export interface DeploymentArtifact {
  /** 仍存在的产物行 id；产物行已清理时为空串 */
  id: string
  name: string
  path: string
  size: number
  sha256: string
}

export interface Deployment {
  id: string
  projectId: string
  targetId: string
  targetName: string
  targetEndpoint: string
  targetEnvironment: DeploymentEnvironment
  deploymentNumber: number
  status: DeploymentStatus
  version: string
  buildId: string
  rollbackOf: string
  approvalId: string
  /** Approved review snapshot when the deployment was gated on a review; empty otherwise. */
  reviewId: string
  triggeredBy: string
  detail: string
  createdAt: number
  startedAt: number
  finishedAt: number
  /** 关联的构建产物快照；未关联时为 null（字段始终存在）。 */
  artifact: DeploymentArtifact | null
  /** AI 风险评估；项目 aiMode=off 或评估失败时缺省。 */
  aiAssessment?: AIAssessment
}

/** AI 部署风险评估（只读建议；gate 模式会据此拒绝高风险部署）。 */
export interface AIAssessment {
  riskLevel: 'low' | 'medium' | 'high'
  reasons: string[]
  missingEvidence: string[]
  model?: string
  promptVersion?: string
  createdAt?: number
}

export interface DeploymentEvent {
  id: number
  deploymentId: string
  stream: 'system' | 'response'
  message: string
  createdAt: number
}

export interface Approval {
  id: string
  deploymentId: string
  projectId: string
  status: ApprovalStatus
  requestedBy: string
  decidedBy: string
  reason: string
  createdAt: number
  expiresAt: number
  decidedAt: number
}

/** The read-only subset of a deployment target the create form needs. */
export interface DeploymentTargetOption {
  id: string
  name: string
  environment: DeploymentEnvironment
  endpoint: string
}

export interface DeployInput {
  targetId: string
  version: string
  buildId?: string
  /**
   * 可选关联的构建产物 id（批次 H4）。必须是同项目成功构建收集到的产物；只传
   * 产物时后端会自动采用其所属构建作为部署的 buildId 快照。
   */
  artifactId?: string
  /** Optional unless the target environment is in AEGIS_DEPLOY_REQUIRE_REVIEW_ENVIRONMENTS. */
  reviewId?: string
}

/**
 * 下载部署关联的构建产物（批次 H4）：复用既有 build artifacts 下载接口
 * `GET /builds/{buildId}/artifacts/{artifactId}`，走带 Authorization 的
 * fetch→Blob（token 不进 URL）。无关联产物、产物行已清理（id 为空）或部署缺少
 * 构建快照时返回 null，由页面显示不可下载的原因。
 */
export async function downloadDeploymentArtifact(
  deployment: Pick<Deployment, 'buildId' | 'artifact'>,
): Promise<BuildArtifactDownload | null> {
  const artifact = deployment.artifact
  if (!artifact || artifact.id === '' || deployment.buildId === '') return null
  const { blob } = await apiBlobRequest(
    `/builds/${encodeURIComponent(deployment.buildId)}/artifacts/${encodeURIComponent(artifact.id)}`,
    { headers: { Accept: 'application/octet-stream' } },
  )
  return { blob, filename: artifactDownloadFilename(artifact.name) }
}

/**
 * Deployment tasks. `list` is the admin-wide page; `projectId` and `status` are
 * optional AND-combined filters, and paging stays server-side.
 */
export const deployTasksAPI = {
  list: ({
    projectId,
    status,
    limit = 20,
    offset = 0,
  }: {
    projectId?: string
    status?: DeploymentStatus
    limit?: number
    offset?: number
  } = {}) => {
    const params = new URLSearchParams({ limit: String(limit), offset: String(offset) })
    if (projectId) params.set('projectId', projectId)
    if (status) params.set('status', status)
    return apiRequest<Page<Deployment>>(`/deployments?${params.toString()}`)
  },
  deployment: (id: string) =>
    apiRequest<Deployment>(`/deployments/${encodeURIComponent(id)}`),
  create: (projectId: string, input: DeployInput) =>
    apiRequest<Deployment>(`/projects/${encodeURIComponent(projectId)}/deployments`, {
      method: 'POST',
      body: JSON.stringify(input),
    }),
  cancel: (id: string) =>
    apiRequest<Deployment>(`/deployments/${encodeURIComponent(id)}/cancel`, {
      method: 'POST',
      body: '{}',
    }),
  /** `reviewId` follows the same optional review gate as a fresh deployment. */
  rollback: (id: string, reviewId?: string) =>
    apiRequest<Deployment>(`/deployments/${encodeURIComponent(id)}/rollback`, {
      method: 'POST',
      body: JSON.stringify(reviewId ? { reviewId } : {}),
    }),
  /** `after` is the exclusive event id cursor (same semantics as build logs). */
  events: (id: string, after = 0, limit = 200) =>
    apiRequest<{ items: DeploymentEvent[] }>(
      `/deployments/${encodeURIComponent(id)}/events?after=${after}&limit=${limit}`,
    ),
}

export const approvalsAPI = {
  approvals: (limit = 20, offset = 0, status?: ApprovalStatus) =>
    apiRequest<Page<Approval>>(
      `/approvals?limit=${limit}&offset=${offset}${status ? `&status=${encodeURIComponent(status)}` : ''}`,
    ),
  approve: (id: string) =>
    apiRequest<Approval>(`/approvals/${encodeURIComponent(id)}/approve`, {
      method: 'POST',
      body: '{}',
    }),
  reject: (id: string, reason?: string) =>
    apiRequest<Approval>(`/approvals/${encodeURIComponent(id)}/reject`, {
      method: 'POST',
      body: JSON.stringify(reason ? { reason } : {}),
    }),
}

/**
 * Active targets the deploy form can use. Every authenticated role may read
 * this read-only projection; the full target registry stays admin-only.
 */
export function listTargets() {
  return apiRequest<{ items: DeploymentTargetOption[] }>('/deployment-targets/options')
}

export const DEPLOY_ENVIRONMENT_TEXT: Record<DeploymentEnvironment, string> = {
  development: '开发',
  staging: '预发布',
  production: '生产',
}

export const DEPLOY_ENVIRONMENT_TONE: Record<DeploymentEnvironment, 'success' | 'warning' | 'neutral'> = {
  development: 'neutral',
  staging: 'warning',
  production: 'success',
}

export const DEPLOYMENT_STATUS_TEXT: Record<DeploymentStatus, string> = {
  queued: '排队中',
  awaiting_approval: '等待审批',
  running: '运行中',
  succeeded: '成功',
  failed: '失败',
  cancelled: '已取消',
  interrupted: '已中断',
  rejected: '已拒绝',
}

export const DEPLOYMENT_STATUS_TONE: Record<
  DeploymentStatus,
  'success' | 'error' | 'running' | 'pending' | 'warning'
> = {
  queued: 'pending',
  awaiting_approval: 'warning',
  running: 'running',
  succeeded: 'success',
  failed: 'error',
  cancelled: 'pending',
  interrupted: 'pending',
  rejected: 'error',
}

export const APPROVAL_STATUS_TEXT: Record<ApprovalStatus, string> = {
  pending: '待审批',
  approved: '已批准',
  rejected: '已拒绝',
  expired: '已过期',
}

export const APPROVAL_STATUS_TONE: Record<ApprovalStatus, 'success' | 'error' | 'warning' | 'pending'> = {
  pending: 'warning',
  approved: 'success',
  rejected: 'error',
  expired: 'pending',
}

const TERMINAL_DEPLOYMENT_STATUSES: DeploymentStatus[] = [
  'succeeded',
  'failed',
  'cancelled',
  'interrupted',
  'rejected',
]

export function isDeploymentTerminal(status: DeploymentStatus): boolean {
  return TERMINAL_DEPLOYMENT_STATUSES.includes(status)
}
