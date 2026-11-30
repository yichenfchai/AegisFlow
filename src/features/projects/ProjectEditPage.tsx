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
  repoURLKindMismatch,
  repoURLSupportsCredentialKind,
  repoURLSupportsSSHKey,
  PROJECT_VISIBILITY_TEXT,
  REPO_CREDENTIAL_KIND_TEXT,
  type Project,
  type ProjectPatch,
  type ProjectVisibility,
  type RepoCredentialInput,
  type RepoCredentialKind,
  type RepoCredentialMetadata,
} from '@/api/projects'
import { ApiError } from '@/api/http'
import { errorText } from '@/api/errors'
import { fmtRel } from '@/api/format'
import { useSession } from '@/stores/session'
import {
  MAX_ARTIFACT_PATHS,
  MAX_CACHE_PATHS,
  MAX_PROJECT_STAGES,
  projectFormError,
  projectWriteError,
  repoCredentialFormError,
  repoCredentialWriteError,
  serializeArtifactPaths,
  serializeCachePaths,
  serializeStages,
  artifactPathsEqual,
  cachePathsEqual,
  stagesEqual,
  type ProjectFormValues,
  type ProjectStageValue,
  type RepoCredentialFormValues,
} from './projectForm'
import { WorkspacePathsEditor } from './WorkspacePathsEditor'

function formValues(project: Project): ProjectFormValues {
  return {
    name: project.name,
    description: project.description,
    repoUrl: project.repoUrl,
    defaultBranch: project.defaultBranch,
    buildCommand: project.buildCommand,
    stages: (project.stages ?? []).map((stage) => ({ name: stage.name, command: stage.command })),
    artifactPaths: [...(project.artifactPaths ?? [])],
    cachePaths: [...(project.cachePaths ?? [])],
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
  const cachePaths = serializeCachePaths(values.cachePaths)
  if (!cachePathsEqual(project.cachePaths ?? [], cachePaths)) patch.cachePaths = cachePaths
  if (values.visibility !== project.visibility) patch.visibility = values.visibility
  return patch
}

/**
 * 项目编辑（真实接口）：复用 PATCH /projects/{id} 修改全部可写字段。
 * 归档项目是只读的——服务端会拒绝字段修改，这里同时禁用表单并说明原因。
 *
 * 页面同时承载「私有仓库凭据」区块（批次 H1 + 增强批次 4）：元数据只读展示
 * （configured/kind/username/更新人/更新时间），token 与 SSH 私钥/known_hosts
 * 永不显示；只有项目维护者或全局管理员可以保存/清除。凭据类型可选
 * HTTPS Token 或 SSH 私钥，字段随类型切换；token、私钥与 known_hosts 都从非受控
 * 输入（FormData）读取到本次请求体，成功保存后立即清空，不进入 React 状态、查询
 * 缓存或任何日志。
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
          hint="https://（推荐）或 http:// 的 git 地址、ssh:// 或 git@ 的 SSH 地址，或部署机上的绝对路径；HTTP(S) 不得内联用户名/密码，SSH 只允许 git@ 登录名（不得含密码）。私有仓库凭据只允许与地址匹配的类型：HTTPS Token 用于 https:// 或本机回环 http://（localhost、127.0.0.0/8、::1），SSH 私钥用于 ssh:// 或 git@host:path；修改仓库地址会清除已保存的凭据，需要重新保存"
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
        <WorkspacePathsEditor
          headingId="build-artifacts-heading"
          title="构建产物"
          description={`匹配构建工作目录内的文件；构建成功后复制到服务端产物存储。最多 ${MAX_ARTIFACT_PATHS} 个相对 glob（例如 out/**、dist/*.zip），每个 1-256 字节，不能是绝对路径、不能包含 '..' 段或反斜杠；留空表示不收集产物。`}
          emptyText="当前不收集构建产物：构建成功后没有可下载的文件。"
          rowTestId="artifact-path-row"
          inputId="artifact-path-input"
          inputLabel="产物路径（相对 glob）"
          inputHint="相对构建工作目录，例如 out/** 或 dist/*.zip；不跟随符号链接，只收集普通文件"
          placeholder="out/**"
          addLabel="添加产物路径"
          maxPaths={MAX_ARTIFACT_PATHS}
          paths={values.artifactPaths}
          disabled={busy || archived}
          onChange={(artifactPaths) => setValues((prev) => ({ ...prev, artifactPaths }))}
        />
        <WorkspacePathsEditor
          headingId="build-cache-heading"
          title="构建缓存"
          description={`构建前恢复、成功后保存；仅缓存匹配的普通文件。最多 ${MAX_CACHE_PATHS} 个相对 glob（例如 node_modules/**、.cache/**），每个 1-256 字节，不能是绝对路径、不能包含 '..' 段或反斜杠；留空表示不使用构建缓存。缓存按项目与分支隔离，恢复/保存失败只记录警告，不影响构建状态与产物。`}
          emptyText="当前不使用构建缓存：每次构建都从零开始。"
          rowTestId="cache-path-row"
          inputId="cache-path-input"
          inputLabel="缓存路径（相对 glob）"
          inputHint="相对构建工作目录，例如 node_modules/** 或 .cache/**；只缓存普通文件，不跟随符号链接，构建工作区内的文件原样恢复"
          placeholder="node_modules/**"
          addLabel="添加缓存路径"
          maxPaths={MAX_CACHE_PATHS}
          paths={values.cachePaths}
          disabled={busy || archived}
          onChange={(cachePaths) => setValues((prev) => ({ ...prev, cachePaths }))}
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

/** 默认凭据类型：已存凭据优先，其次按仓库地址推断，最后回退 HTTPS Token。 */
function defaultRepoCredentialKind(repoUrl: string, stored?: RepoCredentialKind): RepoCredentialKind {
  if (stored) return stored
  if (repoURLSupportsSSHKey(repoUrl)) return 'ssh_key'
  return 'https_token'
}

/**
 * 私有仓库凭据区块：状态只读展示 + 维护者/管理员保存与清除。
 *
 * 增强批次 4 起支持两种类型（HTTPS Token / SSH 私钥），字段随类型切换。
 * 非受控输入（FormData）只在提交时读取一次；保存成功后 reset 并重建表单，
 * token、私钥与 known_hosts 永不进入 React 状态、查询缓存或日志。
 */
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
  // kind 不是秘密，可以进入 state；token/私钥/known_hosts 永远只从 FormData 读取。
  const [kind, setKind] = useState<RepoCredentialKind>(() => defaultRepoCredentialKind(project.repoUrl, metadata?.kind))

  const configured = metadata?.configured === true
  const supported = repoURLSupportsCredentialKind(project.repoUrl, kind)
  const mismatched = repoURLKindMismatch(project.repoUrl, kind)
  const editable = canEdit && !archived

  const refresh = () => queryClient.invalidateQueries({ queryKey: ['project-repo-credential', project.id] })

  const changeKind = (next: RepoCredentialKind) => {
    if (next === kind) return
    setKind(next)
    setError('')
    setNotice('')
    // 表单 key 随 kind 变化重建，未保存的私钥/known_hosts 立即从 DOM 移除。
  }

  const save = async (e?: React.FormEvent<HTMLFormElement>) => {
    e?.preventDefault()
    if (busy || !editable || !supported) return
    const form = formRef.current
    const data = form ? new FormData(form) : null
    const fieldValue = (name: string) => (data ? String(data.get(name) ?? '') : '')
    // 读取到本次请求体即止：这些值不进入 React 状态、查询缓存或日志。
    const values: RepoCredentialFormValues =
      kind === 'https_token'
        ? { kind, username: fieldValue('username'), token: fieldValue('token') }
        : { kind, privateKey: fieldValue('privateKey'), knownHosts: fieldValue('knownHosts') }
    setError('')
    setNotice('')
    const invalid = repoCredentialFormError(project.repoUrl, values)
    if (invalid) {
      setError(invalid)
      return
    }
    const input: RepoCredentialInput =
      kind === 'https_token'
        ? { kind: 'https_token', username: (values.username ?? '').trim() || undefined, token: values.token ?? '' }
        : { kind: 'ssh_key', privateKey: values.privateKey ?? '', knownHosts: values.knownHosts ?? '' }
    setBusy(true)
    try {
      await repoCredentialsAPI.set(project.id, input)
      // 立即清空输入框：保存后 token/私钥/known_hosts 不再出现在页面或浏览器状态中。
      formRef.current?.reset()
      await refresh()
      setNotice(
        kind === 'https_token'
          ? '私有仓库凭据已保存；token 不会回显，之后的构建会以该凭据克隆绑定的仓库地址。'
          : '私有仓库凭据已保存；私钥与 known_hosts 加密存储且永不回显，之后的构建会通过 GIT_SSH_COMMAND 使用该 deploy key（StrictHostKeyChecking=yes）。',
      )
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
        支持两种类型：HTTPS Token（可选用户名 + token/密码，构建时以 HTTP Basic 注入）或 SSH
        私钥（无口令 deploy key + known_hosts，构建时通过 GIT_SSH_COMMAND 注入）。token、私钥与
        known_hosts 均使用 AES-256-GCM 加密存储且永不回显；凭据绑定当前仓库地址，修改仓库地址
        后会失效并需要重新保存。仓库地址必须与凭据类型匹配：HTTPS Token 仅用于 https:// 或
        本机回环 http://（localhost、127.0.0.0/8、::1），SSH 私钥仅用于 ssh:// 或
        git@host:path。有口令保护的私钥不支持（构建 worker 无法交互输入口令）。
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
              <span className="font-medium">{REPO_CREDENTIAL_KIND_TEXT[metadata?.kind ?? kind]}</span>
              {metadata?.kind === 'ssh_key' ? (
                <span className="ml-space-sm">私钥与 known_hosts 已加密保存，永不回显</span>
              ) : (
                <span className="ml-space-sm">
                  用户名：{metadata?.username ? metadata.username : '未填写（构建时使用 x-access-token）'}
                </span>
              )}
              <span className="ml-space-sm text-outline">
                {metadata?.updatedAt ? `更新于 ${fmtRel(metadata.updatedAt * 1000)}` : ''}
                {metadata?.updatedByUsername ? ` · 操作人 ${metadata.updatedByUsername}` : ''}
              </span>
            </p>
          ) : (
            <p role="status" className="text-body-sm text-on-surface">
              未配置：公共仓库无需凭据；私有仓库可保存 HTTPS Token（GitHub PAT / GitLab token /
              私有 registry 密码）或 SSH 私钥（无口令 deploy key + known_hosts）。当前仓库地址：
              {project.repoUrl || '（空）'}
            </p>
          )}

          {editable && (
            <div className="mt-space-lg">
              <Field
                label="凭据类型"
                hint="选择与仓库地址匹配的类型。切换类型会清空未保存的输入；已保存的凭据在重新保存前保持不变。"
                htmlFor="repo-credential-kind"
              >
                <Select
                  id="repo-credential-kind"
                  value={kind}
                  onChange={(event) => changeKind(event.target.value as RepoCredentialKind)}
                  disabled={busy}
                >
                  <option value="https_token">HTTPS Token</option>
                  <option value="ssh_key">SSH 私钥（Deploy Key）</option>
                </Select>
              </Field>
            </div>
          )}

          {!supported && (
            <p role="status" className="mt-space-sm text-body-sm text-on-surface-variant bg-surface-container-low rounded px-space-lg py-space-md">
              {mismatched
                ? kind === 'ssh_key'
                  ? '当前仓库地址是 http(s)://，与所选 SSH 私钥类型不匹配：请先把仓库地址改为 ssh:// 或 git@host:path 再保存，或切换为 HTTPS Token。'
                  : '当前仓库地址是 SSH 形式，与所选 HTTPS Token 类型不匹配：请先把仓库地址改为 https://（或本机回环 http://）再保存，或切换为 SSH 私钥。'
                : kind === 'https_token' && repoURLIsNonLoopbackHTTP(project.repoUrl)
                  ? '当前仓库地址是明文 http://：Token 只允许 https:// 或本机回环 http://（localhost、127.0.0.0/8、::1），因此已禁用保存。请先把仓库地址改为 https:// 再保存凭据。'
                  : kind === 'ssh_key'
                    ? '当前仓库地址不支持 SSH 私钥凭据：仅支持 ssh:// 或 git@host:path；http(s) 请改用 HTTPS Token，file:/// 与本地路径请保持无凭据克隆。'
                    : '当前仓库地址不支持凭据：HTTPS Token 只允许 https:// 或本机回环 http://（localhost、127.0.0.0/8、::1）；SSH 地址请切换为 SSH 私钥类型。'}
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
                // key 含 kind 与 updatedAt：切换类型或元数据刷新后重建表单，非受控
                // 输入以最新值为准，token/私钥/known_hosts 始终从空开始（永不回填）。
                <form
                  ref={formRef}
                  key={`${kind}-${metadata?.updatedAt ?? 0}`}
                  onSubmit={save}
                  className="mt-space-lg space-y-space-lg"
                  aria-busy={busy}
                >
                  {kind === 'https_token' ? (
                    <>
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
                    </>
                  ) : (
                    <>
                      <Field
                        label="SSH 私钥"
                        hint={'无口令的 OpenSSH 或 PEM 私钥（deploy key）全文，含 BEGIN/END 行；最多 32768 字节。有口令保护的私钥会被拒绝，请用 ssh-keygen -N "" 生成专用 deploy key。'}
                        htmlFor="repo-credential-private-key"
                      >
                        <Textarea
                          id="repo-credential-private-key"
                          name="privateKey"
                          mono
                          rows={8}
                          autoComplete="off"
                          spellCheck={false}
                          disabled={busy}
                          placeholder={'-----BEGIN OPENSSH PRIVATE KEY-----\n...'}
                        />
                      </Field>
                      <Field
                        label="known_hosts"
                        hint="用于固定 SSH 服务器主机密钥（known_hosts 格式，至少一行；可用 ssh-keyscan -H <host> 生成）；最多 32768 字节。仅本次构建 clone 使用，永不回显。"
                        htmlFor="repo-credential-known-hosts"
                      >
                        <Textarea
                          id="repo-credential-known-hosts"
                          name="knownHosts"
                          mono
                          rows={4}
                          autoComplete="off"
                          spellCheck={false}
                          disabled={busy}
                          placeholder="github.com ssh-ed25519 AAAA..."
                        />
                      </Field>
                    </>
                  )}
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
        清除后构建会以未认证方式克隆该仓库，私有仓库将克隆失败。此操作会写入项目审计，已保存的 token / SSH 私钥无法找回。
      </ConfirmDialog>
    </section>
  )
}
