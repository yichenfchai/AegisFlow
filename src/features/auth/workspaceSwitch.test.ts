import { describe, expect, it, vi } from 'vitest'
import {
  SWITCH_WORKSPACE_CONFIRM_BUTTON,
  SWITCH_WORKSPACE_TITLE,
  runWorkspaceSwitch,
  workspaceSwitchPath,
} from './workspaceSwitch'

/**
 * 切换工作空间（增强批次 7）：确认动作 = 既有登出 → 清客户端缓存 → 跳转
 * /login?tenant=<slug>&switch=1；登出失败不导航、不清理，保留当前会话。
 */

describe('workspaceSwitchPath', () => {
  it('points the login page at the current workspace with the switch marker', () => {
    expect(workspaceSwitchPath('acme')).toBe('/login?tenant=acme&switch=1')
    expect(workspaceSwitchPath('  acme-corp  ')).toBe('/login?tenant=acme-corp&switch=1')
    expect(workspaceSwitchPath('a&b')).toBe('/login?switch=1')
  })

  it('never puts an invalid slug into the URL', () => {
    expect(workspaceSwitchPath('')).toBe('/login?switch=1')
    expect(workspaceSwitchPath('Not-A-Slug')).toBe('/login?switch=1')
  })

  it('uses a confirmation dialog that explains the explicit re-login', () => {
    expect(SWITCH_WORKSPACE_TITLE).toBe('切换工作空间')
    expect(SWITCH_WORKSPACE_CONFIRM_BUTTON).toBe('确认切换')
  })
})

describe('runWorkspaceSwitch', () => {
  it('logs out first, then clears client state, then navigates to the login page', async () => {
    const calls: string[] = []
    const target = await runWorkspaceSwitch({
      tenantSlug: 'acme',
      logout: async () => {
        calls.push('logout')
      },
      clearClientState: () => calls.push('clear'),
      navigate: (to) => calls.push(`navigate:${to}`),
    })
    expect(calls).toEqual(['logout', 'clear', 'navigate:/login?tenant=acme&switch=1'])
    expect(target).toBe('/login?tenant=acme&switch=1')
  })

  it('keeps the session when the server-side logout fails', async () => {
    const logout = vi.fn(async () => {
      throw new Error('network down')
    })
    const clearClientState = vi.fn()
    const navigate = vi.fn()
    await expect(
      runWorkspaceSwitch({ tenantSlug: 'acme', logout, clearClientState, navigate }),
    ).rejects.toThrow('network down')
    expect(logout).toHaveBeenCalledTimes(1)
    expect(clearClientState).not.toHaveBeenCalled()
    expect(navigate).not.toHaveBeenCalled()
  })
})
