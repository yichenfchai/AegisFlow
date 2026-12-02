import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'

const admin = { username: 'e2e-admin', password: 'E2e-admin-password-2026' }

async function login(page: Page) {
  await page.goto('/login')
  await page.getByLabel('用户名', { exact: true }).fill(admin.username)
  await page.getByLabel('密码', { exact: true }).fill(admin.password)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
}

// Phase 3/4 Kubernetes UI: admin-only registry, empty state and the cluster
// registration dialog. The dialog accepts credentials but never echoes them
// after submit; the real API probes the cluster before saving.
test('Kubernetes 集群页：空态与注册对话框', async ({ page }) => {
  await login(page)
  await page.getByRole('link', { name: 'Kubernetes', exact: true }).click()
  await expect(page).toHaveURL('/k8s')
  await expect(page.getByRole('heading', { name: 'Kubernetes 集群', exact: true })).toBeVisible()
  await expect(page.getByText(/还没有注册集群/)).toBeVisible()

  await page.getByRole('button', { name: '注册集群', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toBeVisible()
  await expect(dialog.getByLabel('名称', { exact: true })).toBeVisible()
  await expect(dialog.getByLabel('API Server', { exact: true })).toBeVisible()
  await expect(dialog.getByLabel('Bearer token', { exact: true })).toBeVisible()
  await dialog.getByRole('button', { name: '取消', exact: true }).click()
  await expect(dialog).toHaveCount(0)
})
