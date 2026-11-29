import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  buildsAPI,
  BUILD_STAGE_STATUS_TEXT,
  BUILD_STAGE_STATUS_TONE,
  BUILD_STATUS_TEXT,
  type Build,
  type BuildStage,
} from './builds'
import { apiRequest } from '@/stores/session'

vi.mock('@/stores/session', () => ({ apiRequest: vi.fn() }))

const apiRequestMock = vi.mocked(apiRequest)

beforeEach(() => {
  apiRequestMock.mockReset()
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
