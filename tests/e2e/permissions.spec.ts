import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'
import { createProjectAndGetId, findProjectRow, login } from './projectHelpers'

async function createMember(page: Page, username: string) {
  await page.evaluate(async ({ username }) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest('/users', {
      method: 'POST',
      body: JSON.stringify({ username, password: 'Member-pass-2026', displayName: username, role: 'member' }),
    })
  }, { username })
}

/**
 * 定位约定（审核 F8）：项目创建保留真实向导覆盖，创建成功由 API 按唯一名称
 * 查到 id 证明；项目列表按名称升序分页（每页 12 条），复用 E2E 数据库时新项目
 * 可能不在第 1 页，因此成员页/构建入口用 findProjectRow 在分页列表里按唯一
 * 名称找行（被测交互本身就是行内链接/按钮），其余用 id 深链。
 */
test('项目可见性与成员：私有项目、邀请、非成员不可见、maintainer 才可写', async ({ page }) => {
  await login(page)
  const suffix = Date.now()
  const name = `e2e-private-${suffix}`
  // 两个普通 member：一个将被邀请为查看者，一个保持局外人。先建账号，
  // 成员页的用户下拉在挂载时读取一次目录。
  const viewerName = `perm-viewer-${suffix}`
  const outsiderName = `perm-outsider-${suffix}`
  await createMember(page, viewerName)
  await createMember(page, outsiderName)

  // 通过向导创建私有项目（返回 id，后续不依赖项目列表行/顺序）。
  const projectID = await createProjectAndGetId(page, {
    name,
    buildCommand: 'echo private-ok',
    visibility: 'private',
  })

  // 列表行仍是产品入口：定位到本用例的行，断言私有徽章并点击「成员」。
  const projectRow = await findProjectRow(page, name)
  await expect(projectRow.getByText('私有')).toBeVisible()
  await projectRow.getByRole('link', { name: '成员' }).click()
  await expect(page).toHaveURL(new RegExp(`/projects/${projectID}/members$`))
  await expect(page.getByRole('heading', { name: new RegExp(`${name} · 成员`) })).toBeVisible()
  const creatorRow = page.getByRole('row', { name: /e2e-admin/ })
  await expect(creatorRow).toContainText('创建者')
  await expect(creatorRow).toContainText('维护者')

  // 两个普通 member 已在开头创建；这里只做邀请与验证。
  await page.getByLabel('用户', { exact: true }).selectOption({ label: viewerName })
  await page.getByLabel('角色', { exact: true }).selectOption('viewer')
  await page.getByRole('button', { name: '添加成员' }).click()
  const viewerRow = page.getByRole('row', { name: new RegExp(viewerName) })
  await expect(viewerRow).toContainText('查看者')

  const browser = page.context().browser()!

  // 非成员直接访问成员页 URL：得到「未找到」，不暴露项目存在。
  const outsiderCtx = await browser.newContext()
  const outsider = await outsiderCtx.newPage()
  await login(outsider, outsiderName, 'Member-pass-2026')
  await outsider.goto(`/projects/${projectID}/members`)
  await expect(outsider.getByText(/未找到该项目/)).toBeVisible()
  await outsiderCtx.close()

  // 查看者成员：能进成员页，但没有管理控件，且触发构建被服务端拒绝。
  const viewerCtx = await browser.newContext()
  const viewer = await viewerCtx.newPage()
  await login(viewer, viewerName, 'Member-pass-2026')
  await viewer.goto(`/projects/${projectID}/members`)
  await expect(viewer.getByRole('heading', { name: new RegExp(`${name} · 成员`) })).toBeVisible()
  await expect(viewer.getByRole('button', { name: '添加成员' })).toHaveCount(0)
  const forbidden = await viewer.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    try {
      await apiRequest(`/projects/${id}/builds`, { method: 'POST', body: '{}' })
      return { status: 201, message: '' }
    } catch (error) {
      const apiError = error as { status: number; message: string }
      return { status: apiError.status, message: apiError.message }
    }
  }, projectID)
  expect(forbidden.status).toBe(403)
  // 403 的展示文案来自统一错误码映射（中文），后端英文 message 不会泄露。
  expect(forbidden.message).toBe('当前账号没有执行该操作的权限')
  await viewerCtx.close()

  // 提升为维护者后，同一个账号可以在项目列表行触发构建（行按唯一名称定位）。
  await viewerRow.getByRole('button', { name: '设为维护者' }).click()
  await expect(viewerRow).toContainText('维护者')

  const maintainerCtx = await browser.newContext()
  const maintainer = await maintainerCtx.newPage()
  await login(maintainer, viewerName, 'Member-pass-2026')
  const row = await findProjectRow(maintainer, name)
  await expect(row).toBeVisible()
  await row.getByRole('button', { name: '构建', exact: true }).click()
  await expect(maintainer).toHaveURL('/builds')
  // 构建列表按创建时间倒序：刚触发的构建在第一页。
  await expect(maintainer.getByRole('row', { name: new RegExp(name) }).first()).toBeVisible()
  await maintainerCtx.close()
})
