import { readFile } from 'node:fs/promises'
import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'

const admin = { username: 'e2e-admin', password: 'E2e-admin-password-2026' }

/**
 * 批次 H3：构建产物端到端验收。webServer 注入 AEGIS_ARTIFACT_DIR（Node 的
 * os.tmpdir()+path 生成跨平台唯一目录，后端启动时创建），因此这里走真实的
 * 收集 -> 落库 -> 列表 -> 带 Authorization 的 Blob 下载链路。
 */
async function login(page: Page) {
  await page.goto('/login')
  await page.getByLabel('用户名', { exact: true }).fill(admin.username)
  await page.getByLabel('密码', { exact: true }).fill(admin.password)
  await page.getByRole('checkbox').setChecked(true)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
}

/** 通过真实向导创建带单条构建命令的项目（名称全局唯一，避免上一轮残留）。 */
async function createProjectWithCommand(page: Page, name: string, command: string) {
  await page.goto('/')
  await page.getByRole('link', { name: '创建项目' }).click()
  await page.getByLabel('项目名称').fill(name)
  await page.getByLabel('构建命令').fill(command)
  await page.getByRole('button', { name: '创建项目', exact: true }).click()
  await expect(page).toHaveURL('/')
  await expect(page.getByRole('row', { name: new RegExp(name) })).toBeVisible()
}

/** 在项目编辑页通过「构建产物」编辑器保存 artifactPaths。 */
async function configureArtifactPaths(page: Page, projectName: string, paths: string[]) {
  const projectRow = page.getByRole('row', { name: new RegExp(projectName) })
  await projectRow.getByRole('link', { name: '编辑' }).click()
  await expect(page).toHaveURL(/\/projects\/[A-Za-z0-9_-]{16,64}\/edit$/)
  await expect(page.getByRole('heading', { name: '构建产物' })).toBeVisible()
  for (const path of paths) {
    await page.getByLabel('产物路径（相对 glob）').fill(path)
    await page.getByRole('button', { name: '添加产物路径' }).click()
  }
  await page.getByRole('button', { name: '保存修改' }).click()
  await expect(page).toHaveURL('/')
  await expect(page.getByText(`项目「${projectName}」已更新`)).toBeVisible()
}

/** 从项目行触发构建并打开第一号构建详情。 */
async function triggerAndOpenBuild(page: Page, projectName: string) {
  const projectRow = page.getByRole('row', { name: new RegExp(projectName) })
  await projectRow.getByRole('button', { name: '构建', exact: true }).click()
  await expect(page).toHaveURL('/builds')
  const buildRow = page.getByRole('row', { name: new RegExp(projectName) })
  await expect(buildRow).toBeVisible()
  await buildRow.getByRole('link', { name: '#1' }).click()
  await expect(page).toHaveURL(/\/builds\/[A-Za-z0-9_-]{16,64}$/)
}

// 命令在 POSIX 由 sh -c、Windows 由 cmd /c 执行：mkdir + 重定向在两者都可用，
// echo 在不同平台分别写入 LF/CRLF，因此内容断言用包含而不是全等。
const artifactCommand = 'mkdir out && echo hello-artifact> out/report.txt'

test('构建产物：成功构建展示文件并可从详情页下载', async ({ page }) => {
  await login(page)
  const name = `e2e-artifact-${Date.now()}`
  await createProjectWithCommand(page, name, artifactCommand)
  await configureArtifactPaths(page, name, ['out/**'])
  await triggerAndOpenBuild(page, name)

  // 构建真实成功后才收集产物：行数、名称与大小都来自真实存储。
  await expect(page.getByTestId('build-status')).toHaveText('成功', { timeout: 20_000 })
  await expect(page.getByRole('heading', { name: '构建产物' })).toBeVisible()
  const artifactRow = page.getByTestId('artifact-row')
  await expect(artifactRow).toHaveCount(1)
  await expect(artifactRow.getByTestId('artifact-name')).toHaveText('report.txt')
  await expect(artifactRow.getByTestId('artifact-size')).toContainText(/\d/)
  await expect(page.getByTestId('artifacts-empty')).toHaveCount(0)

  // 下载走带 Authorization 的 fetch→Blob，token 不进 URL；浏览器收到 download
  // 事件，文件名来自产物名，内容就是构建命令写下的真实字节。
  const downloadPromise = page.waitForEvent('download')
  await artifactRow.getByRole('button', { name: /下载产物 report\.txt/ }).click()
  const download = await downloadPromise
  expect(download.suggestedFilename()).toContain('report.txt')
  const downloadPath = await download.path()
  expect(downloadPath).not.toBeNull()
  const content = await readFile(downloadPath!, 'utf8')
  expect(content).toContain('hello-artifact')
})

test('构建产物：配置了产物路径但未匹配时显示空态', async ({ page }) => {
  await login(page)
  const name = `e2e-artifact-empty-${Date.now()}`
  await createProjectWithCommand(page, name, 'echo no-files-produced')
  await configureArtifactPaths(page, name, ['dist/**'])
  await triggerAndOpenBuild(page, name)

  await expect(page.getByTestId('build-status')).toHaveText('成功', { timeout: 20_000 })
  // 项目配置了 artifactPaths，空列表的含义是「未匹配到产物」，而不是失败。
  await expect(page.getByTestId('artifacts-empty')).toHaveText('未匹配到产物')
  await expect(page.getByTestId('artifact-row')).toHaveCount(0)
  // 构建日志里有服务端收集步骤的明确提示，便于排查 glob。
  await expect(page.getByText('no artifacts matched the configured artifact paths', { exact: true })).toBeVisible({
    timeout: 20_000,
  })
})
