import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  artifactDownloadFilename,
  buildsAPI,
  BUILD_STAGE_STATUS_TEXT,
  BUILD_STAGE_STATUS_TONE,
  BUILD_STATUS_TEXT,
  type Build,
  type BuildArtifact,
  type BuildStage,
} from './builds'
import { apiBlobRequest, apiRequest } from '@/stores/session'

vi.mock('@/stores/session', () => ({ apiRequest: vi.fn(), apiBlobRequest: vi.fn() }))

const apiRequestMock = vi.mocked(apiRequest)
const apiBlobMock = vi.mocked(apiBlobRequest)

beforeEach(() => {
  apiRequestMock.mockReset()
  apiBlobMock.mockReset()
})

afterEach(() => {
  vi.restoreAllMocks()
})

const stages: BuildStage[] = [
  { position: 0, name: 'build', command: 'echo one', status: 'succeeded', startedAt: 100, finishedAt: 101, exitCode: 0 },
  { position: 1, name: 'test', command: 'exit 3', status: 'failed', startedAt: 101, finishedAt: 102, exitCode: 3 },
  { position: 2, name: 'package', command: 'echo never', status: 'skipped' },
]

const build: Build = {
  id: 'build-0000000000000001',
  projectId: 'project-00000000000001',
  buildNumber: 1,
  status: 'failed',
  branch: 'main',
  command: 'echo one',
  repoUrl: '',
  triggeredBy: 'actor',
  createdAt: 100,
  startedAt: 100,
  finishedAt: 102,
  stages,
}

describe('buildsAPI build detail', () => {
  it('reads the build through the encoded path and keeps its stage snapshot', async () => {
    apiRequestMock.mockResolvedValueOnce(build)
    const result = await buildsAPI.build('build/1')
    expect(apiRequestMock).toHaveBeenCalledWith('/builds/build%2F1')
    expect(result.stages).toHaveLength(3)
    expect(result.stages?.[2].status).toBe('skipped')
    expect(result.stages?.[2].startedAt).toBeUndefined()
    expect(result.stages?.[2].exitCode).toBeUndefined()
    // exit code 0 must survive JSON round-tripping (a falsy check would drop it).
    expect(JSON.parse(JSON.stringify(result.stages?.[0])).exitCode).toBe(0)
  })

  it('keeps list pages free of the optional stage array in the type', () => {
    const listed: Build = { ...build, stages: undefined }
    expect(listed.stages).toBeUndefined()
    expect(JSON.stringify(listed)).not.toContain('"stages"')
  })
})

describe('buildsAPI AI diagnosis', () => {
  it('reads the cached diagnosis and can force a refresh', async () => {
    const diagnosis = {
      summary: '编译失败',
      likelyCause: '缺少依赖',
      confidence: 'high' as const,
      suggestions: ['安装依赖'],
      anchors: [{ seq: 7, reason: '模块解析错误' }],
    }
    apiRequestMock.mockResolvedValueOnce(diagnosis)
    await expect(buildsAPI.diagnosis('build/1')).resolves.toEqual(diagnosis)
    expect(apiRequestMock).toHaveBeenCalledWith('/builds/build%2F1/diagnosis')

    apiRequestMock.mockResolvedValueOnce(diagnosis)
    await buildsAPI.diagnose('build/1', true)
    expect(apiRequestMock).toHaveBeenLastCalledWith('/builds/build%2F1/diagnosis', {
      method: 'POST',
      body: JSON.stringify({ refresh: true }),
    })
  })
})

describe('build stage status labels', () => {
  it('localizes every stage status', () => {
    expect(BUILD_STAGE_STATUS_TEXT).toEqual({
      queued: '排队中',
      running: '运行中',
      succeeded: '成功',
      failed: '失败',
      cancelled: '已取消',
      skipped: '已跳过',
    })
  })

  it('maps every stage status to a badge tone', () => {
    expect(Object.keys(BUILD_STAGE_STATUS_TONE).sort()).toEqual(Object.keys(BUILD_STAGE_STATUS_TEXT).sort())
    expect(BUILD_STAGE_STATUS_TONE.succeeded).toBe('success')
    expect(BUILD_STAGE_STATUS_TONE.failed).toBe('error')
    expect(BUILD_STAGE_STATUS_TONE.running).toBe('running')
    expect(BUILD_STAGE_STATUS_TONE.queued).toBe('pending')
    expect(BUILD_STAGE_STATUS_TONE.cancelled).toBe('pending')
    expect(BUILD_STAGE_STATUS_TONE.skipped).toBe('neutral')
  })

  it('leaves the build status vocabulary unchanged', () => {
    expect(BUILD_STATUS_TEXT.interrupted).toBe('已中断')
    expect(Object.keys(BUILD_STATUS_TEXT)).toHaveLength(6)
  })
})

describe('buildsAPI stage-compatible routes', () => {
  it('triggers a build for the project path', async () => {
    apiRequestMock.mockResolvedValueOnce(build)
    await buildsAPI.trigger('project/1', 'main')
    expect(apiRequestMock).toHaveBeenCalledWith('/projects/project%2F1/builds', {
      method: 'POST',
      body: JSON.stringify({ branch: 'main' }),
    })
  })

  it('retries a terminal build without sending a body payload', async () => {
    apiRequestMock.mockResolvedValueOnce({ ...build, buildNumber: 2, status: 'queued' })
    const retried = await buildsAPI.retry('build-1')
    expect(apiRequestMock).toHaveBeenCalledWith('/builds/build-1/retry', { method: 'POST', body: '{}' })
    expect(retried.buildNumber).toBe(2)
  })
})

const artifact: BuildArtifact = {
  id: 'artifact-00000000000001',
  name: 'report.txt',
  path: 'out/report.txt',
  size: 15,
  sha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
  createdAt: 100,
  downloadUrl: '/api/v1/builds/build-1/artifacts/artifact-00000000000001',
}

describe('buildsAPI build artifacts (batch H3)', () => {
  it('lists artifacts through the encoded build path', async () => {
    apiRequestMock.mockResolvedValueOnce({ items: [artifact] })
    const result = await buildsAPI.artifacts('build/1')
    expect(apiRequestMock).toHaveBeenCalledWith('/builds/build%2F1/artifacts')
    expect(result.items).toHaveLength(1)
    expect(result.items[0].path).toBe('out/report.txt')
  })

  it('downloads with the bearer-injected blob helper and an octet-stream Accept', async () => {
    const blob = new Blob(['hello-artifact'], { type: 'application/octet-stream' })
    apiBlobMock.mockResolvedValueOnce({ blob, headers: new Headers() })
    const result = await buildsAPI.downloadArtifact('build/1', artifact)
    expect(apiBlobMock).toHaveBeenCalledWith(
      '/builds/build%2F1/artifacts/artifact-00000000000001',
      { headers: { Accept: 'application/octet-stream' } },
    )
    expect(result.blob).toBe(blob)
    // The download filename comes from the artifact name, never from the URL.
    expect(result.filename).toBe('report.txt')
  })
})

describe('artifactDownloadFilename', () => {
  it('keeps ordinary names', () => {
    expect(artifactDownloadFilename('report.txt')).toBe('report.txt')
  })

  it('strips path separators, control characters and header-breaking symbols', () => {
    expect(artifactDownloadFilename('a/b\\c.txt')).toBe('a_b_c.txt')
    expect(artifactDownloadFilename('a\nb.txt')).toBe('a_b.txt')
    expect(artifactDownloadFilename('a"b.txt')).toBe('a_b.txt')
    expect(artifactDownloadFilename('a\u0085b.txt')).toBe('a_b.txt')
  })

  it('replaces Unicode bidi/format characters so the saved name cannot reorder visually', () => {
    expect(artifactDownloadFilename('\u202Ereport.txt')).toBe('_report.txt')
    expect(artifactDownloadFilename('a\u202Eb.txt')).toBe('a_b.txt')
    expect(artifactDownloadFilename('\u2066report\u2069.txt')).toBe('_report_.txt')
    expect(artifactDownloadFilename('a\u200Eb.txt')).toBe('a_b.txt')
    expect(artifactDownloadFilename('\u061Creport.txt')).toBe('_report.txt')
  })

  it('falls back for empty or traversal-only names and caps the length', () => {
    expect(artifactDownloadFilename('')).toBe('artifact')
    expect(artifactDownloadFilename('..')).toBe('artifact')
    expect(artifactDownloadFilename('x'.repeat(300))).toHaveLength(100)
  })
})
