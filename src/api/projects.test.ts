import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  projectsAPI,
  repoCredentialsAPI,
  repoURLIsNonLoopbackHTTP,
  repoURLKindMismatch,
  repoURLSupportsCredential,
  repoURLSupportsCredentialKind,
  repoURLSupportsSSHKey,
  REPO_CREDENTIAL_KIND_TEXT,
  type RepoCredentialMetadata,
} from './projects'
import { apiRequest } from '@/stores/session'
import { ApiError } from './http'

vi.mock('@/stores/session', () => ({ apiRequest: vi.fn() }))

const apiRequestMock = vi.mocked(apiRequest)

beforeEach(() => {
  apiRequestMock.mockReset()
})

afterEach(() => {
  vi.restoreAllMocks()
})

const metadata: RepoCredentialMetadata = {
  configured: true,
  kind: 'https_token',
  username: 'deploy-bot',
  updatedByUsername: 'mira',
  updatedAt: 1_790_000_000,
}

describe('repoCredentialsAPI', () => {
  it('reads the credential metadata through the encoded project path', async () => {
    apiRequestMock.mockResolvedValueOnce(metadata)
    await expect(repoCredentialsAPI.get('proj/1')).resolves.toEqual(metadata)
    expect(apiRequestMock).toHaveBeenCalledWith('/projects/proj%2F1/repo-credential')
  })

  it('stores the credential with PUT and the documented body', async () => {
    apiRequestMock.mockResolvedValueOnce(metadata)
    await repoCredentialsAPI.set('proj-1', {
      kind: 'https_token',
      username: 'deploy-bot',
      token: 'ghp_abcdefghijklmnopqrstuvwxyz0123456789',
    })
    expect(apiRequestMock).toHaveBeenCalledTimes(1)
    expect(apiRequestMock).toHaveBeenCalledWith('/projects/proj-1/repo-credential', {
      method: 'PUT',
      // The token is only in the request body; the response type has no token field.
      body: JSON.stringify({
        kind: 'https_token',
        username: 'deploy-bot',
        token: 'ghp_abcdefghijklmnopqrstuvwxyz0123456789',
      }),
    })
  })

  it('omits an empty username so the server uses its x-access-token default', async () => {
    apiRequestMock.mockResolvedValueOnce({ configured: true, kind: 'https_token' })
    await repoCredentialsAPI.set('proj-1', { kind: 'https_token', token: 'glpat-0123456789abcdef' })
    const [, init] = apiRequestMock.mock.calls[0]
    expect(init?.body).toBe(JSON.stringify({ kind: 'https_token', token: 'glpat-0123456789abcdef' }))
    expect(String(init?.body)).not.toContain('username')
  })

  it('clears the credential with DELETE', async () => {
    apiRequestMock.mockResolvedValueOnce({ cleared: true })
    await expect(repoCredentialsAPI.clear('proj-1')).resolves.toEqual({ cleared: true })
    expect(apiRequestMock).toHaveBeenCalledWith('/projects/proj-1/repo-credential', { method: 'DELETE' })
  })

  it('stores an SSH deploy key with the documented ssh_key payload', async () => {
    const privateKey = '-----BEGIN OPENSSH PRIVATE KEY-----\nTESTKEYBODY\n-----END OPENSSH PRIVATE KEY-----'
    const knownHosts = 'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest'
    apiRequestMock.mockResolvedValueOnce({ configured: true, kind: 'ssh_key' })
    await repoCredentialsAPI.set('proj-1', { kind: 'ssh_key', privateKey, knownHosts })
    expect(apiRequestMock).toHaveBeenCalledTimes(1)
    expect(apiRequestMock).toHaveBeenCalledWith('/projects/proj-1/repo-credential', {
      method: 'PUT',
      // The key material exists only in the request body; the response type has
      // no privateKey/knownHosts field.
      body: JSON.stringify({ kind: 'ssh_key', privateKey, knownHosts }),
    })
  })

  it('reads ssh_key metadata without any key field', async () => {
    const sshMetadata: RepoCredentialMetadata = { configured: true, kind: 'ssh_key', updatedAt: 1_790_000_001 }
    apiRequestMock.mockResolvedValueOnce(sshMetadata)
    await expect(repoCredentialsAPI.get('proj-1')).resolves.toEqual(sshMetadata)
    expect(sshMetadata).not.toHaveProperty('username')
    expect(sshMetadata).not.toHaveProperty('privateKey')
    expect(sshMetadata).not.toHaveProperty('knownHosts')
  })

  it('propagates the localized ApiError unchanged (503 secrets_not_configured)', async () => {
    const failure = new ApiError(503, 'secrets_not_configured', '密钥存储未配置')
    apiRequestMock.mockRejectedValueOnce(failure)
    await expect(repoCredentialsAPI.set('proj-1', { kind: 'https_token', token: 'x' })).rejects.toBe(failure)
  })

  it('never writes the token to the console or another storage channel', async () => {
    const token = 'ghp_verysecrettoken0123456789abcdef'
    const log = vi.spyOn(console, 'log').mockImplementation(() => {})
    const info = vi.spyOn(console, 'info').mockImplementation(() => {})
    const debug = vi.spyOn(console, 'debug').mockImplementation(() => {})
    const error = vi.spyOn(console, 'error').mockImplementation(() => {})
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    apiRequestMock.mockResolvedValueOnce(metadata)
    const result = await repoCredentialsAPI.set('proj-1', { kind: 'https_token', token })
    // The token travels only in the request body; it is not echoed into the
    // metadata result or any console/storage channel.
    expect(JSON.stringify(result)).not.toContain(token)
    for (const spy of [log, info, debug, error, warn]) {
      for (const call of spy.mock.calls) {
        expect(JSON.stringify(call)).not.toContain(token)
      }
    }
  })

  it('keeps the metadata response free of token/ciphertext fields', () => {
    expect(metadata).not.toHaveProperty('token')
    expect(metadata).not.toHaveProperty('ciphertext')
    expect(JSON.stringify(metadata)).not.toContain('ghp_')
  })
})

describe('repoURLSupportsCredential', () => {
  it('accepts https everywhere and plain http only on a loopback host', () => {
    expect(repoURLSupportsCredential('https://github.com/example/private.git')).toBe(true)
    expect(repoURLSupportsCredential('  https://github.com/example/private.git  ')).toBe(true)
    expect(repoURLSupportsCredential('http://localhost:8080/team/app.git')).toBe(true)
    expect(repoURLSupportsCredential('http://LOCALHOST/team/app.git')).toBe(true)
    expect(repoURLSupportsCredential('http://127.0.0.1:3000/team/app.git')).toBe(true)
    expect(repoURLSupportsCredential('http://127.200.1.9/team/app.git')).toBe(true)
    expect(repoURLSupportsCredential('http://[::1]:8080/team/app.git')).toBe(true)
  })

  it('rejects non-loopback plain http, other schemes and inline credentials', () => {
    for (const unsupported of [
      '',
      'http://git.internal.example/team/app.git',
      'http://localhost.evil.example/team/app.git',
      'http://127.0.0.1.example.com/team/app.git',
      'https://user:pass@github.com/example/private.git',
      'git@github.com:example/private.git',
      'file:///srv/repos/app',
      '/srv/repos/app',
      'D:\\repos\\app',
      'ftp://example.com/app.git',
      'https://',
    ]) {
      expect(repoURLSupportsCredential(unsupported)).toBe(false)
    }
  })
})

describe('repoURLIsNonLoopbackHTTP', () => {
  it('flags exactly the plain-http URLs that may not carry a credential', () => {
    expect(repoURLIsNonLoopbackHTTP('http://git.internal.example/team/app.git')).toBe(true)
    expect(repoURLIsNonLoopbackHTTP('http://example.com/app.git')).toBe(true)
    expect(repoURLIsNonLoopbackHTTP('http://localhost:8080/app.git')).toBe(false)
    expect(repoURLIsNonLoopbackHTTP('http://127.0.0.1:8080/app.git')).toBe(false)
    expect(repoURLIsNonLoopbackHTTP('http://[::1]:8080/app.git')).toBe(false)
    expect(repoURLIsNonLoopbackHTTP('https://git.internal.example/app.git')).toBe(false)
    expect(repoURLIsNonLoopbackHTTP('git@github.com:example/app.git')).toBe(false)
    expect(repoURLIsNonLoopbackHTTP('')).toBe(false)
  })
})

describe('repoURLSupportsSSHKey', () => {
  it('accepts ssh:// URLs (with a login name and port) and scp-like forms', () => {
    for (const supported of [
      'git@github.com:example/private.git',
      'deploy@git.example.com:team/app.git',
      'ssh://git@github.com/example/private.git',
      'ssh://git@git.example.com:2222/team/app.git',
      'ssh://github.com/example/private.git',
      '  ssh://git@github.com/example/private.git  ',
    ]) {
      expect(repoURLSupportsSSHKey(supported)).toBe(true)
    }
  })

  it('rejects http(s), inline ssh passwords, malformed URLs and local paths', () => {
    for (const unsupported of [
      '',
      'https://github.com/example/private.git',
      'http://localhost:8080/team/app.git',
      'ssh://git:secret@git.example.com/team/app.git',
      'ssh://',
      'ssh://git@/team/app.git',
      'ssh://git@git.example.com/team/app.git?ref=main',
      'git@github.com',
      'file:///srv/repos/app',
      '/srv/repos/app',
      'D:\\repos\\app',
    ]) {
      expect(repoURLSupportsSSHKey(unsupported)).toBe(false)
    }
  })
})

describe('repoURLKindMismatch and repoURLSupportsCredentialKind', () => {
  it('matches each kind to its transport in both directions', () => {
    expect(repoURLSupportsCredentialKind('https://github.com/a/b.git', 'https_token')).toBe(true)
    expect(repoURLSupportsCredentialKind('https://github.com/a/b.git', 'ssh_key')).toBe(false)
    expect(repoURLSupportsCredentialKind('git@github.com:a/b.git', 'ssh_key')).toBe(true)
    expect(repoURLSupportsCredentialKind('git@github.com:a/b.git', 'https_token')).toBe(false)
    expect(repoURLSupportsCredentialKind('file:///srv/repos/app', 'https_token')).toBe(false)
    expect(repoURLSupportsCredentialKind('file:///srv/repos/app', 'ssh_key')).toBe(false)

    expect(repoURLKindMismatch('https://github.com/a/b.git', 'ssh_key')).toBe(true)
    expect(repoURLKindMismatch('git@github.com:a/b.git', 'https_token')).toBe(true)
    expect(repoURLKindMismatch('git@github.com:a/b.git', 'ssh_key')).toBe(false)
    expect(repoURLKindMismatch('https://github.com/a/b.git', 'https_token')).toBe(false)
  })
})

describe('REPO_CREDENTIAL_KIND_TEXT', () => {
  it('localizes the supported kinds', () => {
    expect(REPO_CREDENTIAL_KIND_TEXT).toEqual({
      https_token: 'HTTPS Token',
      ssh_key: 'SSH 私钥（Deploy Key）',
    })
  })
})

describe('projectsAPI member routes remain unchanged', () => {
  it('lists members through the project path', async () => {
    apiRequestMock.mockResolvedValueOnce([])
    await projectsAPI.members('proj/1')
    expect(apiRequestMock).toHaveBeenCalledWith('/projects/proj%2F1/members')
  })
})
