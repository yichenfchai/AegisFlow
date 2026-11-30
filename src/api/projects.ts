/** Real project registry API. */
import { apiRequest } from '@/stores/session'
import type { Page } from '@/api/account'

export type ProjectVisibility = 'public' | 'private'
export type ProjectMemberRole = 'maintainer' | 'viewer'

/**
 * 一个多阶段构建阶段（批次 H2）。数组顺序即执行顺序；name 是单行标签且在
 * 同一项目内唯一（大小写敏感、按原值比较），command 最多 4096 字节且允许换行。
 * 阶段列表为空时项目走兼容的单条 buildCommand 模式。
 */
export interface ProjectStage {
  name: string
  command: string
}

export interface Project {
  id: string
  name: string
  description: string
  repoUrl: string
  defaultBranch: string
  /** 构建命令快照来源；为空且无 stages 的项目不能触发构建 */
  buildCommand: string
  /** 多阶段构建配置，按 position 排序；空数组表示单条 buildCommand 模式 */
  stages: ProjectStage[]
  /**
   * 构建产物 glob 列表（批次 H3），按 position 排序；空数组表示构建不收集产物。
   * 仅当服务端配置了 AEGIS_ARTIFACT_DIR 时才能保存非空列表（否则 400
   * artifact_paths_disabled）。匹配构建工作目录内的文件，构建成功后复制到服务端
   * 产物存储。
   */
  artifactPaths: string[]
  /**
   * 构建缓存 glob 列表（按 position 排序）；空数组表示项目不使用构建缓存。
   * 仅当服务端配置了 AEGIS_BUILD_CACHE_DIR 时才能保存非空列表（否则 400
   * cache_paths_disabled）。匹配构建工作目录内的普通文件（不跟随符号链接）：
   * 构建开始、clone 之后恢复，构建成功后保存；缓存键为项目 + 分支，失败不影响
   * 构建状态与产物。
   */
  cachePaths: string[]
  status: 'active' | 'archived'
  /** public 对所有角色可见；private 仅 admin、创建者与项目成员可见 */
  visibility: ProjectVisibility
  createdBy: string
  createdAt: number
  updatedAt: number
}

/** 项目成员：maintainer 可读写，viewer 只读。 */
export interface ProjectMember {
  projectId: string
  userId: string
  username: string
  role: ProjectMemberRole
  createdBy: string
  createdAt: number
}

export type ProjectInput = {
  name: string
  description?: string
  repoUrl?: string
  defaultBranch?: string
  /** 单行 shell 命令，最多 512 字节；无 stages 时触发构建需要它 */
  buildCommand?: string
  /** 可选多阶段配置（最多 20 条）；非空时触发构建以 stages 为准，buildCommand 可为空 */
  stages?: ProjectStage[]
  /** 可选构建产物 glob（最多 10 条）；服务端未配置产物目录时非空列表会被拒绝 */
  artifactPaths?: string[]
  /** 可选构建缓存 glob（最多 10 条）；服务端未配置缓存目录时非空列表会被拒绝 */
  cachePaths?: string[]
  /** 省略时后端按 public 处理 */
  visibility?: ProjectVisibility
}

export type ProjectPatch = Partial<
  Pick<
    Project,
    'name' | 'description' | 'repoUrl' | 'defaultBranch' | 'buildCommand' | 'stages' | 'artifactPaths' | 'cachePaths' | 'visibility'
  >
> & {
  archived?: boolean
}

export const projectsAPI = {
  projects: (limit = 20, offset = 0, status?: 'active' | 'archived') =>
    apiRequest<Page<Project>>(`/projects?limit=${limit}&offset=${offset}${status ? `&status=${status}` : ''}`),
  project: (id: string) => apiRequest<Project>(`/projects/${encodeURIComponent(id)}`),
  create: (input: ProjectInput) =>
    apiRequest<Project>('/projects', { method: 'POST', body: JSON.stringify(input) }),
  update: (id: string, patch: ProjectPatch) =>
    apiRequest<Project>(`/projects/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(patch) }),
  members: (id: string) => apiRequest<ProjectMember[]>(`/projects/${encodeURIComponent(id)}/members`),
  addMember: (id: string, userId: string, role: ProjectMemberRole) =>
    apiRequest<ProjectMember>(`/projects/${encodeURIComponent(id)}/members`, {
      method: 'POST',
      body: JSON.stringify({ userId, role }),
    }),
  updateMember: (id: string, userId: string, role: ProjectMemberRole) =>
    apiRequest<ProjectMember>(`/projects/${encodeURIComponent(id)}/members/${encodeURIComponent(userId)}`, {
      method: 'PATCH',
      body: JSON.stringify({ role }),
    }),
  removeMember: (id: string, userId: string) =>
    apiRequest<{ removed: boolean }>(`/projects/${encodeURIComponent(id)}/members/${encodeURIComponent(userId)}`, {
      method: 'DELETE',
    }),
}

/**
 * 私有仓库凭据（批次 H1）。本批只支持 `https_token`：可选用户名 + token/密码，
 * 以 HTTP Basic 认证用于 GitHub PAT、GitLab token、私有 registry 等；SSH 私钥
 * 明确不支持（服务端返回 400）。
 *
 * 安全属性：token 只出现在 PUT 请求体里，服务端以 AES-256-GCM 加密存储，任何
 * 接口都不回显；元数据只有 configured/kind/username/更新人/更新时间。本模块只
 * 传递请求与响应，绝不把 token 写入 localStorage、全局 store 或日志。
 */
export type RepoCredentialKind = 'https_token'

export interface RepoCredentialMetadata {
  configured: boolean
  /** 已配置时为 https_token；未配置时缺省 */
  kind?: RepoCredentialKind
  /** 可选用户名；空表示构建时使用 x-access-token 占位符 */
  username?: string
  /** 最近一次更新的操作人用户名（仅展示） */
  updatedByUsername?: string
  /** Unix 秒；未配置时为 0/缺省 */
  updatedAt?: number
}

export interface RepoCredentialInput {
  kind: RepoCredentialKind
  username?: string
  token: string
}

/**
 * 本机回环主机（与后端 repoauth 规则对齐）：localhost（不区分大小写）、
 * 127.0.0.0/8 与 ::1。只有这类地址允许使用明文 http:// 携带凭据，因为 token
 * 不会离开本机。
 */
function isLoopbackHostname(hostname: string): boolean {
  const host = hostname.toLowerCase()
  if (host === 'localhost') return true
  if (host.startsWith('[') && host.endsWith(']')) {
    return host.slice(1, -1) === '::1'
  }
  const ipv4 = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(host)
  return ipv4 !== null && Number(ipv4[1]) === 127
}

/** 解析 http(s) 仓库地址；非 http(s)、空白或无法解析时返回 null。 */
function parseHTTPRepoURL(repoUrl: string): URL | null {
  const value = repoUrl.trim()
  if (!/^https?:\/\//i.test(value)) return null
  try {
    const parsed = new URL(value)
    return parsed.hostname === '' ? null : parsed
  } catch {
    return null
  }
}

/**
 * 该仓库地址是否允许保存私有仓库凭据（与后端 repoauth.validateRepoURL 对齐）：
 * https:// 始终允许；http:// 仅允许本机回环 host（localhost、127.0.0.0/8、::1）；
 * file:///、git@、本地路径、内联 userinfo 与未知 scheme 均不允许。非回环
 * http:// 的 Basic token 会明文过网，因此即使后端项目本身接受该公开仓库地址，
 * 凭据区也必须禁用保存。
 */
export function repoURLSupportsCredential(repoUrl: string): boolean {
  const parsed = parseHTTPRepoURL(repoUrl)
  if (!parsed) return false
  if (parsed.username !== '' || parsed.password !== '') return false
  if (parsed.protocol === 'https:') return true
  return isLoopbackHostname(parsed.hostname)
}

/** 仅用于展示/测试：该地址是否为「非回环 http」——凭据因明文传输被禁止。 */
export function repoURLIsNonLoopbackHTTP(repoUrl: string): boolean {
  const parsed = parseHTTPRepoURL(repoUrl)
  return parsed !== null && parsed.protocol === 'http:' && !isLoopbackHostname(parsed.hostname)
}

export const repoCredentialsAPI = {
  get: (projectId: string) =>
    apiRequest<RepoCredentialMetadata>(`/projects/${encodeURIComponent(projectId)}/repo-credential`),
  set: (projectId: string, input: RepoCredentialInput) =>
    apiRequest<RepoCredentialMetadata>(`/projects/${encodeURIComponent(projectId)}/repo-credential`, {
      method: 'PUT',
      body: JSON.stringify(input),
    }),
  clear: (projectId: string) =>
    apiRequest<{ cleared: boolean }>(`/projects/${encodeURIComponent(projectId)}/repo-credential`, {
      method: 'DELETE',
    }),
}

export const REPO_CREDENTIAL_KIND_TEXT: Record<RepoCredentialKind, string> = {
  https_token: 'HTTPS Token',
}

export const PROJECT_VISIBILITY_TEXT: Record<ProjectVisibility, string> = {
  public: '公开',
  private: '私有',
}

export const PROJECT_MEMBER_ROLE_TEXT: Record<ProjectMemberRole, string> = {
  maintainer: '维护者',
  viewer: '查看者',
}
