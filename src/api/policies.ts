/** Real per-project automation-policy API; gate writes are admin/maintainer only. */
import { apiRequest } from '@/stores/session'

/** The scan-gate vocabulary: none disables it, passed requires the latest scan to pass. */
export type RequiredScanVerdict = 'none' | 'passed'

/** AI supervision mode: off, advisory (display only) or gate (block high risk). */
export type AIMode = 'off' | 'advisory' | 'gate'

/**
 * One project's automation policy. A project without a stored row reports the
 * defaults (requireReview=false, requiredScanVerdict=none, updatedBy empty,
 * updatedAt 0), which is also the pre-policy deployment behavior.
 */
export interface ProjectPolicy {
  projectId: string
  /** When true every deployment and rollback must reference an approved review. */
  requireReview: boolean
  /** When passed, the project's latest scan verdict must be passed. */
  requiredScanVerdict: RequiredScanVerdict
  /** AI assessment mode; off keeps the pre-AI deployment behavior. */
  aiMode: AIMode
  /** Last updater actor id; empty when no policy row is stored. */
  updatedBy: string
  /** Last updater username resolved for display; absent when unavailable. */
  updatedByName?: string
  /** Unix seconds of the last update; 0 when no policy row is stored. */
  updatedAt: number
}

export interface PolicyInput {
  requireReview: boolean
  requiredScanVerdict: RequiredScanVerdict
  aiMode: AIMode
}

export const policiesAPI = {
  get: (projectId: string) =>
    apiRequest<ProjectPolicy>(`/projects/${encodeURIComponent(projectId)}/policy`),
  update: (projectId: string, input: PolicyInput) =>
    apiRequest<ProjectPolicy>(`/projects/${encodeURIComponent(projectId)}/policy`, {
      method: 'PUT',
      body: JSON.stringify(input),
    }),
}

export const REQUIRED_SCAN_VERDICT_TEXT: Record<RequiredScanVerdict, string> = {
  none: '不要求',
  passed: '最新扫描必须通过',
}

export const AI_MODE_TEXT: Record<AIMode, string> = {
  off: '关闭',
  advisory: '仅建议',
  gate: '自动门禁',
}

/**
 * Chinese gate warnings for the deployment form and the policy page. Empty means
 * the policy adds no requirement, so the default (off) experience is unchanged.
 */
export function policyGateHints(
  policy: Pick<ProjectPolicy, 'requireReview' | 'requiredScanVerdict' | 'aiMode'>,
): string[] {
  const hints: string[] = []
  if (policy.requireReview) {
    hints.push('该项目策略要求关联已批准审查：创建与回滚部署都必须选择一条本项目已批准的审查。')
  }
  if (policy.requiredScanVerdict === 'passed') {
    hints.push('该项目策略要求最新扫描必须通过：请先由外部扫描工具回写一条通过结论，再进行部署。')
  }
  if (policy.aiMode === 'advisory') {
    hints.push('AI 仅建议：部署会附带一次风险评估并展示结果，但不会阻断部署。')
  }
  if (policy.aiMode === 'gate') {
    hints.push('AI 自动门禁：评估为高风险会拒绝部署；模型不可用时会拒绝而不是放行。')
  }
  return hints
}
