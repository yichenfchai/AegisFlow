import { test, expect } from '@playwright/test'
import {
  createProjectAndGetId,
  findProjectId,
  findProjectRow,
  gotoProjectEdit,
  login,
} from './projectHelpers'

/**
 * 定位约定（审核 F8）：创建向导保留真实 UI 覆盖；列表行不再被当作“创建成功/
 * 编辑入口”的定位手段。项目列表按名称升序分页（每页 12 条），复用 E2E 数据库
 * 时新项目可能不在第 1 页，因此编辑/回读一律用 id 深链；只有被测交互本身是
 * “列表行上的按钮”（归档/恢复）时才用 findProjectRow 在分页列表里按唯一名称
 * 找到该行。
 */
test('项目编辑：名称/构建命令/分支/可见性保存生效，归档后只读', async ({ page }) => {
  await login(page)
  // 唯一项目名，避免复用测试库时与上一轮残留冲突。
  const suffix = Date.now()
  const name = `e2e-edit-${suffix}`
  const renamed = `e2e-edit-${suffix}-renamed`

  // 创建：默认分支改为自由输入后可以直接填非 main/master 的引用名。
  const projectId = await createProjectAndGetId(page, {
    name,
    description: '编辑前描述',
    defaultBranch: 'release/2026',
    buildCommand: 'echo before-edit',
  })

  // 编辑页加载服务端当前值（按 id 深链，不依赖列表行）。
  await gotoProjectEdit(page, projectId)
  await expect(page.getByLabel('项目名称')).toHaveValue(name)
  await expect(page.getByLabel('默认分支')).toHaveValue('release/2026')
  await expect(page.getByLabel('构建命令')).toHaveValue('echo before-edit')

  // 修改名称、构建命令与可见性后保存：回到列表并给出成功提示。
  await page.getByLabel('项目名称').fill(renamed)
  await page.getByLabel('构建命令').fill('echo after-edit')
  await page.getByLabel('可见性').selectOption('private')
  await page.getByRole('button', { name: '保存修改' }).click()
  await expect(page).toHaveURL('/')
  await expect(page.getByText(`项目「${renamed}」已更新`)).toBeVisible()

  // 重新进入编辑页：修改已持久化（详情生效）。
  await gotoProjectEdit(page, projectId)
  await expect(page.getByLabel('项目名称')).toHaveValue(renamed)
  await expect(page.getByLabel('构建命令')).toHaveValue('echo after-edit')
  await expect(page.getByLabel('可见性')).toHaveValue('private')
  await expect(page.getByLabel('默认分支')).toHaveValue('release/2026')

  // 接口侧同样读到新值（按唯一名称查到 id 后再读详情）。
  expect(await findProjectId(page, renamed)).toBe(projectId)
  const persisted = await page.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<{ name: string; buildCommand: string; visibility: string; defaultBranch: string }>(
      `/projects/${encodeURIComponent(id)}`,
    )
  }, projectId)
  expect(persisted.name).toBe(renamed)
  expect(persisted.buildCommand).toBe('echo after-edit')
  expect(persisted.visibility).toBe('private')
  expect(persisted.defaultBranch).toBe('release/2026')

  // 归档后编辑页只读：归档入口在项目列表行上（分页列表中按唯一名称找行），
  // 确认后回到编辑页断言只读。
  const activeRow = await findProjectRow(page, renamed)
  await activeRow.getByRole('button', { name: '归档', exact: true }).click()
  await page.getByRole('button', { name: '确认归档' }).click()
  await expect(activeRow.getByText('已归档')).toBeVisible()
  await gotoProjectEdit(page, projectId)
  await expect(page.getByText(/项目已归档，当前为只读状态/)).toBeVisible()
  await expect(page.getByRole('button', { name: '保存修改' })).toBeDisabled()
  await expect(page.getByLabel('项目名称')).toBeDisabled()
})

// 私有仓库凭据（批次 H1）：创建项目（https repoUrl，不触发构建）→ 维护者在
// 编辑页保存 token → 刷新后显示「已配置」与 username，且 DOM/接口都不回显
// token → 普通 member 只读 → 清除后恢复「未配置」。
test('私有仓库凭据：保存 https token 后不回显，普通成员只读，清除恢复未配置', async ({ page }) => {
  await login(page)
  const suffix = Date.now()
  const name = `e2e-repo-cred-${suffix}`
  // 固定 E2E token：断言它不会出现在页面 DOM 或凭据元数据响应里。
  const token = 'e2e-repo-token-fixed-2026'
  const readerName = `e2e-repo-reader-${suffix}`

  // 先创建一个普通 member 账号，用于验证「可见但非维护者只读」。
  await page.evaluate(async ({ username }) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    await apiRequest('/users', {
      method: 'POST',
      body: JSON.stringify({ username, password: 'Member-pass-2026', displayName: username, role: 'member' }),
    })
  }, { username: readerName })

  const projectID = await createProjectAndGetId(page, {
    name,
    repoUrl: 'https://example.com/private.git',
  })

  // 凭据区块：初始未配置，维护者可见保存表单（按 id 深链）。
  await gotoProjectEdit(page, projectID)
  await expect(page.getByRole('heading', { name: '私有仓库凭据' })).toBeVisible()
  await expect(page.getByText(/^未配置：/)).toBeVisible()
  await page.getByLabel('用户名（可选）').fill('deploy-bot')
  await page.getByLabel('Token / 密码').fill(token)
  await page.getByRole('button', { name: '保存凭据' }).click()

  // 保存成功：状态显示已配置与 username，token 输入被清空且不进入 DOM。
  await expect(page.getByText(/已保存；token 不会回显/)).toBeVisible()
  await expect(page.getByText(/^已配置：/)).toBeVisible()
  await expect(page.getByText('deploy-bot')).toBeVisible()
  await expect(page.getByLabel('Token / 密码')).toHaveValue('')
  await expect(page.locator('body')).not.toContainText(token)
  expect(await page.content()).not.toContain(token)

  // 接口元数据只有公开字段，没有任何 token/ciphertext。
  const metadata = await page.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<Record<string, unknown>>(`/projects/${id}/repo-credential`)
  }, projectID)
  expect(metadata.configured).toBe(true)
  expect(metadata.kind).toBe('https_token')
  expect(metadata.username).toBe('deploy-bot')
  expect(JSON.stringify(metadata)).not.toContain(token)
  expect(metadata).not.toHaveProperty('token')
  expect(metadata).not.toHaveProperty('ciphertext')

  // 刷新后仍然显示已配置（token 已持久化且不回显）。
  await page.reload()
  await expect(page.getByText(/^已配置：/)).toBeVisible()
  await expect(page.getByText('deploy-bot')).toBeVisible()
  await expect(page.locator('body')).not.toContainText(token)

  // 可见但不是维护者的普通 member：状态只读，没有保存/清除入口。
  const browser = page.context().browser()!
  const readerCtx = await browser.newContext()
  const reader = await readerCtx.newPage()
  await login(reader, readerName, 'Member-pass-2026')
  await reader.goto(`/projects/${projectID}/edit`)
  await expect(reader.getByText(/当前角色只读：只有项目维护者或全局管理员可以管理私有仓库凭据/)).toBeVisible()
  await expect(reader.getByRole('button', { name: '保存凭据' })).toHaveCount(0)
  await expect(reader.getByRole('button', { name: '清除凭据' })).toHaveCount(0)
  await readerCtx.close()

  // 清除需要二次确认；清除后恢复未配置，且再次刷新仍是未配置。
  await page.getByRole('button', { name: '清除凭据' }).click()
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.getByRole('button', { name: '确认清除' }).click()
  await expect(page.getByText(/已清除；之后的构建会以未认证方式克隆仓库/)).toBeVisible()
  await expect(page.getByText(/^未配置：/)).toBeVisible()
  await page.reload()
  await expect(page.getByText(/^未配置：/)).toBeVisible()
})

// 一次性测试用 SSH 私钥（无口令，仅用于 E2E 的格式校验；不对应任何真实服务器或
// 仓库访问权）。增强批次 4：私有仓库凭据支持 SSH deploy key + known_hosts。
const E2E_SSH_PRIVATE_KEY = [
  '-----BEGIN OPENSSH PRIVATE KEY-----',
  'b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW',
  'QyNTUxOQAAACAye2mBY7UVBJhzqqBs1PkVayP9VJp5fqEyXGCAmiELQgAAAJho0I7naNCO',
  '5wAAAAtzc2gtZWQyNTUxOQAAACAye2mBY7UVBJhzqqBs1PkVayP9VJp5fqEyXGCAmiELQg',
  'AAAEDbfG5vRE5wv4IF1xWdSFCeWydmlh+1K5D66IUuZ8YA8jJ7aYFjtRUEmHOqoGzU+RVr',
  'I/1Umnl+oTJcYICaIQtCAAAAEmFlZ2lzZmxvdy1lMmUtdGVzdAECAw==',
  '-----END OPENSSH PRIVATE KEY-----',
].join('\n')
const E2E_SSH_KEY_BODY = 'b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW'
const E2E_SSH_KNOWN_HOSTS =
  'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDJ7aYFjtRUEmHOqoGzU+RVrI/1Umnl+oTJcYICaIQtC\n'

// 增强批次 4：SSH 私钥（deploy key）+ known_hosts 凭据保存后不回显；刷新与接口
// 元数据只显示 kind=ssh_key，DOM/接口都不出现私钥内容；清除后恢复未配置。
test('私有仓库凭据（SSH 私钥）：保存 deploy key 后不回显，刷新显示 kind=ssh_key', async ({ page }) => {
  await login(page)
  const suffix = Date.now()
  const name = `e2e-repo-ssh-${suffix}`
  const projectID = await createProjectAndGetId(page, {
    name,
    repoUrl: 'git@github.com:example/private.git',
  })

  await gotoProjectEdit(page, projectID)
  await expect(page.getByRole('heading', { name: '私有仓库凭据' })).toBeVisible()
  await expect(page.getByText(/^未配置：/)).toBeVisible()

  // 选择 SSH 私钥类型：字段切换为私钥 + known_hosts。
  await page.getByLabel('凭据类型').selectOption('ssh_key')
  await expect(page.getByLabel('SSH 私钥')).toBeVisible()
  await page.getByLabel('SSH 私钥').fill(E2E_SSH_PRIVATE_KEY)
  await page.getByLabel('known_hosts').fill(E2E_SSH_KNOWN_HOSTS)
  await page.getByRole('button', { name: '保存凭据' }).click()

  // 保存成功：显示已配置与 SSH kind，输入框被清空，DOM 不含私钥/known_hosts。
  await expect(page.getByText(/私钥与 known_hosts 加密存储且永不回显/)).toBeVisible()
  const configuredStatus = page.getByRole('status').filter({ hasText: /^已配置：/ })
  await expect(configuredStatus).toBeVisible()
  await expect(configuredStatus).toContainText('SSH 私钥（Deploy Key）')
  await expect(page.getByLabel('SSH 私钥')).toHaveValue('')
  await expect(page.getByLabel('known_hosts')).toHaveValue('')
  const pageContent = await page.content()
  // 通用占位符（placeholder）可以包含 "BEGIN OPENSSH PRIVATE KEY" 提示文本；这里
  // 断言的是真实密钥正文与公钥内容没有进入 DOM。
  expect(pageContent).not.toContain(E2E_SSH_KEY_BODY)
  expect(pageContent).not.toContain('AAAAC3NzaC1lZDI1NTE5AAAAIDJ7aYFjtRUEmHOqoGzU')

  // 接口元数据只有公开字段，没有任何私钥/known_hosts/ciphertext。
  const metadata = await page.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<Record<string, unknown>>(`/projects/${encodeURIComponent(id)}/repo-credential`)
  }, projectID)
  expect(metadata.configured).toBe(true)
  expect(metadata.kind).toBe('ssh_key')
  expect(metadata).not.toHaveProperty('username')
  expect(metadata).not.toHaveProperty('privateKey')
  expect(metadata).not.toHaveProperty('knownHosts')
  expect(metadata).not.toHaveProperty('token')
  expect(metadata).not.toHaveProperty('ciphertext')
  const metadataJSON = JSON.stringify(metadata)
  expect(metadataJSON).not.toContain('OPENSSH PRIVATE KEY')
  expect(metadataJSON).not.toContain(E2E_SSH_KEY_BODY)
  expect(metadataJSON).not.toContain('AAAAC3NzaC1lZDI1NTE5AAAAIDJ7aYFjtRUEmHOqoGzU')

  // 刷新后仍然显示已配置且不回显密钥材料。
  await page.reload()
  await expect(page.getByRole('status').filter({ hasText: /^已配置：/ })).toContainText('SSH 私钥（Deploy Key）')
  const reloadedContent = await page.content()
  expect(reloadedContent).not.toContain(E2E_SSH_KEY_BODY)
  expect(reloadedContent).not.toContain('AAAAC3NzaC1lZDI1NTE5AAAAIDJ7aYFjtRUEmHOqoGzU')

  // 清除后恢复未配置。
  await page.getByRole('button', { name: '清除凭据' }).click()
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.getByRole('button', { name: '确认清除' }).click()
  await expect(page.getByText(/^未配置：/)).toBeVisible()
  await page.reload()
  await expect(page.getByText(/^未配置：/)).toBeVisible()
})
