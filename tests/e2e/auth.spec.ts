import { test, expect } from '@playwright/test'
import type { Page } from '@playwright/test'
import { createProjectAndGetId, findProjectRow, findRowAcrossPages, submitUserCreation } from './projectHelpers'

const admin = { username: 'e2e-admin', password: 'E2e-admin-password-2026' }
async function login(page: Page, remember = true) {
  await page.goto('/login')
  await page.getByLabel('用户名', { exact: true }).fill(admin.username)
  await page.getByLabel('密码', { exact: true }).fill(admin.password)
  const checkbox = page.getByRole('checkbox')
  await checkbox.setChecked(remember)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
}

/** 头像打开用户菜单 → 退出登录 → 确认，避免单击头像直接登出。 */
async function logout(page: Page) {
  await page.getByRole('button', { name: '打开用户菜单' }).click()
  await page.getByRole('menuitem', { name: '退出登录' }).click()
  await page.getByRole('button', { name: '确认退出' }).click()
}

test('真实登录、恢复、并发刷新、多标签页和退出撤销', async ({ page, context }) => {
  await page.goto('/settings')
  await expect(page).toHaveURL(/\/login/)
  // LDAP 目录认证默认未配置：登录页不出现目录登录入口，仍显示既有占位按钮。
  await expect(page.getByRole('button', { name: 'LDAP 登录', exact: true })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'LDAP 暂未配置' })).toBeVisible()
  await page.getByLabel('用户名', { exact: true }).fill(admin.username)
  await page.getByLabel('密码', { exact: true }).fill('incorrect-password')
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page.getByText(/账号、密码错误/)).toBeVisible()
  await login(page)
  const cookies = await context.cookies()
  const refresh = cookies.find(c => c.name === 'aegis_refresh')!
  expect(refresh.httpOnly).toBe(true)
  expect(refresh.sameSite).toBe('Strict')
  expect(refresh.expires).toBeGreaterThan(Date.now() / 1000)
  expect(await page.evaluate(() => localStorage.getItem('gp_session'))).toBeNull()
  expect(await page.evaluate(() => document.cookie)).not.toContain('aegis_refresh')
  await page.reload()
  await expect(page.getByRole('button', { name: '打开用户菜单' })).toBeVisible()
  const other = await context.newPage()
  await Promise.all([other.goto('/'), page.reload()])
  await expect(other.getByRole('button', { name: '打开用户菜单' })).toBeVisible()
  // 3 秒 access token 由会话存储在定时器上轮换；轮询可观察的 token 变化代替
  // 固定 sleep，既保持“刷新后用并发请求验证会话”的原意图，又去掉 flaky 窗口。
  const tokenBeforeRefresh = await page.evaluate(async () => {
    const { useSession } = await import('/src/stores/session.ts')
    return useSession.getState().accessToken
  })
  await expect
    .poll(
      () =>
        page.evaluate(async () => {
          const { useSession } = await import('/src/stores/session.ts')
          return useSession.getState().accessToken
        }),
      { timeout: 10_000 },
    )
    .not.toBe(tokenBeforeRefresh)
  const result = await page.evaluate(async () => {
    const { apiRequest, useSession } = await import('/src/stores/session.ts')
    const values = await Promise.all(Array.from({ length: 5 }, () => apiRequest<{ username: string }>('/auth/me')))
    return { values, token: useSession.getState().accessToken }
  })
  expect(result.values.every(u => u.username === admin.username)).toBe(true)
  await logout(page)
  await expect(page).toHaveURL(/\/login/)
  await expect(other).toHaveURL(/\/login/)
  const revoked = await page.request.get('/api/v1/auth/me', { headers: { Authorization: `Bearer ${result.token}` } })
  expect(revoked.status()).toBe(401)
  await page.reload()
  await expect(page).toHaveURL(/\/login/)
})

test('401最多重试一次、403不刷新、退出失败可重试', async ({ page }) => {
  await login(page)
  let attempts = 0
  await page.route('**/api/v1/auth/me', async route => {
    attempts++
    if (attempts === 1) await route.fulfill({ status: 401, contentType: 'application/json', body: JSON.stringify({ error: { code: 'unauthorized', message: 'expired' } }) })
    else await route.continue()
  })
  const retried = await page.evaluate(async () => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<{ username: string }>('/auth/me')
  })
  expect(retried.username).toBe(admin.username)
  expect(attempts).toBe(2)
  await page.unroute('**/api/v1/auth/me')
  await page.route('**/api/v1/auth/logout', route => route.abort('failed'))
  await logout(page)
  await expect(page.getByText(/无法连接服务/)).toBeVisible()
  await expect(page).toHaveURL('/')
  await page.unroute('**/api/v1/auth/logout')
  await page.getByRole('button', { name: '重试退出' }).click()
  await expect(page).toHaveURL(/\/login/)
})

test('会话 Cookie、失效刷新及非管理员限制', async ({ page, context }) => {
  await login(page, false)
  const cookie = (await context.cookies()).find(c => c.name === 'aegis_refresh')!
  expect(cookie.expires).toBe(-1)
  const username = `viewer-${Date.now()}`
  const password = 'Viewer-password-2026'
  const created = await page.evaluate(async ({ username, password }) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest<{ role: string }>('/users', { method: 'POST', body: JSON.stringify({ username, password, displayName: 'Test Viewer', role: 'viewer' }) })
  }, { username, password })
  expect(created.role).toBe('viewer')
  await logout(page)
  await page.getByLabel('用户名', { exact: true }).fill(username)
  await page.getByLabel('密码', { exact: true }).fill(password)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
  const status = await page.evaluate(async () => {
    const { apiRequest } = await import('/src/stores/session.ts')
    try { await apiRequest('/users'); return 200 } catch (error) { return (error as { status: number }).status }
  })
  expect(status).toBe(403)
  await page.goto('/settings')
  await expect(page.getByText(/无权访问|权限不足|没有权限/).first()).toBeVisible()
  await context.clearCookies()
  await page.reload()
  await expect(page).toHaveURL(/\/login/)
})

test('账号管理：创建、重置、禁用、审计与自助安全', async ({ page }) => {
  await login(page)
  // 管理员通过真实 UI 创建成员（唯一用户名，避免数据库残留导致冲突）。
  const memberName = `acct-${Date.now()}`
  await page.goto('/settings')
  await page.getByRole('button', { name: '创建用户' }).click()
  await page.getByLabel('用户名').fill(memberName)
  await page.getByLabel('显示名').fill('账号测试')
  await page.getByLabel('初始密码').fill('Acct-password-2026')
  await page.getByLabel('角色').selectOption('member')
  await submitUserCreation(page)
  // 用户列表按用户名升序、每页 10 条：复用 E2E 数据库时新用户可能不在第 1 页，
  // 按唯一用户名在分页列表中定位（不依赖行顺序）。
  const row = await findRowAcrossPages(page, page.getByRole('row', { name: new RegExp(memberName) }))
  await expect(row).toBeVisible()
  // 变更角色。
  await row.getByRole('combobox').selectOption('viewer')
  await expect(row.getByRole('combobox')).toHaveValue('viewer')
  // 重置密码并禁用。
  await row.getByRole('button', { name: '重置密码' }).click()
  await page.getByLabel('新密码').fill('Acct-newpass-2026')
  await page.getByRole('button', { name: '确认重置' }).click()
  await expect(row.getByRole('button', { name: '禁用', exact: true })).toBeVisible()
  await row.getByRole('button', { name: '禁用', exact: true }).click()
  await page.getByRole('button', { name: '确认禁用' }).click()
  await expect(row.getByText('已禁用')).toBeVisible()
  // 禁用账号即使密码正确也无法登录（403 account_disabled）：登录页显示中文提示，
  // 不渲染后端英文 message。
  const disabledCtx = await page.context().browser()!.newContext()
  const disabledPage = await disabledCtx.newPage()
  await disabledPage.goto('/login')
  await disabledPage.getByLabel('用户名', { exact: true }).fill(memberName)
  await disabledPage.getByLabel('密码', { exact: true }).fill('Acct-newpass-2026')
  await disabledPage.getByRole('button', { name: '登录', exact: true }).click()
  await expect(disabledPage.getByRole('alert')).toContainText('账号已被禁用，请联系管理员')
  await disabledCtx.close()
  // 审计页可查询全部管理操作。断言限定在表格内：筛选下拉里也有同名选项。
  await page.getByRole('button', { name: '审计', exact: true }).click()
  const auditTable = page.getByRole('table')
  for (const action of ['创建用户', '变更角色', '重置密码', '禁用账号']) {
    await expect(auditTable.getByText(action).first()).toBeVisible()
  }
  // 禁用账号即使密码正确也无法登录（403 account_disabled）。
  const denied = await page.request.post('/api/v1/auth/login', {
    data: { username: memberName, password: 'Acct-newpass-2026' },
    headers: { Origin: 'http://localhost:5173' },
  })
  expect(denied.status()).toBe(403)
  // 重新启用后成员可登录，但无权访问管理页。
  await page.getByRole('button', { name: '用户管理' }).click()
  await row.getByRole('button', { name: '启用', exact: true }).click()
  await page.getByRole('button', { name: '确认启用' }).click()
  await expect(row.getByText('正常', { exact: true })).toBeVisible()

  const browser = page.context().browser()!
  const memberCtx = await browser.newContext()
  const member = await memberCtx.newPage()
  await member.goto('/login')
  await member.getByLabel('用户名', { exact: true }).fill(memberName)
  await member.getByLabel('密码', { exact: true }).fill('Acct-newpass-2026')
  await member.getByRole('button', { name: '登录', exact: true }).click()
  await expect(member).toHaveURL('/')
  await member.goto('/settings')
  await expect(member.getByText('无权访问')).toBeVisible()
  // 自助修改密码：保留当前会话。
  await member.goto('/account')
  await member.getByLabel('当前密码').fill('Acct-newpass-2026')
  await member.getByLabel('新密码', { exact: true }).fill('Acct-final-2026')
  await member.getByLabel('确认新密码').fill('Acct-final-2026')
  await member.getByRole('button', { name: '更新密码' }).click()
  await expect(member.getByText('密码已更新')).toBeVisible()
  // 第二个成员会话登录后，撤销其他全部会话立即踢出。
  const ctx2 = await browser.newContext()
  const member2 = await ctx2.newPage()
  await member2.goto('/login')
  await member2.getByLabel('用户名', { exact: true }).fill(memberName)
  await member2.getByLabel('密码', { exact: true }).fill('Acct-final-2026')
  await member2.getByRole('button', { name: '登录', exact: true }).click()
  await expect(member2).toHaveURL('/')
  await member.reload()
  await expect(member.locator('tbody tr')).toHaveCount(2)
  await member.getByRole('button', { name: '撤销其他全部会话' }).click()
  await member.getByRole('button', { name: '确认撤销' }).click()
  await expect(member.locator('tbody tr')).toHaveCount(1)
  await member2.reload()
  await expect(member2).toHaveURL(/\/login/)
  await memberCtx.close()
  await ctx2.close()
})

test('项目管理：创建、归档恢复与角色限制', async ({ page }) => {
  await login(page)
  // 通过真实 UI 创建项目（唯一名称，避免跨运行残留）。创建成功由 API 按唯一
  // 名称查到 id 证明：项目列表按名称升序分页（每页 12 条），复用 E2E 数据库时
  // 新项目可能不在第 1 页，因此不依赖列表行/顺序。
  const name = `e2e-proj-${Date.now()}`
  const projectID = await createProjectAndGetId(page, {
    name,
    description: 'E2E 验证项目',
    repoUrl: 'https://github.com/example/e2e.git',
    defaultBranch: 'main',
  })
  await expect(page.getByRole('heading', { level: 1, name: '项目' })).toBeVisible()
  // 归档/恢复入口在项目列表行上：在分页列表中按唯一名称找到该行（不假设页码）。
  const row = await findProjectRow(page, name)
  await expect(row.getByText('活跃')).toBeVisible()
  // 归档后只读，恢复后回到活跃。
  await row.getByRole('button', { name: '归档', exact: true }).click()
  await page.getByRole('button', { name: '确认归档' }).click()
  await expect(row.getByText('已归档')).toBeVisible()
  await row.getByRole('button', { name: '恢复', exact: true }).click()
  await page.getByRole('button', { name: '确认恢复' }).click()
  await expect(row.getByText('活跃')).toBeVisible()
  // 管理操作进入审计。
  await page.goto('/settings')
  await page.getByRole('button', { name: '审计', exact: true }).click()
  const projectAuditTable = page.getByRole('table')
  await expect(projectAuditTable.getByText('创建项目').first()).toBeVisible()
  await expect(projectAuditTable.getByText('归档项目').first()).toBeVisible()
  await expect(projectAuditTable.getByText('恢复项目').first()).toBeVisible()
  // 服务端校验失败与权限失败都展示统一的错误码中文文案，不泄露后端英文说明。
  const apiMessages = await page.evaluate(async () => {
    const { apiRequest } = await import('/src/stores/session.ts')
    const read = async (request: Promise<unknown>) => {
      try {
        await request
        return ''
      } catch (error) {
        return (error as { message: string }).message
      }
    }
    return {
      validation: await read(
        apiRequest('/projects', { method: 'POST', body: JSON.stringify({ name: 'a' }) }),
      ),
      notFound: await read(apiRequest('/projects/0000000000000000')),
    }
  })
  expect(apiMessages.validation).toBe('提交的内容不合法，请检查后重试')
  expect(apiMessages.notFound).toBe('请求的资源不存在，或你没有查看权限')

  // viewer 可读列表但没有创建入口，直连 API 也被拒绝。
  const username = `proj-viewer-${Date.now()}`
  await page.getByRole('button', { name: '用户管理' }).click()
  await page.evaluate(async ({ username }) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    return apiRequest('/users', { method: 'POST', body: JSON.stringify({ username, password: 'Viewer-pass-2026', displayName: 'Proj Viewer', role: 'viewer' }) })
  }, { username })
  const browser = page.context().browser()!
  const viewerCtx = await browser.newContext()
  const viewer = await viewerCtx.newPage()
  await viewer.goto('/login')
  await viewer.getByLabel('用户名', { exact: true }).fill(username)
  await viewer.getByLabel('密码', { exact: true }).fill('Viewer-pass-2026')
  await viewer.getByRole('button', { name: '登录', exact: true }).click()
  await expect(viewer).toHaveURL('/')
  await expect(viewer.getByRole('link', { name: '创建项目' })).toHaveCount(0)
  // 项目列表可见（分页/顺序无关）：viewer 通过 id 深链能读到该项目。
  await expect(viewer.getByRole('heading', { level: 1, name: '项目' })).toBeVisible()
  const viewerRead = await viewer.evaluate(async (id) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    try {
      await apiRequest(`/projects/${encodeURIComponent(id)}`)
      return 200
    } catch (error) {
      return (error as { status: number }).status
    }
  }, projectID)
  expect(viewerRead).toBe(200)
  const status = await viewer.evaluate(async () => {
    const { apiRequest } = await import('/src/stores/session.ts')
    try {
      await apiRequest('/projects', { method: 'POST', body: JSON.stringify({ name: 'viewer-denied-x' }) })
      return 201
    } catch (error) {
      return (error as { status: number }).status
    }
  })
  expect(status).toBe(403)
  await viewerCtx.close()
})

test('命令面板与确认对话框：ARIA 语义、初始焦点、Esc 关闭与焦点归还', async ({ page }) => {
  await login(page)

  // ⌘K 命令面板：role=dialog + aria-modal，打开时聚焦搜索框，Esc 关闭并归还焦点。
  const paletteTrigger = page.getByRole('button', { name: /搜索资源/ })
  await paletteTrigger.click()
  const palette = page.getByRole('dialog', { name: '全局命令面板' })
  await expect(palette).toBeVisible()
  await expect(palette).toHaveAttribute('aria-modal', 'true')
  await expect(palette.getByPlaceholder('搜索页面与构建...')).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(palette).toHaveCount(0)
  await expect(paletteTrigger).toBeFocused()

  // 确认对话框：可访问名称来自 aria-labelledby，初始焦点在首个可操作控件；
  // Esc 取消后焦点回到打开它的表格按钮，而不是丢到 body。
  await page.goto('/settings')
  const selfRow = page.getByRole('row').filter({ hasText: admin.username })
  await expect(selfRow).toBeVisible()
  const resetTrigger = selfRow.getByRole('button', { name: '重置密码' })
  await resetTrigger.click()
  const resetDialog = page.getByRole('dialog', { name: `重置 ${admin.username} 的密码` })
  await expect(resetDialog).toBeVisible()
  await expect(resetDialog).toHaveAttribute('aria-modal', 'true')
  await expect(resetDialog.getByLabel('新密码')).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(resetDialog).toHaveCount(0)
  await expect(resetTrigger).toBeFocused()
})

test('切换工作空间：用户菜单确认后登出、回到登录页并预填当前工作空间', async ({ page }) => {
  // 增强批次 7：切换工作空间 = 既有登出（撤销会话）+ 登录页预填目标工作空间，
  // 不自动登录、不保留旧会话。使用唯一用户名，避免复用 E2E 数据库时的残留。
  const username = `switch-${Date.now()}`
  const password = 'Switch-password-2026'

  await login(page)
  // 管理员通过真实接口创建本次运行专属的成员账号（登录率受限，账号复用较重）。
  await page.evaluate(async ({ username, password }) => {
    const { apiRequest } = await import('/src/stores/session.ts')
    await apiRequest('/users', {
      method: 'POST',
      body: JSON.stringify({ username, password, displayName: 'Switch Workspace User', role: 'member' }),
    })
  }, { username, password })
  await logout(page)

  await page.getByLabel('用户名', { exact: true }).fill(username)
  await page.getByLabel('密码', { exact: true }).fill(password)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL('/')
  // 记录切换前的 access token 与当前工作空间（断言旧会话失效与目标预填）。
  const before = await page.evaluate(async () => {
    const { useSession } = await import('/src/stores/session.ts')
    const state = useSession.getState()
    return {
      token: state.accessToken,
      tenantSlug: state.user?.tenant.slug ?? '',
      tenantName: state.user?.tenant.name ?? '',
    }
  })
  expect(before.token).toBeTruthy()
  expect(before.tenantSlug).not.toBe('')
  await expect(page.getByTestId('current-tenant')).toContainText(before.tenantName)

  // 用户菜单 → 切换工作空间 → 确认弹窗。
  await page.getByRole('button', { name: '打开用户菜单' }).click()
  await page.getByRole('menuitem', { name: '切换工作空间' }).click()
  const switchDialog = page.getByRole('dialog', { name: '切换工作空间' })
  await expect(switchDialog).toBeVisible()
  await expect(switchDialog).toContainText('撤销本机会话')
  await switchDialog.getByRole('button', { name: '确认切换' }).click()

  // 回到登录页：目标工作空间由 ?tenant= 预填且可编辑，switch=1 显示退出提示。
  await expect(page).toHaveURL(`/login?tenant=${before.tenantSlug}&switch=1`)
  await expect(page.getByText('已退出当前工作空间，请登录目标工作空间')).toBeVisible()
  const tenantField = page.getByLabel('工作空间标识', { exact: true })
  await expect(tenantField).toHaveValue(before.tenantSlug)
  await expect(tenantField).toBeEditable()
  // 不自动回填用户名/密码：密码必须由用户重新输入，避免泄露旧凭据。
  await expect(page.getByLabel('用户名', { exact: true })).toHaveValue('')
  await expect(page.getByLabel('密码', { exact: true })).toHaveValue('')

  // 原会话已被服务端撤销：旧 access token 立即失效，受保护页面重定向回登录页。
  const revoked = await page.request.get('/api/v1/auth/me', {
    headers: { Authorization: `Bearer ${before.token}` },
  })
  expect(revoked.status()).toBe(401)
  await page.goto('/settings')
  await expect(page).toHaveURL(/\/login/)
})
