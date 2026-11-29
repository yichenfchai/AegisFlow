import { readFile } from 'node:fs/promises'
import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'
import {
  createProjectAndGetId,
  gotoProjectEdit,
  login,
  triggerAndOpenBuildFromProjectRow,
} from './projectHelpers'

/**
 * 批次 H3：构建产物端到端验收。webServer 注入 AEGIS_ARTIFACT_DIR（Node 的
 * os.tmpdir()+path 生成跨平台唯一目录，后端启动时创建），因此这里走真实的
 * 收集 -> 落库 -> 列表 -> 带 Authorization 的 Blob 下载链路。
 *
 * 定位约定（审核 F8）：项目创建保留真实向导覆盖，创建成功由 API 按唯一名称
 * 查到 id 证明；配置与重新进入一律用 id 深链，触发构建仍走项目列表行按钮
 * （findProjectRow 在分页列表中按唯一名称找行，不假设行在第一页）。
 */
async function configureArtifactPaths(page: Page, projectId: string, projectName: string, paths: string[]) {
  await gotoProjectEdit(page, projectId)
  await expect(page.getByRole('heading', { name: '构建产物' })).toBeVisible()
  for (const path of paths) {
    await page.getByLabel('产物路径（相对 glob）').fill(path)
    await page.getByRole('button', { name: '添加产物路径' }).click()
  }
  await page.getByRole('button', { name: '保存修改' }).click()
  await expect(page).toHaveURL('/')
  await expect(page.getByText(`项目「${projectName}」已更新`)).toBeVisible()
}

// 命令在 POSIX 由 sh -c、Windows 由 cmd /c 执行：mkdir + 重定向在两者都可用，
// echo 在不同平台分别写入 LF/CRLF，因此内容断言用包含而不是全等。
const artifactCommand = 'mkdir out && echo hello-artifact> out/report.txt'

test('构建产物：成功构建展示文件并可从详情页下载', async ({ page }) => {
  await login(page)
  const name = `e2e-artifact-${Date.now()}`
  const projectId = await createProjectAndGetId(page, { name, buildCommand: artifactCommand })
  await configureArtifactPaths(page, projectId, name, ['out/**'])
  await triggerAndOpenBuildFromProjectRow(page, name, projectId)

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
  const projectId = await createProjectAndGetId(page, { name, buildCommand: 'echo no-files-produced' })
  await configureArtifactPaths(page, projectId, name, ['dist/**'])
  await triggerAndOpenBuildFromProjectRow(page, name, projectId)

  await expect(page.getByTestId('build-status')).toHaveText('成功', { timeout: 20_000 })
  // 项目配置了 artifactPaths，空列表的含义是「未匹配到产物」，而不是失败。
  await expect(page.getByTestId('artifacts-empty')).toHaveText('未匹配到产物')
  await expect(page.getByTestId('artifact-row')).toHaveCount(0)
  // 构建日志里有服务端收集步骤的明确提示，便于排查 glob。
  await expect(page.getByText('no artifacts matched the configured artifact paths', { exact: true })).toBeVisible({
    timeout: 20_000,
  })
})
