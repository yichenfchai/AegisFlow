import { useId, useState } from 'react'
import { Button, Field, Input } from '@/components/ui/DataTable'
import { useDialogFocus } from '@/components/ui/useDialogFocus'
import { platformAPI, type CreatedPlatformTenant } from '@/api/platform'
import {
  normalizeCreateTenantInput,
  platformActionError,
  validateCreateTenantInput,
} from './tenantConsole'

/**
 * 新建租户对话框（平台控制台）：一次提交创建租户与其首位管理员。密码只出现在
 * 请求体中，成功回调只携带管理员账号信息（用户名/邮箱），页面绝不回显密码。
 * 复用现有模态语义（role=dialog + aria-modal、aria-labelledby、焦点圈定、Esc）。
 */
export function NewPlatformTenantDialog({
  onClose,
  onCreated,
}: {
  onClose: () => void
  onCreated: (created: CreatedPlatformTenant) => void
}) {
  const dialogRef = useDialogFocus(true, onClose)
  const titleId = useId()
  const [slug, setSlug] = useState('')
  const [name, setName] = useState('')
  const [adminEmail, setAdminEmail] = useState('')
  const [adminPassword, setAdminPassword] = useState('')
  const [passwordConfirm, setPasswordConfirm] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  const submit = async (event: React.FormEvent) => {
    event.preventDefault()
    if (busy) return
    setError('')
    const input = normalizeCreateTenantInput({ slug, name, adminEmail, adminPassword })
    const invalid = validateCreateTenantInput(input)
    if (invalid) {
      setError(invalid)
      return
    }
    if (adminPassword !== passwordConfirm) {
      setError('两次输入的管理员密码不一致')
      return
    }
    setBusy(true)
    try {
      onCreated(await platformAPI.create(input))
    } catch (cause) {
      setError(platformActionError(cause, '创建'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="fixed inset-0 z-modal bg-black/60 flex items-center justify-center" onClick={onClose}>
      <div
        ref={dialogRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
        className="bg-surface-container rounded-lg border border-surface-container-highest w-[560px] max-h-[88vh] overflow-y-auto p-space-xl focus:outline-none"
        onClick={(event) => event.stopPropagation()}
      >
        <form onSubmit={submit} aria-busy={busy} className="space-y-space-lg">
          <h3 id={titleId} className="text-headline-md font-semibold text-on-surface">
            新建工作空间
          </h3>
          <p className="text-body-sm text-on-surface-variant">
            将同时创建该工作空间的首位管理员。初始密码只在本次请求中提交，创建成功后不再展示；请通过安全渠道转交该管理员。
          </p>
          <Field
            label="工作空间标识（slug）"
            hint="1-32 个小写字母、数字和中间短横线；创建后不可修改"
            htmlFor="platform-tenant-slug"
          >
            <Input
              id="platform-tenant-slug"
              value={slug}
              mono
              maxLength={32}
              disabled={busy}
              onChange={(event) => setSlug(event.target.value)}
              placeholder="例如 acme"
              spellCheck={false}
            />
          </Field>
          <Field label="名称" hint="1-64 字节，展示给该工作空间用户" htmlFor="platform-tenant-name">
            <Input
              id="platform-tenant-name"
              value={name}
              maxLength={64}
              disabled={busy}
              onChange={(event) => setName(event.target.value)}
              placeholder="例如 Acme 研发团队"
            />
          </Field>
          <Field label="管理员邮箱" hint="用于该工作空间首位管理员登录（租户内唯一）" htmlFor="platform-tenant-email">
            <Input
              id="platform-tenant-email"
              type="email"
              autoComplete="off"
              value={adminEmail}
              disabled={busy}
              onChange={(event) => setAdminEmail(event.target.value)}
              placeholder="ops@example.com"
            />
          </Field>
          <Field label="管理员密码" hint="12-72 字节；请使用随机强口令并通过安全渠道转交" htmlFor="platform-tenant-password">
            <Input
              id="platform-tenant-password"
              type="password"
              autoComplete="new-password"
              value={adminPassword}
              disabled={busy}
              onChange={(event) => setAdminPassword(event.target.value)}
            />
          </Field>
          <Field label="确认管理员密码" htmlFor="platform-tenant-password-confirm">
            <Input
              id="platform-tenant-password-confirm"
              type="password"
              autoComplete="new-password"
              value={passwordConfirm}
              disabled={busy}
              onChange={(event) => setPasswordConfirm(event.target.value)}
            />
          </Field>
          {error && (
            <p role="alert" className="text-body-sm text-error bg-error/10 rounded px-space-lg py-space-md">
              {error}
            </p>
          )}
          <div className="flex justify-end gap-space-md pt-space-sm">
            <Button variant="secondary" disabled={busy} onClick={onClose}>
              取消
            </Button>
            <Button type="submit" disabled={busy}>
              {busy ? '创建中...' : '创建'}
            </Button>
          </div>
        </form>
      </div>
    </div>
  )
}
