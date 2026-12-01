import { useEffect, useState } from 'react'
import { buildsAPI, type BuildDiagnosis } from '@/api/builds'
import { ApiError } from '@/api/http'
import { errorText } from '@/api/errors'

const CONFIDENCE_TEXT: Record<BuildDiagnosis['confidence'], string> = {
  low: '低',
  medium: '中',
  high: '高',
}

/**
 * 构建失败的 AI 诊断面板。诊断只是建议：它不会改变构建状态，也不会触发重试；
 * 日志锚点通过 onAnchor 交回详情页，由 LogViewer 高亮对应行。
 */
export function BuildDiagnosisPanel({
  buildId,
  onAnchor,
}: {
  buildId: string
  onAnchor: (seq: number) => void
}) {
  const [diagnosis, setDiagnosis] = useState<BuildDiagnosis | null>(null)
  const [loading, setLoading] = useState(true)
  const [generating, setGenerating] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    let cancelled = false
    buildsAPI
      .diagnosis(buildId)
      .then((value) => {
        if (!cancelled) setDiagnosis(value)
      })
      .catch((cause) => {
        if (cancelled) return
        // 404 表示还没生成过，是正常空态，不显示错误。
        if (cause instanceof ApiError && cause.status === 404) return
        setError(errorText(cause, '诊断加载失败'))
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [buildId])

  const generate = async (refresh: boolean) => {
    setGenerating(true)
    setError('')
    try {
      setDiagnosis(await buildsAPI.diagnose(buildId, refresh))
    } catch (cause) {
      setError(errorText(cause, 'AI 诊断失败，请稍后重试'))
    } finally {
      setGenerating(false)
    }
  }

  return (
    <section
      aria-label="AI 诊断"
      className="rounded-lg border border-surface-container-highest bg-surface-container p-space-lg"
    >
      <div className="mb-space-md flex flex-wrap items-center justify-between gap-space-sm">
        <div className="flex items-center gap-space-sm">
          <h3 className="text-title-sm font-semibold">AI 诊断</h3>
          <span className="rounded-full bg-surface-container-highest px-space-sm py-0.5 text-label-sm text-outline">
            AI 生成，仅供参考
          </span>
        </div>
        <button
          type="button"
          className="text-label-md text-primary hover:underline disabled:opacity-50"
          disabled={generating}
          onClick={() => void generate(diagnosis !== null)}
        >
          {generating ? '生成中…' : diagnosis ? '重新生成' : '生成诊断'}
        </button>
      </div>

      {loading && <p className="text-body-sm text-outline">正在读取诊断…</p>}

      {!loading && !diagnosis && !error && (
        <p className="text-body-sm text-outline">
          还没有诊断。点击「生成诊断」，模型会读取构建阶段和脱敏后的日志尾部。
        </p>
      )}

      {error && (
        <p role="alert" className="text-body-sm text-error">
          {error}
        </p>
      )}

      {diagnosis && (
        <div className="space-y-space-md text-body-sm">
          <p className="text-on-surface">{diagnosis.summary}</p>
          <div className="grid gap-space-md sm:grid-cols-2">
            <div>
              <p className="text-label-sm text-outline">可能原因</p>
              <p className="text-on-surface">{diagnosis.likelyCause}</p>
            </div>
            <div>
              <p className="text-label-sm text-outline">置信度</p>
              <p className="text-on-surface">{CONFIDENCE_TEXT[diagnosis.confidence]}</p>
            </div>
          </div>
          {diagnosis.suggestions.length > 0 && (
            <div>
              <p className="mb-space-xs text-label-sm text-outline">建议</p>
              <ul className="list-disc space-y-1 pl-space-lg text-on-surface">
                {diagnosis.suggestions.map((suggestion) => (
                  <li key={suggestion}>{suggestion}</li>
                ))}
              </ul>
            </div>
          )}
          {diagnosis.anchors.length > 0 && (
            <div>
              <p className="mb-space-xs text-label-sm text-outline">相关日志</p>
              <div className="flex flex-wrap gap-space-sm">
                {diagnosis.anchors.map((anchor) => (
                  <button
                    key={anchor.seq}
                    type="button"
                    className="rounded border border-surface-container-highest px-space-sm py-0.5 font-mono text-label-sm text-primary hover:bg-surface-container-highest"
                    title={anchor.reason}
                    onClick={() => onAnchor(anchor.seq)}
                  >
                    L{anchor.seq}
                  </button>
                ))}
              </div>
            </div>
          )}
          {diagnosis.model && (
            <p className="text-label-sm text-outline">
              模型 {diagnosis.model}
              {diagnosis.createdAt ? ` · ${new Date(diagnosis.createdAt * 1000).toLocaleString()}` : ''}
            </p>
          )}
        </div>
      )}
    </section>
  )
}
