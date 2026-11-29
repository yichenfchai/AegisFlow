import type { BuildArtifact, BuildStatus } from '@/api/builds'

/**
 * 构建产物展示的纯函数（批次 H3），从页面拆出以便单测：
 * 大小人性化、sha256 短显示、空态文案与路径标签。页面只负责取数与交互。
 */
export function artifactSizeText(size: number): string {
  if (!Number.isFinite(size) || size < 0) return '0 B'
  if (size < 1024) return `${Math.round(size)} B`
  const units = ['KiB', 'MiB', 'GiB', 'TiB']
  let value = size / 1024
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit += 1
  }
  const rounded = value >= 100 ? Math.round(value) : Math.round(value * 10) / 10
  return `${rounded} ${units[unit]}`
}

/** 列表里展示 sha256 前 12 位；title 提供完整值。 */
export function artifactShortSha(sha256: string): string {
  return sha256.slice(0, 12)
}

/**
 * 空态文案：构建成功后且项目配置了 artifactPaths 却没收集到文件时，提示
 * 「未匹配到产物」；其余（未配置、失败/取消等）都是「本次构建没有产物」。
 * 未配置时服务端根本不会收集，因此不能把空列表说成“没有匹配”。
 */
export function artifactEmptyText(status: BuildStatus, configuredPaths: number): string {
  if (status === 'succeeded' && configuredPaths > 0) return '未匹配到产物'
  return '本次构建没有产物'
}

/**
 * 列表项的路径短显示：文件名之外的目录部分。与 name 相同时返回空串，避免
 * 重复展示。完整相对路径放在 title 上。
 */
export function artifactPathLabel(artifact: BuildArtifact): string {
  const index = artifact.path.lastIndexOf('/')
  return index < 0 ? '' : artifact.path.slice(0, index)
}
