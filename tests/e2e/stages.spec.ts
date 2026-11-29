import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'

const admin = { username: 'e2e-admin', password: 'E2e-admin-password-2026' }

async function login(page: Page) {
  await page.goto('/login')
  await page.getByLabel('用户名', { exact: true }).fill(admin.username)
  await page.getByLabel('密码', { exact: true }).fill(admin.password)
  await page.getByRole('checkbox').setChecked(true)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
}

/** 创建只有名称的项目：多阶段项目允许「构建命令」为空，由阶段列表决定执行内容。 */
async function createProjectWithoutCommand(page: Page, name: string) {
  await page.goto('/')
  await page.getByRole('link', { name: '创建项目' }).click()
  await page.getByLabel('项目名称').fill(name)
  await page.getByRole('button', { name: '创建项目', exact: true }).click()
  await expect(page).toHaveURL('/')
}

/** 在项目编辑页追加并保存阶段列表（真实 UI：添加阶段 → 填名称/命令 → 保存）。 */
async function configureStages(page: Page, projectName: string, stages: { name: string; command: string }[]) {
  const projectRow = page.getByRole('row', { name: new RegExp(projectName) })
  await projectRow.getByRole('link', { name: '编辑' }).click()
  await expect(page).toHaveURL(/\/projects\/[A-Za-z0-9_-]{16,64}\/edit$/)
  for (let index = 0; index < stages.length; index++) {
    await page.getByRole('button', { name: '添加阶段' }).click()
    await page.getByLabel(`阶段 ${index + 1} 名称`).fill(stages[index].name)
    await page.getByLabel(`阶段 ${index + 1} 命令`).fill(stages[index].command)
  }
  await page.getByRole('button', { name: '保存修改' }).click()
  await expect(page).toHaveURL('/')
}

// 批次 H2：多阶段构建成功路径。真实 UI 配置 3 个阶段、触发构建，详情页展示
// 3 个 succeeded 阶段（名称/状态徽章/耗时/退出码），日志按顺序包含三个阶段输出。
test('多阶段构建：按顺序执行 3 个阶段并展示状态与耗时', async ({ page }) => {
  await login(page)
  const name = `e2e-stages-${Date.now()}`
  await createProjectWithoutCommand(page, name)
  await configureStages(page, name, [
    { name: 'compile', command: 'echo stage-one' },
    { name: 'test', command: 'echo stage-two' },
    { name: 'package', command: 'echo stage-three' },
  ])

  const projectRow = page.getByRole('row', { name: new RegExp(name) })
  await projectRow.getByRole('button', { name: '构建', exact: true }).click()
  await expect(page).toHaveURL('/builds')
  const buildRow = page.getByRole('row', { name: new RegExp(name) })
  await buildRow.getByRole('link', { name: '#1' }).click()
  await expect(page).toHaveURL(/\/builds\/[A-Za-z0-9_-]{16,64}$/)

  await expect(page.getByTestId('build-status')).toHaveText('成功', { timeout: 20_000 })
  await expect(page.getByRole('heading', { name: '构建阶段' })).toBeVisible()
  const stageRows = page.getByTestId('build-stage')
  await expect(stageRows).toHaveCount(3)
  const names = ['compile', 'test', 'package']
  for (let index = 0; index < names.length; index++) {
    const stageRow = stageRows.nth(index)
    await expect(stageRow.getByText(names[index], { exact: true })).toBeVisible()
    await expect(stageRow.getByTestId('stage-status')).toHaveText('成功')
    await expect(stageRow.getByTestId('stage-duration')).toContainText('耗时')
    await expect(stageRow.getByTestId('stage-duration')).not.toContainText('—')
    await expect(stageRow.getByTestId('stage-exit-code')).toHaveText('退出码 0')
  }

  // 三个阶段都真实执行：各自进程输出按顺序到达日志。
  await expect(page.getByText('stage-one', { exact: true })).toBeVisible({ timeout: 20_000 })
  await expect(page.getByText('stage-two', { exact: true })).toBeVisible({ timeout: 20_000 })
  await expect(page.getByText('stage-three', { exact: true })).toBeVisible({ timeout: 20_000 })

  // 阶段配置已持久化：重新进入编辑页能看到保存的顺序与命令。
  await page.goto('/')
  await page.getByRole('row', { name: new RegExp(name) }).getByRole('link', { name: '编辑' }).click()
  await expect(page.getByLabel('阶段 1 名称')).toHaveValue('compile')
  await expect(page.getByLabel('阶段 2 命令')).toHaveValue('echo stage-two')
  await expect(page.getByLabel('阶段 3 名称')).toHaveValue('package')
})

// 批次 H2：第 3 阶段 exit 1。构建 failed；前两个阶段 succeeded、第三个 failed、
// 第四个 skipped；第四个阶段从未启动（没有 stage 4/4 日志、没有输出、耗时为 —）。
test('多阶段构建失败：第三个阶段失败后跳过第四个阶段', async ({ page }) => {
  await login(page)
  const name = `e2e-stages-fail-${Date.now()}`
  await createProjectWithoutCommand(page, name)
  await configureStages(page, name, [
    { name: 'one', command: 'echo stage-one' },
    { name: 'two', command: 'echo stage-two' },
    { name: 'three', command: 'exit 1' },
    { name: 'four', command: 'echo stage-four-not-run' },
  ])

  const projectRow = page.getByRole('row', { name: new RegExp(name) })
  await projectRow.getByRole('button', { name: '构建', exact: true }).click()
  await expect(page).toHaveURL('/builds')
  const buildRow = page.getByRole('row', { name: new RegExp(name) })
  await buildRow.getByRole('link', { name: '#1' }).click()
  await expect(page).toHaveURL(/\/builds\/[A-Za-z0-9_-]{16,64}$/)

  await expect(page.getByTestId('build-status')).toHaveText('失败', { timeout: 20_000 })
  const stageRows = page.getByTestId('build-stage')
  await expect(stageRows).toHaveCount(4)
  const statuses = ['成功', '成功', '失败', '已跳过']
  for (let index = 0; index < statuses.length; index++) {
    await expect(stageRows.nth(index).getByTestId('stage-status')).toHaveText(statuses[index])
  }
  await expect(stageRows.nth(2).getByTestId('stage-exit-code')).toHaveText('退出码 1')
  // skipped 阶段没有进程结果：没有退出码，耗时显示 —。
  await expect(stageRows.nth(3).getByTestId('stage-exit-code')).toHaveCount(0)
  await expect(stageRows.nth(3).getByTestId('stage-duration')).toHaveText('耗时 —')

  // 前两个阶段的输出到达日志；第四个阶段从未执行，没有其输出与启动日志行。
  await expect(page.getByText('stage-one', { exact: true })).toBeVisible({ timeout: 20_000 })
  await expect(page.getByText('stage-two', { exact: true })).toBeVisible({ timeout: 20_000 })
  await expect(page.getByText('stage-four-not-run', { exact: true })).toHaveCount(0)
  await expect(page.getByText(/stage 4\/4/)).toHaveCount(0)
})
