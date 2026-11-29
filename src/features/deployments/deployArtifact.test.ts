import { describe, expect, it } from 'vitest'
import type { Build, BuildArtifact } from '@/api/builds'
import type { Deployment } from '@/api/deployTasks'
import {
  artifactDownloadHint,
  artifactOptionLabel,
  buildOptionLabel,
  succeededBuildOptions,
} from './deployArtifact'

const build = (overrides: Partial<Build>): Build => ({
  id: 'build-1',
  projectId: 'project-1',
  buildNumber: 1,
  status: 'succeeded',
  branch: 'main',
  command: 'echo ok',
  repoUrl: '',
  triggeredBy: 'actor',
  createdAt: 100,
  startedAt: 100,
  finishedAt: 101,
  ...overrides,
})

const artifact: BuildArtifact = {
  id: 'artifact-1',
  name: 'report.txt',
  path: 'out/report.txt',
  size: 1536,
  sha256: '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',
  createdAt: 100,
  downloadUrl: '/api/v1/builds/build-1/artifacts/artifact-1',
}

describe('succeededBuildOptions', () => {
  it('offers only succeeded builds and keeps the server order', () => {
    const builds = [
      build({ id: 'b3', buildNumber: 3, status: 'succeeded' }),
      build({ id: 'b2', buildNumber: 2, status: 'failed' }),
      build({ id: 'b1', buildNumber: 1, status: 'running' }),
      build({ id: 'b0', buildNumber: 4, status: 'succeeded' }),
    ]
    expect(succeededBuildOptions(builds).map((item) => item.id)).toEqual(['b3', 'b0'])
  })

  it('returns an empty list when no build succeeded yet', () => {
    expect(succeededBuildOptions([build({ status: 'queued' })])).toEqual([])
    expect(succeededBuildOptions([])).toEqual([])
  })
})

describe('option labels', () => {
  it('labels builds with the build number and the localized status', () => {
    expect(buildOptionLabel(build({ buildNumber: 7, status: 'succeeded' }))).toBe('#7 · 成功')
  })

  it('labels artifacts with the name and the humanized size', () => {
    expect(artifactOptionLabel(artifact)).toBe('report.txt · 1.5 KiB')
    expect(artifactOptionLabel({ ...artifact, size: 0 })).toBe('report.txt · 0 B')
  })
})

describe('artifactDownloadHint', () => {
  const deployment = (partial: Partial<Deployment>): Pick<Deployment, 'buildId' | 'artifact'> => ({
    buildId: 'build-1',
    artifact: { id: 'artifact-1', name: 'report.txt', path: 'out/report.txt', size: 15, sha256: 'a'.repeat(64) },
    ...partial,
  })

  it('is empty when the artifact is downloadable', () => {
    expect(artifactDownloadHint(deployment({}))).toBe('')
  })

  it('explains the cleaned-up artifact row and the missing build snapshot', () => {
    expect(artifactDownloadHint(deployment({ artifact: null }))).toBe('')
    expect(artifactDownloadHint(deployment({ artifact: { ...artifact, id: '' } }))).toBe(
      '历史产物记录已清理，无法下载',
    )
    expect(artifactDownloadHint(deployment({ buildId: '' }))).toBe('缺少构建记录，无法下载')
  })
})
