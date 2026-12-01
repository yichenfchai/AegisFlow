import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'
import { createProjectAndGetId, findProjectRow, latestBuildId, login } from './projectHelpers'

/**
 * 构建命令在 POSIX 由 `sh -c`、在 Windows 由 `cmd /c` 执行。Go 的 os/exec 会
 * 为 cmd.exe 转义内嵌双引号，而 cmd 不认这种转义：整段 -e 代码会以带引号的
 * 字符串字面量到达 node 并立即退出。因此 Windows 用无引号形式（cmd 的括号
 * 在简单命令里按字面传递），其他平台保留带引号的等价写法；两者运行同一段
 * node 程序，用 node 而不是平台专有命令，避免依赖 sleep/ping 的差异。
 */
const longRunningCommand =
  process.platform === 'win32' ? 'node -e setTimeout(function(){},15000)' : `node -e "setTimeout(function(){},15000)"`
const failingCommand =
  process.platform === 'win32' ? 'node -e process.exit(3)' : `node -e "process.exit(3)"`

/**
 * 定位约定（审核 F8）：创建向导保留为真实 UI 覆盖，创建成功由 API 按唯一
 * 名称查到 id 证明；项目列表按名称升序分页（每页 12 条），复用 E2E 数据库时
 * 新项目可能不在第 1 页，所以这里用 findProjectRow 在分页列表中按唯一名称找
 * 行，再点击行内「构建」保留列表行触发入口的覆盖。构建列表按创建时间倒序，
 * 刚触发的构建必然是本项目最新一条，可用行定位（不依赖项目列表页）。
 */
async function createProjectWithCommand(page: Page, name: string, command: string): Promise<string> {
  const projectId = await createProjectAndGetId(page, { name, buildCommand: command })
  const row = await findProjectRow(page, name)
  await expect(row.getByText('活跃')).toBeVisible()
  await row.getByRole('button', { name: '构建', exact: true }).click()
  await expect(page).toHaveURL('/builds')
  return projectId
}

/** 打开该项目本用例刚触发的构建详情（构建列表最新一条，BuildNumber 恒为 1）。 */
async function openLatestBuild(page: Page, projectId: string) {
  const buildId = await latestBuildId(page, projectId)
  expect(buildId).not.toBe('')
  // 列表确认刚触发的构建可见（构建列表按创建时间倒序，最新一条在第一页），
  // 然后用 id 深链打开详情，不依赖行的位置。
  await expect(page.getByRole('row', { name: /#1/ }).first()).toBeVisible()
  await page.goto(`/builds/${buildId}`)
  await expect(page).toHaveURL(new RegExp(`/builds/${buildId}$`))
  return buildId
}

test('构建闭环：触发、成功日志与 viewer 只读', async ({ page }) => {
  await login(page)
  // 唯一项目名与用户，避免复用测试库时与上一轮数据冲突。
  const name = `e2e-build-${Date.now()}`

  // 通过真实向导创建带构建命令的项目，再从列表行触发构建。
  const projectID = await createProjectWithCommand(page, name, 'echo e2e-build-ok')
  await expect(page.getByRole('row', { name: new RegExp(name) }).first()).toBeVisible()

  // 构建列表按创建时间倒序：刚触发的构建在第一页；详情页用带 Bearer 的 SSE
  // 流式读取日志（EventSource 无法带 Authorization）。
  const buildRow = page.getByRole('row', { name: new RegExp(name) }).first()
  await expect(buildRow).toBeVisible()
  const eventStream = page.waitForResponse(
    (response) => response.url().includes('/api/v1/builds/') && response.url().includes('/events'),
  )
  await buildRow.getByRole('link', { name: '#1' }).click()
  const streamResponse = await eventStream
  expect(streamResponse.status()).toBe(200)
  expect(streamResponse.headers()['content-type']).toContain('text/event-stream')
  await expect(page).toHaveURL(/\/builds\/[A-Za-z0-9_-]{16,64}$/)

  // 详情页展示命令快照，并通过 SSE 推送到达成功终态与日志。
  await expect(page.getByText('echo e2e-build-ok').first()).toBeVisible()
  await expect(page.getByTestId('build-status')).toHaveText('成功', { timeout: 20_000 })
  // 日志按游标累积：进程输出与收尾系统行都要出现。
  await expect(page.getByText('e2e-build-ok', { exact: true })).toBeVisible({ timeout: 20_000 })
  await expect(page.getByText('build succeeded', { exact: true })).toBeVisible({ timeout: 20_000 })
  // 终态构建没有取消按钮。
  await expect(page.getByRole('button', { name: '取消构建' })).toHaveCount(0)

  // 终态构建可以重试：新构建沿用原分支与项目当前命令，并跳到新构建详情。
  await page.getByRole('button', { name: '重试构建' }).click()
  await expect(page.getByRole('heading', { name: '构建 #2' })).toBeVisible({ timeout: 20_000 })
  await expect(page.getByTestId('build-status')).toHaveText('成功', { timeout: 20_000 })
  await expect(page.getByRole('button', { name: '重试构建' })).toBeVisible()

  // 触发构建写入持久化审计，管理员可在审计页按中文动作看到。断言限定在表格内：
  // 审计筛选下拉里也有同名动作选项，直接 getByText 会先命中隐藏的 <option>。
  await page.goto('/settings')
  await page.getByRole('button', { name: '审计', exact: true }).click()
  const auditTable = page.getByRole('table')
  await expect(auditTable.getByText('触发构建').first()).toBeVisible()
  await expect(auditTable.getByText(/构建:/).first()).toBeVisible()

  // viewer 只读：能看到构建列表/详情，但触发构建被服务端拒绝。
  const username = `build-viewer-${Date.now()}`
  await page.evaluate(async ({ username }) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest('/users', {
      method: 'POST',
      body: JSON.stringify({ username, password: 'Viewer-pass-2026', displayName: '构建只读', role: 'viewer' }),
    })
  }, { username })

  const browser = page.context().browser()!
  const viewerCtx = await browser.newContext()
  const viewer = await viewerCtx.newPage()
  await login(viewer, username, 'Viewer-pass-2026')
  await viewer.goto('/builds')
  // 该项目重试后有两行构建，都是最新创建的；用唯一项目名定位第一行即可。
  await expect(viewer.getByRole('row', { name: new RegExp(name) }).first()).toBeVisible()
  const status = await viewer.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    try {
      await apiRequest(`/projects/${id}/builds`, { method: 'POST', body: '{}' })
      return 201
    } catch (error) {
      return (error as { status: number }).status
    }
  }, projectID)
  expect(status).toBe(403)
  await viewerCtx.close()
})

test('构建运行中取消：状态变为已取消并写入取消日志', async ({ page }) => {
  await login(page)
  const name = `e2e-cancel-${Date.now()}`
  const projectId = await createProjectWithCommand(page, name, longRunningCommand)
  await openLatestBuild(page, projectId)

  // 真实 node 长任务先启动为运行中，再通过 UI 取消；不使用固定 sleep。
  await expect(page.getByTestId('build-status')).toHaveText('运行中', { timeout: 20_000 })
  await page.getByRole('button', { name: '取消构建' }).click()
  await expect(page.getByTestId('build-status')).toHaveText('已取消', { timeout: 20_000 })
  // worker 在取消后写入系统日志（build cancelled），SSE 尾部 flush 后可见。
  await expect(page.getByText('build cancelled', { exact: true })).toBeVisible({ timeout: 20_000 })
  // 终态构建不再提供取消入口。
  await expect(page.getByRole('button', { name: '取消构建' })).toHaveCount(0)
})

test('构建失败：非零退出码记录为失败并带退出码说明', async ({ page }) => {
  await login(page)
  const name = `e2e-fail-${Date.now()}`
  const projectId = await createProjectWithCommand(page, name, failingCommand)
  const buildId = await openLatestBuild(page, projectId)

  await expect(page.getByTestId('build-status')).toHaveText('失败', { timeout: 20_000 })
  // 失败日志来自真实进程退出码，不是伪造的演示文案。
  await expect(page.getByText('build failed: exit status 3', { exact: true })).toBeVisible({ timeout: 20_000 })

  // AI 诊断入口只在失败/取消/中断的构建上出现；provider 未配置时面板展示空态，
  // 不会伪造诊断结果。深链复用同一详情页并自动展开面板。
  await page.getByRole('button', { name: 'AI 诊断' }).click()
  const panel = page.getByRole('region', { name: 'AI 诊断' })
  await expect(panel).toBeVisible()
  await expect(panel.getByText(/还没有诊断/)).toBeVisible()
  await page.goto(`/builds/${buildId}/diagnosis`)
  await expect(page.getByRole('region', { name: 'AI 诊断' })).toBeVisible()
})
