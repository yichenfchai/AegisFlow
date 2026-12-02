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

// Phase 1 host inventory: the page is admin-only, starts empty, and the
// enrollment dialog shows the exact one-time agent command without exposing any
// stored token from the server.
test('主机页：空态、注册令牌与一次性 Agent 命令', async ({ page }) => {
  await login(page)
  await page.getByRole('link', { name: '主机', exact: true }).click()
  await expect(page).toHaveURL('/hosts')
  await expect(page.getByRole('heading', { name: '主机', exact: true })).toBeVisible()
  await expect(page.getByText(/还没有主机；点击右上角生成注册令牌/)).toBeVisible()

  await page.getByRole('button', { name: '注册主机', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toBeVisible()
  await expect(dialog.getByText('主机注册令牌')).toBeVisible()
  await expect(dialog.getByText(/aegis-agent -server/)).toBeVisible()
  await dialog.getByRole('button', { name: '关闭', exact: true }).click()
  await expect(dialog).toHaveCount(0)
})
