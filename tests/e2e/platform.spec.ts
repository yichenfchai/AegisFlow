import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'
import { randomBytes } from 'node:crypto'

/**
 * 批次 G2 端到端验收：平台控制台（部署级租户管理）与 `/t/:tenantSlug` 租户
 * 路径深链。
 *
 * E2E webServer 注入 `AEGIS_BOOTSTRAP_PLATFORM_ADMIN=true`，因此首次 bootstrap
 * 的 e2e-admin 就是平台管理员；普通成员账号仍由平台管理员通过真实用户接口创建，
 * 用于验证「无平台入口 / 深链守卫 / 401 与 403」。
 *
 * 用例 1：登录后出现平台控制台入口；/platform/tenants 跨租户列出 default 与计数；
 *         UI 新建租户 C（唯一 slug、管理员邮箱/密码）成功且不回显密码；列表出现 C；
 *         停用 C（确认）后 C 管理员登录被拒（中文提示）；再激活后 C 管理员登录成功。
 * 用例 2：非平台管理员无平台入口、直接访问被既有「无权访问」守卫拒绝；/t/default
 *         未登录 → /login 且工作空间标识预填；已登录 → 首页；/t/<other> 登录态显示
 *         不一致提示且不自动退出，「重新登录」退出后跳转预填登录页。
 */
test.describe.configure({ timeout: 180_000 })

const admin = { username: 'e2e-admin', password: 'E2e-admin-password-2026' }
const suffix = randomBytes(4).toString('hex')
const tenantC = {
  slug: `e2e-c-${suffix}`,
  name: `E2E 平台租户 C ${suffix}`,
  adminEmail: `c-admin-${suffix}@e2e.example`,
  adminPassword: `C-admin-password-${suffix}`,
  // 用户名由邮箱 local part 派生（与服务端一致）。
  adminUsername: `c-admin-${suffix}`,
}
const tenantD = { slug: `e2e-d-${suffix}`, name: `E2E 平台租户 D ${suffix}` }
const member = { username: `e2e-member-${suffix}`, password: `Member-password-${suffix}` }

async function login(page: Page, username: string, password: string, tenantSlug?: string) {
  await page.goto(tenantSlug ? `/login?tenant=${encodeURIComponent(tenantSlug)}` : '/login')
  if (tenantSlug) {
    await expect(page.getByLabel('工作空间标识', { exact: true })).toHaveValue(tenantSlug)
  }
  await page.getByLabel('用户名', { exact: true }).fill(username)
  await page.getByLabel('密码', { exact: true }).fill(password)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
}

/** 头像菜单 → 退出登录 → 确认（与既有鉴权用例相同的真实退出路径）。 */
async function logout(page: Page) {
  await page.getByRole('button', { name: '打开用户菜单' }).click()
  await page.getByRole('menuitem', { name: '退出登录' }).click()
  await page.getByRole('button', { name: '确认退出' }).click()
  await expect(page).toHaveURL(/\/login/)
}

async function createUserOverAPI(page: Page, input: { username: string; password: string; role: string }) {
  return page.evaluate(async (payload) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<{ id: string; username: string }>('/users', {
      method: 'POST',
      body: JSON.stringify(payload),
    })
  }, input)
}

/** 用平台管理员会话在页面上下文里调用真实平台 API 创建第二租户（深链不一致场景）。 */
async function createTenantOverAPI(page: Page, input: { slug: string; name: string }) {
  return page.evaluate(async (payload) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<{
      tenant: { id: string; slug: string; name: string; userCount: number; projectCount: number }
      admin: { username: string; email: string }
    }>('/platform/tenants', {
      method: 'POST',
      body: JSON.stringify({
        slug: payload.slug,
        name: payload.name,
        adminEmail: `${payload.slug}@e2e.example`,
        adminPassword: 'Derived-tenant-password-2026',
      }),
    })
  }, input)
}

test('平台管理员：控制台可见、新建租户、停用/激活与管理员登录', async ({ page }) => {
  await login(page, admin.username, admin.password)
  // 仅平台管理员显示「平台控制台」入口（批 G2）。
  await expect(page.getByRole('link', { name: '平台控制台' })).toBeVisible()
  await page.getByRole('link', { name: '平台控制台' }).click()
  await expect(page).toHaveURL('/platform/tenants')
  await expect(page.getByRole('heading', { name: '平台控制台' })).toBeVisible()

  // 默认工作空间行：名称、状态与（至少 1 个用户的）计数可见。
  const defaultRow = page.getByRole('row', { name: /default/ })
  await expect(defaultRow).toBeVisible()
  await expect(defaultRow.getByText('Default', { exact: true })).toBeVisible()
  await expect(defaultRow.getByText('启用', { exact: true })).toBeVisible()
  // userCount/projectCount 由服务端按租户统计并渲染为数字列。
  await expect(defaultRow.locator('td').nth(2)).toHaveText(/^[0-9]+$/)
  await expect(defaultRow.locator('td').nth(3)).toHaveText(/^[0-9]+$/)

  // UI 新建租户 C：slug/name/管理员邮箱/密码 + 确认。
  await page.getByRole('button', { name: '新建租户' }).click()
  const dialog = page.getByRole('dialog', { name: '新建工作空间' })
  await expect(dialog).toBeVisible()
  await dialog.getByLabel('工作空间标识（slug）').fill(tenantC.slug)
  await dialog.getByLabel('名称').fill(tenantC.name)
  await dialog.getByLabel('管理员邮箱').fill(tenantC.adminEmail)
  await dialog.getByLabel('管理员密码', { exact: true }).fill(tenantC.adminPassword)
  await dialog.getByLabel('确认管理员密码').fill(tenantC.adminPassword)
  await dialog.getByRole('button', { name: '创建', exact: true }).click()

  // 成功提示展示初始管理员账号信息，但绝不回显密码。
  const notice = page.getByRole('status').filter({ hasText: '已创建工作空间' })
  await expect(notice).toBeVisible()
  await expect(notice).toContainText(tenantC.adminUsername)
  await expect(notice).toContainText(tenantC.adminEmail)
  await expect(page.getByRole('dialog', { name: '新建工作空间' })).toHaveCount(0)
  await expect(page.getByText(tenantC.adminPassword)).toHaveCount(0)

  const row = page.getByRole('row', { name: new RegExp(tenantC.slug) })
  await expect(row).toBeVisible()
  await expect(row.getByText(tenantC.name)).toBeVisible()
  await expect(row.getByText('启用')).toBeVisible()
  // 新建租户恰好 1 个用户（初始管理员）、0 个项目。
  await expect(row.locator('td').nth(2)).toHaveText('1')
  await expect(row.locator('td').nth(3)).toHaveText('0')
  // 行内提供该租户的登录入口深链。
  await expect(row.getByRole('link', { name: '登录入口' })).toHaveAttribute('href', `/t/${tenantC.slug}`)

  // 停用租户 C（确认对话框）。
  await row.getByRole('button', { name: '停用' }).click()
  await page.getByRole('button', { name: '确认停用' }).click()
  await expect(page.getByRole('status').filter({ hasText: '已停用' })).toBeVisible()
  await expect(page.getByRole('row', { name: new RegExp(tenantC.slug) }).getByText('已停用')).toBeVisible()

  // 停用后 C 管理员登录被拒：登录页只显示本地化中文提示，不泄露租户状态。
  await logout(page)
  await page.goto(`/login?tenant=${encodeURIComponent(tenantC.slug)}`)
  await page.getByLabel('用户名', { exact: true }).fill(tenantC.adminUsername)
  await page.getByLabel('密码', { exact: true }).fill(tenantC.adminPassword)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page.getByRole('alert')).toContainText('账号、密码错误或会话已过期')
  await expect(page).toHaveURL(/\/login/)

  // 平台管理员重新登录并激活 C。
  await login(page, admin.username, admin.password)
  await page.goto('/platform/tenants')
  const suspendedRow = page.getByRole('row', { name: new RegExp(tenantC.slug) })
  await expect(suspendedRow.getByText('已停用')).toBeVisible()
  await suspendedRow.getByRole('button', { name: '激活' }).click()
  await page.getByRole('button', { name: '确认激活' }).click()
  await expect(page.getByRole('status').filter({ hasText: '已激活' })).toBeVisible()
  await logout(page)

  // 激活后 C 管理员可以登录，顶栏展示该工作空间。
  await login(page, tenantC.adminUsername, tenantC.adminPassword, tenantC.slug)
  const tenantIndicator = page.getByTestId('current-tenant')
  await expect(tenantIndicator).toBeVisible()
  await expect(tenantIndicator).toContainText(tenantC.name)
  await expect(tenantIndicator).toHaveAttribute('title', tenantC.slug)
  // C 管理员不是平台管理员：看不到平台控制台入口。
  await expect(page.getByRole('link', { name: '平台控制台' })).toHaveCount(0)
  await logout(page)
})

test('非平台管理员：无入口、平台页被守卫拒绝、租户深链三态', async ({ page }) => {
  // 1) 未登录访问 /t/default → 登录页且工作空间标识预填。
  await page.goto('/t/default')
  await expect(page).toHaveURL(/\/login\?tenant=default/)
  await expect(page.getByLabel('工作空间标识', { exact: true })).toHaveValue('default')

  // 平台管理员创建普通成员账号（真实 /users 接口）。
  await login(page, admin.username, admin.password)
  await createUserOverAPI(page, { ...member, role: 'member' })
  await logout(page)

  // 2) 成员登录：无平台控制台入口；直接深链平台页得到既有「无权访问」守卫。
  await login(page, member.username, member.password, 'default')
  await expect(page.getByRole('link', { name: '平台控制台' })).toHaveCount(0)
  await page.goto('/platform/tenants')
  await expect(page.getByRole('heading', { name: '无权访问' })).toBeVisible()
  await expect(page.getByText('此页面仅平台管理员可访问')).toBeVisible()

  // 3) 已登录且租户匹配的深链回到首页。
  await page.goto('/t/default')
  await expect(page).toHaveURL('/')

  // 4) 平台管理员创建租户 D，供「登录态租户不匹配」场景使用。
  await logout(page)
  await login(page, admin.username, admin.password)
  const created = await createTenantOverAPI(page, tenantD)
  expect(created.tenant.slug).toBe(tenantD.slug)
  expect(created.tenant.userCount).toBe(1)
  await logout(page)

  // 5) 成员登录后访问 /t/<D>：显示清晰的不一致提示，不自动退出当前会话。
  await login(page, member.username, member.password, 'default')
  await page.goto(`/t/${tenantD.slug}`)
  await expect(page.getByRole('heading', { name: '当前登录的工作空间与链接不一致' })).toBeVisible()
  await expect(page.locator('dt').filter({ hasText: '当前工作空间' })).toBeVisible()
  await expect(page.locator('dt').filter({ hasText: '链接指向' })).toBeVisible()
  await expect(page.getByRole('link', { name: '返回首页' })).toBeVisible()
  // 未自动退出：当前会话仍可调用 /auth/me。
  const stillAuthenticated = await page.evaluate(async () => {
    const { apiRequest } = await import('/src/stores/session.ts')
    const me = await apiRequest<{ username: string }>('/auth/me')
    return me.username
  })
  expect(stillAuthenticated).toBe(member.username)

  // 「重新登录」：退出后跳转预填目标工作空间的登录页（不是自动切换租户）。
  await page.getByRole('button', { name: '重新登录' }).click()
  await expect(page).toHaveURL(new RegExp(`/login\\?tenant=${tenantD.slug}`))
  await expect(page.getByLabel('工作空间标识', { exact: true })).toHaveValue(tenantD.slug)
})
