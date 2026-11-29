import type { Build, BuildArtifact } from '@/api/builds'
import { BUILD_STATUS_TEXT } from '@/api/builds'
import { artifactSizeText } from '@/features/builds/buildArtifacts'
import type { Deployment } from '@/api/deployTasks'

/**
 * 部署与构建产物关联的纯逻辑（批次 H4），从页面拆出以便单测：可选构建过滤、
 * 下拉标签与详情页不可下载原因。页面只负责取数与交互。
 */

/**
 * 部署只能关联成功构建收集到的产物：下拉只列出 succeeded 构建（失败的构建
 * 没有产物行，运行中的构建还没有产物）。列表保持服务端返回的新到旧顺序。
 */
export function succeededBuildOptions(builds: Build[]): Build[] {
  return builds.filter((build) => build.status === 'succeeded')
}

/** 构建下拉标签：构建号 + 中文状态，例如 “#3 · 成功”。 */
export function buildOptionLabel(build: Build): string {
  return `#${build.buildNumber} · ${BUILD_STATUS_TEXT[build.status]}`
}

/** 产物下拉标签：名称 + 人性化大小，与构建详情页同一格式化规则。 */
export function artifactOptionLabel(artifact: BuildArtifact): string {
  return `${artifact.name} · ${artifactSizeText(artifact.size)}`
}

/**
 * 详情页产物的不可下载原因：产物行已清理（快照仍在）与缺少构建快照（无法拼出
 * 下载路径）各给出明确提示；可下载时返回空串。
 */
export function artifactDownloadHint(deployment: Pick<Deployment, 'buildId' | 'artifact'>): string {
  if (!deployment.artifact) return ''
  if (deployment.artifact.id === '') return '历史产物记录已清理，无法下载'
  if (deployment.buildId === '') return '缺少构建记录，无法下载'
  return ''
}
