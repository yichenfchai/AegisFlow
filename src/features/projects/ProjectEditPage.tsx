import { useRef, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Button,
  ConfirmDialog,
  Field,
  Input,
  PageHeader,
  Select,
  Textarea,
} from '@/components/ui/DataTable'
import { StatusBadge } from '@/components/ui/Badge'
import {
  projectsAPI,
  repoCredentialsAPI,
  repoURLIsNonLoopbackHTTP,
  repoURLSupportsCredential,
  PROJECT_VISIBILITY_TEXT,
  REPO_CREDENTIAL_KIND_TEXT,
  type Project,
  type ProjectPatch,
  type ProjectVisibility,
  type RepoCredentialMetadata,
} from '@/api/projects'
import { ApiError } from '@/api/http'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { useSession } from '@/stores/session'
import {
  MAX_ARTIFACT_PATHS,
  MAX_PROJECT_STAGES,
  projectFormError,
  projectWriteError,
  serializeArtifactPaths,
  serializeStages,
  artifactPathsEqual,
  stagesEqual,
  type ProjectFormValues,
  type ProjectStageValue,
} from './projectForm'

function formValues(project: Project): ProjectFormValues {
  return {
    name: project.name,
    description: project.description,
    repoUrl: project.repoUrl,
    defaultBranch: project.defaultBranch,
    buildCommand: project.buildCommand,
    stages: (project.stages ?? []).map((stage) => ({ name: stage.name, command: stage.command })),
    artifactPaths: [...(project.artifactPaths ?? [])],
    visibility: project.visibility,
  }
}

/** 只把真正变化的字段放进 PATCH，避免无修改提交产生审计噪音。 */
function buildPatch(project: Project, values: ProjectFormValues): ProjectPatch {
  const patch: ProjectPatch = {}
  if (values.name.trim() !== project.name) patch.name = values.name.trim()
  if (values.description.trim() !== project.description) patch.description = values.description.trim()
  if (values.repoUrl.trim() !== project.repoUrl) patch.repoUrl = values.repoUrl.trim()
  if (values.defaultBranch.trim() !== project.defaultBranch) patch.defaultBranch = values.defaultBranch.trim()
  if (values.buildCommand.trim() !== project.buildCommand) patch.buildCommand = values.buildCommand.trim()
  const stages = serializeStages(values.stages)
  if (!stagesEqual(project.stages ?? [], stages)) patch.stages = stages
  const artifactPaths = serializeArtifactPaths(values.artifactPaths)
  if (!artifactPathsEqual(project.artifactPaths ?? [], artifactPaths)) patch.artifactPaths = artifactPaths
  if (values.visibility !== project.visibility) patch.visibility = values.visibility
  return patch
}

/**
 * 私有仓库凭据的错误文案：只按状态码/错误码给中文提示，绝不渲染后端英文
 * message（与 errors.ts 的统一约定一致），也绝不回显请求体里的 token。
 */
function repoCredentialWriteError(cause: unknown, action: string): string {
  if (cause instanceof ApiError) {
    if (cause.code === 'secrets_not_configured') {
      return '服务端未配置 AEGIS_SECRET_KEY，暂时无法保存或清除私有仓库凭据；请联系管理员。'
    }
    if (cause.status === 400) {
      return `${action}失败：凭据参数不合法（Token 需 1-4096 字节、用户名 ≤256 字节且不能含控制字符；仓库地址须为 https:// 或本机回环 http://，不支持 SSH 私钥）。`
    }
    if (cause.status === 403) {
      return `${action}失败：只有项目维护者或全局管理员可以管理私有仓库凭据。`
    }
    if (cause.status === 404) {
      return `${action}失败：项目不存在或对你不可见。`
    }
    if (cause.status === 503) {
      return `${action}失败：服务依赖暂不可用，请稍后重试。`
    }
  }
  return errorText(cause, `${action}私有仓库凭据失败，请稍后重试`)
}

/**
 * 项目编辑（真实接口）：复用 PATCH /projects/{id} 修改全部可写字段。
 * 归档项目是只读的——服务端会拒绝字段修改，这里同时禁用表单并说明原因。
 *
 * 页面同时承载「私有仓库凭据」区块（批次 H1）：元数据只读展示
 * （configured/kind/username/更新人/更新时间），token 永不显示；只有项目维护者
 * 或全局管理员可以保存/清除。token 输入用非受控 ref 读取，成功保存后立即清空
 * 输入框，不进入 React 状态、查询缓存或任何日志。
 */
export function ProjectEditPage() {
  const { id = '' } = useParams<{ id: string }>()
  const { user } = useSession()
  const project = useQuery({
    queryKey: ['project', id],
    queryFn: () => projectsAPI.project(id),
    enabled: id !== '',
    retry: false,
  })
  // 维护者判定需要成员列表；管理员不看成员也始终可写。
  const members = useQuery({
    queryKey: ['project-members', id],
    queryFn: () => projectsAPI.members(id),
    enabled: id !== '',
    retry: false,
  })
  // 凭据元数据对项目可见者开放；未配置时 configured=false。
  const credential = useQuery({
    queryKey: ['project-repo-credential', id],
    queryFn: () => repoCredentialsAPI.get(id),
    enabled: id !== '',
    retry: false,
  })

  if (project.error) {
    const status = project.error instanceof ApiError ? project.error.status : 0
    return (
      <>
        <PageHeader title="编辑项目" />
        <p role="alert" className="text-body-md text-error py-space-lg">
          {status === 404
            ? '未找到该项目：它可能是私有项目，而你不是它的成员。'
            : errorText(project.error, '加载项目失败')}
        </p>
        <Link to="/" className="text-body-md text-primary hover:underline">
          返回项目列表
        </Link>
      </>
    )
  }
  if (!project.data) {
    return (
      <>
        <PageHeader title="编辑项目" subtitle="加载中..." />
        <p className="text-body-md text-outline py-space-lg">加载中...</p>
      </>
    )
  }
  const isAdmin = user?.role === 'admin'
  const myRole = (members.data ?? []).find((member) => member.userId === user?.id)?.role
  // key 里带 updatedAt：数据重新拉取后表单以服务端值为准。
  return (
    <ProjectEditForm
      key={`${project.data.id}-${project.data.updatedAt}`}
      project={project.data}
      credential={credential.data}
      credentialLoading={credential.isPending}
      credentialError={credential.error}
      canEditCredential={isAdmin || myRole === 'maintainer'}
    />
  )
}

function ProjectEditForm({
  project,
  credential,
  credentialLoading,
  credentialError,
  canEditCredential,
}: {
  project: Project
  credential?: RepoCredentialMetadata
  credentialLoading: boolean
  credentialError: unknown
  canEditCredential: boolean
}) {
  const nav = useNavigate()
  const queryClient = useQueryClient()
  const archived = project.status === 'archived'
  const [values, setValues] = useState<ProjectFormValues>(() => formValues(project))
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  const field = (key: keyof ProjectFormValues) => (event: React.ChangeEvent<HTMLInputElement | HTMLSelectElement>) =>
    setValues((prev) => ({ ...prev, [key]: event.target.value }))

  const submit = async (e?: React.FormEvent) => {
    e?.preventDefault()
    if (busy || archived) return
    setError('')
    const invalid = projectFormError(values)
    if (invalid) {
      setError(invalid)
      return
    }
    const patch = buildPatch(project, values)
    if (Object.keys(patch).length === 0) {
      setError('没有需要保存的修改')
      return
    }
    setBusy(true)
    try {
      await projectsAPI.update(project.id, patch)
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['projects'] }),
        queryClient.invalidateQueries({ queryKey: ['project', project.id] }),
      ])
      nav('/', { replace: true, state: { notice: `项目「${patch.name ?? project.name}」已更新` } })
    } catch (cause) {
      setError(projectWriteError(cause, '保存'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <>
      <PageHeader
        title={`编辑项目 · ${project.name}`}
        subtitle="保存后写入项目审计；构建命令与构建阶段的改动只影响之后的构建（已触发构建保留快照）"
        actions={
          <Link to="/" className="text-body-md text-primary hover:underline">
            返回项目列表
          </Link>
        }
      />
      {archived && (
        <p role="status" className="mb-space-md text-body-sm text-on-surface-variant bg-surface-container rounded px-space-lg py-space-md border border-surface-container-highest">
          项目已归档，当前为只读状态。请回到项目列表点击「恢复」后再编辑。
        </p>
      )}
      <p className="mb-space-lg text-body-sm text-outline">
        当前可见性：
        {project.visibility === 'private' ? (
          <StatusBadge tone="warning">{PROJECT_VISIBILITY_TEXT.private}</StatusBadge>
        ) : (
          <StatusBadge tone="neutral">{PROJECT_VISIBILITY_TEXT.public}</StatusBadge>
        )}
        <span className="ml-space-sm">创建于 {fmtRel(project.createdAt * 1000)}</span>
      </p>
      <form onSubmit={submit} className="max-w-[640px] space-y-space-xl" aria-busy={busy}>
        <Field label="项目名称" hint="3-64 字节，全局唯一（不区分大小写）" htmlFor="project-name">
          <Input
            id="project-name"
            value={values.name}
            onChange={field('name')}
            disabled={busy || archived}
            placeholder="web-api"
          />
        </Field>
        <Field label="描述" hint="选填，最多 512 字节" htmlFor="project-description">
          <Input
            id="project-description"
            value={values.description}
            onChange={field('description')}
            disabled={busy || archived}
            placeholder="主服务"
          />
        </Field>
        <Field
          label="仓库地址 / 本地路径"
          hint="https://（推荐）或 http:// 的 git 地址、git@ 地址，或部署机上的绝对路径；不得内联用户名/密码（私有仓库请用下方凭据保存）；选填。私有仓库凭据只允许 https:// 或本机回环 http://（localhost、127.0.0.0/8、::1）；修改仓库地址会清除已保存的凭据，需要重新保存"
          htmlFor="project-repo"
        >
          <Input
            id="project-repo"
            mono
            value={values.repoUrl}
            onChange={field('repoUrl')}
            disabled={busy || archived}
            placeholder="https://github.com/example/web-api.git"
          />
        </Field>
        <Field label="默认分支" hint="普通 git 引用名，例如 main、release/2026；选填" htmlFor="project-branch">
          <Input
            id="project-branch"
            mono
            value={values.defaultBranch}
            onChange={field('defaultBranch')}
            disabled={busy || archived}
            placeholder="main"
          />
        </Field>
        <Field
          label="可见性"
          hint="公开：所有角色可见；私有：仅管理员、创建者与项目成员可见（非成员访问返回未找到）"
          htmlFor="project-visibility"
        >
          <Select
            id="project-visibility"
            value={values.visibility}
            onChange={(e) => setValues((prev) => ({ ...prev, visibility: e.target.value as ProjectVisibility }))}
            disabled={busy || archived}
          >
            <option value="public">公开</option>
            <option value="private">私有</option>
          </Select>
        </Field>
        <Field
          label="构建命令"
          hint="单行 shell 命令，最多 512 字节；在临时目录执行。选填：无构建阶段时，未配置构建命令的项目不能触发构建"
          htmlFor="project-build-command"
        >
          <Input
            id="project-build-command"
            mono
            value={values.buildCommand}
            onChange={field('buildCommand')}
            disabled={busy || archived}
            placeholder="echo hello"
          />
        </Field>
        <StagesEditor
          stages={values.stages}
          disabled={busy || archived}
          onChange={(stages) => setValues((prev) => ({ ...prev, stages }))}
        />
        <ArtifactPathsEditor
          paths={values.artifactPaths}
          disabled={busy || archived}
          onChange={(artifactPaths) => setValues((prev) => ({ ...prev, artifactPaths }))}
        />
        {error && (
          <p role="alert" className="text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
            {error}
          </p>
        )}
        <div className="flex gap-space-md">
          <Button type="submit" disabled={busy || archived || !values.name.trim()}>
            {busy ? '保存中...' : '保存修改'}
          </Button>
          <Button type="button" variant="secondary" disabled={busy} onClick={() => nav('/')}>
            返回
          </Button>
        </div>
      </form>
      <RepoCredentialSection
        project={project}
        metadata={credential}
        loading={credentialLoading}
        loadError={credentialError}
        canEdit={canEditCredential}
        archived={archived}
      />
    </>
  )
}

/**
 * 构建阶段编辑器（批次 H2）：有序列表，支持添加/删除/上移/下移。留空表示沿用
 * 单条「构建命令」模式；阶段模式下「构建命令」可为空。字段级校验在保存时由
 * projectFormError 统一执行（非空、长度、名称唯一），这里只负责编辑。
 */
function StagesEditor({
  stages,
  disabled,
  onChange,
}: {
  stages: ProjectStageValue[]
  disabled: boolean
  onChange: (stages: ProjectStageValue[]) => void
}) {
  const update = (index: number, key: 'name' | 'command', value: string) =>
    onChange(stages.map((stage, i) => (i === index ? { ...stage, [key]: value } : stage)))
  const move = (index: number, delta: number) => {
    const target = index + delta
    if (target < 0 || target >= stages.length) return
    const next = [...stages]
    const [moved] = next.splice(index, 1)
    next.splice(target, 0, moved)
    onChange(next)
  }
  return (
    <section aria-labelledby="build-stages-heading" className="space-y-space-md">
      <div>
        <h2 id="build-stages-heading" className="text-title-md font-semibold text-on-surface">
          构建阶段
        </h2>
        <p className="mt-space-xs text-label-sm text-outline">
          按顺序执行的多阶段构建（最多 {MAX_PROJECT_STAGES} 个，0 个表示不使用）。留空则使用上方「构建命令」的单命令模式；阶段模式下「构建命令」可以为空。名称 1-64
          字节单行且项目内唯一（区分大小写），命令 1-4096 字节、可多行。
        </p>
      </div>
      {stages.length === 0 ? (
        <p
          role="status"
          className="text-body-sm text-on-surface-variant rounded border border-surface-container-highest bg-surface-container-low px-space-lg py-space-md"
        >
          当前没有构建阶段：构建会执行单条「构建命令」。
        </p>
      ) : (
        <ol className="space-y-space-lg">
          {stages.map((stage, index) => (
            <li
              key={index}
              className="rounded-lg border border-surface-container-highest bg-surface-container p-space-lg space-y-space-md"
            >
              <div className="flex items-center justify-between gap-space-md">
                <span className="text-body-sm font-medium text-on-surface-variant">阶段 {index + 1}</span>
                <div className="flex gap-space-sm">
                  <Button
                    type="button"
                    variant="secondary"
                    size="sm"
                    ariaLabel={`上移阶段 ${index + 1}`}
                    disabled={disabled || index === 0}
                    onClick={() => move(index, -1)}
                  >
                    上移
                  </Button>
                  <Button
                    type="button"
                    variant="secondary"
                    size="sm"
                    ariaLabel={`下移阶段 ${index + 1}`}
                    disabled={disabled || index === stages.length - 1}
                    onClick={() => move(index, 1)}
                  >
                    下移
                  </Button>
                  <Button
                    type="button"
                    variant="danger"
                    size="sm"
                    ariaLabel={`删除阶段 ${index + 1}`}
                    disabled={disabled}
                    onClick={() => onChange(stages.filter((_, i) => i !== index))}
                  >
                    删除
                  </Button>
                </div>
              </div>
              <Field
                label={`阶段 ${index + 1} 名称`}
                hint="1-64 字节，单行，项目内唯一（区分大小写）"
                htmlFor={`stage-${index}-name`}
              >
                <Input
                  id={`stage-${index}-name`}
                  value={stage.name}
                  onChange={(event) => update(index, 'name', event.target.value)}
                  disabled={disabled}
                  placeholder="build"
                />
              </Field>
              <Field
                label={`阶段 ${index + 1} 命令`}
                hint="1-4096 字节；可多行（例如 npm ci 与 npm run build 分两行）"
                htmlFor={`stage-${index}-command`}
              >
                <Textarea
                  id={`stage-${index}-command`}
                  mono
                  rows={2}
                  value={stage.command}
                  onChange={(event) => update(index, 'command', event.target.value)}
                  disabled={disabled}
                  placeholder="npm run build"
                />
              </Field>
            </li>
          ))}
        </ol>
      )}
      <Button
        type="button"
        variant="secondary"
        disabled={disabled || stages.length >= MAX_PROJECT_STAGES}
        onClick={() => onChange([...stages, { name: '', command: '' }])}
      >
        添加阶段
      </Button>
    </section>
  )
}

/**
 * 构建产物编辑器（批次 H3）：一行一个相对 glob，添加/删除。留空表示构建不收集
 * 产物；非空列表需要服务端配置产物存储（AEGIS_ARTIFACT_DIR），否则保存返回 400
 * 并由 projectWriteError 给出中文提示。字段级校验在保存时由 projectFormError
 * 统一执行，这里只负责编辑。
 */
function ArtifactPathsEditor({
  paths,
  disabled,
  onChange,
}: {
  paths: string[]
  disabled: boolean
  onChange: (paths: string[]) => void
}) {
  const [draft, setDraft] = useState('')
  const add = () => {
    const value = draft.trim()
    if (value === '' || paths.length >= MAX_ARTIFACT_PATHS) return
    onChange([...paths, value])
    setDraft('')
  }
  return (
    <section aria-labelledby="build-artifacts-heading" className="space-y-space-md">
      <div>
        <h2 id="build-artifacts-heading" className="text-title-md font-semibold text-on-surface">
          构建产物
        </h2>
        <p className="mt-space-xs text-label-sm text-outline">
          匹配构建工作目录内的文件；构建成功后复制到服务端产物存储。最多 {MAX_ARTIFACT_PATHS}{' '}
          个相对 glob（例如 out/**、dist/*.zip），每个 1-256 字节，不能是绝对路径、不能包含 '..' 段或反斜杠；留空表示不收集产物。
        </p>
      </div>
      {paths.length === 0 ? (
        <p
          role="status"
          className="text-body-sm text-on-surface-variant rounded border border-surface-container-highest bg-surface-container-low px-space-lg py-space-md"
        >
          当前不收集构建产物：构建成功后没有可下载的文件。
        </p>
      ) : (
        <ul className="space-y-space-sm">
          {paths.map((path, index) => (
            <li
              key={`${path}-${index}`}
              data-testid="artifact-path-row"
              className="flex items-center justify-between gap-space-md rounded border border-surface-container-highest bg-surface-container px-space-lg py-space-sm"
            >
              <span className="min-w-0 break-all font-mono text-body-sm text-on-surface">{path}</span>
              <Button
                type="button"
                variant="danger"
                size="sm"
                ariaLabel={`删除产物路径 ${index + 1}`}
                disabled={disabled}
                onClick={() => onChange(paths.filter((_, i) => i !== index))}
              >
                删除
              </Button>
            </li>
          ))}
        </ul>
      )}
      <div className="flex flex-wrap items-end gap-space-md">
        <div className="min-w-[280px] flex-1">
          <Field
            label="产物路径（相对 glob）"
            hint="相对构建工作目录，例如 out/** 或 dist/*.zip；不跟随符号链接，只收集普通文件"
            htmlFor="artifact-path-input"
          >
            <Input
              id="artifact-path-input"
              mono
              value={draft}
              onChange={(event) => setDraft(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === 'Enter') {
                  event.preventDefault()
                  add()
                }
              }}
              disabled={disabled || paths.length >= MAX_ARTIFACT_PATHS}
              placeholder="out/**"
            />
          </Field>
        </div>
        <Button
          type="button"
          variant="secondary"
          disabled={disabled || paths.length >= MAX_ARTIFACT_PATHS || draft.trim() === ''}
          onClick={add}
        >
          添加产物路径
        </Button>
      </div>
    </section>
  )
}

/** 私有仓库凭据区块：状态只读展示 + 维护者/管理员保存与清除。 */
function RepoCredentialSection({
  project,
  metadata,
  loading,
  loadError,
  canEdit,
  archived,
}: {
  project: Project
  metadata?: RepoCredentialMetadata
  loading: boolean
  loadError: unknown
  canEdit: boolean
  archived: boolean
}) {
  const queryClient = useQueryClient()
  const formRef = useRef<HTMLFormElement>(null)
  const [busy, setBusy] = useState(false)
  const [confirming, setConfirming] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')

  const configured = metadata?.configured === true
  const supported = repoURLSupportsCredential(project.repoUrl)
  const editable = canEdit && !archived

  const refresh = () => queryClient.invalidateQueries({ queryKey: ['project-repo-credential', project.id] })

  const save = async (e?: React.FormEvent<HTMLFormElement>) => {
    e?.preventDefault()
    if (busy || !editable || !supported) return
    const form = formRef.current
    // token 与用户名都只从非受控输入读取到本次请求体：不进入 React 状态、
    // 查询缓存或日志。token 成功保存后由 form.reset() 清空。
    const data = form ? new FormData(form) : null
    const token = data ? String(data.get('token') ?? '') : ''
    const username = data ? String(data.get('username') ?? '') : ''
    setError('')
    setNotice('')
    if (token === '') {
      setError('请输入 Token / 密码')
      return
    }
    setBusy(true)
    try {
      await repoCredentialsAPI.set(project.id, {
        kind: 'https_token',
        username: username.trim() || undefined,
        token,
      })
      // 立即清空输入框：保存后 token 不再出现在页面或浏览器状态中。
      formRef.current?.reset()
      await refresh()
      setNotice('私有仓库凭据已保存；token 不会回显，之后的构建会以该凭据克隆绑定的仓库地址。')
    } catch (cause) {
      setError(repoCredentialWriteError(cause, '保存'))
    } finally {
      setBusy(false)
    }
  }

  const clear = async () => {
    setConfirming(false)
    if (busy || !editable) return
    setBusy(true)
    setError('')
    setNotice('')
    try {
      await repoCredentialsAPI.clear(project.id)
      formRef.current?.reset()
      await refresh()
      setNotice('私有仓库凭据已清除；之后的构建会以未认证方式克隆仓库（私有仓库将克隆失败）。')
    } catch (cause) {
      setError(repoCredentialWriteError(cause, '清除'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <section
      aria-labelledby="repo-credential-heading"
      className="max-w-[640px] mt-space-xl rounded-lg border border-surface-container-highest bg-surface-container p-space-xl"
    >
      <h2 id="repo-credential-heading" className="text-headline-md font-semibold mb-space-sm">
        私有仓库凭据
      </h2>
      <p className="text-label-sm text-outline mb-space-md">
        本批只支持 HTTPS Token：可选用户名 + token/密码，构建时以 HTTP Basic 认证注入。token 使用 AES-256-GCM
        加密存储且永不回显；凭据绑定当前仓库地址（仅 https:// 或本机回环 http://），修改仓库地址后会失效，需要重新保存。SSH
        私钥不在本批范围。
      </p>
      {loading && <p className="text-body-sm text-outline">正在加载凭据状态...</p>}
      {!loading && loadError != null && (
        <p role="alert" className="text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
          {errorText(loadError, '加载私有仓库凭据状态失败，请刷新页面重试')}
        </p>
      )}
      {!loading && loadError == null && (
        <>
          {configured ? (
            <p role="status" className="text-body-sm text-on-surface">
              已配置：
              <span className="font-medium">
                {REPO_CREDENTIAL_KIND_TEXT[metadata?.kind ?? 'https_token']}
              </span>
              <span className="ml-space-sm">
                用户名：{metadata?.username ? metadata.username : '未填写（构建时使用 x-access-token）'}
              </span>
              <span className="ml-space-sm text-outline">
                {metadata?.updatedAt ? `更新于 ${fmtRel(metadata.updatedAt * 1000)}` : ''}
                {metadata?.updatedByUsername ? ` · 操作人 ${metadata.updatedByUsername}` : ''}
              </span>
            </p>
          ) : (
            <p role="status" className="text-body-sm text-on-surface">
              未配置：公共仓库无需凭据；私有仓库可保存 HTTPS Token（GitHub PAT / GitLab token /
              私有 registry 密码）。当前仓库地址：{project.repoUrl || '（空）'}
            </p>
          )}

          {!supported && (
            <p role="status" className="mt-space-sm text-body-sm text-on-surface-variant bg-surface-container-low rounded px-space-lg py-space-md">
              {repoURLIsNonLoopbackHTTP(project.repoUrl)
                ? '当前仓库地址是明文 http://：凭据只允许 https:// 或本机回环 http://（localhost、127.0.0.0/8、::1），因此已禁用保存。请先把仓库地址改为 https:// 再保存凭据。'
                : '当前仓库地址不支持凭据：凭据只允许 https:// 或本机回环 http://（localhost、127.0.0.0/8、::1）；file:///、git@ 与本地路径请保持无凭据克隆。'}
            </p>
          )}
          {archived && (
            <p role="status" className="mt-space-sm text-body-sm text-on-surface-variant">
              项目已归档：恢复后才能修改仓库凭据。
            </p>
          )}
          {!archived && !canEdit && (
            <p role="status" className="mt-space-sm text-body-sm text-on-surface-variant">
              当前角色只读：只有项目维护者或全局管理员可以管理私有仓库凭据。
            </p>
          )}

          {editable && (
            <>
              {supported && (
                // updatedAt 作为 key：元数据刷新后重建表单，非受控用户名以最新值为准，
                // token 输入始终从空开始（永不回填）。
                <form
                  ref={formRef}
                  key={metadata?.updatedAt ?? 0}
                  onSubmit={save}
                  className="mt-space-lg space-y-space-lg"
                  aria-busy={busy}
                >
                  <Field
                    label="用户名（可选）"
                    hint="GitHub/GitLab 匿名 token 认证可留空（构建时使用 x-access-token）；最多 256 字节"
                    htmlFor="repo-credential-username"
                  >
                    <Input
                      id="repo-credential-username"
                      name="username"
                      defaultValue={metadata?.username ?? ''}
                      autoComplete="off"
                      disabled={busy}
                      placeholder="deploy-bot"
                    />
                  </Field>
                  <Field
                    label="Token / 密码"
                    hint={
                      configured
                        ? '输入新 token 以替换现有凭据；保存后不再显示，且无法再次查看'
                        : '1-4096 字节，例如 GitHub PAT (ghp_/github_pat_) 或 GitLab token (glpat-)'
                    }
                    htmlFor="repo-credential-token"
                  >
                    <Input
                      id="repo-credential-token"
                      name="token"
                      type="password"
                      autoComplete="off"
                      disabled={busy}
                      placeholder={configured ? '输入新 Token 以替换' : '粘贴 Token'}
                    />
                  </Field>
                  <div className="flex gap-space-md">
                    <Button type="submit" disabled={busy}>
                      {busy ? '保存中...' : '保存凭据'}
                    </Button>
                  </div>
                </form>
              )}
              {configured && (
                <div className="mt-space-md">
                  <Button type="button" variant="danger" disabled={busy} onClick={() => setConfirming(true)}>
                    清除凭据
                  </Button>
                </div>
              )}
            </>
          )}

          {notice && (
            <p role="status" className="mt-space-md text-body-sm text-on-surface bg-surface-container-low rounded px-space-lg py-space-md">
              {notice}
            </p>
          )}
          {error && (
            <p role="alert" className="mt-space-md text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
              {error}
            </p>
          )}
        </>
      )}
      <ConfirmDialog
        open={confirming}
        title="清除私有仓库凭据"
        confirmText="确认清除"
        danger
        onConfirm={clear}
        onCancel={() => setConfirming(false)}
      >
        清除后构建会以未认证方式克隆该仓库，私有仓库将克隆失败。此操作会写入项目审计，已保存的 token 无法找回。
      </ConfirmDialog>
    </section>
  )
}
