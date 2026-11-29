import { readFile } from 'node:fs/promises'
import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'
import { createServer, type Server } from 'node:http'
import type { AddressInfo } from 'node:net'
import {
  createProjectAndGetId,
  gotoProjectEdit,
  login,
  triggerAndOpenBuildFromProjectRow,
} from './projectHelpers'

/**
 * 批次 H4：部署产物关联端到端验收。
 *
 * 复用 H3 的真实产物能力：项目配置单命令 + artifactPaths，构建成功收集文件后，
 * 新建部署时选择该构建与产物，创建成功后详情页展示产物快照并通过既有
 * build artifacts 下载接口（Bearer fetch→Blob）下载真实字节。上游目标是本 spec
 * 的本地 Node stub，只负责接受部署 POST 与健康检查。
 *
 * 定位约定（审核 F8）：用例不再依赖文件名排序，也不假定新建项目出现在项目
 * 列表第一页；创建保留真实向导覆盖并由 API 按唯一名称查 id 证明，配置/重新
 * 进入用 id 深链，触发构建走项目列表行按钮（分页列表中按唯一名称找行）。
 */
let upstream: Server
let upstreamPort = 0

test.beforeAll(async () => {
  upstream = createServer((req, res) => {
    req.resume()
    req.on('end', () => {
      res.writeHead(200, { 'Content-Type': 'text/plain' })
      res.end('deploy-artifact-line\n')
    })
  })
  await new Promise<void>((resolve) => upstream.listen(0, '127.0.0.1', resolve))
  upstreamPort = (upstream.address() as AddressInfo).port
})

test.afterAll(async () => {
  await new Promise<void>((resolve) => {
    upstream.close(() => resolve())
    // The Go HTTP client keeps idle connections alive; drop them so the
    // Playwright process can exit without waiting for the keep-alive timeout.
    upstream.closeAllConnections()
  })
})

/** 在项目编辑页通过「构建产物」编辑器保存 artifactPaths（按 id 深链）。 */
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

/** 通过真实接口创建部署目标（目标选项对所有角色只读），返回目标 id。 */
async function createTarget(page: Page, name: string) {
  return page.evaluate(
    async ({ name, port }) => {
      const { apiRequest } = await import('/src/stores/session.ts')
      const target = await apiRequest<{ id: string }>('/deployment-targets', {
        method: 'POST',
        body: JSON.stringify({ name, environment: 'staging', endpoint: `http://127.0.0.1:${port}` }),
      })
      return target.id
    },
    { name, port: upstreamPort },
  )
}

/** 通过真实接口读取构建产物列表，返回本用例需要的 id、名称与大小。 */
async function fetchBuildArtifacts(page: Page, buildId: string) {
  return page.evaluate(async (buildId) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    const page = await apiRequest<{ items: { id: string; name: string; size: number; sha256: string }[] }>(
      `/builds/${encodeURIComponent(buildId)}/artifacts`,
    )
    return page.items
  }, buildId)
}

// 命令在 POSIX 由 sh -c、Windows 由 cmd /c 执行：mkdir + 重定向在两者都可用，
// echo 在不同平台分别写入 LF/CRLF，因此内容断言用包含而不是全等。
const artifactCommand = 'mkdir out && echo hello-deploy-artifact> out/report.txt'

test('部署产物：创建部署关联成功构建的产物，详情展示并下载', async ({ page }) => {
  test.setTimeout(180_000)
  await login(page)
  const suffix = Date.now()
  const projectName = `deploy-artifact-${suffix}`

  const projectId = await createProjectAndGetId(page, { name: projectName, buildCommand: artifactCommand })
  await configureArtifactPaths(page, projectId, projectName, ['out/**'])

  // 真实构建 -> 成功 -> 收集到 1 个产物。
  const buildId = await triggerAndOpenBuildFromProjectRow(page, projectName, projectId)
  await expect(page.getByTestId('build-status')).toHaveText('成功', { timeout: 30_000 })
  await expect(page.getByTestId('artifact-row')).toHaveCount(1)
  await expect(page.getByTestId('artifact-name')).toHaveText('report.txt')
  const artifacts = await fetchBuildArtifacts(page, buildId)
  expect(artifacts).toHaveLength(1)
  const artifact = artifacts[0]
  expect(artifact.name).toBe('report.txt')

  const targetId = await createTarget(page, `deploy-artifact-target-${suffix}`)

  // 新建部署：选择项目 -> 选择成功构建（下拉加载的是构建产物）-> 选择产物。
  await page.goto('/deploys/new')
  await page.getByLabel('项目').selectOption(projectId)
  await expect(page.getByLabel('构建')).toContainText('#1', { timeout: 20_000 })
  await expect(page.getByLabel('构建')).toContainText('成功')
  await page.getByLabel('构建').selectOption(buildId)
  await expect(page.getByLabel('部署产物')).toContainText('report.txt', { timeout: 20_000 })
  await page.getByLabel('部署产物').selectOption(artifact.id)
  await page.getByLabel('目标').selectOption(targetId)
  await page.getByLabel('版本').fill(`v1.0.0-${suffix}`)
  await page.getByRole('button', { name: '创建部署', exact: true }).click()
  await expect(page).toHaveURL(/\/deploys\/[A-Za-z0-9_-]{16,64}$/)
  const deploymentId = new URL(page.url()).pathname.split('/').pop()!

  // 详情页展示创建时的产物快照：名称、大小、sha256 短显示。
  const card = page.getByTestId('deployment-artifact')
  await expect(card).toBeVisible()
  await expect(page.getByTestId('deployment-artifact-name')).toHaveText('report.txt')
  const sizeText = artifact.size < 1024 ? `${Math.round(artifact.size)} B` : undefined
  if (sizeText) {
    await expect(page.getByTestId('deployment-artifact-size')).toHaveText(sizeText)
  } else {
    await expect(page.getByTestId('deployment-artifact-size')).toContainText(/\d/)
  }
  await expect(page.getByTestId('deployment-artifact-sha')).toContainText(artifact.sha256.slice(0, 12))

  // 接口契约：部署 JSON 带 buildId 快照与 artifact 快照（与创建时一致）。
  const deployment = await page.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<{
      buildId: string
      artifact: { id: string; name: string; path: string; size: number; sha256: string } | null
    }>(`/deployments/${encodeURIComponent(id)}`)
  }, deploymentId)
  expect(deployment.buildId).toBe(buildId)
  expect(deployment.artifact).toEqual({
    id: artifact.id,
    name: 'report.txt',
    path: 'out/report.txt',
    size: artifact.size,
    sha256: artifact.sha256,
  })

  // 下载走既有 build artifacts 下载接口（Bearer fetch→Blob）：浏览器收到
  // download 事件，文件名来自产物名，内容就是构建命令写下的真实字节。
  const downloadPromise = page.waitForEvent('download')
  await card.getByRole('button', { name: /下载部署产物 report\.txt/ }).click()
  const download = await downloadPromise
  expect(download.suggestedFilename()).toContain('report.txt')
  const downloadPath = await download.path()
  expect(downloadPath).not.toBeNull()
  const content = await readFile(downloadPath!, 'utf8')
  expect(content).toContain('hello-deploy-artifact')
})
