import { expect, type Locator, type Page } from '@playwright/test'

/**
 * 项目/E2E 数据定位辅助。
 *
 * 背景（审核 F8）：项目列表按名称升序、每页 12 条；列表页还有用户（每页 10 条、
 * 按用户名升序）、部署目标（按名称升序）等分页列表。这些是既有产品行为，不是
 * 缺陷。复用 E2E 数据库连续运行时（不 reset 的第二遍），新建资源的名称/时间戳
 * 排序可能落到第 2 页之后，因此用例不应依赖“新建行出现在第 1 页/某个位置”。
 *
 * 约定：
 * - 项目创建保留真实 UI 向导覆盖；创建成功由“API 按唯一名称查到 id”证明。
 * - 需要继续操作项目时一律用 id 深链（编辑页/策略页/成员页），不用列表行导航。
 * - 只有被测交互本身就是“列表行上的按钮/链接”（触发构建、归档、成员入口）时，
 *   才用 findProjectRow 在分页列表中按唯一名称找到该行；它不假设行在固定页。
 */

export const admin = { username: 'e2e-admin', password: 'E2e-admin-password-2026' }

export async function login(page: Page, username = admin.username, password = admin.password) {
  await page.goto('/login')
  await page.getByLabel('用户名', { exact: true }).fill(username)
  await page.getByLabel('密码', { exact: true }).fill(password)
  await page.getByRole('checkbox').setChecked(true)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
}

/** 项目创建向导可填写的字段（未提供的字段保持默认值）。 */
export interface ProjectFields {
  name: string
  description?: string
  repoUrl?: string
  defaultBranch?: string
  buildCommand?: string
  visibility?: 'public' | 'private'
}

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

/** 通过真实创建向导创建项目（保留 UI 覆盖），返回 API 按唯一名称查到的 id。 */
export async function createProjectAndGetId(page: Page, fields: ProjectFields): Promise<string> {
  await page.goto('/')
  await page.getByRole('link', { name: '创建项目' }).click()
  await page.getByLabel('项目名称').fill(fields.name)
  if (fields.description) await page.getByLabel('描述').fill(fields.description)
  if (fields.repoUrl) await page.getByLabel('仓库地址 / 本地路径').fill(fields.repoUrl)
  if (fields.defaultBranch) await page.getByLabel('默认分支').fill(fields.defaultBranch)
  if (fields.buildCommand) await page.getByLabel('构建命令').fill(fields.buildCommand)
  if (fields.visibility) await page.getByLabel('可见性').selectOption(fields.visibility)
  await page.getByRole('button', { name: '创建项目', exact: true }).click()
  await expect(page).toHaveURL('/')
  // 创建成功的证明：项目已按唯一名称出现在 API 结果里（不依赖列表行/顺序）。
  const projectId = await findProjectId(page, fields.name)
  expect(projectId).not.toBe('')
  return projectId
}

/** 按唯一名称查询项目 id（GET /projects?limit=100）。 */
export async function findProjectId(page: Page, name: string): Promise<string> {
  return page.evaluate(async (projectName) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    const result = await apiRequest<{ items: { id: string; name: string }[] }>('/projects?limit=100&offset=0')
    return result.items.find((item) => item.name === projectName)?.id ?? ''
  }, name)
}

/** 直接用 id 打开项目编辑页（不经过项目列表）。 */
export async function gotoProjectEdit(page: Page, projectId: string) {
  await page.goto(`/projects/${projectId}/edit`)
  await expect(page).toHaveURL(new RegExp(`/projects/${escapeRegExp(projectId)}/edit$`))
}

/** 直接用 id 打开项目成员页。 */
export async function gotoProjectMembers(page: Page, projectId: string) {
  await page.goto(`/projects/${projectId}/members`)
  await expect(page).toHaveURL(new RegExp(`/projects/${escapeRegExp(projectId)}/members$`))
}

/** 直接用 id 打开项目策略页。 */
export async function gotoProjectPolicy(page: Page, projectId: string) {
  await page.goto(`/projects/${projectId}/policy`)
  await expect(page).toHaveURL(new RegExp(`/projects/${escapeRegExp(projectId)}/policy$`))
}

/**
 * 在分页数据表中查找一行：只在当前页找不到时点“下一页”，直到找到或没有下一页。
 * 既适用于项目列表（每页 12 条、名称升序），也适用于用户/部署目标等分页列表；
 * 调用方负责先导航到目标列表页。不假设目标行位于任何固定页。
 *
 * 两个细节（复用数据库的第二遍尤其重要）：
 * 1. 先等首行渲染再判断“有没有下一页”：列表加载中只渲染“加载中...”，此时分页
 *    按钮尚未出现；若把它当成最后一页会过早放弃。
 * 2. 刚创建记录时列表可能仍在后台刷新（创建 → invalidate → 重新请求），目标记录
 *    可能晚一拍才出现在第 1 页，而遍历已翻到下一页。因此整轮遍历没找到时重新
 *    加载列表（回到第 1 页）再试，最多 3 轮；最后仍找不到才断言失败。
 */
export async function findRowAcrossPages(page: Page, row: Locator, maxPages = 50): Promise<Locator> {
  for (let pass = 0; pass < 3; pass++) {
    if (pass > 0) {
      await page.reload()
    }
    const firstRow = page.locator('tbody tr').first()
    await expect(firstRow).toBeVisible({ timeout: 15_000 })
    for (let attempt = 0; attempt < maxPages; attempt++) {
      const match = row.first()
      if ((await row.count()) > 0) {
        await expect(match).toBeVisible()
        return match
      }
      const next = page.getByRole('button', { name: '下一页' })
      if ((await next.count()) === 0 || (await next.isDisabled())) break
      const response = page.waitForResponse(
        (candidate) => candidate.request().method() === 'GET' && candidate.url().includes('/api/v1/'),
      )
      await next.click()
      await response
      await expect(firstRow).toBeVisible({ timeout: 15_000 })
    }
  }
  await expect(row.first()).toBeVisible()
  return row.first()
}

/**
 * 在项目列表中按唯一名称找到项目行。仅用于被测交互本身就是列表行按钮/链接的
 * 用例（触发构建、归档/恢复、成员入口）；其余导航用 gotoProject* 深链。
 */
export async function findProjectRow(page: Page, name: string): Promise<Locator> {
  await page.goto('/')
  return findRowAcrossPages(page, page.getByRole('row', { name: new RegExp(escapeRegExp(name)) }))
}

/** 通过真实接口触发构建，返回新构建 id（不经过项目列表）。 */
export async function triggerBuildViaAPI(page: Page, projectId: string): Promise<string> {
  return page.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    const build = await apiRequest<{ id: string }>(`/projects/${encodeURIComponent(id)}/builds`, {
      method: 'POST',
      body: '{}',
    })
    return build.id
  }, projectId)
}

/**
 * 点击设置页「创建用户」表单的「创建」并等待真实 POST /api/v1/users 返回 201。
 * 同时断言创建成功（不再只靠后续列表行间接证明），并避免“创建请求尚未完成就
 * 重新加载列表”的竞态——那会让刚创建的用户在后续定位时暂时不存在。
 */
export async function submitUserCreation(page: Page) {
  const created = page.waitForResponse(
    (candidate) =>
      candidate.request().method() === 'POST' && new URL(candidate.url()).pathname === '/api/v1/users',
  )
  await page.getByRole('button', { name: '创建', exact: true }).click()
  const response = await created
  expect(response.status()).toBe(201)
}

/** 从项目列表行点击「构建」（保留列表行触发入口的覆盖），返回新构建 id。 */
export async function triggerBuildFromProjectRow(page: Page, name: string, projectId: string): Promise<string> {
  const row = await findProjectRow(page, name)
  await row.getByRole('button', { name: '构建', exact: true }).click()
  await expect(page).toHaveURL('/builds')
  const buildId = await latestBuildId(page, projectId)
  expect(buildId).not.toBe('')
  return buildId
}

/** 该项目最新一条构建的 id（服务端按创建时间倒序）。 */
export async function latestBuildId(page: Page, projectId: string): Promise<string> {
  return page.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    const result = await apiRequest<{ items: { id: string }[] }>(
      `/builds?limit=50&offset=0&projectId=${encodeURIComponent(id)}`,
    )
    return result.items[0]?.id ?? ''
  }, projectId)
}

/** 在项目列表行触发构建并打开该构建详情页，返回构建 id。 */
export async function triggerAndOpenBuildFromProjectRow(
  page: Page,
  name: string,
  projectId: string,
): Promise<string> {
  const buildId = await triggerBuildFromProjectRow(page, name, projectId)
  await page.goto(`/builds/${buildId}`)
  await expect(page).toHaveURL(new RegExp(`/builds/${escapeRegExp(buildId)}$`))
  return buildId
}
