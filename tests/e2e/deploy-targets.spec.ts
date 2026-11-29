import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'
import { findRowAcrossPages, submitUserCreation } from './projectHelpers'

const admin = { username: 'e2e-admin', password: 'E2e-admin-password-2026' }

async function login(page: Page, username = admin.username, password = admin.password) {
  await page.goto('/login')
  await page.getByLabel('用户名', { exact: true }).fill(username)
  await page.getByLabel('密码', { exact: true }).fill(password)
  await page.getByRole('checkbox').setChecked(true)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
}

/**
 * 定位约定（审核 F8）：部署目标列表按名称升序分页（每页 12 条），用户列表按
 * 用户名升序分页（每页 10 条）。复用 E2E 数据库时新建记录可能不在第 1 页，
 * 因此行定位统一走 findRowAcrossPages 按唯一名称找到行，不依赖顺序/页码。
 */
test('部署目标：创建、检查、启停、删除与管理员限制', async ({ page }) => {
  await login(page)
  // 唯一名称，避免跨运行残留。
  const name = `target-${Date.now()}`

  // 通过真实向导创建目标：预发布、回环地址（允许不带凭据）、/healthz。
  await page.goto('/deploy-targets')
  await page.getByRole('link', { name: '新建部署目标' }).click()
  await expect(page).toHaveURL('/deploy-targets/new')
  await page.getByLabel('名称').fill(name)
  await page.getByLabel('环境').selectOption('staging')
  await page.getByLabel('端点').fill('http://127.0.0.1:8080')
  await page.getByLabel('健康路径').fill('/healthz')
  await page.getByRole('button', { name: '创建', exact: true }).click()
  await expect(page).toHaveURL('/deploy-targets')

  const row = await findRowAcrossPages(page, page.getByRole('row', { name: new RegExp(name) }))
  await expect(row.getByText('预发布')).toBeVisible()

  // 列表行检查连通性：E2E 后端自身 /healthz 返回 2xx。
  await row.getByRole('button', { name: '检查', exact: true }).click()
  await expect(row.getByText(/健康/)).toBeVisible()

  // 详情页：禁用后再启用，状态徽章随之变化。
  await row.getByRole('link', { name: new RegExp(name) }).click()
  await expect(page).toHaveURL(/\/deploy-targets\/[A-Za-z0-9_-]{16,64}$/)
  const targetId = new URL(page.url()).pathname.split('/').pop()!
  await expect(page.getByRole('heading', { name: new RegExp(name) })).toBeVisible()
  await page.getByLabel('状态').selectOption('disabled')
  await page.getByRole('button', { name: '保存修改' }).click()
  await expect(page.getByLabel('状态')).toHaveValue('disabled')
  await expect(page.locator('span').filter({ hasText: /^已禁用$/ })).toBeVisible()
  await page.getByLabel('状态').selectOption('active')
  await page.getByRole('button', { name: '保存修改' }).click()
  await expect(page.getByLabel('状态')).toHaveValue('active')
  await expect(page.locator('span').filter({ hasText: /^启用$/ })).toBeVisible()

  // 删除后回到列表：该行在任一页都不再出现（顺序无关的断言方式是按 id 读
  // 接口得到 404；列表页仍真实加载）。
  await page.getByRole('button', { name: '删除', exact: true }).click()
  await page.getByRole('button', { name: '确认删除' }).click()
  await expect(page).toHaveURL('/deploy-targets')
  await expect(page.getByRole('row', { name: new RegExp(name) })).toHaveCount(0)
  const deleted = await page.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    try {
      await apiRequest(`/deployment-targets/${encodeURIComponent(id)}`)
      return 200
    } catch (error) {
      return (error as { status: number }).status
    }
  }, targetId)
  expect(deleted).toBe(404)

  // 普通成员：管理接口 403，直接访问管理员页面得到无权访问，且没有创建入口。
  const memberName = `target-viewer-${Date.now()}`
  await page.goto('/settings')
  await page.getByRole('button', { name: '创建用户' }).click()
  await page.getByLabel('用户名').fill(memberName)
  await page.getByLabel('显示名').fill('部署目标只读')
  await page.getByLabel('初始密码').fill('Target-viewer-password-2026')
  await page.getByLabel('角色').selectOption('member')
  await submitUserCreation(page)
  const memberRow = await findRowAcrossPages(page, page.getByRole('row', { name: new RegExp(memberName) }))
  await expect(memberRow).toBeVisible()

  const browser = page.context().browser()!
  const memberCtx = await browser.newContext()
  const member = await memberCtx.newPage()
  await login(member, memberName, 'Target-viewer-password-2026')

  await member.goto('/deploy-targets')
  await expect(member.getByText('无权访问')).toBeVisible()
  await expect(member.getByRole('link', { name: '新建部署目标' })).toHaveCount(0)
  // 管理员专属页面在成员侧边栏中不出现（路由守卫与服务端仍各自强制）。
  await expect(member.locator('aside').getByRole('link', { name: '部署目标' })).toHaveCount(0)

  const status = await member.evaluate(async () => {
    const { apiRequest } = await import('/src/stores/session.ts')
    try {
      await apiRequest('/deployment-targets')
      return 200
    } catch (error) {
      return (error as { status: number }).status
    }
  })
  expect(status).toBe(403)
  await memberCtx.close()
})

test('部署目标凭据：配置后仅显示已配置，接口与页面不回显明文', async ({ page }) => {
  await login(page)
  const suffix = Date.now()
  const name = `target-secret-${suffix}`
  const secret = `e2e-target-bearer-${suffix}`

  // 回环地址允许配置凭据；创建后凭据只能以布尔状态出现。
  await page.goto('/deploy-targets')
  await page.getByRole('link', { name: '新建部署目标' }).click()
  await expect(page).toHaveURL('/deploy-targets/new')
  await page.getByLabel('名称').fill(name)
  await page.getByLabel('环境').selectOption('staging')
  await page.getByLabel('端点').fill('http://127.0.0.1:8080')
  await page.getByLabel('健康路径').fill('/healthz')
  await page.getByLabel('凭据').fill(secret)
  await page.getByRole('button', { name: '创建', exact: true }).click()
  await expect(page).toHaveURL('/deploy-targets')

  const row = await findRowAcrossPages(page, page.getByRole('row', { name: new RegExp(name) }))
  await row.getByRole('link', { name: new RegExp(name) }).click()
  await expect(page).toHaveURL(/\/deploy-targets\/[A-Za-z0-9_-]{16,64}$/)
  await expect(page.getByRole('heading', { name: new RegExp(name) })).toBeVisible()

  // 详情页只显示“已配置”状态，替换凭据输入框为空，页面源码不含明文。
  await expect(page.getByText('已配置', { exact: true })).toBeVisible()
  await expect(page.getByLabel('替换凭据')).toHaveValue('')
  expect(await page.content()).not.toContain(secret)

  const targetId = new URL(page.url()).pathname.split('/').pop()!
  const token = await page.evaluate(async () => {
    const { accessTokenForRequest } = await import('/src/stores/session.ts')
    return accessTokenForRequest()
  })
  const auth = { Authorization: `Bearer ${token}` }
  const detail = await page.request.get(`/api/v1/deployment-targets/${targetId}`, { headers: auth })
  expect(detail.status()).toBe(200)
  const detailBody = await detail.text()
  expect(detailBody).toContain('"hasSecret":true')
  expect(detailBody).not.toContain(secret)

  // 列表接口同样只返回 hasSecret，不因列表投影泄露凭据。
  const list = await page.request.get('/api/v1/deployment-targets?limit=100&offset=0', { headers: auth })
  expect(list.status()).toBe(200)
  const listBody = await list.text()
  expect(listBody).toContain(name)
  expect(listBody).not.toContain(secret)
})
