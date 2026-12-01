import { useEffect, useRef, useState } from 'react'
import { Link, useLocation, useNavigate, useParams } from 'react-router'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, ConfirmDialog, PageHeader } from '@/components/ui/DataTable'
import { StatusBadge } from '@/components/ui/Badge'
import {
  deployTasksAPI,
  downloadDeploymentArtifact,
  isDeploymentTerminal,
  DEPLOY_ENVIRONMENT_TEXT,
  DEPLOY_ENVIRONMENT_TONE,
  DEPLOYMENT_STATUS_TEXT,
  DEPLOYMENT_STATUS_TONE,
  type Deployment,
  type DeploymentEvent,
  type DeploymentStatus,
} from '@/api/deployTasks'
import { artifactShortSha, artifactSizeText } from '@/features/builds/buildArtifacts'
import { downloadBlob } from '@/api/audit'
import { artifactDownloadHint } from './deployArtifact'
import { projectsAPI } from '@/api/projects'
import { ApiError } from '@/api/http'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { useSession } from '@/stores/session'

const CANCELABLE: DeploymentStatus[] = ['queued', 'awaiting_approval', 'running']
const ROLLBACKABLE: DeploymentStatus[] = ['succeeded', 'failed']
/** 终态后继续轮询一小段时间，等后端把最后一批事件 flush 落库。 */
const EVENT_TAIL_GRACE_MS = 4000
const EVENT_POLL_MS = 1500

function deployError(cause: unknown, action: string): string {
  if (cause instanceof ApiError) {
    if (cause.status === 400) return `无法${action}：没有更早的成功版本可回滚，或目标已禁用`
    if (cause.status === 403) return '当前角色没有该操作权限'
    if (cause.status === 404) return '部署不存在或已被删除'
    if (cause.status === 409) return `无法${action}：部署当前状态不允许该操作`
  }
  return errorText(cause, `${action}失败，请稍后重试`)
}

interface EventState {
  deploymentId: string
  lines: DeploymentEvent[]
  error: string
}

/** 事件轮询：按事件 id 游标累积，终态后多读一个宽限期再停止。 */
function useDeploymentEvents(
  deploymentId: string,
  terminal: boolean,
  enabled: boolean,
): { lines: DeploymentEvent[]; error: string } {
  const [state, setState] = useState<EventState>({ deploymentId, lines: [], error: '' })
  const cursor = useRef(0)
  const terminalRef = useRef(terminal)

  useEffect(() => {
    terminalRef.current = terminal
  }, [terminal])

  useEffect(() => {
    if (!enabled) return
    let cancelled = false
    let timer: ReturnType<typeof setTimeout> | undefined
    let tailDeadline = 0
    cursor.current = 0

    const poll = async () => {
      try {
        const page = await deployTasksAPI.events(deploymentId, cursor.current)
        if (cancelled) return
        if (page.items.length > 0) cursor.current = page.items[page.items.length - 1].id
        setState((prev) => ({
          deploymentId,
          lines: [...(prev.deploymentId === deploymentId ? prev.lines : []), ...page.items],
          error: '',
        }))
      } catch (cause) {
        if (cancelled) return
        setState((prev) => ({
          deploymentId,
          lines: prev.deploymentId === deploymentId ? prev.lines : [],
          error: errorText(cause, '事件加载失败'),
        }))
      }
      if (cancelled) return
      if (terminalRef.current) {
        if (tailDeadline === 0) tailDeadline = Date.now() + EVENT_TAIL_GRACE_MS
        if (Date.now() >= tailDeadline) return
      } else {
        tailDeadline = 0
      }
      timer = setTimeout(poll, EVENT_POLL_MS)
    }

    void poll()
    return () => {
      cancelled = true
      if (timer) clearTimeout(timer)
    }
  }, [deploymentId, enabled])

  return state.deploymentId === deploymentId
    ? { lines: state.lines, error: state.error }
    : { lines: [], error: '' }
}

/** 部署产物下载失败的中文映射：404 表示文件已被清理，不渲染后端英文 message。 */
function deploymentArtifactError(cause: unknown): string {
  if (cause instanceof ApiError) {
    if (cause.status === 404) return '产物文件或记录已被清理，无法下载。'
    if (cause.status === 403) return '当前账号没有下载该产物的权限。'
    if (cause.status === 401) return '登录状态已失效，请重新登录后重试。'
  }
  return errorText(cause, '下载产物失败，请稍后重试')
}

/**
 * 部署产物卡片（批次 H4）：展示创建部署时的产物快照（名称、路径、大小、
 * sha256 前 12 位）与下载按钮。下载复用既有 build artifacts 下载接口
 * `GET /builds/{deployment.buildId}/artifacts/{artifact.id}`，走带 Bearer 的
 * fetch→Blob（token 不进 URL）。产物行已被清理（快照 id 为空）或部署缺少构建
 * 快照时按钮禁用并说明原因，历史记录仍可读。
 */
function DeploymentArtifactCard({ deployment }: { deployment: Deployment }) {
  const artifact = deployment.artifact
  const [downloading, setDownloading] = useState(false)
  const [downloadError, setDownloadError] = useState('')
  if (!artifact) return null
  const hint = artifactDownloadHint(deployment)

  const download = async () => {
    if (downloading) return
    setDownloadError('')
    setDownloading(true)
    try {
      const result = await downloadDeploymentArtifact(deployment)
      if (!result) {
        setDownloadError('产物记录已清理或缺少构建记录，无法下载。')
        return
      }
      downloadBlob(result.blob, result.filename)
    } catch (cause) {
      setDownloadError(deploymentArtifactError(cause))
    } finally {
      setDownloading(false)
    }
  }

  return (
    <section
      aria-labelledby="deployment-artifacts-heading"
      data-testid="deployment-artifact"
      className="mb-space-lg rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
    >
      <div className="mb-space-md flex flex-wrap items-center justify-between gap-space-md">
        <h2 id="deployment-artifacts-heading" className="text-title-md font-semibold">
          部署产物
        </h2>
        <span className="text-body-sm text-outline">创建部署时记录的构建产物快照</span>
      </div>
      <div className="flex flex-wrap items-center justify-between gap-space-md rounded border border-surface-container-highest bg-surface-container-low px-space-lg py-space-md">
        <div className="min-w-0 space-y-space-xs">
          <div className="flex flex-wrap items-center gap-space-md">
            <span data-testid="deployment-artifact-name" className="break-all font-mono text-body-sm text-on-surface">
              {artifact.name}
            </span>
            <span data-testid="deployment-artifact-size" className="text-label-sm text-outline">
              {artifactSizeText(artifact.size)}
            </span>
            <span
              data-testid="deployment-artifact-sha"
              className="font-mono text-label-sm text-outline"
              title={`sha256: ${artifact.sha256}`}
            >
              sha256 {artifactShortSha(artifact.sha256)}
            </span>
          </div>
          <p className="break-all font-mono text-label-sm text-outline" title={artifact.path}>
            {artifact.path || '历史产物记录已清理'}
          </p>
        </div>
        <Button
          type="button"
          variant="secondary"
          size="sm"
          ariaLabel={`下载部署产物 ${artifact.name}`}
          disabled={downloading || hint !== ''}
          onClick={() => void download()}
        >
          {downloading ? '下载中...' : '下载产物'}
        </Button>
      </div>
      {hint && (
        <p role="status" className="mt-space-md text-body-sm text-on-surface-variant">
          {hint}
        </p>
      )}
      {downloadError && (
        <p role="alert" className="mt-space-md text-body-sm text-error">
          {downloadError}
        </p>
      )}
    </section>
  )
}

const AI_RISK_TEXT: Record<'low' | 'medium' | 'high', string> = {
  low: '低',
  medium: '中',
  high: '高',
}

/**
 * AI 风险评估卡片：只展示项目 aiMode=advisory 或 gate 时模型给出的结论，
 * 不提供任何“放行/拒绝”操作；gate 的拒绝发生在创建部署时，由表单错误提示。
 */
function DeploymentAIAssessmentCard({ deployment }: { deployment: Deployment }) {
  const assessment = deployment.aiAssessment
  if (!assessment) return null
  return (
    <section
      aria-labelledby="deployment-ai-heading"
      data-testid="deployment-ai-assessment"
      className="mb-space-lg rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
    >
      <div className="mb-space-md flex flex-wrap items-center justify-between gap-space-md">
        <div className="flex items-center gap-space-sm">
          <h2 id="deployment-ai-heading" className="text-title-md font-semibold">
            AI 风险评估
          </h2>
          <span className="rounded-full bg-surface-container-highest px-space-sm py-0.5 text-label-sm text-outline">
            仅供参考
          </span>
        </div>
        <span
          data-testid="deployment-ai-risk"
          className={`rounded-full px-space-md py-0.5 text-label-md font-semibold ${
            assessment.riskLevel === 'high'
              ? 'bg-error/10 text-error'
              : assessment.riskLevel === 'medium'
                ? 'bg-warning/10 text-warning'
                : 'bg-success/10 text-success'
          }`}
        >
          风险 {AI_RISK_TEXT[assessment.riskLevel]}
        </span>
      </div>
      {assessment.reasons.length > 0 && (
        <div className="mb-space-md">
          <p className="mb-space-xs text-label-sm text-outline">理由</p>
          <ul className="list-disc space-y-1 pl-space-lg text-body-sm text-on-surface">
            {assessment.reasons.map((reason) => (
              <li key={reason}>{reason}</li>
            ))}
          </ul>
        </div>
      )}
      {assessment.missingEvidence.length > 0 && (
        <div className="mb-space-md">
          <p className="mb-space-xs text-label-sm text-outline">缺失证据</p>
          <ul className="list-disc space-y-1 pl-space-lg text-body-sm text-on-surface-variant">
            {assessment.missingEvidence.map((item) => (
              <li key={item}>{item}</li>
            ))}
          </ul>
        </div>
      )}
      {assessment.model && (
        <p className="text-label-sm text-outline">
          模型 {assessment.model}
          {assessment.createdAt ? ` · ${fmtRel(assessment.createdAt * 1000)}` : ''}
        </p>
      )}
    </section>
  )
}

/** 部署详情（真实接口）：状态、审批、事件与取消/回滚。 */
export function DeploymentDetailPage() {
  const { user } = useSession()
  const isAdmin = user?.role === 'admin'
  const canWrite = isAdmin || user?.role === 'member'
  const { id = '' } = useParams<{ id: string }>()
  const location = useLocation()
  const nav = useNavigate()
  const queryClient = useQueryClient()
  const [notice, setNotice] = useState((location.state as { notice?: string } | null)?.notice ?? '')
  const [actionError, setActionError] = useState('')
  const [busy, setBusy] = useState(false)
  const [confirmCancel, setConfirmCancel] = useState(false)
  const [confirmRollback, setConfirmRollback] = useState(false)

  const { data: deployment, isLoading, error } = useQuery({
    queryKey: ['deployment', id],
    queryFn: () => deployTasksAPI.deployment(id),
    enabled: id !== '',
    retry: false,
    refetchInterval: (query) => {
      const status = query.state.data?.status
      return status && !isDeploymentTerminal(status) ? EVENT_POLL_MS : false
    },
  })

  const projectsQuery = useQuery({
    queryKey: ['projects'],
    queryFn: () => projectsAPI.projects(100, 0),
    staleTime: 60_000,
  })
  const rollbackOf = deployment?.rollbackOf ?? ''
  const { data: rollbackSource } = useQuery({
    queryKey: ['deployment', rollbackOf],
    queryFn: () => deployTasksAPI.deployment(rollbackOf),
    enabled: rollbackOf !== '',
    retry: false,
    staleTime: 60_000,
  })

  const terminal = deployment ? isDeploymentTerminal(deployment.status) : false
  const events = useDeploymentEvents(id, terminal, Boolean(deployment))
  const endRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    endRef.current?.scrollIntoView({ block: 'nearest' })
  }, [events.lines.length])

  const projectName = projectsQuery.data?.items.find((p) => p.id === deployment?.projectId)?.name

  const cancel = async () => {
    if (!deployment) return
    setActionError('')
    setBusy(true)
    try {
      await deployTasksAPI.cancel(deployment.id)
      setConfirmCancel(false)
      setNotice('已取消该部署')
      await queryClient.invalidateQueries({ queryKey: ['deployment'] })
      await queryClient.invalidateQueries({ queryKey: ['deployments'] })
    } catch (cause) {
      setActionError(deployError(cause, '取消'))
    } finally {
      setBusy(false)
    }
  }

  const rollback = async () => {
    if (!deployment) return
    setActionError('')
    setBusy(true)
    try {
      const next = await deployTasksAPI.rollback(deployment.id)
      setConfirmRollback(false)
      await queryClient.invalidateQueries({ queryKey: ['deployments'] })
      nav(`/deploys/${next.id}`)
    } catch (cause) {
      setActionError(deployError(cause, '回滚'))
    } finally {
      setBusy(false)
    }
  }

  if (error && !deployment) {
    const status = error instanceof ApiError ? error.status : 0
    return (
      <>
        <PageHeader title="部署详情" />
        <p role="alert" className="text-body-md text-error py-space-lg">
          {status === 404 ? '未找到该部署' : deployError(error, '读取')}
        </p>
        <Link to="/deploys" className="text-body-md text-primary hover:underline">
          返回部署记录
        </Link>
      </>
    )
  }
  if (isLoading || !deployment) {
    return (
      <>
        <PageHeader title="部署详情" subtitle="加载中..." />
        <p className="text-body-md text-outline py-space-lg">加载中...</p>
      </>
    )
  }

  const canCancel = CANCELABLE.includes(deployment.status)
  const canRollback = ROLLBACKABLE.includes(deployment.status)

  return (
    <>
      <PageHeader
        title={`部署 #${deployment.deploymentNumber}`}
        subtitle={`${projectName ?? deployment.projectId.slice(0, 8)} · ${deployment.version} · ${DEPLOY_ENVIRONMENT_TEXT[deployment.targetEnvironment]}`}
        actions={
          <>
            <StatusBadge tone={DEPLOYMENT_STATUS_TONE[deployment.status]}>
              {DEPLOYMENT_STATUS_TEXT[deployment.status]}
            </StatusBadge>
            {deployment.approvalId && isAdmin && (
              <Link to="/approvals" className="text-body-md text-primary hover:underline">
                查看审批
              </Link>
            )}
            {canCancel && canWrite && (
              <Button variant="danger" icon="stop_circle" disabled={busy} onClick={() => setConfirmCancel(true)}>
                取消部署
              </Button>
            )}
            {canRollback && canWrite && (
              <Button icon="restart_alt" disabled={busy} onClick={() => setConfirmRollback(true)}>
                回滚
              </Button>
            )}
          </>
        }
      />
      {actionError && (
        <p role="alert" className="mb-space-md text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
          {actionError}
        </p>
      )}
      {notice && (
        <p role="status" className="mb-space-md text-body-sm text-success bg-success/10 rounded px-space-lg py-space-md">
          {notice}
        </p>
      )}

      <div className="grid grid-cols-[340px_1fr] gap-gutter">
        <aside className="bg-surface-container rounded-lg border border-surface-container-highest p-space-xl space-y-space-lg self-start">
          <MetaRow label="项目">
            <span title={deployment.projectId}>{projectName ?? deployment.projectId.slice(0, 8)}</span>
          </MetaRow>
          <MetaRow label="目标">
            <span className="font-mono break-all" title={deployment.targetEndpoint}>
              {deployment.targetName}
            </span>
          </MetaRow>
          <MetaRow label="环境">
            <StatusBadge tone={DEPLOY_ENVIRONMENT_TONE[deployment.targetEnvironment]} dot={false}>
              {DEPLOY_ENVIRONMENT_TEXT[deployment.targetEnvironment]}
            </StatusBadge>
          </MetaRow>
          <MetaRow label="版本">
            <span className="font-mono">{deployment.version}</span>
          </MetaRow>
          <MetaRow label="触发人">
            <span className="font-mono" title={deployment.triggeredBy}>
              {deployment.triggeredBy.slice(0, 8)}
            </span>
          </MetaRow>
          {deployment.approvalId && (
            <MetaRow label="审批 ID">
              <span className="font-mono" title={deployment.approvalId}>
                {deployment.approvalId.slice(0, 8)}
              </span>
            </MetaRow>
          )}
          {deployment.reviewId && (
            <MetaRow label="审查">
              <Link to={`/reviews/${deployment.reviewId}`} className="text-primary hover:underline">
                查看关联审查
              </Link>
            </MetaRow>
          )}
          {deployment.rollbackOf && (
            <MetaRow label="回滚自">
              <Link to={`/deploys/${deployment.rollbackOf}`} className="text-primary hover:underline">
                回滚自 #{rollbackSource?.deploymentNumber ?? deployment.rollbackOf.slice(0, 8)}
              </Link>
            </MetaRow>
          )}
          {deployment.buildId && (
            <MetaRow label="构建">
              <span className="font-mono" title={deployment.buildId}>
                {deployment.buildId.slice(0, 8)}
              </span>
            </MetaRow>
          )}
          <MetaRow label="创建时间">{fmtRel(deployment.createdAt * 1000)}</MetaRow>
          <MetaRow label="开始时间">{deployment.startedAt ? fmtRel(deployment.startedAt * 1000) : '—'}</MetaRow>
          <MetaRow label="结束时间">{deployment.finishedAt ? fmtRel(deployment.finishedAt * 1000) : '—'}</MetaRow>
          {deployment.detail && (
            <MetaRow label="详情">
              <span className="break-all">{deployment.detail}</span>
            </MetaRow>
          )}
          <p className="text-label-sm text-outline pt-space-md border-t border-surface-container-highest">
            目标是创建部署时的快照；之后修改目标不影响本次记录。
          </p>
        </aside>

        <div className="min-w-0 space-y-space-lg">
          <DeploymentArtifactCard deployment={deployment} />
          <DeploymentAIAssessmentCard deployment={deployment} />
          <section className="bg-surface-container rounded-lg border border-surface-container-highest p-space-xl self-start">
            <div className="flex items-center justify-between mb-space-md">
              <h2 className="text-headline-md font-semibold">事件</h2>
              <span className="text-label-sm text-outline">
                {terminal ? '部署已结束' : '每 1.5 秒轮询'}
              </span>
            </div>
            <div className="bg-surface-container-lowest border border-surface-container-highest rounded max-h-[460px] overflow-y-auto p-space-lg font-mono text-body-sm">
              {events.lines.length === 0 && !events.error ? (
                <p className="text-outline">等待事件...</p>
              ) : (
                events.lines.map((line) => (
                  <div key={line.id} className="whitespace-pre-wrap break-all leading-relaxed">
                    <span className="text-outline">[{line.stream}]</span>{' '}
                    <span className={line.stream === 'system' ? 'text-on-surface-variant' : 'text-on-surface'}>
                      {line.message}
                    </span>
                  </div>
                ))
              )}
              <div ref={endRef} />
            </div>
            {events.error && (
              <p role="alert" className="mt-space-md text-body-sm text-error">
                {events.error}
              </p>
            )}
          </section>
        </div>
      </div>

      <ConfirmDialog
        open={confirmCancel}
        title={`取消部署 #${deployment.deploymentNumber}`}
        danger
        confirmText="确认取消"
        onConfirm={() => void cancel()}
        onCancel={() => setConfirmCancel(false)}
      >
        取消后无法恢复；若部署正在等待审批，对应审批会同时关闭。
      </ConfirmDialog>
      <ConfirmDialog
        open={confirmRollback}
        title={`回滚部署 #${deployment.deploymentNumber}`}
        confirmText="确认回滚"
        onConfirm={() => void rollback()}
        onCancel={() => setConfirmRollback(false)}
      >
        回滚会创建一个新的部署，使用同一项目与目标上更早的最近成功版本；原部署记录保持不变。
      </ConfirmDialog>
    </>
  )
}

function MetaRow({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex items-start justify-between gap-space-lg text-body-sm">
      <span className="text-outline shrink-0">{label}</span>
      <span className="text-on-surface text-right min-w-0">{children}</span>
    </div>
  )
}
