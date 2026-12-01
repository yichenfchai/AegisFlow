import { useEffect, useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useParams } from 'react-router'
import { Button, PageHeader } from '@/components/ui/DataTable'
import { StatusBadge } from '@/components/ui/Badge'
import { LogViewer } from '@/components/domain/LogViewer'
import { BuildDiagnosisPanel } from './BuildDiagnosisPanel'
import {
  buildsAPI,
  BUILD_STATUS_TEXT,
  BUILD_STATUS_TONE,
  BUILD_STAGE_STATUS_TEXT,
  BUILD_STAGE_STATUS_TONE,
  type Build,
  type BuildArtifact,
  type BuildStage,
  type BuildStatus,
  type LogEvent,
} from '@/api/builds'
import { streamBuildEvents } from '@/api/buildStream'
import { downloadBlob } from '@/api/audit'
import { projectsAPI } from '@/api/projects'
import { ApiError } from '@/api/http'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import {
  artifactEmptyText,
  artifactPathLabel,
  artifactShortSha,
  artifactSizeText,
} from './buildArtifacts'
import { useSession } from '@/stores/session'
import type { LogLine } from '@/api/types'

const TERMINAL_STATUSES: BuildStatus[] = ['succeeded', 'failed', 'cancelled', 'interrupted']
/** 未结束的构建（排队/运行）用短周期刷新；终态停止。 */
const STATUS_POLL_MS = 1500
const LOG_POLL_MS = 1000
/**
 * 终态先落库、最后一批日志随后 flush（后端用独立的 5s 背景上下文），
 * 所以状态结束后仍以固定上限继续读一段日志，避免丢掉收尾行。
 */
const LOG_TAIL_GRACE_MS = 6000

const isTerminal = (status: BuildStatus) => TERMINAL_STATUSES.includes(status)

/**
 * 阶段耗时：未开始显示 —，运行中显示「进行中」，已结束按秒展示（与构建时间戳
 * 一致，数据库只存 Unix 秒，所以亚秒阶段会显示 0s）。
 */
function stageDuration(stage: BuildStage): string {
  if (stage.startedAt === undefined) return '—'
  if (stage.finishedAt === undefined) return '进行中'
  return `${Math.max(0, stage.finishedAt - stage.startedAt)}s`
}

/**
 * 构建阶段时间线（批次 H2）：按 position 展示名称、状态徽章、耗时、退出码与
 * 命令快照；运行中的阶段高亮。构建详情随既有轮询/SSE 状态帧刷新，阶段状态因此
 * 自动更新。没有阶段快照的旧构建（schema v22 之前）不渲染该区块。
 */
function BuildStagesTimeline({ stages }: { stages: BuildStage[] }) {
  return (
    <section
      aria-labelledby="build-stages-heading"
      className="mb-space-lg rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
    >
      <div className="mb-space-md flex items-center justify-between gap-space-md">
        <h2 id="build-stages-heading" className="text-title-md font-semibold">
          构建阶段
        </h2>
        <span className="text-body-sm text-outline">共 {stages.length} 个，按顺序执行</span>
      </div>
      <ol className="space-y-space-sm">
        {stages.map((stage) => (
          <li
            key={stage.position}
            data-testid="build-stage"
            className={`rounded-lg border px-space-lg py-space-md ${
              stage.status === 'running'
                ? 'border-brand/60 bg-brand/10'
                : 'border-surface-container-highest bg-surface-container-low'
            }`}
          >
            <div className="flex flex-wrap items-center justify-between gap-space-sm">
              <div className="flex items-center gap-space-md">
                <span className="font-mono text-label-sm text-outline">{stage.position + 1}</span>
                <span className="text-body-sm font-medium text-on-surface">{stage.name}</span>
                <span data-testid="stage-status" className="inline-flex">
                  <StatusBadge tone={BUILD_STAGE_STATUS_TONE[stage.status]}>
                    {BUILD_STAGE_STATUS_TEXT[stage.status]}
                  </StatusBadge>
                </span>
              </div>
              <div className="flex items-center gap-space-lg text-body-sm text-on-surface-variant">
                <span data-testid="stage-duration">耗时 {stageDuration(stage)}</span>
                {stage.exitCode !== undefined && <span data-testid="stage-exit-code">退出码 {stage.exitCode}</span>}
                {stage.startedAt !== undefined && (
                  <span className="text-outline">开始 {fmtRel(stage.startedAt * 1000)}</span>
                )}
              </div>
            </div>
            <p className="mt-space-sm whitespace-pre-wrap break-all font-mono text-label-sm text-outline">
              {stage.command}
            </p>
          </li>
        ))}
      </ol>
    </section>
  )
}

/** 产物下载失败的中文映射：404 表示文件已被清理，不渲染后端英文 message。 */
function artifactError(cause: unknown): string {
  if (cause instanceof ApiError) {
    if (cause.status === 404) return '产物不存在或已被清理，无法下载。'
    if (cause.status === 403) return '当前账号没有下载该产物的权限。'
    if (cause.status === 401) return '登录状态已失效，请重新登录后重试。'
  }
  return errorText(cause, '下载产物失败，请稍后重试')
}

/**
 * 构建产物区块（批次 H3）：成功构建的产物列表（名称、短路径、人性化大小、
 * sha256 前 12 位），点击下载走带 Bearer 的 fetch→Blob（token 不进 URL）。
 * 空态区分「项目配置了产物路径但未匹配」与「本次构建没有产物」。数据随构建详情
 * 的状态帧刷新：构建变 succeeded 后查询才启用，产物行在 succeeded 之前写入，
 * 因此不会出现“成功后短暂无产物”的空窗。
 */
function BuildArtifacts({
  build,
  items,
  loading,
  loadError,
  configuredPaths,
}: {
  build: Build
  items: BuildArtifact[]
  loading: boolean
  loadError: unknown
  configuredPaths: number
}) {
  const [downloadingID, setDownloadingID] = useState('')
  const [downloadError, setDownloadError] = useState('')

  const download = async (artifact: BuildArtifact) => {
    if (downloadingID !== '') return
    setDownloadError('')
    setDownloadingID(artifact.id)
    try {
      const { blob, filename } = await buildsAPI.downloadArtifact(build.id, artifact)
      downloadBlob(blob, filename)
    } catch (cause) {
      setDownloadError(artifactError(cause))
    } finally {
      setDownloadingID('')
    }
  }

  return (
    <section
      aria-labelledby="build-artifacts-heading"
      className="mb-space-lg rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
    >
      <div className="mb-space-md flex flex-wrap items-center justify-between gap-space-md">
        <h2 id="build-artifacts-heading" className="text-title-md font-semibold">
          构建产物
        </h2>
        <span className="text-body-sm text-outline">
          {items.length > 0 ? `共 ${items.length} 个文件` : '构建成功后复制到服务端产物存储'}
        </span>
      </div>
      {loading && <p className="text-body-sm text-outline">正在加载构建产物...</p>}
      {!loading && loadError != null && (
        <p role="alert" className="text-body-sm text-error">
          {errorText(loadError, '加载构建产物失败，请刷新页面重试')}
        </p>
      )}
      {!loading && loadError == null && items.length === 0 && (
        <p
          role="status"
          data-testid="artifacts-empty"
          className="text-body-sm text-on-surface-variant bg-surface-container-low rounded px-space-lg py-space-md"
        >
          {artifactEmptyText(build.status, configuredPaths)}
        </p>
      )}
      {!loading && loadError == null && items.length > 0 && (
        <ul className="space-y-space-sm">
          {items.map((artifact) => {
            const pathLabel = artifactPathLabel(artifact)
            return (
              <li
                key={artifact.id}
                data-testid="artifact-row"
                className="flex flex-wrap items-center justify-between gap-space-md rounded border border-surface-container-highest bg-surface-container-low px-space-lg py-space-md"
              >
                <div className="min-w-0 space-y-space-xs">
                  <div className="flex flex-wrap items-center gap-space-md">
                    <span data-testid="artifact-name" className="break-all font-mono text-body-sm text-on-surface">
                      {artifact.name}
                    </span>
                    <span data-testid="artifact-size" className="text-label-sm text-outline">
                      {artifactSizeText(artifact.size)}
                    </span>
                    <span
                      className="font-mono text-label-sm text-outline"
                      title={`sha256: ${artifact.sha256}`}
                    >
                      sha256 {artifactShortSha(artifact.sha256)}
                    </span>
                  </div>
                  <p className="break-all font-mono text-label-sm text-outline" title={artifact.path}>
                    {pathLabel ? `${pathLabel}/` : artifact.path}
                  </p>
                </div>
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  ariaLabel={`下载产物 ${artifact.name}`}
                  disabled={downloadingID !== ''}
                  onClick={() => void download(artifact)}
                >
                  {downloadingID === artifact.id ? '下载中...' : '下载'}
                </Button>
              </li>
            )
          })}
        </ul>
      )}
      {downloadError && (
        <p role="alert" className="mt-space-md text-body-sm text-error">
          {downloadError}
        </p>
      )}
    </section>
  )
}

function opError(cause: unknown, conflict = '构建状态不允许该操作'): string {
  if (cause instanceof ApiError) {
    if (cause.status === 409) return conflict
    if (cause.status === 403) return '当前角色没有该操作权限'
    if (cause.status === 404) return '构建不存在或已被清理'
  }
  return errorText(cause, '操作失败，请稍后重试')
}

const emptyLogs: LogLine[] = []

interface LogState {
  buildID: string
  lines: LogLine[]
  error: string
}

/**
 * 轮询回退：按游标累积构建日志（after 取上一条事件 id，只追加新事件）。
 * SSE 建立失败时才启动；终态后继续读满宽限期，避免丢掉最后一批 flush。
 */
function usePollingLogs(buildID: string, terminal: boolean, enabled: boolean) {
  const [state, setState] = useState<LogState>({ buildID, lines: emptyLogs, error: '' })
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
        const page = await buildsAPI.logs(buildID, cursor.current)
        if (cancelled) return
        if (page.items.length > 0) cursor.current = page.items[page.items.length - 1].id
        setState((prev) => {
          // 切换构建时直接以空列表重建，不依赖 effect 里的同步重置。
          const lines = prev.buildID === buildID ? prev.lines : emptyLogs
          const added = page.items.map((event, index) => ({
            seq: lines.length + index + 1,
            stream: event.stream,
            content: event.message,
            ts: event.createdAt,
          }))
          return { buildID, lines: [...lines, ...added], error: '' }
        })
      } catch (cause) {
        if (cancelled) return
        setState((prev) => ({
          buildID,
          lines: prev.buildID === buildID ? prev.lines : emptyLogs,
          error: errorText(cause, '日志加载失败'),
        }))
      }
      if (cancelled) return
      if (!terminalRef.current) {
        tailDeadline = 0
      } else {
        if (tailDeadline === 0) tailDeadline = Date.now() + LOG_TAIL_GRACE_MS
        if (Date.now() >= tailDeadline) return
      }
      timer = setTimeout(poll, LOG_POLL_MS)
    }

    void poll()
    return () => {
      cancelled = true
      if (timer) clearTimeout(timer)
    }
  }, [buildID, enabled])

  return state.buildID === buildID
    ? { lines: state.lines, error: state.error }
    : { lines: emptyLogs, error: '' }
}

type LogMode = 'connecting' | 'streaming' | 'polling' | 'done'

interface StreamState extends LogState {
  mode: LogMode
}

/**
 * SSE 优先：日志与状态通过 /builds/:id/events 推送（fetch 流式读取，因为
 * EventSource 不能带 Bearer）。首帧 8s / 空闲 30s 超时由 buildStream 中止
 * 连接；这里按既有逻辑重试一次后回退到轮询。连接失败重试期间保持可取消，
 * 服务端到达连接寿命上限时按游标续传，构建终态后停止。
 */
function useBuildStream(buildID: string, onBuild: (build: Build) => void) {
  const [state, setState] = useState<StreamState>({ buildID, lines: emptyLogs, error: '', mode: 'connecting' })
  const cursor = useRef(0)
  const onBuildRef = useRef(onBuild)

  useEffect(() => {
    onBuildRef.current = onBuild
  }, [onBuild])

  useEffect(() => {
    const abort = new AbortController()
    let disposed = false
    let attempts = 0
    let retryTimer: ReturnType<typeof setTimeout> | undefined
    let wakeRetry: (() => void) | undefined
    cursor.current = 0

    /** 可被卸载打断的重试等待：清理时同时清定时器并唤醒等待者退出循环。 */
    const waitBeforeRetry = (ms: number) =>
      new Promise<void>((resolve) => {
        wakeRetry = resolve
        retryTimer = setTimeout(() => {
          retryTimer = undefined
          wakeRetry = undefined
          resolve()
        }, ms)
      })

    const append = (events: LogEvent[]) => {
      setState((prev) => {
        const lines = prev.buildID === buildID ? prev.lines : emptyLogs
        const added = events.map((event, index) => ({
          seq: lines.length + index + 1,
          stream: event.stream,
          content: event.message,
          ts: event.createdAt,
        }))
        return { buildID, lines: [...lines, ...added], error: '', mode: 'streaming' }
      })
    }

    const run = async () => {
      while (!disposed) {
        try {
          const end = await streamBuildEvents(buildID, cursor.current, abort.signal, {
            onOpen: () =>
              setState((prev) => ({
                buildID,
                lines: prev.buildID === buildID ? prev.lines : emptyLogs,
                error: '',
                mode: 'streaming',
              })),
            onStatus: (next) => onBuildRef.current(next),
            onLogs: (events) => {
              cursor.current = events[events.length - 1].id
              append(events)
            },
          })
          attempts = 0
          if (end === 'terminal') {
            setState((prev) => ({
              buildID,
              lines: prev.buildID === buildID ? prev.lines : emptyLogs,
              error: '',
              mode: 'done',
            }))
            return
          }
        } catch (cause) {
          if (disposed) return
          attempts++
          if (attempts >= 2) {
            setState((prev) => ({
              buildID,
              lines: prev.buildID === buildID ? prev.lines : emptyLogs,
              mode: 'polling',
              error: errorText(cause, '日志流不可用，已回退轮询'),
            }))
            return
          }
          await waitBeforeRetry(500 * attempts)
        }
      }
    }

    void run()
    return () => {
      disposed = true
      if (retryTimer !== undefined) {
        clearTimeout(retryTimer)
        retryTimer = undefined
      }
      wakeRetry?.()
      wakeRetry = undefined
      abort.abort()
    }
  }, [buildID])

  return state.buildID === buildID
    ? { lines: state.lines, mode: state.mode, error: state.error }
    : { lines: emptyLogs, mode: 'connecting' as LogMode, error: '' }
}

/** 构建详情（真实接口）：状态、命令快照、触发信息与游标累积的日志流。 */
export function BuildDetailPage({ diagnosisOpen = false }: { diagnosisOpen?: boolean }) {
  const { id = '' } = useParams<{ id: string }>()
  const { user } = useSession()
  const canWrite = user?.role === 'admin' || user?.role === 'member'
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const [actionError, setActionError] = useState('')
  const [cancelling, setCancelling] = useState(false)
  const [retrying, setRetrying] = useState(false)
  const [highlightSeq, setHighlightSeq] = useState<number | undefined>(undefined)
  const [diagnosisVisible, setDiagnosisVisible] = useState(diagnosisOpen)

  const { data: build, isLoading, error } = useQuery({
    queryKey: ['build', id],
    queryFn: () => buildsAPI.build(id),
    enabled: id !== '',
    refetchInterval: (query) => {
      const status = query.state.data?.status
      return status && !isTerminal(status) ? STATUS_POLL_MS : false
    },
  })
  const projectID = build?.projectId
  const { data: project } = useQuery({
    queryKey: ['project', projectID],
    queryFn: () => {
      if (!projectID) throw new Error('构建缺少项目 ID')
      return projectsAPI.project(projectID)
    },
    enabled: Boolean(projectID),
    staleTime: 60_000,
  })

  const terminal = build ? isTerminal(build.status) : false
  const canDiagnose = build?.status === 'failed' || build?.status === 'cancelled' || build?.status === 'interrupted'
  // 产物行在 succeeded 之前写入，所以状态一到终态即可读取；构建列表/详情的
  // 轮询与 SSE 状态帧会触发该查询。失败/取消的构建不请求（服务端本来就为空）。
  const artifacts = useQuery({
    queryKey: ['build-artifacts', id],
    queryFn: () => buildsAPI.artifacts(id),
    enabled: id !== '' && build?.status === 'succeeded',
    retry: false,
  })
  const stream = useBuildStream(id, (next) => {
    queryClient.setQueryData(['build', next.id], next)
  })
  const polling = usePollingLogs(id, terminal, stream.mode === 'polling')
  const lines = stream.mode === 'polling' ? polling.lines : stream.lines
  const logError = stream.mode === 'polling' ? polling.error : stream.error
  const live = stream.mode === 'streaming'

  const cancel = async () => {
    if (!build) return
    setActionError('')
    setCancelling(true)
    try {
      await buildsAPI.cancel(build.id)
      await queryClient.invalidateQueries({ queryKey: ['build', build.id] })
      await queryClient.invalidateQueries({ queryKey: ['builds'] })
    } catch (cause) {
      setActionError(opError(cause, '构建已结束，无法取消'))
    } finally {
      setCancelling(false)
    }
  }

  /** 重试返回的是一个新构建，直接跳到它的详情页。 */
  const retry = async () => {
    if (!build) return
    setActionError('')
    setRetrying(true)
    try {
      const next = await buildsAPI.retry(build.id)
      await queryClient.invalidateQueries({ queryKey: ['builds'] })
      navigate(`/builds/${next.id}`)
    } catch (cause) {
      setActionError(opError(cause, '项目已归档或缺少构建命令，无法重试'))
    } finally {
      setRetrying(false)
    }
  }

  if (error && !build) {
    return (
      <>
        <PageHeader title="构建详情" />
        <p role="alert" className="text-body-md text-error py-space-lg">
          {opError(error)}
        </p>
        <Link to="/builds" className="text-body-md text-primary hover:underline">
          返回构建列表
        </Link>
      </>
    )
  }
  if (isLoading || !build) {
    return (
      <>
        <PageHeader title="构建详情" subtitle="加载中..." />
        <p className="text-body-md text-outline py-space-lg">加载中...</p>
      </>
    )
  }

  const duration =
    build.startedAt && build.finishedAt ? `${build.finishedAt - build.startedAt}s` : '—'

  return (
    <>
      <PageHeader
        title={`构建 #${build.buildNumber}`}
        subtitle={`${project?.name ?? build.projectId.slice(0, 8)} · 分支 ${build.branch || '—'} · ${fmtRel(build.createdAt * 1000)}`}
        actions={
          <>
            <span data-testid="build-status" className="inline-flex">
              <StatusBadge tone={BUILD_STATUS_TONE[build.status]}>{BUILD_STATUS_TEXT[build.status]}</StatusBadge>
            </span>
            {build.status === 'queued' || build.status === 'running' ? (
              canWrite ? (
                <Button variant="danger" icon="stop_circle" disabled={cancelling} onClick={() => void cancel()}>
                  {cancelling ? '取消中...' : '取消构建'}
                </Button>
              ) : null
            ) : null}
            {terminal && canWrite ? (
              <Button icon="restart_alt" disabled={retrying} onClick={() => void retry()}>
                {retrying ? '重试中...' : '重试构建'}
              </Button>
            ) : null}
          </>
        }
      />

      {actionError && (
        <p role="alert" className="mb-space-md text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
          {actionError}
        </p>
      )}

      {build.stages !== undefined && build.stages.length > 0 && <BuildStagesTimeline stages={build.stages} />}

      {terminal && (
        <BuildArtifacts
          build={build}
          items={artifacts.data?.items ?? []}
          loading={build.status === 'succeeded' && artifacts.isPending}
          loadError={artifacts.error}
          configuredPaths={project?.artifactPaths?.length ?? 0}
        />
      )}

      <div className="grid grid-cols-[340px_1fr] gap-gutter">
        <div className="bg-surface-container rounded-lg border border-surface-container-highest p-space-xl space-y-space-lg self-start">
          <MetaRow label="项目">
            <Link to="/" className="hover:underline">
              {project?.name ?? build.projectId.slice(0, 8)}
            </Link>
          </MetaRow>
          <MetaRow label="分支">
            <span className="font-mono">{build.branch || '—'}</span>
          </MetaRow>
          <MetaRow label="构建命令">
            <span className="font-mono break-all">{build.command}</span>
          </MetaRow>          <MetaRow label="触发者">
            <span className="font-mono" title={build.triggeredBy}>
              {build.triggeredBy.slice(0, 8)}
            </span>
          </MetaRow>
          <MetaRow label="触发时间">{fmtRel(build.createdAt * 1000)}</MetaRow>
          <MetaRow label="开始时间">{build.startedAt ? fmtRel(build.startedAt * 1000) : '—'}</MetaRow>
          <MetaRow label="结束时间">{build.finishedAt ? fmtRel(build.finishedAt * 1000) : '—'}</MetaRow>
          <MetaRow label="耗时">{duration}</MetaRow>
          <p className="text-label-sm text-outline pt-space-md border-t border-surface-container-highest">
            阶段与命令快照在触发时固化，之后修改项目配置不影响本次构建。
          </p>
        </div>

        <div className="space-y-space-sm">
          {canDiagnose && (
            <div className="flex items-center justify-between gap-space-md">
              <span className="text-body-sm text-outline">模型会读取阶段和脱敏后的日志尾部，只给建议。</span>
              <button
                type="button"
                className="shrink-0 text-label-md text-primary hover:underline"
                onClick={() => setDiagnosisVisible((visible) => !visible)}
              >
                {diagnosisVisible ? '收起 AI 诊断' : 'AI 诊断'}
              </button>
            </div>
          )}
          {canDiagnose && diagnosisVisible && build && (
            <BuildDiagnosisPanel
              buildId={build.id}
              onAnchor={(seq) => {
                setHighlightSeq(seq)
                document
                  .getElementById(`log-line-${seq}`)
                  ?.scrollIntoView({ behavior: 'smooth', block: 'center' })
              }}
            />
          )}
          <LogViewer
            lines={lines}
            running={!terminal}
            live={live}
            title={build.command}
            maxHeight={560}
            highlightSeq={highlightSeq}
          />
          {logError && (
            <p role="alert" className="text-body-sm text-error">
              {logError}
            </p>
          )}
          {lines.length === 0 && !logError && (
            <p className="text-body-sm text-outline">
              {build.status === 'queued' ? '构建排队中，日志会在开始执行后出现。' : '暂时没有日志输出。'}
            </p>
          )}
        </div>
      </div>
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
