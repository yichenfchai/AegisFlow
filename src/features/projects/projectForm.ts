import { ApiError } from '@/api/http'
import { errorText } from '@/api/errors'
import type { ProjectStage, ProjectVisibility } from '@/api/projects'

export function byteLength(value: string): number {
  return new TextEncoder().encode(value).length
}

/** 控制字符检查（与后端 unicode.IsControl 对齐）：C0（U+0000–U+001F）、DEL 与 C1（U+007F–U+009F）。 */
function hasControlCharacter(value: string): boolean {
  for (const char of value) {
    const code = char.charCodeAt(0)
    if (code < 0x20 || (code >= 0x7f && code <= 0x9f)) return true
  }
  return false
}

/**
 * 除制表符/换行/回车以外的控制字符。构建命令是 shell 脚本，这三种是合法空白；
 * 其他 C0/C1（含 NUL）在客户端先拦，与后端 hasDisallowedControl 一致。
 */
function hasDisallowedControl(value: string): boolean {
  for (const char of value) {
    const code = char.charCodeAt(0)
    if (code === 0x09 || code === 0x0a || code === 0x0d) continue
    if (code < 0x20 || (code >= 0x7f && code <= 0x9f)) return true
  }
  return false
}

/** http(s) 仓库地址是否内联了用户名/密码（后端 validateRepoURL 会拒绝保存）。 */
function repoURLHasUserinfo(repoUrl: string): boolean {
  const value = repoUrl.trim()
  if (!/^https?:\/\//i.test(value)) return false
  try {
    const parsed = new URL(value)
    return parsed.username !== '' || parsed.password !== ''
  } catch {
    return false
  }
}

/** 多阶段构建的字段边界，与后端 projects.validateStages 保持一致。 */
export const MAX_PROJECT_STAGES = 20
export const MAX_STAGE_NAME_BYTES = 64
export const MAX_STAGE_COMMAND_BYTES = 4096

/** 构建产物 glob 的字段边界，与后端 projects.normalizeArtifactPaths 保持一致。 */
export const MAX_ARTIFACT_PATHS = 10
export const MAX_ARTIFACT_PATH_BYTES = 256

/** 构建缓存 glob 的字段边界，与后端 projects.normalizeCachePaths 保持一致。 */
export const MAX_CACHE_PATHS = 10
export const MAX_CACHE_PATH_BYTES = 256

/** 项目编辑页里一个阶段的可编辑值（原始输入，提交前统一 trim）。 */
export interface ProjectStageValue {
  name: string
  command: string
}

/** 项目创建/编辑表单的字段值（均为原始输入，提交前统一 trim）。 */
export interface ProjectFormValues {
  name: string
  description: string
  repoUrl: string
  defaultBranch: string
  buildCommand: string
  stages: ProjectStageValue[]
  /** 构建产物 glob（原始行，提交前 trim；空列表表示不收集）。 */
  artifactPaths: string[]
  /** 构建缓存 glob（原始行，提交前 trim；空列表表示不使用构建缓存）。 */
  cachePaths: string[]
  visibility: ProjectVisibility
}

// 与后端 projects.validateInput 保持同一套边界：分支只做轻量 git-ref 形状检查，
// 完整的 ref 校验发生在真正使用它触发构建时。http:// 与后端一致地允许保存
// （公开/内网/本地仓库），但带私有仓库凭据时只允许 https:// 或本机回环 http://，
// 该规则在凭据区块单独判定（repoURLSupportsCredential）。
const branchPattern = /^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$/
const repoURLPatterns = [
  /^https:\/\/[^\s]+$/,
  /^http:\/\/[^\s]+$/,
  /^git@[A-Za-z0-9._-]+:[^\s]+$/,
  /^file:\/\/\/[^\s]*$/,
  /^\/[^\s]*$/,
  /^[A-Za-z]:[\\/][^\s]*$/,
]

/**
 * 阶段列表校验：返回首条中文错误，空字符串表示通过。顺序即执行顺序；名称是
 * 单行标签且在同一项目内唯一（大小写敏感、按原值比较），命令允许换行但 trim 后
 * 不能为空。列表为空时不校验，项目回退到单条 buildCommand 模式。
 */
export function projectStagesError(stages: ProjectStageValue[]): string {
  if (stages.length > MAX_PROJECT_STAGES) {
    return `构建阶段最多 ${MAX_PROJECT_STAGES} 个`
  }
  const names = new Set<string>()
  for (let index = 0; index < stages.length; index++) {
    const position = index + 1
    const name = stages[index].name
    if (name === '' || byteLength(name) > MAX_STAGE_NAME_BYTES) {
      return `阶段 ${position} 名称需为 1-${MAX_STAGE_NAME_BYTES} 字节`
    }
    if (hasControlCharacter(name)) {
      return `阶段 ${position} 名称不能包含控制字符`
    }
    if (name !== name.trim()) {
      return `阶段 ${position} 名称不能有首尾空白`
    }
    if (names.has(name)) {
      return '阶段名称在同一项目内必须唯一（区分大小写）'
    }
    names.add(name)
    const command = stages[index].command
    if (command.trim() === '' || byteLength(command) > MAX_STAGE_COMMAND_BYTES) {
      return `阶段 ${position} 命令需为 1-${MAX_STAGE_COMMAND_BYTES} 字节且不能为空`
    }
    if (hasDisallowedControl(command)) {
      return `阶段 ${position} 命令不能包含控制字符（换行、回车、制表符除外）`
    }
  }
  return ''
}

/** 把表单阶段序列化为 create/PATCH 载荷：名称与命令去掉首尾空白。 */
export function serializeStages(stages: ProjectStageValue[]): ProjectStage[] {
  return stages.map((stage) => ({ name: stage.name.trim(), command: stage.command.trim() }))
}

/** 比较两份阶段列表（顺序敏感）；用于只把真正变化的 stages 放进 PATCH。 */
export function stagesEqual(left: ProjectStage[], right: ProjectStage[]): boolean {
  if (left.length !== right.length) return false
  return left.every((stage, index) => stage.name === right[index].name && stage.command === right[index].command)
}

/**
 * 单条工作区 glob 校验（产物路径与缓存路径共用同一套规则）：返回中文错误，
 * 空字符串表示通过。规则与后端一致——trim 后 1-256 字节、相对路径（无绝对
 * 路径/盘符）、无 `..`/`.`/空段、无反斜杠、无控制字符；`*`/`?`/`**` 是允许的
 * glob 元字符，未闭合的 `[`/`{` 在客户端先拦。label 决定错误文案里的“产物/缓存”。
 */
function workspacePathError(label: '产物' | '缓存', raw: string, maxBytes: number): string {
  const value = raw.trim()
  if (byteLength(value) < 1 || byteLength(value) > maxBytes) {
    return `${label}路径需为 1-${maxBytes} 字节`
  }
  if (hasControlCharacter(value)) {
    return `${label}路径不能包含控制字符`
  }
  if (value.includes('\\')) {
    return `${label}路径使用 '/' 分隔，不能包含反斜杠`
  }
  if (value.startsWith('/') || /^[A-Za-z]:/.test(value)) {
    return `${label}路径必须是相对于构建工作目录的相对路径`
  }
  const segments = value.split('/')
  if (segments.some((segment) => segment === '')) {
    return `${label}路径不能包含空段（连续的 / 或结尾的 /）`
  }
  if (segments.some((segment) => segment === '..' || segment === '.')) {
    return `${label}路径不能包含 '.' 或 '..' 段`
  }
  const brackets = (value.match(/\[/g)?.length ?? 0) - (value.match(/\]/g)?.length ?? 0)
  const braces = (value.match(/\{/g)?.length ?? 0) - (value.match(/\}/g)?.length ?? 0)
  if (brackets !== 0 || braces !== 0) {
    return `${label}路径的 glob 语法不完整（[ ] 或 { } 未闭合）`
  }
  return ''
}

/** 单条产物路径校验（批次 H3）。 */
export function artifactPathError(raw: string): string {
  return workspacePathError('产物', raw, MAX_ARTIFACT_PATH_BYTES)
}

/** 单条缓存路径校验（构建缓存）。 */
export function cachePathError(raw: string): string {
  return workspacePathError('缓存', raw, MAX_CACHE_PATH_BYTES)
}

/** 产物 glob 列表校验：数量与逐条规则；返回首条中文错误，空字符串表示通过。 */
export function projectArtifactPathsError(paths: string[]): string {
  if (paths.length > MAX_ARTIFACT_PATHS) {
    return `构建产物路径最多 ${MAX_ARTIFACT_PATHS} 个`
  }
  for (const path of paths) {
    const invalid = artifactPathError(path)
    if (invalid) return invalid
  }
  return ''
}

/** 缓存 glob 列表校验：数量与逐条规则；返回首条中文错误，空字符串表示通过。 */
export function projectCachePathsError(paths: string[]): string {
  if (paths.length > MAX_CACHE_PATHS) {
    return `构建缓存路径最多 ${MAX_CACHE_PATHS} 个`
  }
  for (const path of paths) {
    const invalid = cachePathError(path)
    if (invalid) return invalid
  }
  return ''
}

/** 把产物列表序列化为 create/PATCH 载荷：逐条 trim，丢弃空白行。 */
export function serializeArtifactPaths(paths: string[]): string[] {
  return paths.map((path) => path.trim()).filter((path) => path !== '')
}

/** 把缓存列表序列化为 create/PATCH 载荷：逐条 trim，丢弃空白行。 */
export function serializeCachePaths(paths: string[]): string[] {
  return paths.map((path) => path.trim()).filter((path) => path !== '')
}

/** 比较两份产物列表（顺序敏感）；用于只把真正变化的 artifactPaths 放进 PATCH。 */
export function artifactPathsEqual(left: string[], right: string[]): boolean {
  if (left.length !== right.length) return false
  return left.every((path, index) => path === right[index])
}

/** 比较两份缓存列表（顺序敏感）；用于只把真正变化的 cachePaths 放进 PATCH。 */
export function cachePathsEqual(left: string[], right: string[]): boolean {
  if (left.length !== right.length) return false
  return left.every((path, index) => path === right[index])
}

/** 表单前置校验：返回首条中文错误，空字符串表示通过。 */
export function projectFormError(values: ProjectFormValues): string {
  const name = values.name
  if (byteLength(name.trim()) < 3 || byteLength(name) > 64) {
    return '项目名称需为 3-64 字节'
  }
  if (name !== name.trim() || /^[.-\s]/.test(name) || /[\\/:?!*"<>|]/.test(name)) {
    return '项目名称不能以点、连字符或空白开头，且不含路径与特殊字符'
  }
  if (byteLength(values.description.trim()) > 512) {
    return '描述最多 512 字节'
  }
  const repoUrl = values.repoUrl.trim()
  if (byteLength(repoUrl) > 512) {
    return '仓库地址最多 512 字节'
  }
  // 与后端一致：http(s) URL 不得内联用户名/密码（会经项目/构建 JSON 回显，
  // 且绕过加密凭据存储），私有仓库应改为保存加密凭据。
  if (repoUrl !== '' && repoURLHasUserinfo(repoUrl)) {
    return '仓库地址不能内联用户名或密码；请去掉内联凭据并在项目编辑页保存私有仓库凭据'
  }
  if (repoUrl !== '' && !repoURLPatterns.some((pattern) => pattern.test(repoUrl))) {
    return '仓库地址须为 https:// 或 http:// 的 git 地址、git@ 地址、file:/// URL，或部署机上的绝对路径'
  }
  const branch = values.defaultBranch.trim()
  if (
    branch !== '' &&
    (!branchPattern.test(branch) ||
      branch.includes('..') ||
      branch.includes('//') ||
      branch.endsWith('/') ||
      branch.endsWith('.lock') ||
      branch.endsWith('.'))
  ) {
    return '默认分支须为普通 git 引用名，例如 main 或 release/2026'
  }
  if (/[\r\n]/.test(values.buildCommand) || byteLength(values.buildCommand) > 512) {
    return '构建命令需为单行，最多 512 字节'
  }
  if (hasDisallowedControl(values.buildCommand)) {
    return '构建命令不能包含控制字符（制表符除外）'
  }
  const artifactPathsInvalid = projectArtifactPathsError(serializeArtifactPaths(values.artifactPaths))
  if (artifactPathsInvalid) return artifactPathsInvalid
  const cachePathsInvalid = projectCachePathsError(serializeCachePaths(values.cachePaths))
  if (cachePathsInvalid) return cachePathsInvalid
  return projectStagesError(values.stages)
}

/** 把项目创建/保存失败的响应映射为中文提示。 */
export function projectWriteError(cause: unknown, action: '创建' | '保存'): string {
  if (cause instanceof ApiError) {
    if (cause.code === 'artifact_paths_disabled') {
      return '服务端未配置构建产物存储（AEGIS_ARTIFACT_DIR），暂时不能保存构建产物路径；请清空后再保存，或联系管理员开启产物存储。'
    }
    if (cause.code === 'cache_paths_disabled') {
      return '服务端未配置构建缓存存储（AEGIS_BUILD_CACHE_DIR），暂时不能保存缓存路径；请清空后再保存，或联系管理员开启构建缓存。'
    }
    if (cause.status === 400) {
      return '字段不合法：名称 3-64 字节且不含路径字符；仓库地址须为 https/http/git@ URL 或绝对路径且不得内联用户名或密码（保存私有仓库凭据时仅允许 https 或本机回环 http）；分支为普通 git 引用名；构建命令为单行且不超过 512 字节；阶段最多 20 个，名称 1-64 字节且不含控制字符、唯一，命令 1-4096 字节非空且除换行/回车/制表符外不含控制字符；构建产物路径与构建缓存路径各最多 10 个相对 glob，每个 1-256 字节且不含 ..、反斜杠或控制字符'
    }
    if (cause.status === 403) return `没有${action}权限：私有项目需要是维护者`
    if (cause.status === 404) return '项目不存在或不可见（私有项目需要是成员）'
    if (cause.status === 409) {
      return action === '创建'
        ? '同名项目已存在（不区分大小写）'
        : '同名项目已存在（不区分大小写），或项目已归档（归档后为只读，需先恢复）'
    }
  }
  return errorText(cause, `${action}失败，请稍后重试`)
}
