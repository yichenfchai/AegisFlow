import { useState } from 'react'
import { Button, Field, Input } from '@/components/ui/DataTable'

/**
 * 工作区相对 glob 编辑器（构建产物路径与构建缓存路径共用）：有序列表，添加/删除。
 * 客户端校验在保存时由 projectFormError 统一执行（数量/长度/绝对路径/`..`/
 * 反斜杠/控制字符/未闭合 glob），这里只负责编辑；服务端未配置对应存储时保存
 * 非空列表会返回专用 400，并由 projectWriteError 给出中文提示。
 */
export function WorkspacePathsEditor({
  headingId,
  title,
  description,
  emptyText,
  rowTestId,
  inputId,
  inputLabel,
  inputHint,
  placeholder,
  addLabel,
  maxPaths,
  paths,
  disabled,
  onChange,
}: {
  headingId: string
  title: string
  description: string
  emptyText: string
  rowTestId: string
  inputId: string
  inputLabel: string
  inputHint: string
  placeholder: string
  addLabel: string
  maxPaths: number
  paths: string[]
  disabled: boolean
  onChange: (paths: string[]) => void
}) {
  const [draft, setDraft] = useState('')
  const add = () => {
    const value = draft.trim()
    if (value === '' || paths.length >= maxPaths) return
    onChange([...paths, value])
    setDraft('')
  }
  return (
    <section aria-labelledby={headingId} className="space-y-space-md">
      <div>
        <h2 id={headingId} className="text-title-md font-semibold text-on-surface">
          {title}
        </h2>
        <p className="mt-space-xs text-label-sm text-outline">{description}</p>
      </div>
      {paths.length === 0 ? (
        <p
          role="status"
          className="text-body-sm text-on-surface-variant rounded border border-surface-container-highest bg-surface-container-low px-space-lg py-space-md"
        >
          {emptyText}
        </p>
      ) : (
        <ul className="space-y-space-sm">
          {paths.map((path, index) => (
            <li
              key={`${path}-${index}`}
              data-testid={rowTestId}
              className="flex items-center justify-between gap-space-md rounded border border-surface-container-highest bg-surface-container px-space-lg py-space-sm"
            >
              <span className="min-w-0 break-all font-mono text-body-sm text-on-surface">{path}</span>
              <Button
                type="button"
                variant="danger"
                size="sm"
                ariaLabel={`删除${title}路径 ${index + 1}`}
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
          <Field label={inputLabel} hint={inputHint} htmlFor={inputId}>
            <Input
              id={inputId}
              mono
              value={draft}
              onChange={(event) => setDraft(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === 'Enter') {
                  event.preventDefault()
                  add()
                }
              }}
              disabled={disabled || paths.length >= maxPaths}
              placeholder={placeholder}
            />
          </Field>
        </div>
        <Button
          type="button"
          variant="secondary"
          disabled={disabled || paths.length >= maxPaths || draft.trim() === ''}
          onClick={add}
        >
          {addLabel}
        </Button>
      </div>
    </section>
  )
}
